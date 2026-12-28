package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// --- First-run setup needs the one-time code ---

func TestFirstRunSetupCannotBeClaimedWithoutTheCode(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	var info struct {
		SetupRequired bool `json:"setupRequired"`
	}
	_ = json.Unmarshal(doJSON(h, http.MethodGet, "/api/v1/session", nil, nil, "").Body.Bytes(), &info)
	if !info.SetupRequired {
		t.Fatal("fresh server does not ask for setup")
	}
	if r := doJSON(h, http.MethodPost, "/api/v1/auth/setup", map[string]string{"password": "stranger-pass-123"}, nil, ""); r.Code == http.StatusOK {
		t.Fatalf("setup without a code claimed the server: %s", r.Body.String())
	}
	if r := doJSON(h, http.MethodPost, "/api/v1/auth/setup", map[string]string{"setupCode": "AAAAAA-BBBBBB-CCCCCC-DDDDDD", "password": "stranger-pass-123"}, nil, ""); r.Code != http.StatusForbidden {
		t.Fatalf("setup with a wrong code: %d, want 403", r.Code)
	}
	body := setupBody(t, srv)
	if r := doJSON(h, http.MethodPost, "/api/v1/auth/setup", body, nil, ""); r.Code != http.StatusOK {
		t.Fatalf("setup with the code: %d %s", r.Code, r.Body.String())
	}
	body["password"] = "second-claim-123"
	if r := doJSON(h, http.MethodPost, "/api/v1/auth/setup", body, nil, ""); r.Code != http.StatusConflict {
		t.Fatalf("second setup: %d, want 409", r.Code)
	}
	if _, err := srv.Auth.NewSetupCode(context.Background()); err == nil {
		t.Fatal("a setup code was issued with an admin in place")
	}
}

// --- Revocation on password change; expiring, refreshable assistant tokens ---

func TestOwnPasswordChangeRevokesOtherSessions(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	here := setupAdmin(t, srv)
	there := signIn(t, h, "admin", "admin-password-123")
	r := doJSON(h, http.MethodPut, "/api/v1/me/password", map[string]string{"currentPassword": "wrong-one-123", "password": "brand-new-pass-1"}, here, "")
	if r.Code != http.StatusBadRequest {
		t.Fatalf("wrong current password: %d", r.Code)
	}
	r = doJSON(h, http.MethodPut, "/api/v1/me/password", map[string]string{"currentPassword": "admin-password-123", "password": "brand-new-pass-1"}, here, "")
	if r.Code != http.StatusOK {
		t.Fatalf("change password: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodGet, "/api/v1/shares", nil, here, ""); r.Code != http.StatusOK {
		t.Fatalf("the session that changed it was signed out: %d", r.Code)
	}
	if r := doJSON(h, http.MethodGet, "/api/v1/shares", nil, there, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("another session survived the password change: %d", r.Code)
	}
	signIn(t, h, "admin", "brand-new-pass-1")
}

func TestCLIPasswordResetRevokesEverySession(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	// What `sudo diskyard passwd` runs.
	if err := srv.Auth.SetAdminPassword(context.Background(), "reset-from-cli-1"); err != nil {
		t.Fatal(err)
	}
	if r := doJSON(h, http.MethodGet, "/api/v1/shares", nil, admin, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("session survived diskyard passwd: %d", r.Code)
	}
}

type tokenOut struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

func (e *oauthEnv) connect(t *testing.T, clientID string) tokenOut {
	t.Helper()
	code := e.approve(clientID, oauthTestRedirect, "read")
	rec := e.token(tokenParams(code, clientID, oauthTestRedirect, oauthTestVerifier))
	var tok tokenOut
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &tok) != nil {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	return tok
}

func (e *oauthEnv) refresh(clientID, refresh string) *httptest.ResponseRecorder {
	return e.token(url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refresh}})
}

