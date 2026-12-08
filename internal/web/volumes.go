package web

import (
	"encoding/json"
	"net/http"

	"diskyard/internal/app"
)

// Datasets, limits and snapshots (DESIGN.md, "Datasets, limits and
// snapshots"). Reads are open to every signed-in role; changes are admin
// only and audited by the app.

// handleVolumes is every share's folder: GET /api/volumes, ?refresh=1 to
// look again rather than reuse the last minute's look.
func (s *Server) handleVolumes(w http.ResponseWriter, r *http.Request) {
	refresh := false
	switch r.URL.Query().Get("refresh") {
	case "", "0":
	case "1":
		refresh = true
	default:
		s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "refresh must be 1 or 0."})
		return
	}
	v, err := s.App.Volumes(r.Context(), refresh)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleShareVolume is one share's folder, looked at now.
func (s *Server) handleShareVolume(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.ShareVolume(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleShareLimit sets the limit of a share's dataset or subvolume: PUT
// with {"limitBytes": N}, or {"limitBytes": null} to clear it. 200 with
// the folder as it is now.
func (s *Server) handleShareLimit(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		LimitBytes json.RawMessage `json:"limitBytes"`
	}
	err := decode(w, r, &body)
	var limit *int64
	if err == nil {
		if len(body.LimitBytes) == 0 {
			err = &app.Error{Code: app.CodeInvalid, Msg: "limitBytes is required: a number of bytes, or null to remove the limit."}
		} else if uerr := json.Unmarshal(body.LimitBytes, &limit); uerr != nil {
			err = &app.Error{Code: app.CodeInvalid, Msg: "limitBytes must be a whole number of bytes, or null to remove the limit."}
		}
	}
	var v app.VolumeView
	if err == nil {
		v, err = s.App.SetShareLimit(r.Context(), name, limit)
	}
	s.logResult("share limit", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleSnapshots lists a share's snapshots, newest first.
func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.ShareSnapshots(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleCreateSnapshot takes a snapshot now; 201 with its name. The body
// may be left out.
func (s *Server) handleCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := decodeOptional(w, r, &struct{}{})
	var res app.SnapshotCreated
	if err == nil {
		res, err = s.App.CreateSnapshot(r.Context(), name)
	}
	s.logResult("snapshot create", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

// handleDeleteSnapshot deletes one of diskyard's snapshots; 204.
func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	name, snapshot := r.PathValue("name"), r.PathValue("snapshot")
	err := s.App.DeleteSnapshot(r.Context(), name, snapshot)
	s.logResult("snapshot delete", name+"@"+snapshot, err)
	s.writeNoContent(w, err)
}

// handleSnapshotHistory is the share's last 50 scheduled runs, newest
// first.
func (s *Server) handleSnapshotHistory(w http.ResponseWriter, r *http.Request) {
	runs, err := s.App.SnapshotHistory(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// handleSnapshotLog is the end of the share's latest run log.
func (s *Server) handleSnapshotLog(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.SnapshotLog(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleFolderOptions says what a new folder at ?path= could be made as.
func (s *Server) handleFolderOptions(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.FolderOptions(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
