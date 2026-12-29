package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
)

func keyWith(t *testing.T, a *auth.Manager, name string, scopes ...string) string {
	t.Helper()
	_, tok, err := a.CreateAPIKey(context.Background(), name, scopes)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// A jobs:run key must not get a stored password sent to a server it picks.
func TestJobSecretsStayWithTheirAddress(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	key := keyWith(t, srv.Auth, "runner", "read", "jobs:run")
	watch := func(repo, secretName string) map[string]any {
		s := map[string]any{"tool": "pbs", "repo": repo, "maxAgeHours": 24}
		if secretName != "" {
			s["secretName"] = secretName
		}
		return s
	}
	rec := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "PBS", "enabled": true, "kind": "backup.watch", "spec": watch("u@pbs@pbs.example:store", ""), "secret": "pbs-password"}, admin, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var j domain.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &j)
	own := "job:" + j.ID + ":secret"

	evil := "u@pbs@evil.example:store"
	if rec := doJSON(h, "POST", "/api/v1/jobs", map[string]any{"name": "x", "enabled": true, "kind": "backup.watch", "spec": watch(evil, own)}, nil, key); rec.Code != http.StatusForbidden {
		t.Errorf("new job with another job's secret: %d %s", rec.Code, rec.Body)
	}
	for name, body := range map[string]map[string]any{
		"moved":          {"name": "PBS", "spec": watch(evil, "")},
		"moved, named":   {"name": "PBS", "spec": watch(evil, own)},
		"foreign secret": {"name": "PBS", "spec": watch("u@pbs@pbs.example:store", "job:other:secret")},
	} {
		if rec := doJSON(h, "PUT", "/api/v1/jobs/"+j.ID, body, nil, key); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	for _, c := range []struct {
		name string
		body map[string]any
	}{
		{"renamed", map[string]any{"name": "PBS 2", "spec": watch("u@pbs@pbs.example:store", "")}},
		{"moved, new password", map[string]any{"name": "PBS", "spec": watch(evil, ""), "secret": "typed"}},
	} {
		if rec := doJSON(h, "PUT", "/api/v1/jobs/"+j.ID, c.body, nil, key); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body)
		}
	}
}

func TestReadersSeeNoCredentialsInJobs(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	rec := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "Check", "enabled": true, "kind": "backup.verify", "secret": "pw",
		"spec": map[string]any{"repo": "rest:https://bob:hunter2@backup.example/nas", "pingUrl": "https://hc.example/uuid-1234",
			"report": map[string]any{"type": "healthchecks", "url": "https://hc.example/uuid-5678"}}}, admin, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "Check 2", "enabled": true, "kind": "backup.verify", "secret": "pw",
		"spec": map[string]any{"repo": "/mnt/repo", "PingURL": "https://hc.example/uuid-9012"}}, admin, ""); rec.Code != http.StatusOK {
		t.Fatalf("create with a key in another case: %d %s", rec.Code, rec.Body)
	}
	secrets := []string{"hunter2", "uuid-1234", "uuid-5678", "uuid-9012"}
	read := doJSON(h, "GET", "/api/v1/jobs", nil, nil, keyWith(t, srv.Auth, "reader", "read")).Body.String()
	full := doJSON(h, "GET", "/api/v1/jobs", nil, admin, "").Body.String()
	for _, s := range secrets {
		if strings.Contains(read, s) {
			t.Errorf("a read key sees %s", s)
		}
		if !strings.Contains(full, s) {
			t.Errorf("the admin, who edits the job, does not see %s", s)
		}
	}
}

