package web

import (
	"net/http"

	"diskyard/internal/app"
)

// Restoring from a snapshot (DESIGN.md, "Restoring from a snapshot"). Both
// reads name the share's files, so they are admin only (adminGETs), and so
// is the restore itself, like every change.

// handleSnapshotFiles lists one folder of a snapshot: ?path= relative to
// the snapshot's top, "" for the top.
func (s *Server) handleSnapshotFiles(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.SnapshotFiles(r.Context(), r.PathValue("name"), r.PathValue("snapshot"), r.URL.Query().Get("path"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleRestore starts restoring {"path"} out of the snapshot into the
// share; 202 with the restore's record, which says running.
func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	name, snapshot := r.PathValue("name"), r.PathValue("snapshot")
	var body struct {
		Path string `json:"path"`
	}
	err := decode(w, r, &body)
	var rec *app.RestoreRecord
	if err == nil {
		rec, err = s.App.StartRestore(r.Context(), name, snapshot, body.Path)
	}
	s.logResult("snapshot restore", name+"@"+snapshot, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, rec)
}

// handleLatestRestore is the share's latest restore: {"restore": record or
// null}.
func (s *Server) handleLatestRestore(w http.ResponseWriter, r *http.Request) {
	rec, err := s.App.LatestRestore(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"restore": rec})
}
