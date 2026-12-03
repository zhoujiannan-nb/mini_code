package desktopwin

import (
	"log/slog"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	notifyWmShow    = 0x8000 + 1
	notifyTimerLife = 1
	notifyTimerAnim = 2
	notifyLifetime  = 60000
	notifyAnimMs    = 160
	notifySlide     = 16

	notifyWmPaint      = 0x000F
	notifyWmEraseBkgnd = 0x0014
	notifyWmSetCursor  = 0x0020
	notifyWmLButtonUp  = 0x0202
	notifyWmTimer      = 0x0113
	notifyWmDestroy    = 0x0002

	notifyIdcHand = 32649

	notifyWsPopup        = 0x80000000
	notifyWsExTopmost    = 0x00000008
	notifyWsExToolwindow = 0x00000080
	notifyWsExNoactivate = 0x08000000
	notifyWsExLayered    = 0x00080000

	notifySwHide           = 0
	notifySwShownoactivate = 4

	notifyLwaAlpha = 0x00000002

	notifySwpNoSize     = 0x0001
	notifySwpNoMove     = 0x0002
	notifySwpNoZOrder   = 0x0004
	notifySwpNoActivate = 0x0010
	notifySwpShowWindow = 0x0040
	notifyHwndTopmost   = ^uintptr(0)

	notifyDtSingleline  = 0x0020
	notifyDtEndEllipsis = 0x8000
	notifyDtNoprefix    = 0x0800
	notifyDtWordbreak   = 0x0010

	notifyColSurface = 0x00323232
	notifyColBorder  = 0x00464646
	notifyColTitle   = 0x00f1ece8
	notifyColBody    = 0x00a59c94
	notifyColOk      = 0x0080de4a
	notifyColWarn    = 0x005a60f0
)

