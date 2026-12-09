package web

import (
	"net/http"

	"diskyard/internal/app"
)

// Getting files back from a restic backup (DESIGN.md, "Restoring from a
// backup"). The reads name the backed-up files, so they are admin only
// (adminGETs), and so are the restore and stopping it, like every change.

// handleBackupSnapshots lists a restic backup's snapshots, newest first,
// with its latest restore.
func (s *Server) handleBackupSnapshots(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.BackupSnapshots(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleBackupFiles lists one folder of a snapshot: ?path= as the backup
// holds it, "/" (or nothing) for the top.
func (s *Server) handleBackupFiles(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.BackupFiles(r.Context(), r.PathValue("name"), r.PathValue("snapshot"), r.URL.Query().Get("path"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleBackupRestore starts restoring {"snapshot", "path", "to"} from the
// backup; 202 with the restore's record, which says running.
func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Snapshot string `json:"snapshot"`
		Path     string `json:"path"`
		To       string `json:"to"`
	}
	err := decode(w, r, &body)
	var rec *app.BackupRestoreRecord
	if err == nil {
		rec, err = s.App.StartBackupRestore(r.Context(), name, body.Snapshot, body.Path, body.To)
	}
	s.logResult("backup restore", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, rec)
}

// handleLatestBackupRestore is the backup's latest restore: {"restore":
// record or null}.
func (s *Server) handleLatestBackupRestore(w http.ResponseWriter, r *http.Request) {
	rec, err := s.App.LatestBackupRestore(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"restore": rec})
}

// handleStopBackupRestore stops the backup's running restore.
func (s *Server) handleStopBackupRestore(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	rec, err := s.App.StopBackupRestore(r.Context(), name)
	s.logResult("backup restore stop", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"restore": rec})
}
