//go:build windows

// QQ 式悬浮卡片: 无边框置顶窗口, 悬停托盘图标 350ms 弹出,
// 显示未读数与最近 10 条消息。点击卡片 = 清未读 + 打开桌面;
// 光标离开「卡片+托盘图标」区域自动隐藏(看门狗定时器)。
package main

import (
	"fmt"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	timerWatch = 2 // 卡片看门狗定时器

	cardW       = 360 // 卡片宽度(px)
	cardRowH    = 56  // 单条消息行高
	cardHeadH   = 42  // 头部高度
	cardMaxRows = 10
)

// COLORREF = 0x00BBGGRR
const (
	clBg     = 0xFFFFFF
	clBorder = 0xD8D8D8
	clTitle  = 0x222222
	clBody   = 0x555555
	clApp    = 0xD85241 // RGB(65,82,216) 应用名蓝
	clTime   = 0x989898

	clBtnBg       = 0xF2F2F2 // 清除按钮常态底色
	clBtnBgHover  = 0xE4E4E4 // 悬停底色
	clBtnBorder   = 0xC8C8C8
	clBtnText     = 0x444444
)

// cardBtnRect 清除按钮在卡片头部的矩形(相对客户区)
func cardBtnRect(w int32) rect {
	return rect{L: w - 78, T: 9, R: w - 18, B: 33}
}

func ptInRect(r rect, p point) bool {
	return p.X >= r.L && p.X < r.R && p.Y >= r.T && p.Y < r.B
}

// lpPoint 从鼠标消息的 lParam 提取客户区坐标
func lpPoint(lp uintptr) point {
	return point{X: int32(int16(uint16(lp))), Y: int32(int16(uint16(lp >> 16)))}
}

var card struct {
	mu        sync.Mutex
	hwnd      uintptr
	vis       bool
	x, y, w, h int32
	ax, ay    int32 // 弹出时光标位置(= 托盘图标锚点)
	btnHover  bool  // 鼠标悬停在清除按钮上
	fontHead, fontTitle, fontBody uintptr
	brushBg, penBorder            uintptr
	brushBtn, brushBtnHover, penBtn uintptr
}

var cardWndProcCb = syscall.NewCallback(cardWndProc)

func init() {
	uiCardRefresh = func() {
		card.mu.Lock()
		vis, hwnd := card.vis, card.hwnd
		card.mu.Unlock()
		if vis && hwnd != 0 {
			procPostMessageW.Call(hwnd, wmAppCard, 0, 0)
		}
	}
}

func cardToggle() {
	card.mu.Lock()
	vis := card.vis
	card.mu.Unlock()
	if vis {
		cardHide()
	} else {
		cardShow(getCursor())
	}
}

// cardShow 在托盘图标上方弹出卡片(替代 tooltip, 有无未读都弹)
func cardShow(anchor point) {
	st.mu.Lock()
	recent := append([]Message{}, st.recent...)
	st.mu.Unlock()
	if len(recent) > cardMaxRows {
		recent = recent[:cardMaxRows]
	}

	h := cardEnsure()
	w := int32(cardW)
	ht := int32(cardHeadH) + int32(cardRowH)*int32(len(recent)) + 10

	// 位置: 光标上方右对齐, 约束在主屏工作区内(任务栏在顶栏时放光标下方)
	var wa rect
	procSystemParametersInfoW.Call(0x0030 /*SPI_GETWORKAREA*/, 0, uintptr(unsafe.Pointer(&wa)), 0)
	x := anchor.X - w + 20
	y := anchor.Y - ht - 8
	if x < wa.L {
		x = wa.L
	}
	if x+w > wa.R {
		x = wa.R - w
	}
	if y < wa.T {
		y = anchor.Y + 24
	}

	card.mu.Lock()
	card.ax, card.ay = anchor.X, anchor.Y
	card.x, card.y, card.w, card.h = x, y, w, ht
	card.vis = true
	card.mu.Unlock()

	procSetWindowPos.Call(h, ^uintptr(0) /*HWND_TOPMOST*/,
		uintptr(x), uintptr(y), uintptr(w), uintptr(ht),
		0x0040 /*SWP_SHOWWINDOW*/)
	setCardRgn(h, w, ht)
	procShowWindow.Call(h, 4 /*SW_SHOWNOACTIVATE*/)
	procSetTimer.Call(h, timerWatch, 300, 0)
	procInvalidateRect.Call(h, 0, 0)
}

