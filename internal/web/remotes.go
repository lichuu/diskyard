package web

import (
	"net/http"

	"diskyard/internal/app"
)

// remoteChangeRoutes add, change, remove and connect folders from other
// servers. They store SMB passwords and decide what the host mounts as
// root, so, like backupSettingsRoutes, they need an admin signed in or an
// admin API key, never an app's OAuth token. Reading them follows the
// Storage page: any role that may see it.
var remoteChangeRoutes = map[string]bool{
	"POST /api/remotes":              true,
	"PUT /api/remotes/{id}":          true,
	"DELETE /api/remotes/{id}":       true,
	"POST /api/remotes/{id}/connect": true,
}

func (s *Server) remoteRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /api/remotes":               s.handleRemotes,
		"POST /api/remotes":              s.handleAddRemote,
		"PUT /api/remotes/{id}":          s.handleSetRemote,
		"DELETE /api/remotes/{id}":       s.handleRemoveRemote,
		"POST /api/remotes/{id}/connect": s.handleConnectRemote,
	}
}

// handleRemotes is every folder from another server: GET /api/remotes,
// ?refresh=1 to look again now.
func (s *Server) handleRemotes(w http.ResponseWriter, r *http.Request) {
	refresh := false
	switch r.URL.Query().Get("refresh") {
	case "", "0":
	case "1":
		refresh = true
	default:
		s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "refresh must be 1 or 0."})
		return
	}
	v, err := s.App.Remotes(r.Context(), refresh)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleAddRemote connects a folder from another server; 201 with it.
// The body is a RemoteInput; its password is never logged.
func (s *Server) handleAddRemote(w http.ResponseWriter, r *http.Request) {
	var in app.RemoteInput
	err := decode(w, r, &in)
	var v app.RemoteView
	if err == nil {
		v, err = s.App.AddRemote(r.Context(), in)
	}
	s.logResult("remote add", in.MountPoint, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

// handleSetRemote changes one; a missing password keeps the stored one
// while the server stays the same. 200 with it as it is now.
func (s *Server) handleSetRemote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in app.RemoteInput
	err := decode(w, r, &in)
	var v app.RemoteView
	if err == nil {
		v, err = s.App.SetRemote(r.Context(), id, in)
	}
	s.logResult("remote change", id, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleRemoveRemote unmounts one and removes its units; 204.
func (s *Server) handleRemoveRemote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.App.RemoveRemote(r.Context(), id)
	s.logResult("remote remove", id, err)
	s.writeNoContent(w, err)
}

// handleConnectRemote tries to mount one again now; 200 with it.
func (s *Server) handleConnectRemote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := decodeOptional(w, r, &struct{}{})
	var v app.RemoteView
	if err == nil {
		v, err = s.App.ConnectRemote(r.Context(), id)
	}
	s.logResult("remote connect", id, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
