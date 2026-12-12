package web_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"diskyard/internal/auth"
	"diskyard/internal/store"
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
	// A member holds no scope at all (a viewer now reads everything).
	viewerTok, err := authMgr.IssueSession(ctx, "member@example.com", "member", "oidc")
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

// The test push only reaches the caller's own subscriptions, never another
// user's, and reports per-subscription outcomes.
func TestWebPushTestOnlyReachesOwnSubscriptions(t *testing.T) {
	srv, st, _, authMgr, admin := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()
	_, aliceTok, err := authMgr.CreateAPIKey(ctx, "alice", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	_, idleTok, err := authMgr.CreateAPIKey(ctx, "idle", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	_, sharesTok, err := authMgr.CreateAPIKey(ctx, "shares-only", []string{"shares:write"})
	if err != nil {
		t.Fatal(err)
	}

	newSub := func(actor, endpoint string) {
		t.Helper()
		priv, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		authSecret := make([]byte, 16)
		_, _ = rand.Read(authSecret)
		// Loopback endpoints are refused by the push client's dial guard, so
		// delivery fails fast and deterministically without network access.
		if _, err := st.SavePushSubscription(ctx, store.PushSubscription{
			Actor:    actor,
			Endpoint: endpoint,
			P256DH:   base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
			Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
		}); err != nil {
			t.Fatal(err)
		}
	}
	newSub("key:alice", "https://127.0.0.1/push/alice-phone")
	newSub("key:alice", "https://127.0.0.1/push/alice-laptop")
	newSub("key:bob", "https://127.0.0.1/push/bob-phone")

	if rec := doJSON(h, "POST", "/api/v1/push/test", nil, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: got %d, want 401", rec.Code)
	}
	if rec := doJSON(h, "POST", "/api/v1/push/test", nil, nil, sharesTok); rec.Code != http.StatusForbidden {
		t.Fatalf("shares:write key: got %d, want 403", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/push/test", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(admin)
	csrf := httptest.NewRecorder()
	h.ServeHTTP(csrf, req)
	if csrf.Code != http.StatusForbidden {
		t.Fatalf("cross-site admin cookie: got %d, want 403", csrf.Code)
	}

	type report struct {
		Sent, Pruned, Failed int
		Detail               string
	}
	decode := func(rec *httptest.ResponseRecorder) report {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("push test: got %d %s", rec.Code, rec.Body.String())
		}
		var r report
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	r := decode(doJSON(h, "POST", "/api/v1/push/test", nil, nil, aliceTok))
	if r.Sent+r.Pruned+r.Failed != 2 || r.Failed != 2 || r.Detail == "" {
		t.Fatalf("alice push test = %+v, want 2 failed own subscriptions", r)
	}
	if r := decode(doJSON(h, "POST", "/api/v1/push/test", nil, nil, idleTok)); r != (report{}) {
		t.Fatalf("user without subscriptions = %+v, want zero report", r)
	}
	if subs, err := st.ListPushSubscriptions(ctx, "key:bob"); err != nil || len(subs) != 1 {
		t.Fatalf("bob's subscription disturbed: %v %v", subs, err)
	}
	entries, err := st.ListAudit(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Action == "push.test" && e.Actor == "key:alice" && e.Detail == "sent=0 pruned=0 failed=2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing push.test audit entry: %+v", entries)
	}
}
