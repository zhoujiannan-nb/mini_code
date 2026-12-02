package web

import (
	"sync"
	"testing"

	"github.com/user/mini_code/config"
)

type savingBackend struct {
	fakeBackend
	mu  sync.Mutex
	cur *config.AppConfig
}

func (s *savingBackend) GetConfig() *config.AppConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		s.cur = &config.AppConfig{
			Model: config.ModelConfig{Provider: "vllm", ModelName: "test"},
		}
	}
	return s.cur
}

func (s *savingBackend) SaveConfig(cfg *config.AppConfig) (*SaveResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = cfg
	return &SaveResult{}, nil
}

func TestPluginRelPathAndID(t *testing.T) {
	for _, tc := range []struct {
		p    string
		want bool
	}{
		{"index.html", true},
		{"assets/a.css", true},
		{"a b.svg", true},
		{"", false},
		{"../evil", false},
		{"a/../../evil", false},
		{"/etc/passwd", false},
		{"..\\evil", false},
		{"c:/windows/win.ini", false},
		{"./x", true},
		{"a//b", true},
	} {
		if got := pluginRelPathOK(tc.p); got != tc.want {
			t.Errorf("pluginRelPathOK(%q) = %v, want %v", tc.p, got, tc.want)
		}
	}
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"mc-access", true}, {"a1", true}, {"", false}, {"A1", false},
		{"a..b", false}, {"../x", false}, {"a/b", false}, {"-a", false},
	} {
		if got := config.ValidPluginID(tc.id); got != tc.want {
			t.Errorf("ValidPluginID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
	for _, tc := range []struct {
		repo string
		want bool
	}{
		{"zhoujiannan-nb/mini_code-plugins", true},
		{"owner/name", true},
		{"owner", false},
		{"owner/name/extra", false},
		{"", false},
	} {
		if got := config.ValidPluginRepo(tc.repo); got != tc.want {
			t.Errorf("ValidPluginRepo(%q) = %v, want %v", tc.repo, got, tc.want)
		}
	}
}