func cardHide() {
	card.mu.Lock()
	vis, hwnd := card.vis, card.hwnd
	card.vis = false
	card.btnHover = false
	card.mu.Unlock()
	if vis && hwnd != 0 {
		procKillTimer.Call(hwnd, timerWatch)
		procShowWindow.Call(hwnd, 0 /*SW_HIDE*/)
	}
}

// cardResize 消息数变化时重算高度并重绘(卡片开着时来新消息实时刷新)
func cardResize() {
	st.mu.Lock()
	recent := append([]Message{}, st.recent...)
	st.mu.Unlock()
	if len(recent) > cardMaxRows {
		recent = recent[:cardMaxRows]
	}
	ht := int32(cardHeadH) + int32(cardRowH)*int32(len(recent)) + 10
	card.mu.Lock()
	card.h = ht
	card.mu.Unlock()
	procSetWindowPos.Call(card.hwnd, 0,
		0, 0, uintptr(cardW), uintptr(ht),
		0x2|0x4 /*SWP_NOMOVE|SWP_NOZORDER*/)
	setCardRgn(card.hwnd, cardW, ht)
	procInvalidateRect.Call(card.hwnd, 0, 0)
}

// setCardRgn 把窗口裁剪为与绘制一致的圆角矩形, 消掉四角黑残留。
// 成功后区域归系统所有, 不用 DeleteObject。
func setCardRgn(hwnd uintptr, w, h int32) {
	rgn, _, _ := procCreateRoundRectRgn.Call(0, 0, uintptr(w+1), uintptr(h+1), 16, 16)
	procSetWindowRgn.Call(hwnd, rgn, 1)
}

// cardWatchdog 每 300ms 检查: 光标离开「卡片+托盘图标」区域即隐藏
func cardWatchdog() {
	card.mu.Lock()
	vis := card.vis
	x, y, w, h := card.x, card.y, card.w, card.h
	ax, ay := card.ax, card.ay
	card.mu.Unlock()
	if !vis {
		return
	}
	pt := getCursor()
	inCard := pt.X >= x && pt.X < x+w && pt.Y >= y && pt.Y < y+h
	nearIcon := abs32(pt.X-ax) <= 48 && abs32(pt.Y-ay) <= 48
	if !inCard && !nearIcon {
		cardHide()
	}
}

// cardEnsure 懒创建卡片窗口与 GDI 资源(仅在 UI 线程调用)
func cardEnsure() uintptr {
	card.mu.Lock()
	h := card.hwnd
	card.mu.Unlock()
	if h != 0 {
		return h
	}

	hinst, _, _ := procGetModuleHandleW.Call(0)
	var wc wndClassEx
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	wc.LpfnWndProc = cardWndProcCb
	wc.HInstance = hinst
	wc.HCursor, _, _ = procLoadCursorW.Call(0, 32512)
	cls, _ := syscall.UTF16PtrFromString("pim-tray-card")
	wc.LpszClassName = uintptr(unsafe.Pointer(cls))
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	h, _, _ = procCreateWindowExW.Call(
		0x08000000|0x80|0x8, // WS_EX_NOACTIVATE|WS_EX_TOOLWINDOW|WS_EX_TOPMOST
		uintptr(unsafe.Pointer(cls)), 0,
		0x80000000, // WS_POPUP (无边框)
		0, 0, 0, 0, 0, 0, hinst, 0)

	card.mu.Lock()
	card.hwnd = h
	card.fontHead = makeFont(-15, 700)
	card.fontTitle = makeFont(-14, 700)
	card.fontBody = makeFont(-13, 400)
	card.brushBg, _, _ = procCreateSolidBrush.Call(clBg)
	card.penBorder, _, _ = procCreatePen.Call(0 /*PS_SOLID*/, 1, clBorder)
	card.brushBtn, _, _ = procCreateSolidBrush.Call(clBtnBg)
	card.brushBtnHover, _, _ = procCreateSolidBrush.Call(clBtnBgHover)
	card.penBtn, _, _ = procCreatePen.Call(0, 1, clBtnBorder)
	card.mu.Unlock()
	return h
}