func TestAssistantTokensExpireRefreshAndAreRevocable(t *testing.T) {
	e := newOAuthEnv(t)
	clientID := e.registerClient("Helper", oauthTestRedirect)
	tok := e.connect(t, clientID)
	if tok.ExpiresIn <= 0 || tok.ExpiresIn > 3600 || tok.RefreshToken == "" {
		t.Fatalf("token has no expiry or refresh token: %+v", tok)
	}
	if rec := e.mcpToolsList(tok.AccessToken); rec.Code != http.StatusOK {
		t.Fatalf("access token on MCP: %d", rec.Code)
	}
	// An assistant token is for MCP, not the whole API.
	if rec := doJSON(e.h, http.MethodGet, "/api/v1/shares", nil, nil, tok.AccessToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("assistant token on the REST API: %d, want 401", rec.Code)
	}
	// Refresh rotates both tokens; the old access token stops.
	rec := e.refresh(clientID, tok.RefreshToken)
	var next tokenOut
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &next) != nil || next.RefreshToken == tok.RefreshToken {
		t.Fatalf("refresh: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.mcpToolsList(tok.AccessToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old access token after refresh: %d", rec.Code)
	}
	if rec := e.mcpToolsList(next.AccessToken); rec.Code != http.StatusOK {
		t.Fatalf("new access token: %d", rec.Code)
	}
	// A refresh token used twice means a copy exists: the connection ends.
	if rec := e.refresh(clientID, tok.RefreshToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed refresh token: %d", rec.Code)
	}
	if rec := e.mcpToolsList(next.AccessToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("access token after refresh replay: %d", rec.Code)
	}
	if rec := e.refresh(clientID, next.RefreshToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("refresh after revocation: %d", rec.Code)
	}

	// Connected apps lists a connection and revokes it.
	tok = e.connect(t, clientID)
	list := doJSON(e.h, http.MethodGet, "/api/v1/oauth/apps", nil, e.admin, "")
	var apps struct {
		Apps []struct {
			ID         string `json:"id"`
			ClientName string `json:"clientName"`
			ApprovedBy string `json:"approvedBy"`
			ExpiresAt  string `json:"expiresAt"`
		} `json:"apps"`
	}
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &apps) != nil || len(apps.Apps) != 1 || apps.Apps[0].ClientName != "Helper" || apps.Apps[0].ApprovedBy != "admin" || apps.Apps[0].ExpiresAt == "" {
		t.Fatalf("connected apps: %d %s", list.Code, list.Body.String())
	}
	if rec := doJSON(e.h, http.MethodDelete, "/api/v1/oauth/apps/"+apps.Apps[0].ID, nil, e.admin, ""); rec.Code != http.StatusOK {
		t.Fatalf("revoke app: %d", rec.Code)
	}
	if rec := e.mcpToolsList(tok.AccessToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked app's access token: %d", rec.Code)
	}
	if rec := e.refresh(clientID, tok.RefreshToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("revoked app's refresh token: %d", rec.Code)
	}

	// A password change disconnects the assistants its account approved.
	tok = e.connect(t, clientID)
	if err := e.auth.SetAdminPassword(context.Background(), "after-the-leak-1"); err != nil {
		t.Fatal(err)
	}
	if rec := e.mcpToolsList(tok.AccessToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("assistant token survived the password change: %d", rec.Code)
	}
	if rec := e.refresh(clientID, tok.RefreshToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("assistant refresh survived the password change: %d", rec.Code)
	}
}

// --- API key scopes ---

