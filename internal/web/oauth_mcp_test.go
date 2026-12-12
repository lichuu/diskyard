package web_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/auth"
	"diskyard/internal/store"

	"github.com/go-chi/chi/v5"
)

const (
	oauthTestVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk-extra-entropy"
	oauthTestRedirect = "http://127.0.0.1:43210/callback"
)

func oauthTestChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type oauthEnv struct {
	t     *testing.T
	h     http.Handler
	st    *store.Store
	auth  *auth.Manager
	admin *http.Cookie
}

func newOAuthEnv(t *testing.T) *oauthEnv {
	t.Helper()
	srv, st, _, authMgr, adminCookie := newRecoveryTestServer(t)
	if err := st.EnsureOAuthMCPSchema(context.Background()); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	// Applying it twice must be harmless.
	if err := st.EnsureOAuthMCPSchema(context.Background()); err != nil {
		t.Fatalf("ensure schema again: %v", err)
	}
	r, ok := srv.Handler().(chi.Router)
	if !ok {
		t.Fatalf("server handler is %T, not a chi.Router", srv.Handler())
	}
	srv.RegisterOAuthMCPRoutes(r)
	return &oauthEnv{t: t, h: srv.Handler(), st: st, auth: authMgr, admin: adminCookie}
}

func (e *oauthEnv) do(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *oauthEnv) register(remoteAddr string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	return e.do(req)
}

func (e *oauthEnv) registerClient(name string, redirects ...string) string {
	e.t.Helper()
	rec := e.register("", map[string]any{"client_name": name, "redirect_uris": redirects})
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ClientID == "" {
		e.t.Fatalf("register response: %v %s", err, rec.Body.String())
	}
	return out.ClientID
}

func authorizeParams(clientID, redirect, scope string) url.Values {
	return url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirect},
		"code_challenge":        {oauthTestChallenge(oauthTestVerifier)},
		"code_challenge_method": {"S256"},
		"scope":                 {scope},
		"state":                 {"xyz-state"},
		"resource":              {"http://example.com/api/v1/mcp"},
	}
}

func (e *oauthEnv) getAuthorize(v url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+v.Encode(), nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return e.do(req)
}

var csrfFieldRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// consent renders the consent page as cookie and returns the form fields
// and the CSRF cookie it set.
func (e *oauthEnv) consent(v url.Values, cookie *http.Cookie) (url.Values, *http.Cookie) {
	e.t.Helper()
	rec := e.getAuthorize(v, cookie)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("consent page: %d %s", rec.Code, rec.Body.String())
	}
	m := csrfFieldRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		e.t.Fatalf("consent page has no csrf field: %s", rec.Body.String())
	}
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "diskyard_oauth_csrf" {
			csrfCookie = c
		}
	}
	if csrfCookie == nil {
		e.t.Fatal("consent page set no csrf cookie")
	}
	form := url.Values{}
	for k, vals := range v {
		form[k] = vals
	}
	form.Set("csrf", m[1])
	return form, csrfCookie
}

func (e *oauthEnv) postAuthorize(form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	return e.do(req)
}

// approve runs the whole browser consent and returns the issued code.
func (e *oauthEnv) approve(clientID, redirect, scope string) string {
	e.t.Helper()
	form, csrf := e.consent(authorizeParams(clientID, redirect, scope), e.admin)
	form.Set("decision", "approve")
	rec := e.postAuthorize(form, e.admin, csrf)
	if rec.Code != http.StatusFound {
		e.t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		e.t.Fatalf("approve location: %v", err)
	}
	if got := loc.Scheme + "://" + loc.Host + loc.Path; got != redirect {
		e.t.Fatalf("approve redirected to %q, want %q", got, redirect)
	}
	q := loc.Query()
	if q.Get("state") != "xyz-state" || q.Get("code") == "" || q.Get("iss") != "http://example.com" {
		e.t.Fatalf("approve redirect query: %v", q)
	}
	return q.Get("code")
}

func (e *oauthEnv) token(v url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return e.do(req)
}

func tokenParams(code, clientID, redirect, verifier string) url.Values {
	return url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"redirect_uri":  {redirect},
		"code_verifier": {verifier},
	}
}

func oauthErrCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Error
}

func (e *oauthEnv) mcpToolsList(bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	return e.do(req)
}

