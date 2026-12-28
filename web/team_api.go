package web

import (
	"encoding/json"
	"net/http"
)

func (s *server) handleGetTeam(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if sess, err := s.be.Mgr().Get(id); err != nil || sess == nil {
		writeErr(w, http.StatusNotFound, "session not found: "+id)
		return
	}
	proj, err := s.be.Mgr().Teams().TeamProjection(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, proj)
}

func (s *server) handleSetTeam(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if sess, err := s.be.Mgr().Get(id); err != nil || sess == nil {
		writeErr(w, http.StatusNotFound, "session not found: "+id)
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Enabled == nil {
		writeErr(w, http.StatusBadRequest, "invalid request body: enabled boolean is required")
		return
	}
	if err := s.be.Mgr().Teams().TeamSetEnabled(id, *req.Enabled); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	proj, err := s.be.Mgr().Teams().TeamProjection(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, proj)
}