func TestAPIKeyScopesAreValidatedAndMonitorReadsOnlyMonitoring(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	for _, bad := range [][]string{{"root"}, {"read", "everything"}, {"monitor", "admin"}} {
		if code, _ := createKey(t, h, admin, "bad-"+strings.Join(bad, "-"), bad...); code != http.StatusBadRequest {
			t.Errorf("key with scopes %v: %d, want 400", bad, code)
		}
	}
	scopes := doJSON(h, http.MethodGet, "/api/v1/keys/scopes", nil, admin, "")
	for _, want := range []string{`"monitor"`, `"read"`, `"shares:write"`, `"users:write"`, `"storage:write"`, `"jobs:run"`, `"admin"`, `"description"`} {
		if !strings.Contains(scopes.Body.String(), want) {
			t.Fatalf("scopes list lacks %s: %s", want, scopes.Body.String())
		}
	}
	code, mon := createKey(t, h, admin, "prometheus", "monitor")
	if code != http.StatusOK {
		t.Fatalf("monitor key: %d", code)
	}
	if r := doJSON(h, http.MethodGet, "/metrics", nil, nil, mon); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "diskyard_") {
		t.Fatalf("monitor key on /metrics: %d %s", r.Code, r.Body.String())
	}
	for _, path := range []string{"/api/v1/status", "/api/v1/shares", "/api/v1/config", "/api/v1/audit", "/api/v1/alerts"} {
		if r := doJSON(h, http.MethodGet, path, nil, nil, mon); r.Code != http.StatusForbidden {
			t.Errorf("monitor key on %s: %d, want 403", path, r.Code)
		}
	}
	mcp := doJSON(h, http.MethodPost, "/api/v1/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, nil, mon)
	if mcp.Code != http.StatusForbidden {
		t.Fatalf("monitor key on MCP: %d %s", mcp.Code, mcp.Body.String())
	}
	// A narrower key does what it says and nothing more.
	_, jobs := createKey(t, h, admin, "automation", "read", "jobs:run")
	if r := doJSON(h, http.MethodGet, "/api/v1/jobs", nil, nil, jobs); r.Code != http.StatusOK {
		t.Fatalf("jobs key reading jobs: %d", r.Code)
	}
	if r := doJSON(h, http.MethodDelete, "/api/v1/shares/media", nil, nil, jobs); r.Code != http.StatusForbidden && r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("jobs key deleting a share: %d", r.Code)
	}
}

// --- /api/health ---

func TestHealthEndpointForExternalMonitors(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	r := doJSON(h, http.MethodGet, "/api/health", nil, nil, "")
	if r.Code != http.StatusOK || strings.TrimSpace(r.Body.String()) != `{"live":true}` {
		t.Fatalf("unauthenticated health: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodGet, "/api/health?strict=1", nil, nil, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated strict health: %d, want 401", r.Code)
	}
	if r := doJSON(h, http.MethodGet, "/api/health?strict=2", nil, nil, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("strict=2: %d", r.Code)
	}
	_, mon := createKey(t, h, admin, "gatus", "monitor")
	ok := doJSON(h, http.MethodGet, "/api/health?strict=1", nil, nil, mon)
	if ok.Code != http.StatusOK || !strings.Contains(ok.Body.String(), `"status":"ok"`) {
		t.Fatalf("healthy strict: %d %s", ok.Code, ok.Body.String())
	}
	// A failing disk, as the alert loop records it; health reports it.
	if _, err := srv.Store.UpsertActiveAlert(context.Background(), domain.ActiveAlert{Key: "disk:sdz:smart", Source: "storage", Level: "critical", Message: "Disk sdz is failing"}); err != nil {
		t.Fatal(err)
	}
	bad := doJSON(h, http.MethodGet, "/api/health?strict=1", nil, nil, mon)
	if bad.Code != http.StatusServiceUnavailable || !strings.Contains(bad.Body.String(), `"status":"failed"`) || !strings.Contains(bad.Body.String(), "sdz") {
		t.Fatalf("failing strict: %d %s", bad.Code, bad.Body.String())
	}
	soft := doJSON(h, http.MethodGet, "/api/health", nil, nil, mon)
	if soft.Code != http.StatusOK || !strings.Contains(soft.Body.String(), `"status":"failed"`) {
		t.Fatalf("failing non-strict: %d %s", soft.Code, soft.Body.String())
	}
	// Still nothing about it without a key.
	if r := doJSON(h, http.MethodGet, "/api/health", nil, nil, ""); strings.Contains(r.Body.String(), "sdz") || strings.Contains(r.Body.String(), "failed") {
		t.Fatalf("unauthenticated health leaked a problem: %s", r.Body.String())
	}
}

// --- Sign-in hardening ---