var (
	notifyGdi32 = windows.NewLazySystemDLL("gdi32.dll")

	procRegisterClassExW = user32.NewProc("RegisterClassExW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procBeginPaint       = user32.NewProc("BeginPaint")
	procEndPaint         = user32.NewProc("EndPaint")
	procFillRect         = user32.NewProc("FillRect")
	procInvalidateRect   = user32.NewProc("InvalidateRect")
	procDrawTextW        = user32.NewProc("DrawTextW")
	procCreateFontW      = notifyGdi32.NewProc("CreateFontW")
	procCreateSolidBrush = notifyGdi32.NewProc("CreateSolidBrush")
	procCreatePen        = notifyGdi32.NewProc("CreatePen")
	procRoundRect        = notifyGdi32.NewProc("RoundRect")
	procEllipse          = notifyGdi32.NewProc("Ellipse")
	procGetStockObject   = notifyGdi32.NewProc("GetStockObject")
	procSelectObject     = notifyGdi32.NewProc("SelectObject")
	procDeleteObject     = notifyGdi32.NewProc("DeleteObject")
	procSetTextColor     = notifyGdi32.NewProc("SetTextColor")
	procSetBkMode        = notifyGdi32.NewProc("SetBkMode")
	procSetLayeredAttr   = user32.NewProc("SetLayeredWindowAttributes")
	procLoadCursorW      = user32.NewProc("LoadCursorW")
	procSetCursor        = user32.NewProc("SetCursor")

	procGetMessageW      = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")

	notifyOnce  sync.Once
	notifyReady = make(chan struct{})
	notifyHwnd  uintptr

	notifyMu        sync.Mutex
	notifyTitle     string
	notifyBody      string
	notifyWarn      bool
	notifySessionID string
	notifyClickFn   func(string)
	notifyTargetX   int
	notifyTargetY   int
	notifyAnimAt    time.Time
	notifyHiding    bool
	notifyVisible   bool

	notifyGdiMu    sync.Mutex
	notifyGdiScale float64
	notifyBgBrush  uintptr
	notifyOkBrush  uintptr
	notifyWarnBrs  uintptr
	notifyBorderPn uintptr
	notifyTitleFnt uintptr
	notifyBodyFnt  uintptr
)

type notifyWndClass struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type notifyPaintStruct struct {
	hdc         uintptr
	fErase      int32
	rcPaint     winRect
	fRestore    int32
	fIncUpdate  int32
	rgbReserved [32]byte
}

func SetNotifyClick(fn func(string)) {
	notifyMu.Lock()
	notifyClickFn = fn
	notifyMu.Unlock()
}

func showNotifyPopup(title, body string, warn bool, sessionID string) {
	notifyOnce.Do(func() { go notifyThread() })
	select {
	case <-notifyReady:
	case <-time.After(2 * time.Second):
		slog.Warn("desktop: notify window not ready, drop popup")
		return
	}
	if notifyHwnd == 0 {
		return
	}
	notifyMu.Lock()
	notifyTitle, notifyBody, notifyWarn, notifySessionID = title, body, warn, sessionID
	notifyMu.Unlock()
	procPostMessageW.Call(notifyHwnd, notifyWmShow, 0, 0)
}

func notifyThread() {
	runtime.LockOSThread()
	className, _ := windows.UTF16PtrFromString("MCNotifyPopup")
	var inst windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &inst)
	cursor, _, _ := procLoadCursorW.Call(0, notifyIdcHand)
	wc := notifyWndClass{
		lpfnWndProc:   windows.NewCallback(notifyWndProc),
		hInstance:     uintptr(inst),
		hCursor:       cursor,
		lpszClassName: className,
	}
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		slog.Error("desktop: notify class register failed", "err", err)
		close(notifyReady)
		return
	}
	scale := notifyDPIScale()
	w := int(380 * scale)
	h := int(84 * scale)
	x, y := notifyAnchor(w, h, scale)
	hwnd, _, err := procCreateWindowExW.Call(
		notifyWsExTopmost|notifyWsExToolwindow|notifyWsExNoactivate|notifyWsExLayered,
		uintptr(unsafe.Pointer(className)), 0, notifyWsPopup,
		uintptr(x), uintptr(y), uintptr(w), uintptr(h), 0, 0, uintptr(inst), 0,
	)
	if hwnd == 0 {
		slog.Error("desktop: notify window create failed", "err", err)
		close(notifyReady)
		return
	}
	notifyGdiEnsure(scale)
	procSetLayeredAttr.Call(hwnd, 0, 0, notifyLwaAlpha)
	notifyHwnd = hwnd
	close(notifyReady)
	var msg [6]uintptr
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg[0])), 0, 0, 0)
		if r == 0 || r == ^uintptr(0) {
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg[0])))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg[0])))
	}
}

func notifyDPIScale() float64 {
	dpi := systemDPI()
	if dpi < 96 {
		dpi = 96
	}
	return float64(dpi) / 96.0
}

func notifyAnchor(w, h int, scale float64) (int, int) {
	var wa [4]int32
	procSystemParametersInfoW.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&wa[0])), 0)
	margin := int(14 * scale)
	return int(wa[2]) - w - margin, int(wa[3]) - h - margin
}

func notifyGdiEnsure(scale float64) {
	notifyGdiMu.Lock()
	defer notifyGdiMu.Unlock()
	if notifyGdiScale == scale && notifyBgBrush != 0 {
		return
	}
	for _, obj := range []uintptr{notifyBgBrush, notifyOkBrush, notifyWarnBrs, notifyBorderPn, notifyTitleFnt, notifyBodyFnt} {
		if obj != 0 {
			procDeleteObject.Call(obj)
		}
	}
	notifyBgBrush, _, _ = procCreateSolidBrush.Call(notifyColSurface)
	notifyOkBrush, _, _ = procCreateSolidBrush.Call(notifyColOk)
	notifyWarnBrs, _, _ = procCreateSolidBrush.Call(notifyColWarn)
	notifyBorderPn, _, _ = procCreatePen.Call(0, 1, notifyColBorder)
	notifyTitleFnt = notifyMakeFont(-int(14*scale), 600)
	notifyBodyFnt = notifyMakeFont(-int(12*scale), 400)
	notifyGdiScale = scale
}

