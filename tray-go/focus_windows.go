//go:build windows

// 找回已打开的网页桌面标签页(三级策略):
//  1. 窗口标题匹配: 桌面页为活动标签时窗口标题含目标名, 直接置前(瞬时)
//  2. MSAA 切标签: Chromium 标签条不在 UIA 树里但在 MSAA(IAccessible) 树里
//     (ROLE_SYSTEM_PAGETAB=37), accDoDefaultAction 等效点击该标签;
//     Edge 无障碍树懒建+客户端断开后回收, 冷连接需轮询等待重建
//  3. 都失败由 worker 回退 openURL 开新标签
//
// COM STA 要求所有调用在同一线程: 独立 goroutine LockOSThread + channel 串行化;
// 后台 15s 心跳探测窗口, 减少 Edge 回收无障碍树导致的冷等待。
package main

import (
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// 桌面页标签匹配词: relay 注入固定标题「pim 桌面」;「Ubuntu KDE」是注入生效前
// 旧桌面页的原始标题(Selkies 页), 保留兜底。Edge 标签名带内存占用后缀, 用 contains。
var desktopTabTitles = []string{"pim 桌面", "Ubuntu KDE"}

const (
	objidClient     = 0xFFFFFFFC // 窗口客户区 MSAA 对象
	rolePageTab     = 37         // ROLE_SYSTEM_PAGETAB
	rolePageTabLst  = 60         // ROLE_SYSTEM_PAGETABLIST(标签条容器)
	maxWalkNodes    = 3000       // MSAA 树遍历节点上限(桌面页内容树可能很大)
	switchTries     = 8          // 无障碍树懒建重试次数
	switchRetryWait = 800 * time.Millisecond
)

var (
	ole32  = syscall.NewLazyDLL("ole32.dll")
	oleacc = syscall.NewLazyDLL("oleacc.dll")
)

var (
	procCoInitializeEx             = ole32.NewProc("CoInitializeEx")
	procEnumWindows                = user32.NewProc("EnumWindows")
	procIsWindowVisible            = user32.NewProc("IsWindowVisible")
	procGetWindowTextW             = user32.NewProc("GetWindowTextW")
	procGetClassNameW              = user32.NewProc("GetClassNameW")
	procIsIconic                   = user32.NewProc("IsIconic")
	prockeybd_event                = user32.NewProc("keybd_event")
	procAccessibleObjectFromWindow = oleacc.NewProc("AccessibleObjectFromWindow")
	procAccessibleChildren         = oleacc.NewProc("AccessibleChildren")
)

var iidIAccessible = GUID{0x618736e0, 0x3c3d, 0x11cf,
	[8]byte{0x81, 0x0c, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}

// ---------- COM 基础 ----------

type GUID struct {
	D1 uint32
	D2 uint16
	D3 uint16
	D4 [8]byte
}

// VARIANT, x64 下 24 字节
type VARIANT struct {
	VT  uint16
	R1  uint16
	R2  uint16
	R3  uint16
	Val uintptr
	R4  uintptr
}

const (
	vtI4       = 3
	vtDispatch = 9
	vtBstr     = 8
)

// vt 取 COM 对象 vtable 第 idx 项地址
func vt(p uintptr, idx int) uintptr {
	t := *(*uintptr)(unsafe.Pointer(p))
	return *(*uintptr)(unsafe.Pointer(t + uintptr(idx)*8))
}

func comcall(p uintptr, idx int, args ...uintptr) uintptr {
	all := append([]uintptr{p}, args...)
	r1, _, _ := syscall.SyscallN(vt(p, idx), all...)
	return r1
}

func childToPtr(v *VARIANT) uintptr { return uintptr(unsafe.Pointer(v)) }

// IAccessible vtable 下标(IDispatch 占 0-6, 经 oleacc.h 核对)
const (
	accChildCount   = 8
	accParent       = 7
	accName         = 10
	accRole         = 13
	accHitTest      = 24
	accDoDefaultAct = 25
)

// ---------- 托盘集成入口 ----------

var (
	focusReq  chan struct{} // 切换请求(容量 1, 连点去重)
	focusRes  chan bool     // 切换结果(testFocus 同步等待用)
	testFocus func() bool   // --focus 自测入口(仅 Windows)
)

func init() {
	focusReq = make(chan struct{}, 1)
	focusRes = make(chan bool, 1)
	// findDesktop 托盘钩子: 投递请求即返回(容量 1, 连点去重), 由 focusWorker 异步执行
	findDesktop = func() {
		select {
		case focusReq <- struct{}{}:
		default:
		}
	}
	// 注意: COM 对象有套间亲和性, 缓存等一切 MSAA 操作必须只在 focusWorker
	// 线程发生; 自测也经请求通道走 worker(带超时), 绝不能在其他线程直调
	testFocus = func() bool {
		select {
		case focusReq <- struct{}{}:
		default:
		}
		select {
		case r := <-focusRes:
			return r
		case <-time.After(30 * time.Second):
			logf("focus: 自测等待超时")
			return false
		}
	}
	go focusWorker()
}

// focusWorker 常驻 COM 线程: 处理切换请求 + 周期性探测保活
func focusWorker() {
	runtime.LockOSThread()
	procCoInitializeEx.Call(0, 2)
	primeCache() // 后台预取标签条缓存, 首次点击即快
	keep := time.NewTicker(15 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-focusReq:
			t0 := time.Now()
			ok := focusDesktop()
			if !ok {
				logf("focus: 未找回桌面标签, 回退打开新页")
				openURL(serverURL + "/")
			}
			logf("focus done in %v", time.Since(t0).Round(time.Millisecond))
			select {
			case focusRes <- ok:
			default:
			}
		case <-keep.C:
			msaaKeepWarm()
		}
	}
}

// focusDesktop 三级策略, 命中返回 true(不做回退, 由调用方决定)
func focusDesktop() bool {
	wins := chromiumWindows()

	// 1) 桌面页是活动标签: 窗口标题直接命中, 置前即可
	for _, h := range wins {
		if tabMatch(winTitle(h)) {
			logf("focus: 窗口标题命中, 置前 hwnd=0x%x", h)
			frontWindow(h)
			return true
		}
	}

	// 2) 桌面页被切到后台: MSAA 遍历标签条 accDoDefaultAction 切换
	for _, h := range wins {
		for try := 0; try < switchTries; try++ {
			t, ok := msaaFindTab(h)
			if ok {
				cv := VARIANT{VT: vtI4} // CHILDID_SELF
				if t.childID != 0 {
					cv.Val = uintptr(uint32(t.childID))
				}
				hr := comcall(t.parent, accDoDefaultAct, childToPtr(&cv))
				comcall(t.parent, 2 /*Release*/) // msaaFindTab 移交的引用
				frontWindow(h)
				logf("focus: MSAA 切标签 %q hwnd=0x%x try=%d hr=0x%x", t.name, h, try, hr)
				return true
			}
			if len(msaaTabs(h)) > 0 {
				break // 树已建但没有目标标签, 不必等重建
			}
			time.Sleep(switchRetryWait) // 树还没建好(懒建), 等待重试
		}
	}
	return false
}

// tabMatch 标签名(或窗口标题)是否为桌面页
func tabMatch(s string) bool {
	s = strings.ToLower(s)
	for _, kw := range desktopTabTitles {
		if strings.Contains(s, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

// frontWindow 恢复最小化并置前。
// 前台锁: 本进程不拥有前台权限时 SetForegroundWindow 会被系统静默拒绝,
// 先模拟一次 Alt 按下/抬起解锁(标准 hack), 再置前。
func frontWindow(hwnd uintptr) {
	if ic, _, _ := procIsIconic.Call(hwnd); ic != 0 {
		procShowWindow.Call(hwnd, 9 /*SW_RESTORE*/)
	}
	prockeybd_event.Call(0x12 /*VK_MENU*/, 0, 0, 0)
	prockeybd_event.Call(0x12, 0, 2 /*KEYEVENTF_KEYUP*/, 0)
	procSetForegroundWindow.Call(hwnd)
}

// ---------- Chromium 窗口枚举 ----------

var (
	chromiumHwnds  []uintptr
	chromiumEnumCb = syscall.NewCallback(chromiumEnumProc)
)

func chromiumEnumProc(hwnd, lp uintptr) uintptr {
	if vis, _, _ := procIsWindowVisible.Call(hwnd); vis == 0 {
		return 1
	}
	buf := make([]uint16, 128)
	procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), 128)
	if utf16ToStr(buf) == "Chrome_WidgetWin_1" {
		chromiumHwnds = append(chromiumHwnds, hwnd)
	}
	return 1
}

func chromiumWindows() []uintptr {
	chromiumHwnds = nil
	procEnumWindows.Call(chromiumEnumCb, 0)
	return chromiumHwnds
}

func winTitle(hwnd uintptr) string {
	buf := make([]uint16, 256)
	n, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), 256)
	return utf16ToStr(buf[:n])
}