func TestOAuthMCPDiscoveryMetadata(t *testing.T) {
	e := newOAuthEnv(t)

	rec := e.do(httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("AS metadata: %d %s", rec.Code, rec.Body.String())
	}
	var as map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &as); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"issuer":                 "http://example.com",
		"authorization_endpoint": "http://example.com/oauth/authorize",
		"token_endpoint":         "http://example.com/oauth/token",
		"registration_endpoint":  "http://example.com/oauth/register",
	}
	for k, v := range want {
		if as[k] != v {
			t.Errorf("AS metadata %s = %v, want %s", k, as[k], v)
		}
	}
	lists := map[string]string{
		"response_types_supported":              `["code"]`,
		"grant_types_supported":                 `["authorization_code"]`,
		"code_challenge_methods_supported":      `["S256"]`,
		"token_endpoint_auth_methods_supported": `["none"]`,
		"scopes_supported":                      `["read","admin"]`,
	}
	for k, v := range lists {
		got, _ := json.Marshal(as[k])
		if string(got) != v {
			t.Errorf("AS metadata %s = %s, want %s", k, got, v)
		}
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("AS metadata is not readable cross-origin")
	}

	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/api/v1/mcp"} {
		rec = e.do(httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		var prm struct {
			Resource             string   `json:"resource"`
			AuthorizationServers []string `json:"authorization_servers"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &prm); err != nil {
			t.Fatal(err)
		}
		if prm.Resource != "http://example.com/api/v1/mcp" || len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != "http://example.com" {
			t.Fatalf("%s: %+v", path, prm)
		}
	}

	pre := httptest.NewRequest(http.MethodOptions, "/oauth/token", nil)
	pre.Header.Set("Origin", "https://assistant.example")
	pre.Header.Set("Access-Control-Request-Method", "POST")
	if rec := e.do(pre); rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("token preflight: %d %v", rec.Code, rec.Header())
	}
}

func TestOAuthMCPDynamicRegistration(t *testing.T) {
	e := newOAuthEnv(t)

	rec := e.register("198.51.100.1:1000", map[string]any{
		"client_name":                "Claude",
		"redirect_uris":              []string{"https://claude.ai/api/mcp/auth_callback", "http://localhost:3334/cb", "http://[::1]:9/cb"},
		"token_endpoint_auth_method": "client_secret_basic",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	id, _ := out["client_id"].(string)
	if id == "" || out["token_endpoint_auth_method"] != "none" || out["client_secret"] != nil || out["client_name"] != "Claude" {
		t.Fatalf("register response: %v", out)
	}
	c, err := e.st.GetOAuthClient(context.Background(), id)
	if err != nil || len(c.RedirectURIs) != 3 || c.ClientName != "Claude" {
		t.Fatalf("stored client: %+v %v", c, err)
	}
	if _, err := e.st.GetOAuthClient(context.Background(), "dyc_nope"); err != store.ErrNotFound {
		t.Fatalf("unknown client: %v", err)
	}

	bad := []string{
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"https://ok.example/cb#frag",
		"http://evil.example/cb",
		"http://localhost.evil.example/cb",
		"http://127.0.0.2.nip.io/cb",
		"https://ok.example/c\nb",
		"https://ok.example/c\x00b",
		"https://user:pass@ok.example/cb",
		"myapp:/callback",
		"/relative/cb",
		"https:///nohost",
		"ftp://ok.example/cb",
		"https://" + strings.Repeat("a", 2100) + ".example/cb",
	}
	for i, u := range bad {
		rec := e.register(fmt.Sprintf("198.51.100.%d:1000", i+10), map[string]any{"client_name": "x", "redirect_uris": []string{u}})
		if rec.Code != http.StatusBadRequest || oauthErrCode(t, rec) != "invalid_redirect_uri" {
			t.Errorf("redirect %q: %d %s, want 400 invalid_redirect_uri", u, rec.Code, rec.Body.String())
		}
	}
	for i, body := range []map[string]any{
		{"client_name": "x"},
		{"client_name": "x", "redirect_uris": []string{}},
		{"client_name": "evil‮ppa", "redirect_uris": []string{"https://ok.example/cb"}},
		{"client_name": strings.Repeat("n", 101), "redirect_uris": []string{"https://ok.example/cb"}},
		{"client_name": "x", "redirect_uris": []string{"https://ok.example/cb"}, "grant_types": []string{"client_credentials"}},
	} {
		if rec := e.register(fmt.Sprintf("198.51.100.%d:1000", i+100), body); rec.Code != http.StatusBadRequest {
			t.Errorf("bad registration %v: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	textReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`client_name=x`))
	textReq.Header.Set("Content-Type", "text/plain")
	textReq.RemoteAddr = "198.51.100.200:1"
	if rec := e.do(textReq); rec.Code != http.StatusBadRequest {
		t.Errorf("non-JSON registration: %d", rec.Code)
	}

	// Rate limited per address.
	limited := false
	for i := 0; i < 12; i++ {
		rec := e.register("203.0.113.9:5000", map[string]any{"client_name": "spam", "redirect_uris": []string{"https://ok.example/cb"}})
		if rec.Code == http.StatusTooManyRequests {
			limited = true
			if i < 10 {
				t.Fatalf("rate limited after only %d registrations", i)
			}
			break
		}
	}
	if !limited {
		t.Fatal("registration from one address was never rate limited")
	}
}

func TestOAuthMCPFullConsentPKCEAndMCPCall(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	clientID := e.registerClient("Test Assistant", oauthTestRedirect)

	code := e.approve(clientID, oauthTestRedirect, "read")
	rec := e.token(tokenParams(code, clientID, oauthTestRedirect, oauthTestVerifier))
	if rec.Code != http.StatusOK {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("token Cache-Control = %q", cc)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Scope       string `json:"scope"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tok); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.AccessToken, "dky_") || tok.TokenType != "Bearer" || tok.Scope != "read" {
		t.Fatalf("token response: %+v", tok)
	}

	// The token is a real API key: MCP accepts it.
	rec = e.mcpToolsList(tok.AccessToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("mcp tools/list: %d %s", rec.Code, rec.Body.String())
	}
	var rpc struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil || rpc.Error != nil || len(rpc.Result.Tools) == 0 {
		t.Fatalf("mcp tools/list result: %v %s", err, rec.Body.String())
	}

	// It is listed (and so revocable) under System → API Keys.
	keys, err := e.st.ListAPIKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var keyID string
	for _, k := range keys {
		if k.Name == "oauth:Test Assistant" {
			keyID = k.ID
			if len(k.Scopes) != 1 || k.Scopes[0] != "read" {
				t.Fatalf("key scopes: %v", k.Scopes)
			}
		}
	}
	if keyID == "" {
		t.Fatalf("no oauth:Test Assistant key in %+v", keys)
	}

	// Both steps are audited.
	audit, err := e.st.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, a := range audit {
		if a.Outcome == "ok" {
			seen[a.Action] = true
		}
	}
	if !seen["oauth.authorize"] || !seen["oauth.token"] {
		t.Fatalf("audit missing oauth entries: %+v", audit)
	}

	// Replaying the code fails, and revokes the token it issued.
	rec = e.token(tokenParams(code, clientID, oauthTestRedirect, oauthTestVerifier))
	if rec.Code != http.StatusBadRequest || oauthErrCode(t, rec) != "invalid_grant" {
		t.Fatalf("replay: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.mcpToolsList(tok.AccessToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token still works after code replay: %d", rec.Code)
	}

	// An admin-scoped grant, with the loopback port chosen afresh (RFC 8252).
	other := "http://127.0.0.1:55555/callback"
	code = e.approve(clientID, other, "read admin")
	rec = e.token(tokenParams(code, clientID, other, oauthTestVerifier))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"scope":"read admin"`) {
		t.Fatalf("admin token: %d %s", rec.Code, rec.Body.String())
	}

	// JSON token requests are accepted too.
	code = e.approve(clientID, oauthTestRedirect, "")
	b, _ := json.Marshal(map[string]string{"grant_type": "authorization_code", "code": code, "client_id": clientID, "redirect_uri": oauthTestRedirect, "code_verifier": oauthTestVerifier})
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if rec := e.do(req); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"scope":"read"`) {
		t.Fatalf("JSON token: %d %s", rec.Code, rec.Body.String())
	}

	// Connecting the same assistant again gets a key of its own.
	code = e.approve(clientID, oauthTestRedirect, "read")
	if rec := e.token(tokenParams(code, clientID, oauthTestRedirect, oauthTestVerifier)); rec.Code != http.StatusOK {
		t.Fatalf("reconnect token: %d %s", rec.Code, rec.Body.String())
	}
	keys, _ = e.st.ListAPIKeys(ctx)
	names := map[string]bool{}
	for _, k := range keys {
		names[k.Name] = true
	}
	if !names["oauth:Test Assistant (2)"] || !names["oauth:Test Assistant (3)"] {
		t.Fatalf("reconnect key names: %v", names)
	}
}