func cardWndProc(hwnd uintptr, msg uint32, wp, lp uintptr) uintptr {
	switch msg {
	case wmPaint:
		paintCard(hwnd)
		return 0
	case wmEraseBkgnd:
		return 1 // 双缓冲内自绘背景, 禁默认擦除防闪烁
	case wmAppCard:
		cardResize()
		return 0
	case wmTimer:
		if wp == timerWatch {
			cardWatchdog()
		}
		return 0
	case wmMouseMove:
		pt := lpPoint(lp)
		card.mu.Lock()
		hover := ptInRect(cardBtnRect(card.w), pt)
		changed := hover != card.btnHover
		card.btnHover = hover
		card.mu.Unlock()
		if changed {
			procInvalidateRect.Call(hwnd, 0, 0)
		}
		return 0
	case wmLButtonUp:
		pt := lpPoint(lp)
		card.mu.Lock()
		inBtn := ptInRect(cardBtnRect(card.w), pt)
		card.mu.Unlock()
		cardHide()
		if inBtn {
			// 清除按钮: 只清未读, 不打开桌面
			go func() {
				clearUnread()
				if uiRefreshHook != nil {
					uiRefreshHook()
				}
			}()
			return 0
		}
		// 命中的消息行: 触发该通知的「查看」(QQ 打开对应聊天) + 清未读 + 切桌面
		st.mu.Lock()
		recent := append([]Message{}, st.recent...)
		st.mu.Unlock()
		clicked := Message{}
		if row := (pt.Y - cardHeadH) / cardRowH; pt.Y >= cardHeadH &&
			row >= 0 && row < int32(len(recent)) {
			clicked = recent[row]
		}
		go func() {
			notifyClick(clicked) // 先触发查看(QQ 开聊天窗), 再切桌面让用户看到
			clearUnread()
			openDesktop()
		}()
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wp, lp)
	return r
}