func utf16ToStr(b []uint16) string {
	for i, c := range b {
		if c == 0 {
			return syscall.UTF16ToString(b[:i])
		}
	}
	return syscall.UTF16ToString(b)
}

// ---------- MSAA 树遍历 ----------

type msaaTab struct {
	parent  uintptr
	childID int32
	name    string
}

// msaaTabs 全量收集标签(用于判断树是否已建)
func msaaTabs(hwnd uintptr) []msaaTab {
	tabs, _, _ := findTabs(hwnd, maxWalkNodes, nil)
	return tabs
}

// tabCache 已定位的标签条容器(PAGETABLIST 的 IAccessible 引用, 缓存持有)。
// 命中一次后记住, 后续切换只枚举它的一层子节点(毫秒级), 避开全树遍历
// ——全树遍历(含活动标签的整个网页内容树)是切换延迟的主要来源;
// 树重建/结构变化导致失配时自动回退慢路径并重新缓存
var tabCache struct {
	mu      sync.Mutex
	hwnd    uintptr
	tablist uintptr
}

func msaaFindTab(hwnd uintptr) (msaaTab, bool) {
	tabCache.mu.Lock()
	tl, ch := tabCache.tablist, tabCache.hwnd
	tabCache.mu.Unlock()
	if tl != 0 && ch == hwnd {
		t1 := time.Now()
		if t, ok := matchInTablist(tl); ok {
			logf("tab cache hit in %v", time.Since(t1).Round(time.Millisecond))
			return t, true
		}
		logf("tab cache enumerate failed in %v", time.Since(t1).Round(time.Millisecond))
		// 缓存失配: 释放旧引用, 慢路径命中后重建
		comcall(tl, 2 /*Release*/)
		tabCache.mu.Lock()
		tabCache.tablist = 0
		tabCache.mu.Unlock()
		logf("tab cache miss, rebuild")
	} else if tl == 0 {
		logf("tab cache empty, full walk")
	}
	_, t, ok := findTabs(hwnd, maxWalkNodes, tabMatch)
	if ok {
		cacheTablist(t, hwnd)
	}
	return t, ok
}

