package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func doJSON(t *testing.T, method, url string, body string) (int, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPluginCentreListsDisabledPlugins(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "on-skin", `{"id":"on-skin","name":"On Skin","styles":["s.css"]}`,
		map[string]string{"s.css": "body{}"})
	installPlugin(t, home, "off-skin", `{"id":"off-skin","name":"Off Skin","styles":["s.css"]}`,
		map[string]string{"s.css": "body{}"})
	installPlugin(t, home, "manifest-off", `{"id":"manifest-off","name":"Manifest Off","enabled":false}`, nil)

	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	code, body := doJSON(t, "POST", srv.URL+"/api/plugins/off-skin/toggle", `{"enabled":false}`)
	if code != 200 {
		t.Fatalf("toggle status = %d (%s)", code, body)
	}

	code, body = doJSON(t, "GET", srv.URL+"/api/plugins", "")
	if code != 200 {
		t.Fatalf("list status = %d", code)
	}
	for _, want := range []string{"on-skin", "off-skin", "manifest-off"} {
		if !strings.Contains(body, want) {
			t.Errorf("centre list is missing %q\n%s", want, body)
		}
	}
	var payload struct {
		Plugins []struct {
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
			Reason  string `json:"reason"`
		} `json:"plugins"`
		Dir string `json:"dir"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("payload: %v", err)
	}
	byID := map[string]bool{}
	reason := map[string]string{}
	for _, p := range payload.Plugins {
		byID[p.ID] = p.Enabled
		reason[p.ID] = p.Reason
	}
	if !byID["on-skin"] {
		t.Error("on-skin should be enabled")
	}
	if byID["off-skin"] {
		t.Error("off-skin was toggled off but still reports enabled")
	}
	if reason["off-skin"] == "" {
		t.Error("a disabled plugin must explain why")
	}
	if byID["manifest-off"] {
		t.Error("a manifest with enabled:false must stay off")
	}
	if payload.Dir == "" {
		t.Error("the list must report the plugin directory")
	}
}

func TestPluginToggleIsIdempotentAndReversible(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "skin", `{"id":"skin","styles":["s.css"]}`, map[string]string{"s.css": "body{}"})
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	for i := 0; i < 2; i++ {
		if code, body := doJSON(t, "POST", srv.URL+"/api/plugins/skin/toggle", `{"enabled":false}`); code != 200 {
			t.Fatalf("toggle off #%d: %d %s", i, code, body)
		}
	}
	statePath := filepath.Join(home, ".mini_code", "plugins.state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("state file: %v", err)
	}
	if n := strings.Count(string(raw), `"skin"`); n != 1 {
		t.Fatalf("state file has %d entries for skin:\n%s", n, raw)
	}
	if code, body := doJSON(t, "POST", srv.URL+"/api/plugins/skin/toggle", `{"enabled":true}`); code != 200 {
		t.Fatalf("toggle on: %d %s", code, body)
	}
	raw, _ = os.ReadFile(statePath)
	if strings.Contains(string(raw), `"skin"`) {
		t.Fatalf("enabling did not clear the entry:\n%s", raw)
	}
}

func TestPluginToggleRejectsMissingBody(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "skin", `{"id":"skin"}`, nil)
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	for _, body := range []string{`{}`, `{"enabled":null}`, `not json`} {
		if code, _ := doJSON(t, "POST", srv.URL+"/api/plugins/skin/toggle", body); code != 400 {
			t.Errorf("body %q: status = %d, want 400", body, code)
		}
	}
}

func TestPluginToggleUnknown404(t *testing.T) {
	pluginHome(t)
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()
	if code, _ := doJSON(t, "POST", srv.URL+"/api/plugins/nope/toggle", `{"enabled":true}`); code != 404 {
		t.Errorf("status = %d, want 404", code)
	}
}

func TestPluginUninstall(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "skin", `{"id":"skin","styles":["s.css"]}`, map[string]string{"s.css": "body{}"})
	junk := filepath.Join(home, ".mini_code", "plugins", "junk")
	if err := os.MkdirAll(junk, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	if code, body := doJSON(t, "DELETE", srv.URL+"/api/plugins/skin", ""); code != 200 {
		t.Fatalf("uninstall: %d %s", code, body)
	}
	if _, err := os.Stat(filepath.Join(home, ".mini_code", "plugins", "skin")); !os.IsNotExist(err) {
		t.Error("the plugin directory was not removed")
	}
	if code, _ := doJSON(t, "DELETE", srv.URL+"/api/plugins/junk", ""); code != 400 {
		t.Errorf("junk uninstall status = %d, want 400", code)
	}
	if _, err := os.Stat(junk); err != nil {
		t.Error("a non-plugin directory must not be deleted")
	}
}

func TestPluginProcessAPINotAProcessPlugin(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "skin", `{"id":"skin","styles":["s.css"]}`, map[string]string{"s.css": "body{}"})
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	code, body := doJSON(t, "POST", srv.URL+"/api/plugins/skin/process", `{"action":"start"}`)
	if code != 400 || !strings.Contains(body, "程序类") {
		t.Fatalf("status=%d body=%s, want 400 explaining it is not a process plugin", code, body)
	}
	if code, _ := doJSON(t, "POST", srv.URL+"/api/plugins/skin/process", `{"action":"explode"}`); code != 400 {
		t.Errorf("unknown action status = %d, want 400", code)
	}
}

func TestPluginProcessListShowsStopped(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "svc", `{"id":"svc","name":"Svc",
		"process":{"command":"python","args":["-V"],"expose":{"tool":true,
		"endpoint":"http://127.0.0.1:9"},"description":"d"}}`, nil)
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	code, body := doJSON(t, "GET", srv.URL+"/api/plugins/processes", "")
	if code != 200 {
		t.Fatalf("status = %d", code)
	}
	if !strings.Contains(body, `"stopped"`) || !strings.Contains(body, "python -V") {
		t.Fatalf("process list = %s", body)
	}
	_, listBody := doJSON(t, "GET", srv.URL+"/api/plugins", "")
	var payload struct {
		Plugins []struct {
			ID       string `json:"id"`
			Category string `json:"category"`
			Process  *struct {
				State string `json:"state"`
			} `json:"process"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal([]byte(listBody), &payload); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if len(payload.Plugins) != 1 {
		t.Fatalf("plugins = %d", len(payload.Plugins))
	}
	p := payload.Plugins[0]
	if p.Category != "process" {
		t.Errorf("category = %q, want process", p.Category)
	}
	if p.Process == nil || p.Process.State != "stopped" {
		t.Errorf("inline process state = %+v", p.Process)
	}
}

func TestPluginProcessLogsEmpty(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "svc", `{"id":"svc","process":{"command":"x"}}`, nil)
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()
	code, body := doJSON(t, "GET", srv.URL+"/api/plugins/svc/logs", "")
	if code != 200 {
		t.Fatalf("status = %d", code)
	}
	if !strings.Contains(body, `"lines":[]`) {
		t.Errorf("lines is not an empty array: %s", body)
	}
}

