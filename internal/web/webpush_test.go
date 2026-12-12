package web_test

import (
	"context"
	"net/http"
	"testing"

	"diskyard/internal/auth"
)

// Every push subscription receives every alert, so subscribing requires the
// same "read" scope as listing alerts.
func TestWebPushSubscribeRequiresReadScope(t *testing.T) {
	srv, _, _, authMgr, _ := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()
	_, sharesTok, err := authMgr.CreateAPIKey(ctx, "shares-key", []string{"shares:write"})
	if err != nil {
		t.Fatal(err)
	}
	viewerTok, err := authMgr.IssueSession(ctx, "viewer@example.com", "viewer", "oidc")
	if err != nil {
		t.Fatal(err)
	}
	viewer := &http.Cookie{Name: auth.CookieName, Value: viewerTok}
	body := map[string]any{"endpoint": "https://push.example.com/x", "keys": map[string]string{"p256dh": "x", "auth": "y"}}

	if rec := doJSON(h, "POST", "/api/v1/push/subscribe", body, nil, sharesTok); rec.Code != http.StatusForbidden {
		t.Fatalf("shares:write key subscribe: got %d, want 403", rec.Code)
	}
	if rec := doJSON(h, "GET", "/api/v1/push/vapid-public-key", nil, viewer, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("scope-less viewer vapid key: got %d, want 403", rec.Code)
	}
	if rec := doJSON(h, "POST", "/api/v1/push/subscribe", body, viewer, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("scope-less viewer subscribe: got %d, want 403", rec.Code)
	}
	_, readTok, err := authMgr.CreateAPIKey(ctx, "read-key", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	// A read key passes the scope check and reaches subscription validation.
	if rec := doJSON(h, "POST", "/api/v1/push/subscribe", body, nil, readTok); rec.Code != http.StatusBadRequest {
		t.Fatalf("read key subscribe with bad keys: got %d %s, want 400", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "GET", "/api/v1/push/vapid-public-key", nil, nil, readTok); rec.Code != http.StatusOK {
		t.Fatalf("read key vapid key: got %d %s", rec.Code, rec.Body.String())
	}
}
