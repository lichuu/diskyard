package web

import (
	"net/http"

	"diskyard/internal/app"
	"diskyard/internal/mirror"
)

// mirrorSettingsRoutes add, change and remove cloud mirrors and the remotes
// set on the page. The remotes hold storage keys and a mirror decides what
// diskyard sends off the server as root, so, like backupSettingsRoutes,
// they need an admin signed in or an admin API key, never an app's OAuth
// token; reading them is admin-only (adminGETs). Running, checking and
// stopping a mirror are like running a backup: any admin, an app included.
var mirrorSettingsRoutes = map[string]bool{
	"GET /api/settings/mirrors":                   true,
	"POST /api/settings/mirrors":                  true,
	"PUT /api/settings/mirrors/{name}":            true,
	"DELETE /api/settings/mirrors/{name}":         true,
	"POST /api/settings/mirrors/remotes":          true,
	"PUT /api/settings/mirrors/remotes/{name}":    true,
	"DELETE /api/settings/mirrors/remotes/{name}": true,
}

func (s *Server) mirrorRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /api/mirrors":                            s.handleMirrors,
		"POST /api/mirrors/remotes":                   s.handleRefreshRemotes,
		"POST /api/mirrors/{name}/run":                s.handleMirrorRun,
		"POST /api/mirrors/{name}/check":              s.handleMirrorCheck,
		"POST /api/mirrors/{name}/stop":               s.handleMirrorStop,
		"GET /api/mirrors/{name}/history":             s.handleMirrorHistory,
		"GET /api/mirrors/{name}/log":                 s.handleMirrorLog,
		"GET /api/settings/mirrors":                   s.handleMirrorSettings,
		"POST /api/settings/mirrors":                  s.handleAddMirror,
		"PUT /api/settings/mirrors/{name}":            s.handleSetMirror,
		"DELETE /api/settings/mirrors/{name}":         s.handleRemoveMirror,
		"POST /api/settings/mirrors/remotes":          s.handleAddMirrorRemote,
		"PUT /api/settings/mirrors/remotes/{name}":    s.handleSetMirrorRemote,
		"DELETE /api/settings/mirrors/remotes/{name}": s.handleRemoveMirrorRemote,
	}
}

func (s *Server) handleMirrors(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.Mirrors()
	if err != nil {
		s.fail(w, err)
		return
	}
	// A check names the folder's files; a viewer sees its counts only, as
	// it sees no file in a backup or a snapshot.
	if s.principal(r).role != RoleAdmin {
		for i := range v.Mirrors {
			if c := v.Mirrors[i].LastCheck; c != nil {
				cc := *c
				cc.MoreItems += int64(len(cc.Items))
				cc.Items = []mirror.Item{}
				v.Mirrors[i].LastCheck = &cc
			}
		}
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleRefreshRemotes(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.RefreshMirrorRemotes(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, v)
}

// handleMirrorRun starts a run now; {"allowDeletes": N} raises the delete
// limit for this run alone. Audited as mirror.run.
func (s *Server) handleMirrorRun(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AllowDeletes int `json:"allowDeletes"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &in); err != nil {
			s.fail(w, err)
			return
		}
	}
	name := r.PathValue("name")
	res, err := s.App.RunMirror(r.Context(), name, in.AllowDeletes)
	s.logResult("mirror run", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

// handleMirrorCheck starts a check (a dry run); {"mode": "mirror"} checks a
// copy as it would run in mirror mode. Audited as mirror.check.
func (s *Server) handleMirrorCheck(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode string `json:"mode"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &in); err != nil {
			s.fail(w, err)
			return
		}
	}
	name := r.PathValue("name")
	res, err := s.App.CheckMirror(r.Context(), name, in.Mode)
	s.logResult("mirror check", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) handleMirrorStop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.StopMirror(r.Context(), name)
	s.logResult("mirror stop", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleMirrorHistory(w http.ResponseWriter, r *http.Request) {
	runs, err := s.App.MirrorHistory(r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// handleMirrorLog returns the end of the latest run's log (?which=run, the
// default) or check's (?which=check).
func (s *Server) handleMirrorLog(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.MirrorLog(r.PathValue("name"), r.URL.Query().Get("which"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleMirrorSettings(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.MirrorSettings()
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleAddMirror(w http.ResponseWriter, r *http.Request) {
	var in app.MirrorInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	m, err := s.App.SaveMirror(r.Context(), "", in)
	s.logResult("mirror.settings.add", in.Name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (s *Server) handleSetMirror(w http.ResponseWriter, r *http.Request) {
	var in app.MirrorInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	name := r.PathValue("name")
	m, err := s.App.SaveMirror(r.Context(), name, in)
	s.logResult("mirror.settings.change", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleRemoveMirror(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.RemoveMirror(r.Context(), name)
	s.logResult("mirror.settings.remove", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// The remote bodies hold storage keys, so nothing of them is logged: the
// log line names the remote, as the audit line does.

func (s *Server) handleAddMirrorRemote(w http.ResponseWriter, r *http.Request) {
	var in app.MirrorRemoteInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	v, err := s.App.SaveMirrorRemote(r.Context(), "", in)
	s.logResult("mirror.remote.add", in.Name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) handleSetMirrorRemote(w http.ResponseWriter, r *http.Request) {
	var in app.MirrorRemoteInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	name := r.PathValue("name")
	v, err := s.App.SaveMirrorRemote(r.Context(), name, in)
	s.logResult("mirror.remote.change", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleRemoveMirrorRemote(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.RemoveMirrorRemote(r.Context(), name)
	s.logResult("mirror.remote.remove", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
