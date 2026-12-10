package web

import (
	"net/http"

	"diskyard/internal/app"
)

// replicationSettingsRoutes set replications up, change and remove them,
// and trust far servers. They decide which servers diskyard sends a
// share's data to and which host keys it accepts, so, like
// backupSettingsRoutes, they need an admin signed in or an admin API key,
// never an app's OAuth token. Setup, scan and test change nothing on the
// far side (setup may make diskyard's own key) and are admin-only POSTs.
var replicationSettingsRoutes = map[string]bool{
	"POST /api/settings/replications":          true,
	"PUT /api/settings/replications/{name}":    true,
	"DELETE /api/settings/replications/{name}": true,
	"POST /api/settings/replications/setup":    true,
	"POST /api/settings/replications/test":     true,
	"POST /api/settings/replications/scan":     true,
	"POST /api/settings/replications/trust":    true,
}

func (s *Server) replicationRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /api/replications":                    s.handleReplications,
		"GET /api/replications/{name}":             s.handleReplication,
		"GET /api/replications/{name}/history":     s.handleReplicationHistory,
		"GET /api/replications/{name}/log":         s.handleReplicationLog,
		"POST /api/replications/{name}/run":        s.handleReplicationRun,
		"POST /api/replications/{name}/stop":       s.handleReplicationStop,
		"POST /api/settings/replications":          s.handleAddReplication,
		"PUT /api/settings/replications/{name}":    s.handleSetReplication,
		"DELETE /api/settings/replications/{name}": s.handleRemoveReplication,
		"POST /api/settings/replications/setup":    s.handleReplicationSetup,
		"POST /api/settings/replications/test":     s.handleReplicationTest,
		"POST /api/settings/replications/scan":     s.handleReplicationScan,
		"POST /api/settings/replications/trust":    s.handleReplicationTrust,
	}
}

func (s *Server) handleReplications(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.Replications(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleReplication(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.Replication(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleReplicationHistory(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.ReplicationHistory(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": v})
}

func (s *Server) handleReplicationLog(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.ReplicationLog(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleReplicationRun starts a run now; 202 with what was started, 409
// while one runs. The app audits it as replication.run.
func (s *Server) handleReplicationRun(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	res, err := s.App.RunReplication(r.Context(), name)
	s.logResult("replication run", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) handleReplicationStop(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.StopReplication(r.Context(), name)
	s.logResult("replication stop", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleAddReplication(w http.ResponseWriter, r *http.Request) {
	var in app.ReplicationInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	v, err := s.App.SaveReplication(r.Context(), "", in)
	s.logResult("replication.settings.add", in.Share, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) handleSetReplication(w http.ResponseWriter, r *http.Request) {
	var in app.ReplicationInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	name := r.PathValue("name")
	v, err := s.App.SaveReplication(r.Context(), name, in)
	s.logResult("replication.settings.change", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleRemoveReplication(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.RemoveReplication(r.Context(), name)
	s.logResult("replication.settings.remove", name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleReplicationSetup(w http.ResponseWriter, r *http.Request) {
	var in app.ReplicationInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	v, err := s.App.ReplicationSetup(r.Context(), in)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleReplicationTest(w http.ResponseWriter, r *http.Request) {
	var in app.ReplicationInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	v, err := s.App.TestReplication(r.Context(), in)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// serverInput is a far server: its host and SSH port, and for trust the
// fingerprint of the host key the person checked.
type serverInput struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Fingerprint string `json:"fingerprint"`
}

func (s *Server) handleReplicationScan(w http.ResponseWriter, r *http.Request) {
	var in serverInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	v, err := s.App.ScanHost(r.Context(), in.Host, in.Port)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) handleReplicationTrust(w http.ResponseWriter, r *http.Request) {
	var in serverInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	v, err := s.App.TrustHost(r.Context(), in.Host, in.Port, in.Fingerprint)
	s.logResult("replication.trust", in.Host, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
