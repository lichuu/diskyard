package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// RegisterWebPushOps registers browser and phone Web Push (VAPID) endpoints.
func (s *Server) RegisterWebPushOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "getVAPIDPublicKey",
		Method:      http.MethodGet,
		Path:        "/api/v1/push/vapid-public-key",
		Summary:     "Get the server's VAPID public key for browser Web Push subscription",
		Tags:        []string{"Alerts"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			PublicKey string `json:"publicKey"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		if s == nil || s.Store == nil {
			return nil, huma.Error503ServiceUnavailable("push store unavailable")
		}
		keys, err := s.Store.EnsureVAPIDKeys(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				PublicKey string `json:"publicKey"`
			}
		}{}
		out.Body.PublicKey = keys.PublicKey
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "subscribeWebPush",
		Method:      http.MethodPost,
		Path:        "/api/v1/push/subscribe",
		Summary:     "Register or update a browser/phone Web Push subscription",
		Tags:        []string{"Alerts"},
	}, func(ctx context.Context, in *struct {
		UserAgent string `header:"User-Agent"`
		Body      struct {
			Endpoint  string `json:"endpoint"`
			P256DH    string `json:"p256dh,omitempty"`
			Auth      string `json:"auth,omitempty"`
			UserAgent string `json:"userAgent,omitempty"`
			Keys      *struct {
				P256DH string `json:"p256dh"`
				Auth   string `json:"auth"`
			} `json:"keys,omitempty"`
		}
	}) (*struct{ Body store.PushSubscription }, error) {
		// Every subscription receives every alert, so subscribing needs the
		// same "read" scope as GET /api/v1/alerts: an OIDC viewer or a key
		// scoped only to shares:write must not get alerts pushed to it.
		p, err := requireScope(ctx, "read")
		if err != nil {
			return nil, err
		}
		if s == nil || s.Store == nil {
			return nil, huma.Error503ServiceUnavailable("push store unavailable")
		}
		endpoint := strings.TrimSpace(in.Body.Endpoint)
		p256dh := strings.TrimSpace(in.Body.P256DH)
		authKey := strings.TrimSpace(in.Body.Auth)
		if in.Body.Keys != nil {
			if p256dh == "" {
				p256dh = strings.TrimSpace(in.Body.Keys.P256DH)
			}
			if authKey == "" {
				authKey = strings.TrimSpace(in.Body.Keys.Auth)
			}
		}
		if err := alerts.ValidatePushSubscription(endpoint, p256dh, authKey); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		ua := strings.TrimSpace(in.Body.UserAgent)
		if ua == "" {
			ua = strings.TrimSpace(in.UserAgent)
		}
		saved, err := s.Store.SavePushSubscription(ctx, store.PushSubscription{
			Actor:     p.Actor,
			Endpoint:  endpoint,
			P256DH:    p256dh,
			Auth:      authKey,
			UserAgent: ua,
		})
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "push.subscribe", saved.ID, "ok", "")
		return &struct{ Body store.PushSubscription }{Body: saved}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "unsubscribeWebPush",
		Method:      http.MethodDelete,
		Path:        "/api/v1/push/subscribe",
		Summary:     "Remove a browser/phone Web Push subscription for the current user",
		Tags:        []string{"Alerts"},
	}, func(ctx context.Context, in *struct {
		Endpoint string `query:"endpoint"`
		Body     *struct {
			Endpoint string `json:"endpoint,omitempty"`
		}
	}) (*struct {
		Body struct {
			OK      bool `json:"ok"`
			Removed bool `json:"removed"`
		}
	}, error) {
		p, err := requireScope(ctx, "")
		if err != nil {
			return nil, err
		}
		if s == nil || s.Store == nil {
			return nil, huma.Error503ServiceUnavailable("push store unavailable")
		}
		endpoint := strings.TrimSpace(in.Endpoint)
		if endpoint == "" && in.Body != nil {
			endpoint = strings.TrimSpace(in.Body.Endpoint)
		}
		if endpoint == "" {
			return nil, huma.Error400BadRequest("endpoint is required")
		}
		removed, err := s.Store.DeletePushSubscription(ctx, endpoint, p.Actor)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		// The endpoint is a capability URL; audit only its push service.
		s.audit(ctx, p, "push.unsubscribe", pushServiceHost(endpoint), "ok", "")
		out := &struct {
			Body struct {
				OK      bool `json:"ok"`
				Removed bool `json:"removed"`
			}
		}{}
		out.Body.OK = true
		out.Body.Removed = removed
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "testWebPush",
		Method:      http.MethodPost,
		Path:        "/api/v1/push/test",
		Summary:     "Send a test notification to the current user's own browser/phone push subscriptions",
		Tags:        []string{"Alerts"},
	}, func(ctx context.Context, _ *struct{}) (*pushTestOutput, error) {
		p, err := requireScope(ctx, "read")
		if err != nil {
			return nil, err
		}
		if s == nil || s.Store == nil {
			return nil, huma.Error503ServiceUnavailable("push store unavailable")
		}
		// PushToSubscribers treats an empty actor as "everyone"; a test must
		// only ever reach the caller's own devices.
		if strings.TrimSpace(p.Actor) == "" {
			return nil, huma.Error403Forbidden("push test requires an identified user")
		}
		payload, err := alerts.EncodeWebPushMessage(alerts.WebPushMessage{
			Title: "diskyard test notification",
			Body:  "Push notifications are working on this device.",
			Level: "info",
			URL:   "/",
			Tag:   "diskyard-test",
		})
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		sendCtx, cancel := context.WithTimeout(ctx, pushTestTimeout)
		defer cancel()
		rep, err := alerts.PushToSubscribers(sendCtx, s.Store, nil, p.Actor, "", payload)
		out := &pushTestOutput{}
		out.Body.Sent, out.Body.Pruned, out.Body.Failed = rep.Sent, rep.Pruned, rep.Failed
		outcome := "ok"
		if err != nil {
			if rep.Sent+rep.Pruned+rep.Failed == 0 {
				return nil, huma.Error500InternalServerError(err.Error())
			}
			outcome = "error"
			out.Body.Detail = truncateDetail(err.Error(), 400)
		}
		s.audit(ctx, p, "push.test", p.Actor, outcome, fmt.Sprintf("sent=%d pruned=%d failed=%d", rep.Sent, rep.Pruned, rep.Failed))
		return out, nil
	})

	// server.go registers RegisterPullSSHOps as a free function, but host key
	// pinning audits through the Server, so it is registered from here.
	s.registerSSHHostKeyOps(api)
}

const pushTestTimeout = 30 * time.Second

type pushTestOutput struct {
	Body struct {
		Sent   int    `json:"sent"`
		Pruned int    `json:"pruned"`
		Failed int    `json:"failed"`
		Detail string `json:"detail,omitempty"`
	}
}

func truncateDetail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// pushServiceHost returns the scheme://host of a push endpoint for logs.
func pushServiceHost(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "(invalid endpoint)"
	}
	return u.Scheme + "://" + u.Host
}
