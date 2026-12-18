package desktop

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"unsafe"
)

type fakeWindow struct {
	mu     sync.Mutex
	evalJS []string
}

func (f *fakeWindow) Run()                           {}
func (f *fakeWindow) Destroy()                       {}
func (f *fakeWindow) Handle() unsafe.Pointer         { return nil }
func (f *fakeWindow) Bind(string, interface{}) error { return nil }
func (f *fakeWindow) Dispatch(fn func())             { fn() }
func (f *fakeWindow) Navigate(string)                {}
func (f *fakeWindow) Eval(js string) {
	f.mu.Lock()
	f.evalJS = append(f.evalJS, js)
	f.mu.Unlock()
}

func (f *fakeWindow) evals() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.evalJS...)
}

type fakePlatform struct {
	shown int
}

func (f *fakePlatform) Fatal(string)                            {}
func (f *fakePlatform) AcquireSingleInstance() (bool, func())   { return true, func() {} }
func (f *fakePlatform) NotifyExisting(string) error             { return nil }
func (f *fakePlatform) StartShowListener(func(string))          {}
func (f *fakePlatform) NewWindow(WindowOptions) (Window, error) { return nil, nil }
func (f *fakePlatform) ShowWindow(Window)                       { f.shown++ }
func (f *fakePlatform) SetDarkTitleBar(Window, bool)            {}
func (f *fakePlatform) PrefersDark() bool                       { return false }
func (f *fakePlatform) RunTray([]byte, func(), func())          {}
func (f *fakePlatform) Notify(string, string, bool, string)     {}

func TestShowFocusesSessionInOpenWindow(t *testing.T) {
	p := &fakePlatform{}
	w := &fakeWindow{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}
	a.setCurrent(w)

	a.handleShow("s-42")
	if p.shown != 1 {
		t.Fatalf("ShowWindow 调用 %d 次", p.shown)
	}
	evals := w.evals()
	if len(evals) != 1 {
		t.Fatalf("Eval 调用 %d 次", len(evals))
	}
	want := "window.__mcOpenSession && window.__mcOpenSession(\"s-42\")"
	if evals[0] != want {
		t.Fatalf("Eval 脚本 = %q", evals[0])
	}
	if a.takePending() != "" {
		t.Fatal("窗口已打开时 pending 应被消费")
	}
}

func TestShowWithoutWindowQueuesPending(t *testing.T) {
	p := &fakePlatform{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}

	a.handleShow("s-77")
	if a.takePending() != "s-77" {
		t.Fatal("无窗口时 pending 必须保留给新窗口")
	}
	select {
	case <-a.openCh:
	default:
		t.Fatal("无窗口时必须请求开窗")
	}
}

func TestShowEmptyOnlyDisplaysWindow(t *testing.T) {
	p := &fakePlatform{}
	w := &fakeWindow{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}
	a.setCurrent(w)

	a.handleShow("")
	if p.shown != 1 {
		t.Fatalf("ShowWindow 调用 %d 次", p.shown)
	}
	if len(w.evals()) != 0 {
		t.Fatal("空会话不应 Eval")
	}
}

func TestShowEscapesSessionID(t *testing.T) {
	p := &fakePlatform{}
	w := &fakeWindow{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}
	a.setCurrent(w)

	sid := "s\";alert(1);//"
	a.handleShow(sid)
	evals := w.evals()
	if len(evals) != 1 {
		t.Fatalf("Eval 调用 %d 次", len(evals))
	}
	b, _ := json.Marshal(sid)
	if !strings.Contains(evals[0], string(b)) {
		t.Fatalf("脚本未安全编码 sessionID: %q", evals[0])
	}
}

func TestShowAfterShutdownIgnored(t *testing.T) {
	p := &fakePlatform{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}
	a.shutdown()
	a.handleShow("s-1")
	if p.shown != 0 {
		t.Fatal("已退出不应再开窗")
	}
	select {
	case <-a.openCh:
		t.Fatal("已退出不应请求开窗")
	default:
	}
}

func TestOpenLinkParsing(t *testing.T) {
	if HasOpenLink([]string{"desktop", "-p", "7500"}) {
		t.Fatal("普通参数不应识别为链接")
	}
	args := []string{"minicode://open?session=s-9", "-p", "7501"}
	if !HasOpenLink(args) {
		t.Fatal("应识别 minicode:// 链接")
	}
	if got := ParseOpenSession(args); got != "s-9" {
		t.Fatalf("session=%q", got)
	}
	if got := ParseOpenSession([]string{"minicode://open"}); got != "" {
		t.Fatalf("无 session 参数应返回空, got %q", got)
	}
	if got := ParseOpenSession([]string{"MINICODE://open?session=s%2B1"}); got != "s+1" {
		t.Fatalf("编码 session=%q", got)
	}
}

func TestShowMessageRoundTrip(t *testing.T) {
	raw := ShowMessage("s-1")
	sid, ok := ParseShowMessage(raw)
	if !ok || sid != "s-1" {
		t.Fatalf("parse(%q)=%q,%v", raw, sid, ok)
	}
	raw = ShowMessage("a\nb\tc\rd")
	sid, ok = ParseShowMessage(raw)
	if !ok || sid != "abcd" {
		t.Fatalf("sanitize parse(%q)=%q,%v", raw, sid, ok)
	}
	sid, ok = ParseShowMessage("show\n")
	if !ok || sid != "" {
		t.Fatalf("show 无 session=%q,%v", sid, ok)
	}
	if _, ok := ParseShowMessage("nope"); ok {
		t.Fatal("非法消息不应通过")
	}
}
