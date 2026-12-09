package web

import "net/http"

// handleTimeMachine is GET /api/smb/timemachine[?share=NAME]: whether the
// Time Machine shares (or the one named, saved or not) are announced to
// Macs. It only reads.
func (s *Server) handleTimeMachine(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.TimeMachine(r.Context(), r.URL.Query().Get("share"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
