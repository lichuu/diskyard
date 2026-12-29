package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// alertsBody is GET /api/v1/alerts.
type alertsBody struct {
	Active   []domain.ActiveAlert `json:"active"`
	Routes   []domain.AlertRoute  `json:"routes"`
	Settings domain.AlertSettings `json:"settings"`
}

func (s *Server) registerAlertOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listAlerts",
		Method:      http.MethodGet,
		Path:        "/api/v1/alerts",
		Summary:     "Get active alerts, alert destinations and alert settings",
		Description: "Reads what the background check (every minute) recorded; it never checks or notifies anything itself. Destination secrets are never returned: secretFields names the ones that are stored.",
		Tags:        []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body alertsBody }, error) {
		p, err := requireScope(ctx, "read")
		if err != nil {
			return nil, err
		}
		active, err := s.Store.ListAlerts(ctx, false)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		routes, err := s.Store.ListAlertRoutes(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		for i := range routes {
			routes[i] = routes[i].Masked()
			if !p.Can("admin") {
				// Config can hold mail addresses and chat IDs.
				routes[i].Config = nil
			}
		}
		settings, err := s.Store.GetAlertSettings(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body alertsBody }{Body: alertsBody{Active: active, Routes: routes, Settings: settings}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "saveAlertRoute",
		Method:      http.MethodPost,
		Path:        "/api/v1/alerts/routes",
		Summary:     "Add or edit an alert destination",
		Description: "With the id of an existing destination this edits it. Secret fields (the secret, a secret endpoint, and the config keys in secretFields) left blank keep their stored value, unless the kind changes.",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Route  domain.AlertRoute `json:"route"`
			Secret string            `json:"secret,omitempty"`
		}
	}) (*struct{ Body domain.AlertRoute }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		r := in.Body.Route
		r.SecretFields, r.LastOKAt, r.LastError, r.LastErrorAt, r.Queued, r.HasSecret = nil, "", "", "", 0, false
		action := "alert.route.create"
		if r.ID != "" {
			got, err := s.Store.GetAlertRoute(ctx, r.ID)
			switch {
			case err == nil:
				action = "alert.route.update"
				r.KeepSecrets(got)
			case !errors.Is(err, store.ErrNotFound):
				return nil, huma.Error500InternalServerError(err.Error())
			}
		} else {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			r.ID = hex.EncodeToString(b)
		}
		if err := r.Validate(); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Store.UpsertAlertRoute(ctx, r, in.Body.Secret); err != nil {
			switch {
			case errors.Is(err, store.ErrConflict):
				return nil, huma.Error409Conflict(conflictText(err))
			case errors.Is(err, store.ErrDeclarative):
				return nil, huma.Error409Conflict(err.Error())
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, action, r.Name, "ok", r.Kind)
		saved, err := s.Store.GetAlertRoute(ctx, r.ID)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body domain.AlertRoute }{Body: saved.Masked()}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteAlertRoute",
		Method:      http.MethodDelete,
		Path:        "/api/v1/alerts/routes/{id}",
		Summary:     "Delete an alert destination and its stored secrets",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		if err := s.Store.DeleteAlertRoute(ctx, in.ID); err != nil {
			switch {
			case errors.Is(err, store.ErrNotFound):
				return nil, huma.Error404NotFound("alert route not found")
			case errors.Is(err, store.ErrDeclarative):
				return nil, huma.Error409Conflict(err.Error())
			default:
				return nil, huma.Error500InternalServerError("could not delete alert route", err)
			}
		}
		s.audit(ctx, p, "alert.route.delete", in.ID, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "testAlertRoute",
		Method:      http.MethodPost,
		Path:        "/api/v1/alerts/routes/{id}/test",
		Summary:     "Send a test notification to an alert destination",
		Description: "Waits at most the send timeout (20 s) for the destination.",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body map[string]bool }, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		r, err := s.Store.GetAlertRoute(ctx, in.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, huma.Error404NotFound("alert route not found")
		}
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if err := s.Alerts.SendTest(ctx, r); err != nil {
			return nil, huma.Error502BadGateway(err.Error())
		}
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "testAllAlertRoutes",
		Method:      http.MethodPost,
		Path:        "/api/v1/alerts/test",
		Summary:     "Send a test notification to every enabled alert destination at once",
		Tags:        []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Results []alerts.TestResult `json:"results"`
		}
	}, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		res, err := s.Alerts.TestAll(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				Results []alerts.TestResult `json:"results"`
			}
		}{}
		out.Body.Results = res
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "saveAlertSettings",
		Method:      http.MethodPut,
		Path:        "/api/v1/alerts/settings",
		Summary:     "Set the reminder interval, push contact and alert limits",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Settings domain.AlertSettings `json:"settings"`
		}
	}) (*struct{ Body domain.AlertSettings }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		a := in.Body.Settings
		if err := a.Validate(); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if a.Limits == nil {
			stored, err := s.Store.GetAlertSettings(ctx)
			if err != nil {
				return nil, huma.Error500InternalServerError(err.Error())
			}
			a.Limits = stored.Limits
		}
		if err := s.Store.SaveAlertSettings(ctx, a); err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "alert.settings", "", "ok", "")
		return &struct{ Body domain.AlertSettings }{Body: a}, nil
	})
}
