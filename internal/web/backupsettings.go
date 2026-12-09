package web

import (
	"net/http"

	"diskyard/internal/app"
)

// backupSettingsRoutes add, change and remove backups on the page. They
// store repository passwords and keys and decide what diskyard runs as root,
// so, like alertSettingsRoutes, they need an admin signed in or an admin API
// key, never an app's OAuth token; reading them is admin-only (adminGETs).
// A job set on the page runs only the fixed restic invocations, with no
// hooks, so an admin key cannot make diskyard run anything else.
var backupSettingsRoutes = map[string]bool{
	"GET /api/settings/backups":              true,
	"POST /api/settings/backups":             true,
	"PUT /api/settings/backups/{name}":       true,
	"DELETE /api/settings/backups/{name}":    true,
	"POST /api/settings/backups/test":        true,
	"POST /api/settings/backups/{name}/test": true,
}

func (s *Server) backupRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /api/settings/backups":              s.handleBackupSettings,
		"POST /api/settings/backups":             s.handleAddBackup,
		"PUT /api/settings/backups/{name}":       s.handleSetBackup,
		"DELETE /api/settings/backups/{name}":    s.handleRemoveBackup,
		"POST /api/settings/backups/test":        s.handleTestNewBackup,
		"POST /api/settings/backups/{name}/test": s.handleTestBackup,
		// One backup's status read again now; it reads, as the check of
		// all of them does, so a viewer may (viewerPOSTs).
		"POST /api/backups/{name}/check": s.handleCheckBackup,
		// A share's snapshot schedule. No secret and nothing but the
		// share's own snapshots, so an admin app may set it as it may
		// take a snapshot.
		"PUT /api/shares/{name}/snapshots/schedule":    s.handleSetSnapshotSchedule,
		"DELETE /api/shares/{name}/snapshots/schedule": s.handleRemoveSnapshotSchedule,
	}
}

func (s *Server) handleBackupSettings(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.BackupSettings()
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// The request bodies hold passwords and keys, so nothing of them is
// logged: the log line names the backup, as the audit line does.

func (s *Server) handleAddBackup(w http.ResponseWriter, r *http.Request) {
	var in app.BackupInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	b, err := s.App.SaveBackup(r.Context(), "", in)
	s.logResult("backup.settings.add", in.Name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

func (s *Server) handleSetBackup(w http.ResponseWriter, r *http.Request) {
	var in app.BackupInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	name := r.PathValue("name")
	b, err := s.App.SaveBackup(r.Context(), name, in)
	s.logResult("backup.settings.change", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) handleRemoveBackup(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.RemoveBackup(r.Context(), name)
	s.logResult("backup.settings.remove", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestNewBackup(w http.ResponseWriter, r *http.Request) {
	s.testBackup(w, r, "")
}

func (s *Server) handleTestBackup(w http.ResponseWriter, r *http.Request) {
	s.testBackup(w, r, r.PathValue("name"))
}

func (s *Server) testBackup(w http.ResponseWriter, r *http.Request, name string) {
	var in app.BackupInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.App.TestBackup(r.Context(), name, in)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCheckBackup(w http.ResponseWriter, r *http.Request) {
	if err := s.App.CheckBackup(r.Context(), r.PathValue("name")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSetSnapshotSchedule(w http.ResponseWriter, r *http.Request) {
	var in app.SnapshotScheduleInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	name := r.PathValue("name")
	v, err := s.App.SetSnapshotSchedule(r.Context(), name, in)
	s.logResult("snapshot.schedule.set", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleRemoveSnapshotSchedule(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.RemoveSnapshotSchedule(r.Context(), name)
	s.logResult("snapshot.schedule.remove", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
