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
	notifyAnimMs    = 200
	notifySlide     = 22

	notifyWmPaint      = 0x000F
	notifyWmEraseBkgnd = 0x0014
	notifyWmLButtonUp  = 0x0202
	notifyWmTimer      = 0x0113
	notifyWmDestroy    = 0x0002

	notifyWsPopup        = 0x80000000
	notifyWsExTopmost    = 0x00000008
	notifyWsExToolwindow = 0x00000080
	notifyWsExNoactivate = 0x08000000
	notifyCsDropshadow   = 0x00020000

	notifySwHide           = 0
	notifySwShownoactivate = 4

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

	procRegisterClassExW   = user32.NewProc("RegisterClassExW")
	procCreateWindowExW    = user32.NewProc("CreateWindowExW")
	procBeginPaint         = user32.NewProc("BeginPaint")
	procEndPaint           = user32.NewProc("EndPaint")
	procFillRect           = user32.NewProc("FillRect")
	procInvalidateRect     = user32.NewProc("InvalidateRect")
	procDrawTextW          = user32.NewProc("DrawTextW")
	procSetWindowRgn       = user32.NewProc("SetWindowRgn")
	procCreateFontW        = notifyGdi32.NewProc("CreateFontW")
	procCreateSolidBrush   = notifyGdi32.NewProc("CreateSolidBrush")
	procCreateRoundRectRgn = notifyGdi32.NewProc("CreateRoundRectRgn")
	procCreatePen          = notifyGdi32.NewProc("CreatePen")
	procRoundRect          = notifyGdi32.NewProc("RoundRect")
	procEllipse            = notifyGdi32.NewProc("Ellipse")
	procGetStockObject     = notifyGdi32.NewProc("GetStockObject")
	procSelectObject       = notifyGdi32.NewProc("SelectObject")
	procDeleteObject       = notifyGdi32.NewProc("DeleteObject")
	procSetTextColor       = notifyGdi32.NewProc("SetTextColor")
	procSetBkMode          = notifyGdi32.NewProc("SetBkMode")

	procGetMessageW      = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")

	notifyOnce  sync.Once
	notifyReady = make(chan struct{})
	notifyHwnd  uintptr

	notifyMu       sync.Mutex
	notifyTitle    string
	notifyBody     string
	notifyWarn     bool
	notifyClickFn  func()
	notifyTargetX  int
	notifyTargetY  int
	notifyAnimAt   time.Time
	notifyHiding   bool
	notifyVisible  bool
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

func SetNotifyClick(fn func()) {
	notifyMu.Lock()
	notifyClickFn = fn
	notifyMu.Unlock()
}

func showNotifyPopup(title, body string, warn bool) {
	notifyOnce.Do(func() { go notifyThread() })
	<-notifyReady
	if notifyHwnd == 0 {
		return
	}
	notifyMu.Lock()
	notifyTitle, notifyBody, notifyWarn = title, body, warn
	notifyMu.Unlock()
	procPostMessageW.Call(notifyHwnd, notifyWmShow, 0, 0)
}

func notifyThread() {
	runtime.LockOSThread()
	className, _ := windows.UTF16PtrFromString("MCNotifyPopup")
	var inst windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &inst)
	wc := notifyWndClass{
		style:         notifyCsDropshadow,
		lpfnWndProc:   windows.NewCallback(notifyWndProc),
		hInstance:     uintptr(inst),
		lpszClassName: className,
	}
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		slog.Error("desktop: notify class register failed", "err", err)
		close(notifyReady)
		return
	}
	hwnd, _, err := procCreateWindowExW.Call(
		notifyWsExTopmost|notifyWsExToolwindow|notifyWsExNoactivate,
		uintptr(unsafe.Pointer(className)), 0, notifyWsPopup,
		0, 0, 0, 0, 0, 0, uintptr(inst), 0,
	)
	if hwnd == 0 {
		slog.Error("desktop: notify window create failed", "err", err)
		close(notifyReady)
		return
	}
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
	q := 1 - p
	return 1 - q*q*q
}

func notifyPresent(hwnd uintptr) {
	scale := float64(systemDPI()) / 96.0
	w := int(380 * scale)
	h := int(84 * scale)
	var wa [4]int32
	procSystemParametersInfoW.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&wa[0])), 0)
	margin := int(14 * scale)
	x := int(wa[2]) - w - margin
	y := int(wa[3]) - h - margin
	rad := int(14 * scale)
	rgn, _, _ := procCreateRoundRectRgn.Call(0, 0, uintptr(w), uintptr(h), uintptr(rad*2), uintptr(rad*2))
	procSetWindowRgn.Call(hwnd, rgn, 1)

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
		procSetWindowPos.Call(hwnd, 0, uintptr(x), uintptr(y), uintptr(w), uintptr(h), 0x0010|0x0040)
		procInvalidateRect.Call(hwnd, 0, 1)
		procSetTimer.Call(hwnd, notifyTimerLife, notifyLifetime, 0)
		return
	}
	startY := y + int(notifySlide*scale)
	procSetWindowPos.Call(hwnd, 0, uintptr(x), uintptr(startY), uintptr(w), uintptr(h), 0x0010|0x0040)
	procShowWindow.Call(hwnd, notifySwShownoactivate)
	procInvalidateRect.Call(hwnd, 0, 1)
	procSetTimer.Call(hwnd, notifyTimerAnim, 16, 0)
}