func TestSignInsAreAuditedWithTheClientAddress(t *testing.T) {
	srv, _ := newTestServer(t, false)
	srv.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")}
	h := srv.Handler()
	setupAdmin(t, srv)
	post := func(password string) {
		b, _ := json.Marshal(map[string]string{"password": password})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "10.0.0.1:4000"
		req.Header.Set("X-Forwarded-For", "198.51.100.7")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	post("wrong-password-1")
	post("admin-password-123")
	entries, err := srv.Store.ListAudit(context.Background(), 20)
	if err != nil {
		t.Fatal(err)
	}
	var denied, ok bool
	for _, e := range entries {
		if e.Action == "auth.login" && strings.Contains(e.Detail, "198.51.100.7") {
			denied = denied || e.Outcome == "denied"
			ok = ok || e.Outcome == "ok"
		}
	}
	if !denied || !ok {
		t.Fatalf("sign-ins not audited with the forwarded client address: %+v", entries)
	}
}

// A client that hangs up before the answer comes still leaves its entry.
func TestASignInIsAuditedWhenTheClientHangsUp(t *testing.T) {
	srv, _ := newTestServer(t, false)
	setupAdmin(t, srv)
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	conn, err := net.Dial("tcp", hs.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	body := `{"password":"wrong-password-1"}`
	fmt.Fprintf(conn, "POST /api/v1/auth/login HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	time.Sleep(5 * time.Millisecond) // the server checks the password for longer than this
	_ = conn.Close()
	for range 100 {
		entries, err := srv.Store.ListAudit(context.Background(), 20)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Action == "auth.login" && e.Outcome == "denied" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the denied sign-in left no audit entry")
}

// --- MCP endpoints and unknown API paths ---

func TestMCPHTTPTransportFollowsTheSpec(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	_, key := createKey(t, h, admin, "assistant", "read")
	for _, path := range []string{"/mcp", "/api/v1/mcp"} {
		r := doJSON(h, http.MethodPost, path, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18"}}, nil, "")
		if r.Code != http.StatusUnauthorized || !strings.Contains(r.Header().Get("WWW-Authenticate"), "resource_metadata=") || !strings.HasPrefix(r.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("unauthenticated POST %s: %d %q %s", path, r.Code, r.Header().Get("WWW-Authenticate"), r.Body.String())
		}
		r = doJSON(h, http.MethodPost, path, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18"}}, nil, key)
		if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"protocolVersion":"2025-06-18"`) {
			t.Fatalf("initialize on %s: %d %s", path, r.Code, r.Body.String())
		}
		r = doJSON(h, http.MethodPost, path, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"}, nil, key)
		if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"result":{}`) {
			t.Fatalf("ping on %s: %d %s", path, r.Code, r.Body.String())
		}
		r = doJSON(h, http.MethodPost, path, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, nil, key)
		if r.Code != http.StatusAccepted || r.Body.Len() != 0 {
			t.Fatalf("notification on %s: %d %q", path, r.Code, r.Body.String())
		}
		if r := doJSON(h, http.MethodGet, path, nil, nil, key); r.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s: %d, want 405", path, r.Code)
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("MCP-Protocol-Version", "1999-01-01")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("unsupported MCP-Protocol-Version on %s: %d", path, rec.Code)
		}
	}
	meta := doJSON(h, http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil, nil, "")
	if meta.Code != http.StatusOK || !strings.Contains(meta.Body.String(), `/mcp"`) {
		t.Fatalf("resource metadata for /mcp: %d %s", meta.Code, meta.Body.String())
	}
	for _, path := range []string{"/api/v1/nope", "/api/nope", "/mcp/sse", "/oauth/nope", "/.well-known/nope"} {
		r := doJSON(h, http.MethodGet, path, nil, nil, "")
		if r.Code != http.StatusNotFound || !strings.HasPrefix(r.Header().Get("Content-Type"), "application/json") || strings.Contains(r.Body.String(), "<html") {
			t.Errorf("unknown %s: %d %q", path, r.Code, r.Header().Get("Content-Type"))
		}
	}
}