// A sign-in finished in a browser that did not start it signs that browser
// in to someone else's account.
func TestOIDCCallbackNeedsTheBrowserThatStarted(t *testing.T) {
	srv, idp, _ := oidcServer(t, func(o *domain.OIDCConfig) { o.AdminGroups = []string{"a"} })
	h := srv.Handler()
	// Opened under another name, it starts over under the configured one.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://192.0.2.9/api/v1/auth/oidc/login", nil))
	if to := rec.Header().Get("Location"); to != "http://127.0.0.1/api/v1/auth/oidc/login?home" {
		t.Fatalf("sign-in under another name went to %q", to)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/api/v1/auth/oidc/login?home", nil))
	loc, _ := url.Parse(rec.Header().Get("Location"))
	idp.next(map[string]any{"nonce": loc.Query().Get("nonce"), "sub": "s", "email": "a@example.com", "email_verified": true, "groups": []string{"a"}})
	cb := httptest.NewRecorder()
	h.ServeHTTP(cb, httptest.NewRequest("GET", "/api/v1/auth/oidc/callback?code=x&state="+url.QueryEscape(loc.Query().Get("state")), nil))
	if cb.Code != http.StatusUnauthorized {
		t.Fatalf("callback without the browser's cookie: %d", cb.Code)
	}
	for _, c := range cb.Result().Cookies() {
		if c.Name == auth.CookieName {
			t.Fatal("a session was issued")
		}
	}
}

// What single sign-on gave, a change of its rules or of the person's groups
// takes away, from their assistants as well.
func TestSSOChangesDisconnectAssistants(t *testing.T) {
	ctx := context.Background()
	srv, idp, admin := oidcServer(t, func(o *domain.OIDCConfig) {
		o.AdminGroups, o.ViewerGroups = []string{"admins"}, []string{"family"}
	})
	h := srv.Handler()
	signIn := func(group string) {
		oidcSignIn(t, h, idp, map[string]any{"sub": "s", "email": "a@example.com", "email_verified": true, "groups": []string{group}})
	}
	connect := func(scope string) string {
		tok, _, err := srv.Auth.ConnectAssistant(ctx, "c", "App", "a@example.com", []string{scope})
		if err != nil {
			t.Fatal(err)
		}
		return tok.AccessToken
	}
	works := func(tok string) bool { _, err := srv.Auth.AuthenticateBearer(ctx, tok); return err == nil }

	signIn("admins")
	tok := connect("admin")
	signIn("admins")
	if !works(tok) {
		t.Fatal("signing in again disconnected the assistant")
	}
	signIn("family")
	if works(tok) {
		t.Error("an admin assistant outlived its owner's admin group")
	}
	tok = connect("read")
	signIn("nobody")
	if works(tok) {
		t.Error("an assistant outlived its owner's access")
	}
	tok = connect("read")
	cfg, _ := srv.Store.GetConfig(ctx)
	cfg.OIDC.ViewerGroups = nil
	if rec := doJSON(h, "PUT", "/api/v1/config", map[string]any{"config": cfg}, admin, ""); rec.Code != http.StatusOK {
		t.Fatalf("save settings: %d %s", rec.Code, rec.Body)
	}
	if works(tok) {
		t.Error("an assistant outlived a change of the single sign-on rules")
	}

	// A change made outside the page, such as in the declarative file,
	// applies at the next start.
	tok = connect("read")
	if err := srv.Auth.ApplySSORules(ctx); err != nil || !works(tok) {
		t.Fatalf("unchanged rules disconnected the assistant (err=%v)", err)
	}
	cfg.OIDC.AdminGroups = []string{"others"}
	if err := srv.Store.SaveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := srv.Auth.ApplySSORules(ctx); err != nil || works(tok) {
		t.Errorf("changed rules left the assistant connected (err=%v)", err)
	}
}

// rclone accepts any SFTP server unless told which key to expect.
func TestSFTPRemoteNeedsATrustedHostKey(t *testing.T) {
	t.Setenv("DISKYARD_KNOWN_HOSTS", t.TempDir()+"/known_hosts")
	srv, _ := newTestServer(t, false)
	admin := setupAdmin(t, srv)
	rec := doJSON(srv.Handler(), "POST", "/api/v1/cloud/remotes", map[string]any{
		"remote":  map[string]any{"name": "box", "provider": "sftp", "options": map[string]string{"host": "sftp.example", "user": "u"}},
		"secrets": map[string]string{"pass": "hunter22"}}, admin, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "host key") {
		t.Fatalf("saved without a trusted key: %d %s", rec.Code, rec.Body)
	}
}