// primeCache 启动时后台预取标签条缓存(只查找不切换), 让首次点击就快
func primeCache() {
	for _, h := range chromiumWindows() {
		if _, ok := msaaFindTab(h); ok {
			logf("tab cache primed")
			return
		}
	}
}

// cacheTablist 缓存标签列表的父容器引用。优先用遍历命中时捕获的直接父容器
// (walkAccTabs 已 AddRef, 权移交本函数), 回退 accParent / 简易子 parent;
// 建成后校验枚举子节点可用, 失败记日志不留坏缓存
func cacheTablist(t msaaTab, hwnd uintptr) {
	var tl uintptr
	if walkContainer != 0 {
		tl = walkContainer // 遍历时捕获并 AddRef, 引用移交缓存
		walkContainer = 0
	} else if t.childID != 0 {
		tl = t.parent // 简易子元素的 parent 就是容器
		comcall(tl, 1 /*AddRef*/, 0)
	} else {
		var pv VARIANT
		comcall(t.parent, accParent, uintptr(unsafe.Pointer(&pv)))
		if pv.VT == vtDispatch && pv.Val != 0 {
			tl = pv.Val // get_accParent 返回新引用
		}
	}
	// 校验: 容器必须能枚举出子节点(空枚举说明引用失效或拿错对象)
	if tl != 0 {
		var cnt int32
		comcall(tl, accChildCount, uintptr(unsafe.Pointer(&cnt)))
		if cnt <= 0 {
			logf("tab cache: container childCount=%d, drop", cnt)
			comcall(tl, 2 /*Release*/)
			tl = 0
		}
	}
	tabCache.mu.Lock()
	old := tabCache.tablist
	tabCache.hwnd, tabCache.tablist = hwnd, tl
	tabCache.mu.Unlock()
	if old != 0 {
		comcall(old, 2 /*Release*/)
	}
	if tl != 0 {
		logf("tab cache built hwnd=0x%x", hwnd)
	} else {
		logf("tab cache build FAILED")
	}
}

