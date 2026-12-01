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
	tabCache.cache = make(map[uintptr]uintptr)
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
	t0 := time.Now()
	wins := chromiumWindows()

	// 1) 桌面页是活动标签: 窗口标题直接命中, 置前即可
	for _, h := range wins {
		if tabMatch(winTitle(h)) {
			logf("focus: 窗口标题命中, 置前 hwnd=0x%x", h)
			frontWindow(h)
			return true
		}
	}
	logf("focus: tier1 标题扫描 %v (%d 窗口)", time.Since(t0).Round(time.Millisecond), len(wins))

	// 2) 桌面页被切到后台: MSAA 遍历标签条 accDoDefaultAction 切换
	for _, h := range wins {
		for try := 0; try < switchTries; try++ {
			t, ok, built := msaaFindTab(h)
			if ok {
				cv := VARIANT{VT: vtI4} // CHILDID_SELF
				if t.childID != 0 {
					cv.Val = uintptr(uint32(t.childID))
				}
				t1 := time.Now()
				hr := comcall(t.parent, accDoDefaultAct, childToPtr(&cv))
				comcall(t.parent, 2 /*Release*/) // msaaFindTab 移交的引用
				logf("focus: accDoDefaultAction %v hr=0x%x", time.Since(t1).Round(time.Millisecond), hr)
				t2 := time.Now()
				frontWindow(h)
				logf("focus: frontWindow %v", time.Since(t2).Round(time.Millisecond))
				logf("focus: MSAA 切标签 %q hwnd=0x%x try=%d", t.name, h, try)
				return true
			}
			if built {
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

// msaaTabs 全量收集标签(仅测试/诊断用)
func msaaTabs(hwnd uintptr) []msaaTab {
	tabs, _, _, _ := findTabs(hwnd, maxWalkNodes, nil)
	return tabs
}

// tabCache 每个窗口的标签列表父容器(PAGETABLIST 所在层, IAccessible 引用)。
// 多窗口时逐窗口缓存, 否则未缓存窗口每次点击都全树遍历(实测 ~1s/窗口)
var tabCache struct {
	mu    sync.Mutex
	cache map[uintptr]uintptr // hwnd -> 容器引用
}

// treeDead 已确认无障碍树建不起来的窗口(Electron 小窗/隐藏窗口等),
// 停车期内跳过全树遍历, 到期自动重试; 标题检查(tier1)不受影响
var treeDead = struct {
	mu      sync.Mutex
	m       map[uintptr]time.Time
	strikes map[uintptr]int
}{m: make(map[uintptr]time.Time), strikes: make(map[uintptr]int)}

const (
	deadStrikes = 2                // 连续失败次数后停车
	deadParkDur = 10 * time.Minute // 停车时长
)

func treeDeadParked(hwnd uintptr) bool {
	treeDead.mu.Lock()
	defer treeDead.mu.Unlock()
	return time.Since(treeDead.m[hwnd]) < deadParkDur
}

func treeDeadMark(hwnd uintptr, built bool) {
	treeDead.mu.Lock()
	defer treeDead.mu.Unlock()
	if built {
		delete(treeDead.strikes, hwnd)
		return
	}
	treeDead.strikes[hwnd]++
	if treeDead.strikes[hwnd] >= deadStrikes {
		treeDead.m[hwnd] = time.Now()
		logf("tree dead hwnd=0x%x, park %v", hwnd, deadParkDur)
	}
}

func msaaFindTab(hwnd uintptr) (msaaTab, bool, bool) {
	if treeDeadParked(hwnd) {
		return msaaTab{}, false, true // 停车窗口不重试不等待
	}
	tabCache.mu.Lock()
	tl := tabCache.cache[hwnd]
	tabCache.mu.Unlock()
	if tl != 0 {
		t1 := time.Now()
		t, ok, healthy := matchInTablist(tl)
		if ok {
			logf("tab cache hit in %v", time.Since(t1).Round(time.Millisecond))
			return t, true, true
		}
		if healthy {
			// 缓存健康但该窗口没有目标标签: 直接跳过, 千万别重建(全树遍历 ~1s)
			return msaaTab{}, false, true
		}
		logf("tab cache stale in %v, rebuild", time.Since(t1).Round(time.Millisecond))
		// 缓存失配: 释放旧引用, 慢路径命中后重建
		comcall(tl, 2 /*Release*/)
		tabCache.mu.Lock()
		delete(tabCache.cache, hwnd)
		tabCache.mu.Unlock()
	} else if !treeDeadParked(hwnd) {
		logf("tab cache empty(hwnd=0x%x), full walk", hwnd)
	}
	_, t, ok, built := findTabs(hwnd, maxWalkNodes, tabMatch)
	treeDeadMark(hwnd, built)
	cacheTablist(hwnd, t) // 命中与否都缓存容器(容器来自遍历捕获, 与命中无关)
	return t, ok, built
}

// primeCache 启动时后台预取各窗口的标签容器缓存(只查找不切换), 让首次点击就快
func primeCache() {
	wins := chromiumWindows()
	n := 0
	for _, h := range wins {
		if _, ok, _ := msaaFindTab(h); ok {
			n++
		}
	}
	logf("tab cache primed (%d/%d windows)", n, len(wins))
}

// cacheTablist 缓存窗口的标签列表父容器。优先用遍历时捕获的直接父容器
// (walkAccTabs 已 AddRef, 权移交本函数), 回退 accParent / 简易子 parent;
// 建成后校验枚举子节点可用, 失败记日志不留坏缓存
func cacheTablist(hwnd uintptr, t msaaTab) {
	var tl uintptr
	if walkContainer != 0 {
		tl = walkContainer // 遍历时捕获并 AddRef, 引用移交缓存
		walkContainer = 0
	} else if t.childID != 0 {
		tl = t.parent // 简易子元素的 parent 就是容器
		comcall(tl, 1 /*AddRef*/, 0)
	} else if t.parent != 0 {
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
	old := tabCache.cache[hwnd]
	tabCache.cache[hwnd] = tl
	tabCache.mu.Unlock()
	if old != 0 {
		comcall(old, 2 /*Release*/)
	}
	if tl != 0 {
		logf("tab cache built hwnd=0x%x", hwnd)
	} else {
		logf("tab cache build FAILED hwnd=0x%x", hwnd)
	}
}

// matchInTablist 只枚举标签条容器的一层子节点匹配目标标签。
// healthy: 容器枚举成功且有标签子节点(缓存可继续用, 只是无目标)。
// 未命中时枚举到的引用自清; 命中时该标签的引用移交调用方
func matchInTablist(tablist uintptr) (t msaaTab, ok bool, healthy bool) {
	var cnt int32
	comcall(tablist, accChildCount, uintptr(unsafe.Pointer(&cnt)))
	if cnt <= 0 {
		return msaaTab{}, false, false
	}
	vars := make([]VARIANT, cnt)
	got := int32(0)
	if hr, _, _ := procAccessibleChildren.Call(tablist, 0, uintptr(cnt),
		uintptr(unsafe.Pointer(&vars[0])), uintptr(unsafe.Pointer(&got))); hr != 0 {
		return msaaTab{}, false, false
	}
	tabsSeen := 0
	for i := int32(0); i < got; i++ {
		v := vars[i]
		switch v.VT {
		case vtDispatch:
			child := v.Val
			self := VARIANT{VT: vtI4}
			if accRoleInt(child, self) == rolePageTab {
				tabsSeen++
				t := msaaTab{child, 0, accNameStr(child, self)}
				if tabMatch(t.name) {
					return t, true, true
				}
			}
			comcall(child, 2 /*Release*/)
		case vtI4:
			cid := int32(v.Val)
			cv := VARIANT{VT: vtI4, Val: uintptr(uint32(cid))}
			if accRoleInt(tablist, cv) == rolePageTab {
				tabsSeen++
				t := msaaTab{tablist, cid, accNameStr(tablist, cv)}
				if tabMatch(t.name) {
					comcall(tablist, 1 /*AddRef*/, 0) // 命中后引用移交调用方
					return t, true, true
				}
			}
		}
	}
	// 枚举成功且有标签 → 缓存健康, 只是该窗口没有目标标签
	return msaaTab{}, false, tabsSeen > 0
}

// msaaKeepWarm 周期保活: 有缓存时枚举一次标签条(让 Edge 感知客户端存活,
// 顺带保持标签名新鲜); 无缓存时浅层探测, 避免全树遍历烧 CPU
func msaaKeepWarm() {
	wins := chromiumWindows()
	live := make(map[uintptr]bool, len(wins))
	for _, h := range wins {
		live[h] = true
	}
	tabCache.mu.Lock()
	for h := range tabCache.cache { // 清理已关闭窗口的缓存引用
		if !live[h] {
			comcall(tabCache.cache[h], 2 /*Release*/)
			delete(tabCache.cache, h)
		}
	}
	tabCache.mu.Unlock()
	treeDead.mu.Lock()
	for h := range treeDead.m {
		if !live[h] {
			delete(treeDead.m, h)
			delete(treeDead.strikes, h)
		}
	}
	treeDead.mu.Unlock()
	for _, h := range wins {
		if treeDeadParked(h) {
			continue
		}
		tabCache.mu.Lock()
		tl := tabCache.cache[h]
		tabCache.mu.Unlock()
		if tl != 0 {
			matchInTablist(tl) // 枚举一次标签: 保活 + 保持标签名新鲜
			continue
		} // 无缓存: 浅层探测保树热; 顺路捕获到容器就建缓存
		findTabs(h, warmBudget, nil)
		if walkContainer != 0 {
			cacheTablist(h, msaaTab{})
		}
	}
}

// warmBudget 保活探测的节点预算(远小于正式遍历)
const warmBudget = 200

// findTabs 遍历 MSAA 树收集 PAGETAB(role=37)。
// match != nil 时命中即停并返回该标签; 否则收集全部直到预算耗尽。
// built: 无障碍树是否可访问(区分"树没建好要重试"和"树建好了但无目标标签")
func findTabs(hwnd uintptr, budget int, match func(string) bool) ([]msaaTab, msaaTab, bool, bool) {
	var pacc uintptr
	hr, _, _ := procAccessibleObjectFromWindow.Call(hwnd, objidClient,
		uintptr(unsafe.Pointer(&iidIAccessible)), uintptr(unsafe.Pointer(&pacc)))
	if hr != 0 || pacc == 0 {
		return nil, msaaTab{}, false, false
	}
	var tabs []msaaTab
	var hit msaaTab
	walkNodes = 0
	walkContainer = 0
	stopped := walkAccTabs(pacc, 0, &tabs, &hit, budget, match)
	// 提前终止也返回 stopped=true, 用 hit.parent 区分"命中"与"扫完标签条无目标"
	return tabs, hit, stopped && hit.parent != 0, walkNodes > 0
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
	foundTabHere := false
	for i := int32(0); i < got; i++ {
		v := vars[i]
		switch v.VT {
		case vtDispatch: // 子对象是独立 IAccessible
			child := v.Val
			self := VARIANT{VT: vtI4}
			role := accRoleInt(child, self)
			if role == rolePageTab {
				// 捕获标签的父容器(任意标签都行, 供缓存; 命中与否无关)
				if walkContainer == 0 {
					if n := comcall(pacc, 1 /*AddRef*/, 0); n != 0 {
						walkContainer = pacc
					}
				}
				foundTabHere = true
				t := msaaTab{child, 0, accNameStr(child, self)}
				if match != nil && match(t.name) {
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
				if walkContainer == 0 {
					if n := comcall(pacc, 1 /*AddRef*/, 0); n != 0 {
						walkContainer = pacc
					}
				}
				foundTabHere = true
				t := msaaTab{pacc, cid, accNameStr(pacc, cv)}
				if match != nil && match(t.name) {
					*hit = t
					return true
				}
				*tabs = append(*tabs, t)
			}
		}
	}
	// 标签条容器的子标签已扫完仍无目标 → 本窗口必无目标标签, 终止整树遍历
	// (避免继续深挖活动标签的网页内容树, 那是重建遍历 ~1s 的来源)
	if foundTabHere && walkContainer == pacc && match != nil {
		return true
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
