package web

import "net/http"

// handleHistory returns the performance history over ?range=hour (the
// default), day, month or year. Viewers may read it; members may not
// (requireSession); it changes nothing.
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = "hour"
	}
	v, err := s.App.History(r.Context(), rng)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
