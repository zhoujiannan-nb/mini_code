package desktopwin

import (
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestNotifyEaseBounds(t *testing.T) {
	if got := notifyEase(0); got != 0 {
		t.Fatalf("ease(0)=%v", got)
	}
	if got := notifyEase(1); got != 1 {
		t.Fatalf("ease(1)=%v", got)
	}
	if got := notifyEase(-0.5); got != 0 {
		t.Fatalf("ease(-0.5)=%v", got)
	}
	if got := notifyEase(2); got != 1 {
		t.Fatalf("ease(2)=%v", got)
	}
	mid := notifyEase(0.5)
	if mid <= 0.5 || mid >= 1 {
		t.Fatalf("ease(0.5)=%v 应为快出缓停曲线", mid)
	}
}

func TestNotifyAlphaAndOffset(t *testing.T) {
	if got := notifyAlpha(0, false); got != 0 {
		t.Fatalf("show alpha(0)=%d", got)
	}
	if got := notifyAlpha(1, false); got != 255 {
		t.Fatalf("show alpha(1)=%d", got)
	}
	if got := notifyAlpha(0, true); got != 255 {
		t.Fatalf("hide alpha(0)=%d", got)
	}
	if got := notifyAlpha(1, true); got != 0 {
		t.Fatalf("hide alpha(1)=%d", got)
	}
	if got := notifyOffset(1, false, 1); got != 0 {
		t.Fatalf("show offset(1)=%d", got)
	}
	if got := notifyOffset(0, false, 1); got != notifySlide {
		t.Fatalf("show offset(0)=%d", got)
	}
	if got := notifyOffset(1, true, 1); got != notifySlide {
		t.Fatalf("hide offset(1)=%d", got)
	}
}

func TestNotifyGdiCacheReuse(t *testing.T) {
	notifyGdiMu.Lock()
	saved := []uintptr{notifyBgBrush, notifyOkBrush, notifyWarnBrs, notifyBorderPn, notifyTitleFnt, notifyBodyFnt}
	savedScale := notifyGdiScale
	notifyBgBrush, notifyOkBrush, notifyWarnBrs, notifyBorderPn, notifyTitleFnt, notifyBodyFnt = 0, 0, 0, 0, 0, 0
	notifyGdiScale = 0
	notifyGdiMu.Unlock()
	defer func() {
		notifyGdiMu.Lock()
		notifyBgBrush, notifyOkBrush, notifyWarnBrs, notifyBorderPn, notifyTitleFnt, notifyBodyFnt = saved[0], saved[1], saved[2], saved[3], saved[4], saved[5]
		notifyGdiScale = savedScale
		notifyGdiMu.Unlock()
	}()

	notifyGdiEnsure(1)
	notifyGdiMu.Lock()
	first := []uintptr{notifyBgBrush, notifyTitleFnt, notifyBodyFnt}
	notifyGdiMu.Unlock()
	if first[0] == 0 || first[1] == 0 || first[2] == 0 {
		t.Skip("GDI 对象创建失败(无桌面会话?)")
	}
	notifyGdiEnsure(1)
	notifyGdiMu.Lock()
	second := []uintptr{notifyBgBrush, notifyTitleFnt, notifyBodyFnt}
	notifyGdiMu.Unlock()
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("同 DPI 二次 ensure 重建了 GDI 对象 #%d", i)
		}
	}
	notifyGdiEnsure(1.5)
	notifyGdiMu.Lock()
	third := notifyBgBrush
	notifyGdiMu.Unlock()
	if third == first[0] {
		t.Fatal("DPI 变化后必须重建 GDI 对象")
	}
	notifyGdiMu.Lock()
	objs := []uintptr{notifyBgBrush, notifyOkBrush, notifyWarnBrs, notifyBorderPn, notifyTitleFnt, notifyBodyFnt}
	notifyBgBrush, notifyOkBrush, notifyWarnBrs, notifyBorderPn, notifyTitleFnt, notifyBodyFnt = 0, 0, 0, 0, 0, 0
	notifyGdiMu.Unlock()
	for _, o := range objs {
		if o != 0 {
			procDeleteObject.Call(o)
		}
	}
}

func waitNotifyState(ms int, ok func() bool) bool {
	deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
	for {
		if ok() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNotifyPopupShowAndClick(t *testing.T) {
	if windows.GetDesktopWindow() == 0 {
		t.Skip("无桌面会话")
	}
	clicked := make(chan string, 4)
	SetNotifyClick(func(sid string) { clicked <- sid })
	defer SetNotifyClick(nil)

	showNotifyPopup("测试标题", "测试正文", false, "s-notify-1")
	if notifyHwnd == 0 {
		t.Skip("notify 窗口创建失败")
	}
	if !waitNotifyState(2000, func() bool {
		notifyMu.Lock()
		defer notifyMu.Unlock()
		return notifyVisible
	}) {
		t.Fatal("present 后必须可见")
	}
	notifyMu.Lock()
	sid := notifySessionID
	notifyMu.Unlock()
	if sid != "s-notify-1" {
		t.Fatalf("sessionID=%q", sid)
	}

	procPostMessageW.Call(notifyHwnd, notifyWmLButtonUp, 0, 0)
	select {
	case got := <-clicked:
		if got != "s-notify-1" {
			t.Fatalf("点击回调收到 %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("点击回调未触发")
	}

	procPostMessageW.Call(notifyHwnd, notifyWmLButtonUp, 0, 0)
	select {
	case got := <-clicked:
		t.Fatalf("隐藏动画期间重复点击不应再次回调,收到 %q", got)
	case <-time.After(150 * time.Millisecond):
	}

	showNotifyPopup("测试标题2", "测试正文2", true, "s-notify-2")
	if !waitNotifyState(2000, func() bool {
		notifyMu.Lock()
		defer notifyMu.Unlock()
		return !notifyHiding && notifySessionID == "s-notify-2"
	}) {
		t.Fatal("重新弹出失败")
	}
	procPostMessageW.Call(notifyHwnd, notifyWmLButtonUp, 0, 0)
	select {
	case got := <-clicked:
		if got != "s-notify-2" {
			t.Fatalf("第二次点击回调收到 %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("重新弹出后点击应再次回调")
	}
}

func TestNotifyPaintNoCrash(t *testing.T) {
	if notifyHwnd == 0 {
		t.Skip("notify 窗口未创建")
	}
	procPostMessageW.Call(notifyHwnd, notifyWmPaint, 0, 0)
	var rc winRect
	if r, _, _ := procGetClientRect.Call(notifyHwnd, uintptr(unsafe.Pointer(&rc))); r == 0 || rc.r <= 0 {
		t.Fatalf("客户区尺寸异常: %+v", rc)
	}
}
