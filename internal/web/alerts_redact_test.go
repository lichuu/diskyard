package web_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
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
	if !strings.Contains(admin.Body.String(), "SECRET-WEBHOOK-TOKEN") {
		t.Fatalf("admin should see the full endpoint: %s", admin.Body.String())
	}
}
