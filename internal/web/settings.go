package web

import (
	"net/http"

	"diskyard/internal/app"
)

// alertSettingsRoutes set where alerts go and the heartbeat. They store
// secrets and make the server send requests to addresses an admin types, so
// they need an admin: a person signed in, or an admin API key, which an
// admin made on purpose. Never an app's OAuth token: an app is approved on
// a page that offers it the shares, not the server's outbound requests or
// secrets. Reading them is admin-only too (adminGETs); viewers see the
// destinations' names and kinds in GET /api/alerts.
var alertSettingsRoutes = map[string]bool{
	"GET /api/settings/alerts":                         true,
	"POST /api/settings/alerts/destinations":           true,
	"PUT /api/settings/alerts/destinations/{id}":       true,
	"DELETE /api/settings/alerts/destinations/{id}":    true,
	"POST /api/settings/alerts/destinations/{id}/test": true,
	"PUT /api/settings/alerts/remind":                  true,
	"PUT /api/settings/heartbeat":                      true,
	"DELETE /api/settings/heartbeat":                   true,
	"POST /api/settings/heartbeat/test":                true,
}

func (s *Server) settingsRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /api/settings/alerts":                         s.handleAlertSettings,
		"POST /api/settings/alerts/destinations":           s.handleAddDestination,
		"PUT /api/settings/alerts/destinations/{id}":       s.handleSetDestination,
		"DELETE /api/settings/alerts/destinations/{id}":    s.handleRemoveDestination,
		"POST /api/settings/alerts/destinations/{id}/test": s.handleTestDestination,
		"PUT /api/settings/alerts/remind":                  s.handleSetRemind,
		"PUT /api/settings/heartbeat":                      s.handleSetHeartbeat,
		"DELETE /api/settings/heartbeat":                   s.handleRemoveHeartbeat,
		"POST /api/settings/heartbeat/test":                s.handleTestHeartbeat,
	}
}

func (s *Server) handleAlertSettings(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.AlertSettings()
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// The request bodies hold secrets, so nothing of them is logged: the log
// line names the destination, as the audit line does.

func (s *Server) handleAddDestination(w http.ResponseWriter, r *http.Request) {
	var in app.DestinationInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	d, err := s.App.SaveDestination(r.Context(), "", in)
	s.logResult("alerts.destination.add", in.Kind, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

func (s *Server) handleSetDestination(w http.ResponseWriter, r *http.Request) {
	var in app.DestinationInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	id := r.PathValue("id")
	d, err := s.App.SaveDestination(r.Context(), id, in)
	s.logResult("alerts.destination.change", id, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleRemoveDestination(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.App.RemoveDestination(r.Context(), id)
	s.logResult("alerts.destination.remove", id, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestDestination(w http.ResponseWriter, r *http.Request) {
	res, err := s.App.TestDestination(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSetRemind(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RemindHours *int `json:"remindHours"`
	}
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.RemindHours == nil {
		s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "remindHours is required."})
		return
	}
	err := s.App.SetRemindHours(r.Context(), *in.RemindHours)
	s.logResult("alerts.remind", "", err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSetHeartbeat(w http.ResponseWriter, r *http.Request) {
	var in app.HeartbeatInput
	if err := decode(w, r, &in); err != nil {
		s.fail(w, err)
		return
	}
	err := s.App.SetHeartbeat(r.Context(), in)
	s.logResult("heartbeat.set", in.Kind, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRemoveHeartbeat(w http.ResponseWriter, r *http.Request) {
	err := s.App.RemoveHeartbeat(r.Context())
	s.logResult("heartbeat.remove", "", err)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestHeartbeat(w http.ResponseWriter, r *http.Request) {
	res, err := s.App.TestHeartbeat(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