// paintCard GDI 绘制: 内存 DC 双缓冲 → BitBlt 一次性上屏(无闪烁);
// 白底圆角卡片 + 头部未读数/清除按钮 + 消息列表。
// 圆角外区域由窗口区域(SetWindowRgn)裁掉, 不留黑角。
func paintCard(hwnd uintptr) {
	var ps paintStruct
	hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	defer procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))

	card.mu.Lock()
	w, h := card.w, card.h
	fontHead, fontTitle, fontBody := card.fontHead, card.fontTitle, card.fontBody
	brushBg, penBorder := card.brushBg, card.penBorder
	brushBtn, penBtn, btnHover := card.brushBtn, card.penBtn, card.btnHover
	if btnHover {
		brushBtn = card.brushBtnHover
	}
	card.mu.Unlock()

	// 内存位图双缓冲
	memDC, _, _ := procCreateCompatibleDC.Call(hdc)
	defer procDeleteDC.Call(memDC)
	hbmp, _, _ := procCreateCompatibleBitmap.Call(hdc, uintptr(w), uintptr(h))
	defer procDeleteObject.Call(hbmp)
	obmp, _, _ := procSelectObject.Call(memDC, hbmp)
	defer procSelectObject.Call(memDC, obmp)

	// 整面白底(圆角外的四角也要有确定内容, 虽然会被窗口区域裁掉)
	bgRect := rect{L: 0, T: 0, R: w, B: h}
	procFillRect.Call(memDC, uintptr(unsafe.Pointer(&bgRect)), brushBg)

	// 圆角描边
	op, _, _ := procSelectObject.Call(memDC, penBorder)
	procRoundRect.Call(memDC, 0, 0, uintptr(w), uintptr(h), 16, 16)
	procSelectObject.Call(memDC, op)
	procSetBkMode.Call(memDC, 1) // TRANSPARENT

	dc := memDC // 以下所有绘制都进内存缓冲

	st.mu.Lock()
	unread := st.unread
	recent := append([]Message{}, st.recent...)
	st.mu.Unlock()
	if len(recent) > cardMaxRows {
		recent = recent[:cardMaxRows]
	}

	// 头部: 左侧未读数(无未读显示状态) + 右侧清除按钮
	head := "暂无未读"
	if unread > 0 {
		head = fmt.Sprintf("未读 %d 条", unread)
	}
	drawText(dc, fontHead, head, 16, 10, w-110, 24, clTitle)
	br := cardBtnRect(w)
	ob2, _, _ := procSelectObject.Call(dc, brushBtn)
	op2, _, _ := procSelectObject.Call(dc, penBtn)
	procRoundRect.Call(dc, uintptr(br.L), uintptr(br.T), uintptr(br.R), uintptr(br.B), 8, 8)
	procSelectObject.Call(dc, ob2)
	procSelectObject.Call(dc, op2)
	drawTextC(dc, fontBody, "清除", br, clBtnText)

	// 消息列表(最新在上); 时间列 68px 完整显示 HH:MM:SS
	for i, m := range recent {
		y := int32(cardHeadH) + int32(i)*cardRowH
		drawText(dc, fontTitle, rowTitle(m), 16, y+6, w-96, 20, clTitle)
		drawText(dc, fontBody, rowTime(m.TS), w-80, y+8, 68, 18, clTime)
		drawText(dc, fontBody, m.Body, 16, y+30, w-32, 18, clBody)
	}

	// 一次性上屏
	procBitBlt.Call(hdc, 0, 0, uintptr(w), uintptr(h), memDC, 0, 0, 0x00CC0020 /*SRCCOPY*/)
}

// drawText 单行文本, 超宽自动省略号
func drawText(hdc, font uintptr, s string, x, y, w, h int32, color uint32) {
	procSelectObject.Call(hdc, font)
	procSetTextColor.Call(hdc, uintptr(color))
	r := rect{L: x, T: y, R: x + w, B: y + h}
	b := utf16Clip(s, 200)
	procDrawTextW.Call(hdc, utf16Ptr(b), ^uintptr(0) /*cchText=-1*/,
		uintptr(unsafe.Pointer(&r)),
		0x20|0x8000|0x800) // DT_SINGLELINE|DT_END_ELLIPSIS|DT_NOPREFIX
}

// drawTextC 水平+垂直居中的单行文本(按钮用)
func drawTextC(hdc, font uintptr, s string, r rect, color uint32) {
	procSelectObject.Call(hdc, font)
	procSetTextColor.Call(hdc, uintptr(color))
	b := utf16Clip(s, 100)
	procDrawTextW.Call(hdc, utf16Ptr(b), ^uintptr(0),
		uintptr(unsafe.Pointer(&r)),
		0x20|0x1|0x4) // DT_SINGLELINE|DT_CENTER|DT_VCENTER
}

func rowTitle(m Message) string {
	switch {
	case m.Title != "" && m.App != "":
		return m.App + " · " + m.Title
	case m.Title != "":
		return m.Title
	case m.App != "":
		return m.App
	}
	return "新消息"
}

// rowTime 提取时间部分("11-30 09:44:47" → "09:44:47", 含秒)
func rowTime(ts string) string {
	if i := strings.Index(ts, " "); i >= 0 {
		return ts[i+1:]
	}
	return ts
}
