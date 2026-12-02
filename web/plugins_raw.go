package web

import (
	"log/slog"
	"os"
	"path"
	"regexp"
	"strings"
)

var pluginRawRefRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

var pluginGitHubRawBase = "https://raw.githubusercontent.com"

var pluginRawBaseURLRe = regexp.MustCompile(`^https?://[A-Za-z0-9._~:\[\]-]+(/[A-Za-z0-9._~/-]*)?$`)

func init() {
	if v := strings.TrimSpace(os.Getenv("MINICODE_GITHUB_RAW")); v != "" {
		v = strings.TrimRight(v, "/")
		if pluginRawBaseURLRe.MatchString(v) {
			pluginGitHubRawBase = v
			slog.Info("plugin raw-file host overridden", "base", v)
		} else {
			slog.Warn("MINICODE_GITHUB_RAW ignored: not an http(s) base URL", "value", v)
		}
	}
}

func pluginRawBase(repo, ref string) string {
	if !pluginRawRefRe.MatchString(ref) {
		ref = "main"
	}
	return pluginGitHubRawBase + "/" + repo + "/" + ref + "/"
}

func pluginRawURL(repo, ref, p string) string {
	return pluginRawBase(repo, ref) + strings.TrimPrefix(p, "/")
}

func pluginRelPathOK(p string) bool {
	if p == "" || len(p) > 200 {
		return false
	}
	if strings.ContainsAny(p, "\\") || strings.HasPrefix(p, "/") || strings.Contains(p, ":") {
		return false
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return false
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
