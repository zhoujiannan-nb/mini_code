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
func (f *fakePlatform) NotifyExisting() error                   { return nil }
func (f *fakePlatform) StartShowListener(func())                {}
func (f *fakePlatform) NewWindow(WindowOptions) (Window, error) { return nil, nil }
func (f *fakePlatform) ShowWindow(Window)                       { f.shown++ }
func (f *fakePlatform) SetDarkTitleBar(Window, bool)            {}
func (f *fakePlatform) PrefersDark() bool                       { return false }
func (f *fakePlatform) RunTray([]byte, func(), func())          {}
func (f *fakePlatform) Notify(string, string, bool, string)     {}
func (f *fakePlatform) SetNotifyClick(func(string))             {}

func TestNotifyClickFocusesSessionInOpenWindow(t *testing.T) {
	p := &fakePlatform{}
	w := &fakeWindow{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}
	a.setCurrent(w)

	a.handleNotifyClick("s-42")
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

func TestNotifyClickWithoutWindowQueuesPending(t *testing.T) {
	p := &fakePlatform{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}

	a.handleNotifyClick("s-77")
	if a.takePending() != "s-77" {
		t.Fatal("无窗口时 pending 必须保留给新窗口")
	}
	select {
	case <-a.openCh:
	default:
		t.Fatal("无窗口时必须请求开窗")
	}
}

func TestNotifyClickEscapesSessionID(t *testing.T) {
	p := &fakePlatform{}
	w := &fakeWindow{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}
	a.setCurrent(w)

	sid := "s\";alert(1);//"
	a.handleNotifyClick(sid)
	evals := w.evals()
	if len(evals) != 1 {
		t.Fatalf("Eval 调用 %d 次", len(evals))
	}
	b, _ := json.Marshal(sid)
	if !strings.Contains(evals[0], string(b)) {
		t.Fatalf("脚本未安全编码 sessionID: %q", evals[0])
	}
}

func TestNotifyClickAfterShutdownIgnored(t *testing.T) {
	p := &fakePlatform{}
	a := &appState{platform: p, openCh: make(chan struct{}, 1), closeCh: make(chan struct{})}
	a.shutdown()
	a.handleNotifyClick("s-1")
	if p.shown != 0 {
		t.Fatal("已退出不应再开窗")
	}
	select {
	case <-a.openCh:
		t.Fatal("已退出不应请求开窗")
	default:
	}
}
