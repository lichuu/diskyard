package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestAlertRoutesRedactedForReadOnlyCallers(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	h := srv.Handler()
	ctx := context.Background()
	_, adminTok, err := authMgr.CreateAPIKey(ctx, "admin", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	_, roTok, err := authMgr.CreateAPIKey(ctx, "ro", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	const hook = "https://discord.com/api/webhooks/123/SECRET-WEBHOOK-TOKEN"
	save := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{
		"route": map[string]any{"name": "d", "kind": "discord", "enabled": true, "endpoint": hook, "minLevel": "warning"},
	}, nil, adminTok)
	if save.Code != http.StatusOK {
		t.Fatalf("save: %d %s", save.Code, save.Body.String())
	}
	tg := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{
		"route": map[string]any{"name": "t", "kind": "telegram", "enabled": true, "endpoint": "https://api.telegram.org/botX/sendMessage", "minLevel": "warning"},
	}, nil, adminTok)
	if tg.Code != http.StatusBadRequest {
		t.Fatalf("telegram route without chatId: want 400, got %d", tg.Code)
	}

	ro := doJSON(h, http.MethodGet, "/api/v1/alerts", nil, nil, roTok)
	if ro.Code != http.StatusOK {
		t.Fatalf("ro list: %d", ro.Code)
	}
	if strings.Contains(ro.Body.String(), "SECRET-WEBHOOK-TOKEN") {
		t.Fatalf("read-only caller saw the webhook credential: %s", ro.Body.String())
	}
	if !strings.Contains(ro.Body.String(), "https://discord.com/") {
		t.Fatalf("redacted endpoint should keep scheme and host: %s", ro.Body.String())
	}
	admin := doJSON(h, http.MethodGet, "/api/v1/alerts", nil, nil, adminTok)
	if strings.Contains(admin.Body.String(), "SECRET-WEBHOOK-TOKEN") {
		t.Fatalf("secrets are write-only, admins included: %s", admin.Body.String())
	}
	if !strings.Contains(admin.Body.String(), `"secretFields":["endpoint"]`) {
		t.Fatalf("admin list should say the endpoint is stored: %s", admin.Body.String())
	}
}

// Editing a destination without re-entering its secrets keeps them; the
// list never returns them; level and enabled can be changed.
func TestAlertRouteEditKeepsSecrets(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	h := srv.Handler()
	ctx := context.Background()
	_, tok, err := authMgr.CreateAPIKey(ctx, "admin", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	const hook = "https://hc-ping.com/11111111-2222-3333-4444-555555555555"
	rec := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{
		"route":  map[string]any{"name": "hc", "kind": "heartbeat", "enabled": true, "endpoint": hook, "config": map[string]string{"failEndpoint": hook + "/fail", "intervalMinutes": "5"}},
		"secret": "bearer-123",
	}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var saved domain.AlertRoute
	_ = json.Unmarshal(rec.Body.Bytes(), &saved)
	if strings.Contains(rec.Body.String(), "5555") {
		t.Fatalf("save response leaked the URL: %s", rec.Body.String())
	}

	// Edit: rename, disable, critical only, no endpoint, no secret.
	rec = doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{
		"route": map[string]any{"id": saved.ID, "name": "hc2", "kind": "heartbeat", "enabled": false, "minLevel": "critical", "endpoint": "", "config": map[string]string{"intervalMinutes": "10"}},
	}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body.String())
	}
	got, err := srv.Store.GetAlertRoute(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "hc2" || got.Enabled || got.MinLevel != "critical" || got.Endpoint != hook ||
		got.Config["failEndpoint"] != hook+"/fail" || got.Config["intervalMinutes"] != "10" {
		t.Fatalf("edit lost or kept the wrong fields: %+v", got)
	}
	if sec, _ := srv.Store.GetSecret(ctx, "alert_route:"+saved.ID); string(sec) != "bearer-123" {
		t.Fatalf("secret not kept: %q", sec)
	}

	// A new route needs an endpoint: nothing is prefilled server-side.
	rec = doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{
		"route": map[string]any{"name": "empty", "kind": "ntfy", "enabled": true, "endpoint": ""},
	}, nil, tok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("route without endpoint: want 400, got %d", rec.Code)
	}

	// Changing the kind drops the old secret instead of sending it elsewhere.
	rec = doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{
		"route": map[string]any{"id": saved.ID, "name": "hc2", "kind": "webhook", "enabled": true, "endpoint": "https://example.com/hook"},
	}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("kind change: %d %s", rec.Code, rec.Body.String())
	}
	if has, _ := srv.Store.HasSecret(ctx, "alert_route:"+saved.ID); has {
		t.Fatal("secret of the old kind kept after a kind change")
	}
}

