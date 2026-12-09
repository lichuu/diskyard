package web

import (
	"bytes"
	"io"
	"net/http"

	"diskyard/internal/app"
	"diskyard/internal/storage"
)

// handlePoolStart starts an operation on a pool now: POST
// /api/storage/pools/{name}/{operation} with an optional body
// {"force":true} (a SnapRAID sync only: sync anyway). 202 with what was
// started; 409 while the pool runs an operation; 422 with the reason it
// cannot start. Admin only; the app audits it.
func (s *Server) handlePoolStart(w http.ResponseWriter, r *http.Request) {
	name, op := r.PathValue("name"), r.PathValue("operation")
	var body struct {
		Force bool `json:"force"`
	}
	if err := decodeOptional(w, r, &body); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.App.StartPoolOperation(r.Context(), name, op, body.Force)
	s.logResult("pool "+op, name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

// handlePoolStop stops the operation diskyard runs on the pool; 202, or
// 422 when nothing diskyard can stop is running.
func (s *Server) handlePoolStop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := decodeOptional(w, r, &struct{}{}); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.App.StopPoolOperation(r.Context(), name)
	s.logResult("pool stop", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

// handlePoolHistory returns the pool's last 50 finished runs, newest first.
func (s *Server) handlePoolHistory(w http.ResponseWriter, r *http.Request) {
	runs, err := s.App.PoolHistory(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// handleStorageGuide writes out how to replace a pool's member or add a
// disk (?action=replace|add&kind=&pool=&member=&disk=, disk repeated for
// several). It only reads; nothing runs the steps.
func (s *Server) handleStorageGuide(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for k := range q {
		switch k {
		case "action", "kind", "pool", "member", "disk":
		default:
			s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "Unknown parameter " + k + "; give action, kind, pool, member and disk."})
			return
		}
	}
	var disks []string
	for _, d := range q["disk"] {
		if d != "" {
			disks = append(disks, d)
		}
	}
	v, err := s.App.StorageGuide(r.Context(), storage.GuideRequest{
		Action: q.Get("action"), Kind: q.Get("kind"), Pool: q.Get("pool"), Member: q.Get("member"), Disks: disks,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handlePoolLog returns the end of an operation's latest log
// (?operation=scrub|check|sync; the one that ran last by default).
func (s *Server) handlePoolLog(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.PoolLog(r.Context(), r.PathValue("name"), r.URL.Query().Get("operation"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// decodeOptional is decode for a body that may be left out (empty, or only
// white space).
func decodeOptional(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return &app.Error{Code: app.CodeInvalid, Msg: "The request body is larger than 64 KiB."}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	return decode(w, r, v)
}