func notifyAnimStep(hwnd uintptr) {
	notifyMu.Lock()
	start, hiding, tx, ty := notifyAnimAt, notifyHiding, notifyTargetX, notifyTargetY
	notifyMu.Unlock()
	scale := float64(systemDPI()) / 96.0
	p := float64(time.Since(start).Milliseconds()) / notifyAnimMs
	e := notifyEase(p)
	off := int(notifySlide * scale * (1 - e))
	if hiding {
		off = int(notifySlide * scale * e)
	}
	procSetWindowPos.Call(hwnd, 0, uintptr(tx), uintptr(ty+off), 0, 0, 0x0001|0x0004|0x0010)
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
		if clicked {
			notifyMu.Lock()
			fn := notifyClickFn
			notifyMu.Unlock()
			if fn != nil {
				go fn()
			}
		}
		return
	}
	notifyHiding = true
	notifyAnimAt = time.Now()
	fn := notifyClickFn
	notifyMu.Unlock()
	procKillTimer.Call(hwnd, notifyTimerLife)
	procSetTimer.Call(hwnd, notifyTimerAnim, 16, 0)
	if clicked && fn != nil {
		go fn()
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
	bg, _, _ := procCreateSolidBrush.Call(notifyColSurface)
	procFillRect.Call(hdc, uintptr(unsafe.Pointer(&rc)), bg)
	procDeleteObject.Call(bg)

	scale := float64(systemDPI()) / 96.0
	rad := int(14 * scale)
	pen, _, _ := procCreatePen.Call(0, 1, notifyColBorder)
	oldPen, _, _ := procSelectObject.Call(hdc, pen)
	nullBrush, _, _ := procGetStockObject.Call(5)
	oldBrush, _, _ := procSelectObject.Call(hdc, nullBrush)
	procRoundRect.Call(hdc, 0, 0, uintptr(rc.r), uintptr(rc.b), uintptr(rad*2), uintptr(rad*2))
	procSelectObject.Call(hdc, oldBrush)
	procSelectObject.Call(hdc, oldPen)
	procDeleteObject.Call(pen)
	procSetBkMode.Call(hdc, 1)

	notifyMu.Lock()
	title, body, warn := notifyTitle, notifyBody, notifyWarn
	notifyMu.Unlock()

	pad := int(16 * scale)
	dotR := int(5 * scale)
	dotX := pad + dotR
	dotY := pad + int(9*scale)
	dotCol := uintptr(notifyColOk)
	if warn {
		dotCol = notifyColWarn
	}
	db, _, _ := procCreateSolidBrush.Call(dotCol)
	oldB, _, _ := procSelectObject.Call(hdc, db)
	nullPen, _, _ := procGetStockObject.Call(8)
	oldP, _, _ := procSelectObject.Call(hdc, nullPen)
	procEllipse.Call(hdc, uintptr(dotX-dotR), uintptr(dotY-dotR), uintptr(dotX+dotR), uintptr(dotY+dotR))
	procSelectObject.Call(hdc, oldP)
	procSelectObject.Call(hdc, oldB)
	procDeleteObject.Call(db)

	textX := int32(pad + int(18*scale))
	notifyDrawText(hdc, title, -int(14*scale), 600, notifyColTitle,
		winRect{textX, int32(pad - int(2*scale)), rc.r - int32(pad), int32(pad) + int32(20*scale)},
		notifyDtSingleline|notifyDtEndEllipsis|notifyDtNoprefix)
	notifyDrawText(hdc, body, -int(12*scale), 400, notifyColBody,
		winRect{textX, int32(pad) + int32(24*scale), rc.r - int32(pad), rc.b - int32(pad/2)},
		notifyDtWordbreak|notifyDtEndEllipsis|notifyDtNoprefix)
	procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
}

func notifyDrawText(hdc uintptr, text string, height, weight int, color uintptr, rc winRect, format uintptr) {
	if text == "" {
		return
	}
	face, _ := windows.UTF16PtrFromString("Microsoft YaHei UI")
	font, _, _ := procCreateFontW.Call(
		uintptr(height), 0, 0, 0, uintptr(weight), 0, 0, 0,
		1, 0, 0, 0, 0, uintptr(unsafe.Pointer(face)),
	)
	old, _, _ := procSelectObject.Call(hdc, font)
	procSetTextColor.Call(hdc, color)
	t, _ := windows.UTF16PtrFromString(text)
	procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(t)), ^uintptr(0), uintptr(unsafe.Pointer(&rc)), format)
	procSelectObject.Call(hdc, old)
	procDeleteObject.Call(font)
}