func TestAlertCredentialsAcrossSettingsDownloadAndRestore(t *testing.T) {
	src, _, _, _, srcCookie := newRecoveryTestServer(t)
	h := src.Handler()
	for _, r := range []domain.AlertRoute{
		{ID: "push", Name: "Push", Enabled: true, Kind: "pushover", Endpoint: "https://example.invalid/private-path",
			Config: map[string]string{"user": "private-user", "apiUrl": "https://example.invalid/private-api"}},
		{ID: "mail", Name: "Mail", Enabled: true, Kind: "smtp", Endpoint: "mail.example.invalid:587",
			Config: map[string]string{"from": "a@example.invalid", "to": "b@example.invalid", "username": "monitor"}},
		{ID: "notify", Name: "Notify", Enabled: true, Kind: "apprise", Endpoint: "https://example.invalid/private-notify",
			Config: map[string]string{"urls": "service://private-token", "tag": "test"}},
	} {
		save := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{"route": r, "secret": "private-password"}, srcCookie, "")
		if save.Code != http.StatusOK {
			t.Fatalf("save %s: %d", r.ID, save.Code)
		}
	}
	download := doJSON(h, http.MethodGet, "/api/v1/config/export", nil, srcCookie, "")
	if download.Code != http.StatusOK || strings.Contains(download.Body.String(), "private-") {
		t.Fatal("settings export failed or included a credential")
	}

	dst, st, _, _, cookie := newRecoveryTestServer(t)
	h = dst.Handler()
	restore := doJSON(h, http.MethodPost, "/api/v1/config/import", json.RawMessage(download.Body.Bytes()), cookie, "")
	if restore.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", restore.Code, restore.Body.String())
	}
	for _, id := range []string{"push", "mail", "notify"} {
		got, err := st.GetAlertRoute(t.Context(), id)
		if err != nil || got.Enabled || got.HasSecret {
			t.Fatalf("route %s not restored in a paused state: %v", id, err)
		}
		if id == "mail" && (got.Endpoint != "mail.example.invalid:587" || got.Config["username"] != "monitor") {
			t.Error("SMTP server or username missing after restore")
		}
	}
	// The same empty address that a redacted backup can carry is invalid in a normal save.
	route := domain.AlertRoute{ID: "notify", Name: "Notify", Kind: "apprise", Enabled: true, SecretFields: []string{"endpoint"}}
	save := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{"route": route}, cookie, "")
	if save.Code != http.StatusBadRequest {
		t.Fatalf("enabled an incomplete destination: status %d", save.Code)
	}
	route.Endpoint = "https://example.invalid/private-address"
	route.Config = map[string]string{"urls": "service://private-token", "tag": "test"}
	save = doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{"route": route, "secret": "private-password"}, cookie, "")
	got, err := st.GetAlertRoute(t.Context(), route.ID)
	if save.Code != http.StatusOK || strings.Contains(save.Body.String(), "private-") || err != nil || !got.Enabled || !got.HasSecret || got.Config["urls"] != route.Config["urls"] {
		t.Fatalf("could not safely re-enable the restored destination: status %d, err %v", save.Code, err)
	}
}
