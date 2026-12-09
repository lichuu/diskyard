//go:build integration

package integration

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/app"
	"diskyard/internal/store"
	"diskyard/internal/system"
	"diskyard/internal/web"
)

// TestOAuthAgainstRealSamba runs the whole OAuth flow over a real listener,
// as an MCP client and a browser would, against the real tools: a share made
// through MCP with an app's token must pass the real testparm and land in
// the generated file, and oauth.json must be root's alone.
func TestOAuthAgainstRealSamba(t *testing.T) {
	requireTool(t, "testparm")
	dir := t.TempDir()
	cfg := system.DevConfig(dir)
	cfg.MCPAllowChanges = true
	if err := os.MkdirAll(filepath.Join(dir, "mnt", "oauthshare"), 0o755); err != nil {
		t.Fatal(err)
	}
	sys := &system.System{Cfg: cfg, Runner: runner}
	if _, err := sys.Setup(); err != nil {
		t.Fatal(err)
	}
	a := app.New(sys, &store.Store{Path: cfg.StateFile})
	hash, err := web.HashPassword("a long test password")
	if err != nil {
		t.Fatal(err)
	}
	ws := web.New(a, hash, false, "integration", log.New(io.Discard, "", 0))
	// The public address must be known before the handler is built.
	var h http.Handler
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer ts.Close()
	ws.PublicURL = ts.URL
	h = ws.Handler()

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	plain := &http.Client{CheckRedirect: browser.CheckRedirect}
	send := func(c *http.Client, method, path, ctype, body string, headers ...string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(resp.Body)
		return resp, data
	}

	// The 401 leads to the metadata.
	resp, _ := send(plain, "POST", "/mcp", "application/json", `{}`)
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), ts.URL+"/.well-known/oauth-protected-resource/mcp") {
		t.Fatalf("401: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	redirect := "http://127.0.0.1:9/callback"
	resp, data := send(plain, "POST", "/oauth/register", "application/json", `{"client_name":"Integration","redirect_uris":["`+redirect+`"]}`)
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if resp.StatusCode != 201 || json.Unmarshal(data, &reg) != nil {
		t.Fatalf("register: %d %s", resp.StatusCode, data)
	}
	verifier := strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {reg.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"}, "state": {"s1"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "resource": {ts.URL + "/mcp"}}
	resp, _ = send(browser, "GET", "/oauth/authorize?"+q.Encode(), "", "")
	id := strings.TrimPrefix(resp.Header.Get("Location"), "../#/authorize/")
	if resp.StatusCode != 302 || id == resp.Header.Get("Location") {
		t.Fatalf("authorize: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, data := send(browser, "POST", "/api/login", "application/json", `{"password":"a long test password"}`, "Origin", ts.URL); resp.StatusCode != 204 {
		t.Fatalf("login: %d %s", resp.StatusCode, data)
	}
	resp, data = send(browser, "POST", "/api/oauth/requests/"+id+"/approve", "application/json", `{"role":"admin"}`, "Origin", ts.URL)
	var appr struct{ Redirect string }
	if resp.StatusCode != 200 || json.Unmarshal(data, &appr) != nil {
		t.Fatalf("approve: %d %s", resp.StatusCode, data)
	}
	back, _ := url.Parse(appr.Redirect)
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {redirect},
		"client_id": {reg.ClientID}, "code_verifier": {verifier}, "resource": {ts.URL + "/mcp"}}
	resp, data = send(plain, "POST", "/oauth/token", "application/x-www-form-urlencoded", form.Encode())
	var tok struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(data, &tok) != nil || tok.Access == "" {
		t.Fatalf("token: %d %s", resp.StatusCode, data)
	}

	// A share made through MCP with the app's token passes the real testparm.
	call := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"create_share","arguments":{"revision":0,"share":{"name":"oauthshare","path":"` +
		filepath.Join(dir, "mnt", "oauthshare") + `","smb":{"enabled":true,"access":"public","browseable":true},"nfs":{"enabled":false}}}}}`
	resp, data = send(plain, "POST", "/mcp", "application/json", call, "Authorization", "Bearer "+tok.Access)
	if resp.StatusCode != 200 || strings.Contains(string(data), `"isError":true`) {
		t.Fatalf("create_share: %d %s", resp.StatusCode, data)
	}
	res := testparm(t, "-s", cfg.SambaMain)
	if res.Code != 0 || !strings.Contains(res.Stdout, "[oauthshare]") {
		t.Fatalf("testparm after the MCP change: %d\n%s\n%s", res.Code, res.Stdout, res.Stderr)
	}
	entries, err := a.AuditEntries(20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Action == "share.create" && e.Via == "mcp" && strings.HasPrefix(e.Actor, "oauth:Integration (") && strings.HasSuffix(e.Actor, ") for admin") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no share.create by the app in the audit log: %+v", entries)
	}

	// oauth.json: private, and no token in it.
	fi, err := os.Stat(a.OAuthPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("oauth.json: %v %v", fi, err)
	}
	stored, _ := os.ReadFile(a.OAuthPath())
	if strings.Contains(string(stored), tok.Access) || strings.Contains(string(stored), tok.Refresh) {
		t.Fatal("a token is stored in the clear")
	}

	// Refresh, then the old refresh token again: the grant is revoked.
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {reg.ClientID}}
	resp, data = send(plain, "POST", "/oauth/token", "application/x-www-form-urlencoded", refresh.Encode())
	var tok2 struct {
		Access string `json:"access_token"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(data, &tok2) != nil {
		t.Fatalf("refresh: %d %s", resp.StatusCode, data)
	}
	if resp, data := send(plain, "POST", "/oauth/token", "application/x-www-form-urlencoded", refresh.Encode()); resp.StatusCode != 400 || !strings.Contains(string(data), "invalid_grant") {
		t.Fatalf("reuse: %d %s", resp.StatusCode, data)
	}
	if resp, _ := send(plain, "POST", "/mcp", "application/json", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Authorization", "Bearer "+tok2.Access); resp.StatusCode != 401 {
		t.Fatalf("after reuse: %d", resp.StatusCode)
	}
}
