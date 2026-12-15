package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"diskyard/internal/auth"
)

// Each user keeps their own dismissed notices; a key without "read" (which
// cannot see the bell's notices either) cannot keep any.
func TestDismissedNoticesFollowTheUser(t *testing.T) {
	srv, _, _, authMgr, admin := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()
	viewerTok, err := authMgr.IssueSession(ctx, "viewer@example.com", "viewer", "oidc")
	if err != nil {
		t.Fatal(err)
	}
	viewer := &http.Cookie{Name: auth.CookieName, Value: viewerTok}
	_, sharesTok, err := authMgr.CreateAPIKey(ctx, "shares-key", []string{"shares:write"})
	if err != nil {
		t.Fatal(err)
	}

	read := func(c *http.Cookie) []map[string]string {
		t.Helper()
		rec := doJSON(h, http.MethodGet, "/api/v1/me/dismissed-notices", nil, c, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("read: %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Dismissed []map[string]string `json:"dismissed"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Dismissed
	}

	body := map[string]any{"dismissed": []map[string]string{{"key": "hold:1a2b"}}}
	if rec := doJSON(h, http.MethodPut, "/api/v1/me/dismissed-notices", body, admin, ""); rec.Code != http.StatusOK {
		t.Fatalf("admin put: %d %s", rec.Code, rec.Body.String())
	}
	if got := read(admin); len(got) != 1 || got[0]["key"] != "hold:1a2b" {
		t.Fatalf("admin reads %v", got)
	}
	if got := read(viewer); len(got) != 0 {
		t.Fatalf("viewer sees the admin's dismissals: %v", got)
	}
	if rec := doJSON(h, http.MethodPut, "/api/v1/me/dismissed-notices", body, viewer, ""); rec.Code != http.StatusOK {
		t.Fatalf("viewer put: %d %s", rec.Code, rec.Body.String())
	}

	if rec := doJSON(h, http.MethodGet, "/api/v1/me/dismissed-notices", nil, nil, sharesTok); rec.Code != http.StatusForbidden {
		t.Fatalf("shares:write key read: got %d, want 403", rec.Code)
	}
	if rec := doJSON(h, http.MethodGet, "/api/v1/me/dismissed-notices", nil, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous read: got %d, want 401", rec.Code)
	}

	long := map[string]any{"dismissed": []map[string]string{{"key": strings.Repeat("x", 201)}}}
	if rec := doJSON(h, http.MethodPut, "/api/v1/me/dismissed-notices", long, admin, ""); rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("over-long key: got %d, want a 4xx", rec.Code)
	}
	many := make([]map[string]string, 201)
	for i := range many {
		many[i] = map[string]string{"key": "k" + strings.Repeat("y", i%5) + string(rune('a'+i%26))}
	}
	if rec := doJSON(h, http.MethodPut, "/api/v1/me/dismissed-notices", map[string]any{"dismissed": many}, admin, ""); rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("201 entries: got %d, want a 4xx", rec.Code)
	}
	if got := read(admin); len(got) != 1 {
		t.Fatalf("a refused put changed the list: %v", got)
	}
}