func TestOAuthMCPPKCEWrongVerifierRejected(t *testing.T) {
	e := newOAuthEnv(t)
	clientID := e.registerClient("PKCE", oauthTestRedirect)
	code := e.approve(clientID, oauthTestRedirect, "read")

	rec := e.token(tokenParams(code, clientID, oauthTestRedirect, strings.Repeat("w", 50)))
	if rec.Code != http.StatusBadRequest || oauthErrCode(t, rec) != "invalid_grant" {
		t.Fatalf("wrong verifier: %d %s", rec.Code, rec.Body.String())
	}
	// The failed attempt burned the code.
	rec = e.token(tokenParams(code, clientID, oauthTestRedirect, oauthTestVerifier))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code usable after failed PKCE: %d %s", rec.Code, rec.Body.String())
	}
	// Malformed verifiers never reach the code.
	code = e.approve(clientID, oauthTestRedirect, "read")
	if rec := e.token(tokenParams(code, clientID, oauthTestRedirect, "short")); rec.Code != http.StatusBadRequest || oauthErrCode(t, rec) != "invalid_request" {
		t.Fatalf("short verifier: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.token(tokenParams(code, "dyc_someone_else", oauthTestRedirect, oauthTestVerifier)); rec.Code != http.StatusBadRequest || oauthErrCode(t, rec) != "invalid_grant" {
		t.Fatalf("other client_id: %d %s", rec.Code, rec.Body.String())
	}
	bad := tokenParams("x", clientID, oauthTestRedirect, oauthTestVerifier)
	bad.Set("grant_type", "password")
	if rec := e.token(bad); oauthErrCode(t, rec) != "unsupported_grant_type" {
		t.Fatalf("password grant: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.token(tokenParams("not-a-real-code", clientID, oauthTestRedirect, oauthTestVerifier)); oauthErrCode(t, rec) != "invalid_grant" {
		t.Fatalf("unknown code: %d %s", rec.Code, rec.Body.String())
	}
}

func TestOAuthMCPConcurrentRedemptionSingleUse(t *testing.T) {
	e := newOAuthEnv(t)
	clientID := e.registerClient("Racer", oauthTestRedirect)
	code := e.approve(clientID, oauthTestRedirect, "read")

	const n = 8
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = e.token(tokenParams(code, clientID, oauthTestRedirect, oauthTestVerifier)).Code
		}(i)
	}
	wg.Wait()
	// At most one redemption wins; the losers count as replays, which may
	// also revoke the winner's token (RFC 6749 §4.1.2), so zero is allowed.
	ok := 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusBadRequest:
		default:
			t.Fatalf("concurrent redemption status %d", c)
		}
	}
	if ok > 1 {
		t.Fatalf("concurrent redemptions: %v, more than one 200", codes)
	}

	// At the store, the atomic claim admits exactly one consumer.
	code, err := e.st.CreateOAuthCode(context.Background(), store.OAuthCode{ClientID: clientID, RedirectURI: oauthTestRedirect, CodeChallenge: "c", Actor: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	var won sync.Map
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := e.st.ConsumeOAuthCode(context.Background(), code); err == nil {
				won.Store(i, true)
			}
		}(i)
	}
	wg.Wait()
	winners := 0
	won.Range(func(_, _ any) bool { winners++; return true })
	if winners != 1 {
		t.Fatalf("store consume winners = %d, want 1", winners)
	}
}

