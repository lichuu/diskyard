package web

import (
	"net/http"

	"diskyard/internal/app"
	"diskyard/internal/model"
)

// Folder permissions (DESIGN.md, "Folder permissions"). Reading follows
// reading folder names (any role but member), and so does what it shows: a
// viewer gets the counts of a change to everything inside but not the
// names of the files in it. The preview, the change and stopping a change
// to everything inside are admin changes like any other.

// handleFolderPerms reads one folder's permissions: ?path=.
func (s *Server) handleFolderPerms(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.FolderPermissions(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if s.principal(r).role != RoleAdmin {
		v.HideNames()
	}
	writeJSON(w, http.StatusOK, v)
}

type permPreviewBody struct {
	Path      string           `json:"path"`
	Change    model.PermChange `json:"change"`
	Recursive bool             `json:"recursive"`
	HardLinks bool             `json:"hardLinks"`
}

// handlePreviewFolderPerms says what a change would do, changing nothing.
func (s *Server) handlePreviewFolderPerms(w http.ResponseWriter, r *http.Request) {
	var body permPreviewBody
	if err := decode(w, r, &body); err != nil {
		s.fail(w, err)
		return
	}
	p, err := s.App.PreviewFolderPermissions(r.Context(), body.Path, body.Change, body.Recursive, body.HardLinks)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleSetFolderPerms makes a change; with recursive, the change to
// everything inside goes on after the answer, which carries its record.
func (s *Server) handleSetFolderPerms(w http.ResponseWriter, r *http.Request) {
	var body app.PermRequest
	err := decode(w, r, &body)
	var res app.PermResult
	if err == nil {
		res, err = s.App.ChangeFolderPermissions(r.Context(), body, nil)
	}
	s.logResult("folder perms", body.Path, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePermRun is the latest change to everything inside a folder:
// {"run": record or null}.
func (s *Server) handlePermRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.App.LatestPermRun()
	if err != nil {
		s.fail(w, err)
		return
	}
	if run != nil && s.principal(r).role != RoleAdmin {
		run.HideNames()
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

// handleStopPermRun stops the change to everything inside going on now.
func (s *Server) handleStopPermRun(w http.ResponseWriter, r *http.Request) {
	err := s.App.StopPermRun(r.Context())
	s.logResult("folder perms stop", "", err)
	s.writeNoContent(w, err)
}
