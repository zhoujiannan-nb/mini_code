package plugin

import (
	"path"
	"strings"
)

func normalizeAssetPath(rel string) string {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, `\`, "/"))
	rel = strings.TrimPrefix(rel, "/")
	if i := strings.IndexByte(rel, '?'); i >= 0 {
		rel = rel[:i]
	}
	return path.Clean(rel)
}

func hasAnyExt(name string, exts ...string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if i := strings.IndexByte(lower, '?'); i >= 0 {
		lower = lower[:i]
	}
	for _, e := range exts {
		if strings.HasSuffix(lower, e) {
			return true
		}
	}
	return false
}