func TestOAuthMCPRedirectURIMismatchRejected(t *testing.T) {
	e := newOAuthEnv(t)
	clientID := e.registerClient("Strict", oauthTestRedirect)

	for _, redirect := range []string{
		"https://evil.example/callback",
		"http://127.0.0.1:43210/other",
		"http://127.0.0.1:43210/callback?x=1",
		"http://localhost:43210/callback",
		"",
	} {
		rec := e.getAuthorize(authorizeParams(clientID, redirect, "read"), e.admin)
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Errorf("redirect %q: %d location=%q, want 400 without redirect", redirect, rec.Code, rec.Header().Get("Location"))
		}
		if strings.Contains(rec.Body.String(), `name="csrf"`) {
			t.Errorf("redirect %q: consent form rendered", redirect)
		}
	}
	// Unknown client: no redirect either, even to a plausible URI.
	rec := e.getAuthorize(authorizeParams("dyc_unknown", oauthTestRedirect, "read"), e.admin)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("unknown client: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Once client and redirect are verified, errors go back to the client.
	v := authorizeParams(clientID, oauthTestRedirect, "read")
	v.Set("code_challenge_method", "plain")
	rec = e.getAuthorize(v, e.admin)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || loc.Query().Get("error") != "invalid_request" || loc.Query().Get("state") != "xyz-state" {
		t.Fatalf("plain PKCE: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	v = authorizeParams(clientID, oauthTestRedirect, "read root")
	rec = e.getAuthorize(v, e.admin)
	loc, _ = url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || loc.Query().Get("error") != "invalid_scope" {
		t.Fatalf("bad scope: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	v = authorizeParams(clientID, oauthTestRedirect, "read")
	v.Set("code_challenge", "too-short")
	if rec := e.getAuthorize(v, e.admin); rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "error=invalid_request") {
		t.Fatalf("short challenge: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// A code bound to one redirect URI cannot be redeemed for another.
	code := e.approve(clientID, oauthTestRedirect, "read")
	rec = e.token(tokenParams(code, clientID, "http://127.0.0.1:43210/other", oauthTestVerifier))
	if rec.Code != http.StatusBadRequest || oauthErrCode(t, rec) != "invalid_grant" {
		t.Fatalf("token with other redirect: %d %s", rec.Code, rec.Body.String())
	}
}

func TestOAuthMCPConsentRequiresSignedInAdmin(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	clientID := e.registerClient("Viewer Test", oauthTestRedirect)
	params := authorizeParams(clientID, oauthTestRedirect, "read")

	// Not signed in: a sign-in prompt, no consent form, no redirect.
	rec := e.getAuthorize(params, nil)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("Location") != "" || strings.Contains(rec.Body.String(), `name="csrf"`) {
		t.Fatalf("anonymous: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Sign in") || !strings.Contains(rec.Body.String(), `href="/oauth/authorize?`) {
		t.Fatalf("anonymous page lacks sign-in/return links: %s", rec.Body.String())
	}

	// An admin API key is not a browser session.
	_, adminKey, err := e.auth.CreateAPIKey(ctx, "admin-key", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+adminKey)
	if rec := e.do(req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("API key consent: %d", rec.Code)
	}

	// A viewer session is refused.
	viewerTok, err := e.auth.IssueSession(ctx, "viewer@example.com", "viewer", "oidc")
	if err != nil {
		t.Fatal(err)
	}
	viewer := &http.Cookie{Name: auth.CookieName, Value: viewerTok}
	rec = e.getAuthorize(params, viewer)
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), `name="csrf"`) {
		t.Fatalf("viewer consent page: %d %s", rec.Code, rec.Body.String())
	}

	// Nor can a viewer post an approval with an admin's consent form.
	form, csrf := e.consent(params, e.admin)
	form.Set("decision", "approve")
	rec = e.postAuthorize(form, viewer, csrf)
	if rec.Code != http.StatusForbidden || rec.Header().Get("Location") != "" {
		t.Fatalf("viewer approve: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Deny goes back with access_denied.
	form, csrf = e.consent(params, e.admin)
	form.Set("decision", "deny")
	rec = e.postAuthorize(form, e.admin, csrf)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusFound || loc.Query().Get("error") != "access_denied" || loc.Query().Get("state") != "xyz-state" || loc.Query().Get("code") != "" {
		t.Fatalf("deny: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestOAuthMCPConsentCSRF(t *testing.T) {
	e := newOAuthEnv(t)
	clientID := e.registerClient("CSRF Test", oauthTestRedirect)
	params := authorizeParams(clientID, oauthTestRedirect, "admin")

	form, csrf := e.consent(params, e.admin)
	form.Set("decision", "approve")

	refused := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusForbidden || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d location=%q, want 403", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	noField := url.Values{}
	for k, v := range form {
		noField[k] = v
	}
	noField.Del("csrf")
	refused("missing csrf field", e.postAuthorize(noField, e.admin, csrf))
	refused("missing csrf cookie", e.postAuthorize(form, e.admin))

	wrong := url.Values{}
	for k, v := range form {
		wrong[k] = v
	}
	wrong.Set("csrf", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	refused("wrong csrf field", e.postAuthorize(wrong, e.admin, csrf))
	refused("forged csrf cookie", e.postAuthorize(form, e.admin, &http.Cookie{Name: "diskyard_oauth_csrf", Value: form.Get("csrf")}))

	// A nonce from another admin session does not carry over.
	otherTok, err := e.auth.IssueSession(context.Background(), "admin", "admin", "password")
	if err != nil {
		t.Fatal(err)
	}
	refused("other session", e.postAuthorize(form, &http.Cookie{Name: auth.CookieName, Value: otherTok}, csrf))

	// A cross-site form post is refused before it reaches the handler.
	req := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(e.admin)
	req.AddCookie(csrf)
	refused("cross-site post", e.do(req))

	// The genuine form still works.
	rec := e.postAuthorize(form, e.admin, csrf)
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "code=") {
		t.Fatalf("genuine approve: %d %s", rec.Code, rec.Body.String())
	}
	var cleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == "diskyard_oauth_csrf" && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Error("csrf cookie not cleared after use")
	}
}

func TestOAuthMCPConsentEscapesClientName(t *testing.T) {
	e := newOAuthEnv(t)
	evil := `<script>alert(1)</script>"><img src=x onerror=alert(2)>`
	clientID := e.registerClient(evil, oauthTestRedirect)

	rec := e.getAuthorize(authorizeParams(clientID, oauthTestRedirect, "read"), e.admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("consent: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "<script>alert") || strings.Contains(body, "<img src=x") {
		t.Fatalf("client name not escaped: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("escaped client name missing: %s", body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content type %q", ct)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "form-action 'self' http://127.0.0.1:43210") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("consent CSP: %q", csp)
	}
	// The sign-in prompt escapes it too.
	rec = e.getAuthorize(authorizeParams(clientID, oauthTestRedirect, "read"), nil)
	if strings.Contains(rec.Body.String(), "<script>alert") {
		t.Fatalf("sign-in page not escaped: %s", rec.Body.String())
	}
	// The minted key name carries the escaped-in-HTML name verbatim but bounded.
	code := e.approve(clientID, oauthTestRedirect, "read")
	if rec := e.token(tokenParams(code, clientID, oauthTestRedirect, oauthTestVerifier)); rec.Code != http.StatusOK {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	keys, _ := e.st.ListAPIKeys(context.Background())
	found := false
	for _, k := range keys {
		if strings.HasPrefix(k.Name, "oauth:<script>") && len(k.Name) <= 64 {
			found = true
		}
	}
	if !found {
		t.Fatalf("no bounded oauth key: %+v", keys)
	}
}

func TestOAuthMCPStoreCodeLifecycle(t *testing.T) {
	e := newOAuthEnv(t)
	ctx := context.Background()
	code, err := e.st.CreateOAuthCode(ctx, store.OAuthCode{ClientID: "c", RedirectURI: "https://x.example/cb", CodeChallenge: "ch", Scopes: []string{"read"}, Actor: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.st.ConsumeOAuthCode(ctx, code)
	if err != nil || got.ClientID != "c" || got.Actor != "admin" || len(got.Scopes) != 1 {
		t.Fatalf("consume: %+v %v", got, err)
	}
	if _, err := e.st.ConsumeOAuthCode(ctx, code); err != store.ErrOAuthCodeUsed {
		t.Fatalf("second consume: %v", err)
	}
	if _, err := e.st.ConsumeOAuthCode(ctx, "nope"); err != store.ErrNotFound {
		t.Fatalf("unknown consume: %v", err)
	}
	// A key bound after a replay is revoked at once.
	if err := e.st.BindOAuthCodeKey(ctx, code, "k1"); err != store.ErrOAuthCodeUsed {
		t.Fatalf("bind after replay: %v", err)
	}
}
