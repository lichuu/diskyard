package web_test

import (
	"context"
	"net/http"
	"testing"
)

// The test endpoint must accept the same scope that creates jobs ("jobs:run");
// "jobs:write" is not a real scope, so scoped keys were always refused.
func TestPullSSHTestEndpointScope(t *testing.T) {
	srv, _, _, authMgr, _ := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()
	_, jobsTok, err := authMgr.CreateAPIKey(ctx, "jobs-key", []string{"read", "jobs:run"})
	if err != nil {
		t.Fatal(err)
	}
	_, roTok, err := authMgr.CreateAPIKey(ctx, "ro-key", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	// An injection-shaped host is rejected by validation before ssh ever runs.
	body := map[string]any{"sshHost": "-oProxyCommand=id", "remotePath": "/srv/data"}
	if rec := doJSON(h, "POST", "/api/v1/backups/ssh/test", body, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: got %d, want 401", rec.Code)
	}
	if rec := doJSON(h, "POST", "/api/v1/backups/ssh/test", body, nil, roTok); rec.Code != http.StatusForbidden {
		t.Fatalf("read-only key: got %d, want 403", rec.Code)
	}
	if rec := doJSON(h, "POST", "/api/v1/backups/ssh/test", body, nil, jobsTok); rec.Code != http.StatusBadRequest {
		t.Fatalf("jobs:run key: got %d %s, want 400 from host validation", rec.Code, rec.Body.String())
	}
}