func TestPluginMakePrompt(t *testing.T) {
	pluginHome(t)
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	for _, kind := range []string{"process", "tool", "appearance"} {
		code, body := doJSON(t, "GET", srv.URL+"/api/plugins/prompt?kind="+kind, "")
		if code != 200 {
			t.Fatalf("%s: status = %d", kind, code)
		}
		var payload struct {
			Kind   string `json:"kind"`
			Prompt string `json:"prompt"`
			Dir    string `json:"dir"`
		}
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatalf("%s: payload: %v", kind, err)
		}
		if payload.Kind != kind {
			t.Errorf("kind = %q, want %q", payload.Kind, kind)
		}
		if !strings.Contains(payload.Prompt, "plugin.json") {
			t.Errorf("%s prompt does not mention plugin.json", kind)
		}
		if !strings.Contains(payload.Prompt, payload.Dir) {
			t.Errorf("%s prompt does not name the plugin directory", kind)
		}
	}
	code, body := doJSON(t, "GET", srv.URL+"/api/plugins/prompt?kind=tool", "")
	if code != 200 || !strings.Contains(body, "stdin") {
		t.Errorf("tool prompt does not mention stdin")
	}
	_, body = doJSON(t, "GET", srv.URL+"/api/plugins/prompt?kind=appearance", "")
	for _, want := range []string{"boot", "index.html", ".js"} {
		if !strings.Contains(body, want) {
			t.Errorf("appearance prompt is missing %q", want)
		}
	}
	for _, unwanted := range []string{"composer-bar", "ui.slots", "styles:"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("appearance prompt still teaches the removed UI mechanism (%q)", unwanted)
		}
	}
	if code, _ := doJSON(t, "GET", srv.URL+"/api/plugins/prompt?kind=nonsense", ""); code != 400 {
		t.Errorf("unknown kind status = %d, want 400", code)
	}
}

func TestLegacyUIManifestsLoadButDoNothing(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "pet-skin", `{"id":"pet-skin","ui":{
		"slots":[{"slot":"composer-bar","html":"bar.html","height":72}],
		"accent":"#ff7500",
		"motion":[{"event":"send","class":"mc-shake"}]}}`, map[string]string{
		"bar.html": "<b onclick=\"alert(1)\">hi</b>",
	})
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	_, body := doJSON(t, "GET", srv.URL+"/api/plugins", "")
	if !strings.Contains(body, `"id":"pet-skin"`) {
		t.Fatalf("a legacy ui manifest must still load: %s", body)
	}
	for _, unwanted := range []string{`"ui"`, `"slots"`, `"motion"`, `"accent"`, `"has_styles"`, `"has_wallpaper"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("removed UI field leaked into the centre payload (%s): %s", unwanted, body)
		}
	}
	page, _ := embeddedPage()
	got := injectPluginAssets(page)
	for _, unwanted := range []string{"pet-skin", "bar.html", "mc-slot", "mc-plugin-ui", "mc-plugin-accent"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("legacy ui plugin still reaches the page (%q)", unwanted)
		}
	}
}

func TestCatalogueHandlesUnreachableRepo(t *testing.T) {
	pluginHome(t)
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()
	code, body := doJSON(t, "GET", srv.URL+"/api/plugins/catalog", "")
	if code != 502 && code != 200 {
		t.Fatalf("status = %d, want 502 (offline) or 200 (online)\n%s", code, body)
	}
	if code == 502 && !strings.Contains(body, "error") {
		t.Errorf("the failure is not explained: %s", body)
	}
}

func TestCatalogueInstallRejectsBadID(t *testing.T) {
	pluginHome(t)
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()
	for _, body := range []string{`{"id":"../etc"}`, `{"id":""}`, `{"id":"A-B"}`, `not json`} {
		if code, _ := doJSON(t, "POST", srv.URL+"/api/plugins/install", body); code != 400 {
			t.Errorf("body %q: status = %d, want 400", body, code)
		}
	}
}
