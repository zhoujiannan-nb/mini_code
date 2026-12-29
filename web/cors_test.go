package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLocalCORSActualRequestHeaders(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	h := localCORS(next)

	cases := []struct {
		name       string
		origin     string
		wantAllow  string
		wantHeader bool
	}{
		{name: "file page", origin: "null", wantAllow: "*", wantHeader: true},
		{name: "no origin (curl)", origin: "", wantAllow: "*", wantHeader: true},
		{name: "loopback other port", origin: "http://127.0.0.1:8750", wantAllow: "http://127.0.0.1:8750", wantHeader: true},
		{name: "localhost", origin: "http://localhost:5500", wantAllow: "http://localhost:5500", wantHeader: true},
		{name: "ipv6 loopback", origin: "http://[::1]:5500", wantAllow: "http://[::1]:5500", wantHeader: true},
		{name: "remote site", origin: "https://evil.example", wantAllow: "", wantHeader: false},
		{name: "remote site with loopback in path", origin: "http://127.0.0.1.evil.example", wantAllow: "", wantHeader: false},
		{name: "file path origin", origin: "file://", wantAllow: "", wantHeader: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7500/api/sessions", nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			got := rec.Header().Get("Access-Control-Allow-Origin")
			if got != tc.wantAllow {
				t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, tc.wantAllow)
			}
			if tc.wantHeader && tc.origin != "" && rec.Header().Get("Vary") == "" {
				t.Fatalf("loopback/explicit origin should set Vary: Origin")
			}
			if !tc.wantHeader && tc.origin != "" && got != "" {
				t.Fatalf("non-local origin %q must not receive CORS headers", tc.origin)
			}
			if rec.Body.String() != `{"ok":true}` {
				t.Fatalf("body = %q", rec.Body.String())
			}
		})
	}
}

func TestLocalCORSPreflight(t *testing.T) {
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	h := localCORS(next)

	req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:7500/api/sessions", nil)
	req.Header.Set("Origin", "null")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type, x-custom")
	req.Header.Set("Access-Control-Request-Private-Network", "true")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if called {
		t.Fatal("preflight must be answered before reaching the router")
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got != corsAllowMethods {
		t.Fatalf("Access-Control-Allow-Methods = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "content-type, x-custom" {
		t.Fatalf("Access-Control-Allow-Headers = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Private-Network"); got != "true" {
		t.Fatalf("Access-Control-Allow-Private-Network = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Max-Age"); got != corsMaxAge {
		t.Fatalf("Access-Control-Max-Age = %q", got)
	}
}

func TestLocalCORSRejectsRemotePreflight(t *testing.T) {
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	h := localCORS(next)

	req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:7500/api/sessions", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if !called {
		t.Fatal("remote preflight should fall through to the router")
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("remote origin must not get ACAO, got %q", got)
	}
}

func TestNewServerReturnsCORSHeaders(t *testing.T) {
	be := newTestBackend(t)
	api := httptest.NewServer(NewServer(be))
	defer api.Close()

	// Simulate a file:// page (Origin: null) reading the live session list.
	req, err := http.NewRequest(http.MethodGet, api.URL+"/api/sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "null")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/sessions status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("GET /api/sessions Access-Control-Allow-Origin = %q, want *", got)
	}

	// Preflight for the JSON POST API (e.g. /api/messages) from a local page.
	req, err = http.NewRequest(http.MethodOptions, api.URL+"/api/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "http://127.0.0.1:5500")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS /api/messages status = %d, want 204", resp2.StatusCode)
	}
	if got := resp2.Header.Get("Access-Control-Allow-Origin"); got != "http://127.0.0.1:5500" {
		t.Fatalf("OPTIONS ACAO = %q", got)
	}
}
