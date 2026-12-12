package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/jobs"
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

func crossSiteJSON(h http.Handler, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSSHHostKeyEndpointsAuthz(t *testing.T) {
	t.Setenv(jobs.KnownHostsEnv, filepath.Join(t.TempDir(), "known_hosts"))
	srv, _, _, authMgr, admin := newRecoveryTestServer(t)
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
	scan := map[string]any{"sshHost": "-oProxyCommand=id", "port": 22}
	trust := map[string]any{"sshHost": "nas.local", "keyLine": "ssh-ed25519 AAAA", "fingerprint": "SHA256:x"}
	for path, body := range map[string]any{"/api/v1/backups/ssh/hostkey/scan": scan, "/api/v1/backups/ssh/hostkey/trust": trust} {
		if rec := doJSON(h, "POST", path, body, nil, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s unauthenticated: got %d, want 401", path, rec.Code)
		}
		if rec := doJSON(h, "POST", path, body, nil, roTok); rec.Code != http.StatusForbidden {
			t.Fatalf("%s read-only key: got %d, want 403", path, rec.Code)
		}
		if rec := crossSiteJSON(h, path, body, admin); rec.Code != http.StatusForbidden {
			t.Fatalf("%s cross-site admin cookie: got %d, want 403", path, rec.Code)
		}
		// Authorized callers reach input validation, which runs before any ssh tool.
		if rec := doJSON(h, "POST", path, body, nil, jobsTok); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s jobs:run key: got %d %s, want 400", path, rec.Code, rec.Body.String())
		}
		if rec := doJSON(h, "POST", path, body, admin, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s admin session: got %d %s, want 400", path, rec.Code, rec.Body.String())
		}
	}
}

func TestSSHHostKeyTrustEndpoint(t *testing.T) {
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	t.Setenv(jobs.KnownHostsEnv, knownHosts)
	srv, st, _, _, admin := newRecoveryTestServer(t)
	h := srv.Handler()

	const key = "AAAAC3NzaC1lZDI1NTE5AAAAIBveot9mkiAmDG6zUF0jNMGgkd0IjObGoljjjn/eFh3w"
	const fp = "SHA256:Bdhw47Xl3wzUBP3yaysJQ7aaFUituz+eBjuNs1k6YhI"

	bad := map[string]any{"sshHost": "nas.local", "port": 2222, "keyLine": "ssh-ed25519 " + key, "fingerprint": "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}
	if rec := doJSON(h, "POST", "/api/v1/backups/ssh/hostkey/trust", bad, admin, ""); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "fingerprint") {
		t.Fatalf("fingerprint mismatch: got %d %s", rec.Code, rec.Body.String())
	}
	injected := map[string]any{"sshHost": "nas.local", "port": 2222, "keyLine": "ssh-ed25519 " + key + "\n* ssh-ed25519 " + key, "fingerprint": fp}
	if rec := doJSON(h, "POST", "/api/v1/backups/ssh/hostkey/trust", injected, admin, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("multi-line key: got %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(knownHosts); !os.IsNotExist(err) {
		t.Fatalf("rejected requests created known_hosts: %v", err)
	}

	good := map[string]any{"sshHost": "backup@nas.local", "port": 2222, "keyLine": "[nas.local]:2222 ssh-ed25519 " + key, "fingerprint": fp}
	rec := doJSON(h, "POST", "/api/v1/backups/ssh/hostkey/trust", good, admin, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("trust: got %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK             bool   `json:"ok"`
		KnownHostsPath string `json:"knownHostsPath"`
		Key            struct {
			Fingerprint string `json:"fingerprint"`
			Trusted     bool   `json:"trusted"`
		} `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.KnownHostsPath != knownHosts || out.Key.Fingerprint != fp || !out.Key.Trusted {
		t.Fatalf("unexpected trust response: %s", rec.Body.String())
	}
	b, err := os.ReadFile(knownHosts)
	if err != nil || string(b) != "[nas.local]:2222 ssh-ed25519 "+key+"\n" {
		t.Fatalf("known_hosts = %q, %v", b, err)
	}
	if fi, _ := os.Stat(knownHosts); fi.Mode().Perm() != 0o600 {
		t.Fatalf("known_hosts mode %o", fi.Mode().Perm())
	}

	entries, err := st.ListAudit(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	var okAudit, deniedAudit bool
	for _, e := range entries {
		if e.Action != "ssh.hostkey.trust" {
			continue
		}
		if e.Outcome == "ok" && e.Target == "nas.local:2222" && strings.Contains(e.Detail, fp) {
			okAudit = true
		}
		if e.Outcome == "denied" {
			deniedAudit = true
		}
	}
	if !okAudit || !deniedAudit {
		t.Fatalf("missing ssh.hostkey.trust audit entries (ok=%v denied=%v): %+v", okAudit, deniedAudit, entries)
	}
}
