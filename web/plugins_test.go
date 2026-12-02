package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pluginHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("USERPROFILE", dir)
	t.Setenv("HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, ".mini_code", "plugins"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return dir
}

func installPlugin(t *testing.T, home, id, manifest string, files map[string]string) {
	t.Helper()
	base := filepath.Join(home, ".mini_code", "plugins", id)
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	for name, body := range files {
		p := filepath.Join(base, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func TestPluginAssetsNotInjectedWithoutPlugins(t *testing.T) {
	pluginHome(t)
	page, err := embeddedPage()
	if err != nil {
		t.Fatalf("embeddedPage: %v", err)
	}
	if !strings.Contains(page, pluginAssetsMarker) {
		t.Fatal("index.html lost the plugin asset marker")
	}
	got := injectPluginAssets(page)
	want := strings.Replace(page, pluginAssetsMarker, "", 1)
	if got != want {
		t.Fatal("injectPluginAssets changed the page although no plugin is installed")
	}
}

func TestPluginUIFieldsNoLongerReachThePage(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "skin", `{"id":"skin","styles":["skin.css"],"wallpaper":"bg.webp",
		"ui":{"accent":"#ff7500","slots":[{"slot":"composer-bar","html":"bar.html"}],
		"motion":[{"event":"send","class":"mc-shake"}]}}`,
		map[string]string{"skin.css": "body{}", "bg.webp": "fake", "bar.html": "<b>hi</b>"})

	page, err := embeddedPage()
	if err != nil {
		t.Fatalf("embeddedPage: %v", err)
	}
	got := injectPluginAssets(page)
	if strings.Contains(got, pluginAssetsMarker) {
		t.Fatal("marker was not replaced")
	}
	for _, unwanted := range []string{
		"/plugins/skin/skin.css", "bg.webp", "mc-plugin-wallpaper",
		"mc-plugin-accent", "--accent:#ff7500", "mc-slot", "bar.html", "mc-plugin-ui",
	} {
		if strings.Contains(got, unwanted) {
			t.Errorf("plugin UI mechanism still reaches the page (%q)", unwanted)
		}
	}
}

func TestPluginAssetRouteIsGone(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "skin", `{"id":"skin","styles":["skin.css"]}`, map[string]string{
		"skin.css": "body{--x:1}",
	})
	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	for _, p := range []string{
		"/plugins/skin/skin.css",
		"/plugins/skin/bar.html",
		"/plugins/skin/",
	} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Errorf("%s must not be served anymore, got 200", p)
		}
	}
}

func TestPluginsListAPI(t *testing.T) {
	home := pluginHome(t)
	installPlugin(t, home, "b-skin", `{"id":"b-skin","name":"B Skin","version":"2.0.0","styles":["s.css"]}`,
		map[string]string{"s.css": "body{}"})
	installPlugin(t, home, "a-tools", `{"id":"a-tools","name":"A Tools",
		"tools":[{"name":"z_tool","command":"x"},{"name":"a_tool","command":"x"}]}`, nil)
	installPlugin(t, home, "disabled", `{"id":"disabled","enabled":false}`, nil)

	srv := httptest.NewServer(NewServer(newTestBackend(t)))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/plugins")
	if err != nil {
		t.Fatalf("GET /api/plugins: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	body := string(b)
	for _, want := range []string{`"a-tools"`, `"b-skin"`, `"A Tools"`, `"2.0.0"`, `"a_tool"`, `"z_tool"`} {
		if !strings.Contains(body, want) {
			t.Errorf("/api/plugins is missing %s\n%s", want, body)
		}
	}
	if strings.Contains(body, `"error"`) {
		t.Error("/api/plugins reported an error for a valid plugin")
	}
	if !strings.Contains(body, `"id":"disabled"`) || !strings.Contains(body, `"enabled":false`) {
		t.Error("/api/plugins should list a disabled plugin with enabled:false")
	}
	if strings.Index(body, "a-tools") > strings.Index(body, "b-skin") {
		t.Error("/api/plugins is not sorted by id")
	}
	if strings.Index(body, "a_tool") > strings.Index(body, "z_tool") {
		t.Error("tool names are not sorted")
	}
}

func TestValidPluginID(t *testing.T) {
	for _, s := range []string{"a", "a-b", "abc123", "0x"} {
		if !validPluginID(s) {
			t.Errorf("validPluginID(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "-a", "A", "a_b", "a/b", "../a", "a b", strings.Repeat("a", 65)} {
		if validPluginID(s) {
			t.Errorf("validPluginID(%q) = true, want false", s)
		}
	}
}