// matchInTablist 只枚举标签条容器的一层子节点匹配目标标签
// (未命中时枚举到的引用自清; 命中时该标签的引用移交调用方)
func matchInTablist(tablist uintptr) (msaaTab, bool) {
	var cnt int32
	comcall(tablist, accChildCount, uintptr(unsafe.Pointer(&cnt)))
	if cnt <= 0 {
		return msaaTab{}, false
	}
	vars := make([]VARIANT, cnt)
	got := int32(0)
	if hr, _, _ := procAccessibleChildren.Call(tablist, 0, uintptr(cnt),
		uintptr(unsafe.Pointer(&vars[0])), uintptr(unsafe.Pointer(&got))); hr != 0 {
		return msaaTab{}, false
	}
	for i := int32(0); i < got; i++ {
		v := vars[i]
		switch v.VT {
		case vtDispatch:
			child := v.Val
			self := VARIANT{VT: vtI4}
			if accRoleInt(child, self) == rolePageTab {
				t := msaaTab{child, 0, accNameStr(child, self)}
				if tabMatch(t.name) {
					return t, true // 引用移交调用方
				}
			}
			comcall(child, 2 /*Release*/)
		case vtI4:
			cid := int32(v.Val)
			cv := VARIANT{VT: vtI4, Val: uintptr(uint32(cid))}
			if accRoleInt(tablist, cv) == rolePageTab {
				t := msaaTab{tablist, cid, accNameStr(tablist, cv)}
				if tabMatch(t.name) {
					comcall(tablist, 1 /*AddRef*/, 0) // 命中后引用移交调用方
					return t, true
				}
			}
		}
	}
	return msaaTab{}, false
}

// msaaKeepWarm 周期保活: 有缓存时枚举一次标签条(让 Edge 感知客户端存活,
// 顺带保持标签名新鲜); 无缓存时浅层探测, 避免全树遍历烧 CPU
func msaaKeepWarm() {
	tabCache.mu.Lock()
	tl := tabCache.tablist
	tabCache.mu.Unlock()
	if tl != 0 {
		matchInTablist(tl)
		return
	}
	for _, h := range chromiumWindows() {
		findTabs(h, warmBudget, nil) // 浅层走一小段即停
	}
}

// warmBudget 保活探测的节点预算(远小于正式遍历)
const warmBudget = 200

