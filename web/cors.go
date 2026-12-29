package web

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

const (
	corsAllowMethods = "GET, POST, PUT, DELETE, OPTIONS"
	corsAllowHeaders = "Content-Type, Authorization"
	corsMaxAge       = "600"
)

// localCORS answers CORS for loopback callers only. Mini Code listens on
// 127.0.0.1; browser pages opened from the same machine — a file:// page
// (Origin: null) or another local port such as the read-only companion UI —
// can then call the local API directly without any extra proxy or bridge.
// Requests carrying a non-loopback Origin get no CORS headers, so an arbitrary
// website open in the user's browser cannot read the local API.
func localCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if localOrigin, allowOrigin := localCORSOrigin(origin); localOrigin {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", allowOrigin)
			if origin != "" {
				h.Add("Vary", "Origin")
			}
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", corsAllowMethods)
				allowHeaders := strings.TrimSpace(r.Header.Get("Access-Control-Request-Headers"))
				if allowHeaders == "" {
					allowHeaders = corsAllowHeaders
				}
				h.Set("Access-Control-Allow-Headers", allowHeaders)
				h.Set("Access-Control-Max-Age", corsMaxAge)
				if strings.EqualFold(strings.TrimSpace(r.Header.Get("Access-Control-Request-Private-Network")), "true") {
					h.Set("Access-Control-Allow-Private-Network", "true")
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// localCORSOrigin reports whether a browser Origin may talk to the local API
// and which Access-Control-Allow-Origin value to send back. An empty Origin
// (curl / same-origin navigation) and the literal "null" origin (file:// pages)
// are allowed with "*"; loopback http(s) origins are echoed back verbatim.
func localCORSOrigin(origin string) (bool, string) {
	if origin == "" || origin == "null" {
		return true, "*"
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false, ""
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false, ""
	}
	if !isLoopbackHost(u.Hostname()) {
		return false, ""
	}
	return true, origin
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