func notifyMakeFont(height, weight int) uintptr {
	face, _ := windows.UTF16PtrFromString("Microsoft YaHei UI")
	font, _, _ := procCreateFontW.Call(
		uintptr(height), 0, 0, 0, uintptr(weight), 0, 0, 0,
		1, 0, 0, 0, 0, uintptr(unsafe.Pointer(face)),
	)
	return font
}

func notifyAlpha(e float64, hiding bool) uintptr {
	a := e
	if hiding {
		a = 1 - e
	}
	if a < 0 {
		a = 0
	}
	if a > 1 {
		a = 1
	}
	return uintptr(a*255 + 0.5)
}

func notifyOffset(e float64, hiding bool, scale float64) int {
	off := notifySlide * scale * (1 - e)
	if hiding {
		off = notifySlide * scale * e
	}
	return int(off)
}

func notifyWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	switch msg {
	case notifyWmShow:
		notifyPresent(hwnd)
		return 0
	case notifyWmPaint:
		notifyPaint(hwnd)
		return 0
	case notifyWmEraseBkgnd:
		return 1
	case notifyWmLButtonUp:
		notifyDismiss(hwnd, true)
		return 0
	case notifyWmSetCursor:
		procSetCursor.Call(0, notifyIdcHand)
		return 1
	case notifyWmTimer:
		switch wp {
		case notifyTimerLife:
			procKillTimer.Call(hwnd, notifyTimerLife)
			notifyDismiss(hwnd, false)
		case notifyTimerAnim:
			notifyAnimStep(hwnd)
		}
		return 0
	case notifyWmDestroy:
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

func notifyEase(p float64) float64 {
	if p > 1 {
		p = 1
	}
	if p < 0 {
		p = 0
	}
	q := 1 - p
	return 1 - q*q*q
}

func notifyPresent(hwnd uintptr) {
	scale := notifyDPIScale()
	notifyGdiEnsure(scale)
	w := int(380 * scale)
	h := int(84 * scale)
	x, y := notifyAnchor(w, h, scale)

	notifyMu.Lock()
	notifyTargetX, notifyTargetY = x, y
	already := notifyVisible
	notifyHiding = false
	notifyVisible = true
	notifyAnimAt = time.Now()
	notifyMu.Unlock()

	procKillTimer.Call(hwnd, notifyTimerLife)
	procKillTimer.Call(hwnd, notifyTimerAnim)
	if already {
		procSetWindowPos.Call(hwnd, notifyHwndTopmost, uintptr(x), uintptr(y), uintptr(w), uintptr(h), notifySwpNoActivate)
		procSetLayeredAttr.Call(hwnd, 0, 255, notifyLwaAlpha)
		procInvalidateRect.Call(hwnd, 0, 0)
		procSetTimer.Call(hwnd, notifyTimerLife, notifyLifetime, 0)
		return
	}
	startY := y + notifyOffset(0, false, scale)
	procSetWindowPos.Call(hwnd, notifyHwndTopmost, uintptr(x), uintptr(startY), uintptr(w), uintptr(h), notifySwpNoActivate|notifySwpShowWindow)
	procSetLayeredAttr.Call(hwnd, 0, 0, notifyLwaAlpha)
	procInvalidateRect.Call(hwnd, 0, 0)
	procSetTimer.Call(hwnd, notifyTimerAnim, 8, 0)
}

func notifyAnimStep(hwnd uintptr) {
	notifyMu.Lock()
	start, hiding, tx, ty := notifyAnimAt, notifyHiding, notifyTargetX, notifyTargetY
	notifyMu.Unlock()
	scale := notifyDPIScale()
	p := float64(time.Since(start).Microseconds()) / (notifyAnimMs * 1000)
	e := notifyEase(p)
	off := notifyOffset(e, hiding, scale)
	procSetWindowPos.Call(hwnd, 0, uintptr(tx), uintptr(ty+off), 0, 0, notifySwpNoSize|notifySwpNoZOrder|notifySwpNoActivate)
	procSetLayeredAttr.Call(hwnd, 0, notifyAlpha(e, hiding), notifyLwaAlpha)
	if p >= 1 {
		procKillTimer.Call(hwnd, notifyTimerAnim)
		if hiding {
			procShowWindow.Call(hwnd, notifySwHide)
			notifyMu.Lock()
			notifyVisible = false
			notifyHiding = false
			notifyMu.Unlock()
		} else {
			procSetTimer.Call(hwnd, notifyTimerLife, notifyLifetime, 0)
		}
	}
}

func notifyDismiss(hwnd uintptr, clicked bool) {
	notifyMu.Lock()
	if !notifyVisible || notifyHiding {
		notifyMu.Unlock()
		return
	}
	notifyHiding = true
	notifyAnimAt = time.Now()
	fn := notifyClickFn
	sid := notifySessionID
	notifyMu.Unlock()
	procKillTimer.Call(hwnd, notifyTimerLife)
	procSetTimer.Call(hwnd, notifyTimerAnim, 8, 0)
	if clicked && fn != nil {
		go fn(sid)
	}
}

func notifyPaint(hwnd uintptr) {
	var ps notifyPaintStruct
	hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	if hdc == 0 {
		return
	}
	var rc winRect
	procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
	scale := notifyDPIScale()
	notifyGdiEnsure(scale)

	notifyGdiMu.Lock()
	bg, okB, warnB, pen := notifyBgBrush, notifyOkBrush, notifyWarnBrs, notifyBorderPn
	titleF, bodyF := notifyTitleFnt, notifyBodyFnt
	notifyGdiMu.Unlock()

	procFillRect.Call(hdc, uintptr(unsafe.Pointer(&rc)), bg)
	rad := int(14 * scale)
	oldPen, _, _ := procSelectObject.Call(hdc, pen)
	nullBrush, _, _ := procGetStockObject.Call(5)
	oldBrush, _, _ := procSelectObject.Call(hdc, nullBrush)
	procRoundRect.Call(hdc, 0, 0, uintptr(rc.r), uintptr(rc.b), uintptr(rad*2), uintptr(rad*2))
	procSelectObject.Call(hdc, oldBrush)
	procSelectObject.Call(hdc, oldPen)
	procSetBkMode.Call(hdc, 1)

	notifyMu.Lock()
	title, body, warn := notifyTitle, notifyBody, notifyWarn
	notifyMu.Unlock()

	pad := int(16 * scale)
	dotR := int(5 * scale)
	dotX := pad + dotR
	dotY := pad + int(9*scale)
	db := okB
	if warn {
		db = warnB
	}
	oldB, _, _ := procSelectObject.Call(hdc, db)
	nullPen, _, _ := procGetStockObject.Call(8)
	oldP, _, _ := procSelectObject.Call(hdc, nullPen)
	procEllipse.Call(hdc, uintptr(dotX-dotR), uintptr(dotY-dotR), uintptr(dotX+dotR), uintptr(dotY+dotR))
	procSelectObject.Call(hdc, oldP)
	procSelectObject.Call(hdc, oldB)

	textX := int32(pad + int(18*scale))
	notifyDrawText(hdc, title, titleF, notifyColTitle,
		winRect{textX, int32(pad - int(2*scale)), rc.r - int32(pad), int32(pad) + int32(20*scale)},
		notifyDtSingleline|notifyDtEndEllipsis|notifyDtNoprefix)
	notifyDrawText(hdc, body, bodyF, notifyColBody,
		winRect{textX, int32(pad) + int32(24*scale), rc.r - int32(pad), rc.b - int32(pad/2)},
		notifyDtWordbreak|notifyDtEndEllipsis|notifyDtNoprefix)
	procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
}

func notifyDrawText(hdc uintptr, text string, font, color uintptr, rc winRect, format uintptr) {
	if text == "" || font == 0 {
		return
	}
	old, _, _ := procSelectObject.Call(hdc, font)
	procSetTextColor.Call(hdc, color)
	t, _ := windows.UTF16PtrFromString(text)
	procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(t)), ^uintptr(0), uintptr(unsafe.Pointer(&rc)), format)
	procSelectObject.Call(hdc, old)
}
