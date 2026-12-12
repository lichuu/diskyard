package web_test

import (
	"context"
	"net/http"
	"testing"

	"diskyard/internal/web"
)

// setupAdmin claims the fresh server's first admin account and returns its
// session cookie.
func setupAdmin(t *testing.T, srv *web.Server) *http.Cookie {
	t.Helper()
	rec := doJSON(srv.Handler(), http.MethodPost, "/api/v1/auth/setup", setupBody(t, srv), nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("setup admin: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "diskyard_session" {
			return c
		}
	}
	t.Fatal("setup set no session cookie")
	return nil
}

// setupBody is a first-run setup request with a valid one-time code, as an
// admin would copy it from `sudo -u _diskyard diskyard setup-code`.
func setupBody(t *testing.T, srv *web.Server) map[string]string {
	t.Helper()
	code, err := srv.Auth.NewSetupCode(context.Background())
	if err != nil {
		t.Fatalf("setup code: %v", err)
	}
	return map[string]string{"setupCode": code, "password": "admin-password-123"}
}
