package web

import (
	"net/http"
	"strings"
)

const pluginAssetsMarker = "<!--mc-plugin-assets-->"

func (s *server) handlePluginAssetGone(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "plugin UI assets are no longer served", http.StatusGone)
}

func injectPluginAssets(page string) string {
	return strings.Replace(page, pluginAssetsMarker, "", 1)
}

func validPluginID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i, c := range id {
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
		if !ok {
			return false
		}
		if i == 0 && !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}