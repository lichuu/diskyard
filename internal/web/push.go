package web

// Web Push: the public key and the subscriptions (GET /api/push), turning
// notifications on and off for a browser, and a test. Any signed-in admin or
// viewer may turn them on for their own browser and off again; an admin sees
// and removes anyone's; only an admin sends a test. Off in demo mode.

import (
	"bytes"
	"io"
	"net/http"

	"diskyard/internal/app"
)

func (s *Server) principal(r *http.Request) principal {
	p, _ := r.Context().Value(principalKey{}).(principal)
	return p
}

// demoNoPush refuses the changing push routes in demo mode, which makes no
// outbound request.
func (s *Server) demoNoPush(w http.ResponseWriter) bool {
	if s.Demo || s.App.PushOff {
		writeError(w, http.StatusForbidden, "forbidden", "Notifications are not available in this demo.")
		return true
	}
	return false
}

func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	if s.Demo {
		writeJSON(w, http.StatusOK, app.PushView{Subscriptions: []app.PushSubscription{}})
		return
	}
	v, err := s.App.Push(r.Context(), s.principal(r).role == RoleAdmin)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// pushSubscriptionBody is the browser's PushSubscription as toJSON() gives
// it, plus a label.
type pushSubscriptionBody struct {
	Endpoint string `json:"endpoint"`
	// ExpirationTime is part of what browsers send; it is not used.
	ExpirationTime *float64 `json:"expirationTime"`
	Keys           struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
	Label string `json:"label"`
}

// handlePushSubscribe stores a subscription: 201 with the entry when it is
// new, 200 when the endpoint was known already.
func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.demoNoPush(w) {
		return
	}
	var body pushSubscriptionBody
	err := decode(w, r, &body)
	var sub app.PushSubscription
	created := false
	if err == nil {
		sub, created, err = s.App.SubscribePush(r.Context(), app.PushInput{
			Endpoint: body.Endpoint, P256DH: body.Keys.P256DH, Auth: body.Keys.Auth, Label: body.Label})
	}
	// Never the endpoint: it is the subscription itself.
	s.logResult("push subscribe", sub.ID, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, sub)
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if s.demoNoPush(w) {
		return
	}
	id := r.PathValue("id")
	err := s.App.UnsubscribePush(r.Context(), id, s.principal(r).role == RoleAdmin)
	s.logResult("push unsubscribe", id, err)
	s.writeNoContent(w, err)
}

// handlePushTest sends a test notification to every subscription, or with
// {"id": "..."} to one, and reports each: {"results": [...]}.
func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	if s.demoNoPush(w) {
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	// An empty body means every subscription.
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	peek, err := io.ReadAll(r.Body)
	if err != nil {
		s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "The request body is larger than 64 KiB."})
		return
	}
	if len(peek) > 0 {
		r.Body = io.NopCloser(bytes.NewReader(peek))
		if err := decode(w, r, &body); err != nil {
			s.fail(w, err)
			return
		}
	}
	results, err := s.App.TestPush(r.Context(), body.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}