// findTabs 遍历 MSAA 树收集 PAGETAB(role=37)。
// match != nil 时命中即停并返回该标签; 否则收集全部直到预算耗尽。
func findTabs(hwnd uintptr, budget int, match func(string) bool) ([]msaaTab, msaaTab, bool) {
	var pacc uintptr
	hr, _, _ := procAccessibleObjectFromWindow.Call(hwnd, objidClient,
		uintptr(unsafe.Pointer(&iidIAccessible)), uintptr(unsafe.Pointer(&pacc)))
	if hr != 0 || pacc == 0 {
		return nil, msaaTab{}, false
	}
	var tabs []msaaTab
	var hit msaaTab
	walkNodes = 0
	walkContainer = 0
	stopped := walkAccTabs(pacc, 0, &tabs, &hit, budget, match)
	return tabs, hit, stopped && match != nil
}

var walkNodes int
var walkContainer uintptr // 命中标签的直接父容器(遍历时 AddRef 捕获)

// walkAccTabs 递归遍历: 子元素两种形态, VT_DISPATCH=独立 IAccessible 对象;
// VT_I4=简易子 ID 经父对象访问。命中 match 时返回 true 并向上终止整棵遍历。
func walkAccTabs(pacc uintptr, depth int, tabs *[]msaaTab, hit *msaaTab, budget int, match func(string) bool) bool {
	defer comcall(pacc, 2 /*Release*/)
	if depth > 14 {
		return false
	}
	walkNodes++
	if walkNodes > budget {
		return false
	}
	var cnt int32
	comcall(pacc, accChildCount, uintptr(unsafe.Pointer(&cnt)))
	if cnt <= 0 {
		return false
	}
	vars := make([]VARIANT, cnt)
	got := int32(0)
	hr, _, _ := procAccessibleChildren.Call(pacc, 0, uintptr(cnt),
		uintptr(unsafe.Pointer(&vars[0])), uintptr(unsafe.Pointer(&got)))
	if hr != 0 {
		return false
	}
	for i := int32(0); i < got; i++ {
		v := vars[i]
		switch v.VT {
		case vtDispatch: // 子对象是独立 IAccessible
			child := v.Val
			self := VARIANT{VT: vtI4}
			role := accRoleInt(child, self)
			if role == rolePageTab {
				t := msaaTab{child, 0, accNameStr(child, self)}
				if match != nil && match(t.name) {
					// 捕获命中标签的直接父容器(枚举其子节点即标签列表, 缓存用)
					if walkContainer == 0 {
						if n := comcall(pacc, 1 /*AddRef*/, 0); n != 0 {
							walkContainer = pacc
						}
					}
					*hit = t
					return true
				}
				*tabs = append(*tabs, t)
				comcall(child, 2 /*Release*/) // 仅取名字, 引用即还
			} else if walkAccTabs(child, depth+1, tabs, hit, budget, match) {
				return true
			}
		case vtI4: // 简易子元素, 经父对象访问
			cid := int32(v.Val)
			cv := VARIANT{VT: vtI4, Val: uintptr(uint32(cid))}
			role := accRoleInt(pacc, cv)
			if role == rolePageTab {
				t := msaaTab{pacc, cid, accNameStr(pacc, cv)}
				if match != nil && match(t.name) {
					if walkContainer == 0 {
						if n := comcall(pacc, 1 /*AddRef*/, 0); n != 0 {
							walkContainer = pacc
						}
					}
					*hit = t
					return true
				}
				*tabs = append(*tabs, t)
			}
		}
	}
	return false
}

func accNameStr(pacc uintptr, child VARIANT) string {
	var bstr uintptr
	comcall(pacc, accName, childToPtr(&child), uintptr(unsafe.Pointer(&bstr)))
	if bstr == 0 {
		return ""
	}
	l := *(*int32)(unsafe.Pointer(bstr - 4))
	if l <= 0 {
		return ""
	}
	return utf16ToStr((*[1 << 15]uint16)(unsafe.Pointer(bstr))[:l:l])
}

func accRoleInt(pacc uintptr, child VARIANT) int32 {
	var rv VARIANT
	comcall(pacc, accRole, childToPtr(&child), uintptr(unsafe.Pointer(&rv)))
	if rv.VT == vtI4 {
		return int32(rv.Val)
	}
	return -1
}
