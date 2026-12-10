package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
)

const pub = "https://shares.example.com"

// oauthFixture is the usual fixture with a public address, so OAuth is on.
func oauthFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, true)
	f.srv.PublicURL = pub
	f.h = f.srv.Handler()
	return f
}

func pkce(seed string) (verifier, challenge string) {
	verifier = strings.Repeat(seed, 43/len(seed)+1)[:43]
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (f *fixture) form(path string, v url.Values, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

func (f *fixture) register(t *testing.T, body string) string {
	t.Helper()
	w := f.do("POST", "/oauth/register", body, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", w.Code, w.Body)
	}
	var out map[string]any
	decodeBody(t, w, &out)
	if out["token_endpoint_auth_method"] != "none" || out["client_secret"] != nil {
		t.Fatalf("registration %v", out)
	}
	return out["client_id"].(string)
}

const appRedirect = "http://127.0.0.1:43210/callback"

func authQuery(clientID, challenge string) url.Values {
	return url.Values{"client_id": {clientID}, "redirect_uri": {appRedirect}, "response_type": {"code"},
		"state": {"st&ate=1"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "resource": {pub + "/mcp"}}
}

// authorize starts an authorization and returns the pending request's id.
func (f *fixture) authorize(t *testing.T, q url.Values) string {
	t.Helper()
	w := f.do("GET", "/oauth/authorize?"+q.Encode(), "", "")
	loc := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(loc, "../#/authorize/") {
		t.Fatalf("authorize: %d %q %s", w.Code, loc, w.Body)
	}
	return strings.TrimPrefix(loc, "../#/authorize/")
}

// approve approves request id as role and returns the code from the
// redirect, after checking the state and issuer came back.
func (f *fixture) approve(t *testing.T, cookie, id, role string) string {
	t.Helper()
	w := f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"`+role+`"}`, cookie)
	if w.Code != 200 {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	var out struct{ Redirect string }
	decodeBody(t, w, &out)
	u, err := url.Parse(out.Redirect)
	if err != nil || u.Scheme+"://"+u.Host+u.Path != appRedirect {
		t.Fatalf("redirect %q", out.Redirect)
	}
	q := u.Query()
	if q.Get("state") != "st&ate=1" || q.Get("iss") != pub || q.Get("code") == "" {
		t.Fatalf("redirect %q", out.Redirect)
	}
	return q.Get("code")
}

type tokenReply struct {
	Access       string `json:"access_token"`
	Type         string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Refresh      string `json:"refresh_token"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorMessage string `json:"error_description"`
}

func (f *fixture) token(t *testing.T, v url.Values) (*httptest.ResponseRecorder, tokenReply) {
	t.Helper()
	w := f.form("/oauth/token", v)
	var r tokenReply
	decodeBody(t, w, &r)
	return w, r
}

func redeem(clientID, code, verifier string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {appRedirect},
		"client_id": {clientID}, "code_verifier": {verifier}, "resource": {pub + "/mcp"}}
}

// connect runs the whole flow for a new client and returns its tokens.
func (f *fixture) connect(t *testing.T, cookie, role string) (string, tokenReply) {
	t.Helper()
	cid := f.register(t, `{"client_name":"Test client","redirect_uris":["`+appRedirect+`"],"token_endpoint_auth_method":"none","application_type":"native"}`)
	verifier, challenge := pkce("v1")
	id := f.authorize(t, authQuery(cid, challenge))
	code := f.approve(t, cookie, id, role)
	w, tok := f.token(t, redeem(cid, code, verifier))
	if w.Code != 200 {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	return cid, tok
}

// The whole flow, as an MCP client sees it: the 401, discovery,
// registration, the person's approval, the code, calls to /mcp, refresh,
// reuse of an old refresh token, and revocation.
func TestOAuthWholeFlow(t *testing.T) {
	f := oauthFixture(t)
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	// 1. The 401 says where to look.
	w := f.do("POST", "/mcp", ping, "")
	wantError(t, w, http.StatusUnauthorized, "unauthorized")
	want := `Bearer realm="diskyard", resource_metadata="` + pub + `/.well-known/oauth-protected-resource/mcp"`
	if got := w.Header().Get("WWW-Authenticate"); got != want {
		t.Fatalf("WWW-Authenticate %q, want %q", got, want)
	}

	// 2. Discovery: the resource names the authorization server, which
	// names its endpoints.
	var prm map[string]any
	w = f.do("GET", "/.well-known/oauth-protected-resource/mcp", "", "")
	decodeBody(t, w, &prm)
	if prm["resource"] != pub+"/mcp" || fmt.Sprint(prm["authorization_servers"]) != "["+pub+"]" || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("protected resource metadata %v", prm)
	}
	var as map[string]any
	decodeBody(t, f.do("GET", "/.well-known/oauth-authorization-server", "", ""), &as)
	if as["issuer"] != pub || as["authorization_endpoint"] != pub+"/oauth/authorize" || as["token_endpoint"] != pub+"/oauth/token" ||
		as["registration_endpoint"] != pub+"/oauth/register" || fmt.Sprint(as["code_challenge_methods_supported"]) != "[S256]" ||
		as["client_id_metadata_document_supported"] != true || as["authorization_response_iss_parameter_supported"] != true {
		t.Fatalf("authorization server metadata %v", as)
	}

	// 3-5. Register, ask, and the person approves in the UI. Changes over MCP
	// are turned on here, because only then is "Look and change" a choice;
	// step 7 turns them off again.
	f.srv.App.Sys.Cfg.MCPAllowChanges = true
	cid := f.register(t, `{"client_name":"Claude Code","redirect_uris":["`+appRedirect+`"],"grant_types":["authorization_code","refresh_token"],"token_endpoint_auth_method":"none","unknown_field":1}`)
	verifier, challenge := pkce("abc")
	q := authQuery(cid, challenge)
	// A loopback redirect may use another port at each request.
	q.Set("redirect_uri", "http://127.0.0.1:50001/callback")
	id := f.authorize(t, q)
	cookie := f.login(t)
	var req map[string]any
	w = f.do("GET", "/api/oauth/requests/"+id, "", cookie)
	decodeBody(t, w, &req)
	client := req["client"].(map[string]any)
	if w.Code != 200 || req["id"] != id || client["name"] != "Claude Code" || client["redirectHost"] != "127.0.0.1:50001" ||
		client["redirectLocal"] != true || client["registeredAt"] == nil || fmt.Sprint(req["roles"]) != "[viewer admin]" ||
		req["resource"] != pub+"/mcp" || req["expiresAt"] != "2026-01-01T12:10:00Z" || client["idHost"] != "" {
		t.Fatalf("request %d %s", w.Code, w.Body)
	}
	w = f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"admin"}`, cookie)
	var appr struct{ Redirect string }
	decodeBody(t, w, &appr)
	u, _ := url.Parse(appr.Redirect)
	code := u.Query().Get("code")
	if w.Code != 200 || u.Host != "127.0.0.1:50001" || u.Query().Get("state") != "st&ate=1" || u.Query().Get("iss") != pub || code == "" {
		t.Fatalf("approve: %d %s", w.Code, w.Body)
	}
	// Answered once.
	wantError(t, f.do("GET", "/api/oauth/requests/"+id, "", cookie), http.StatusNotFound, "not_found")

	// 6. The code for tokens.
	v := redeem(cid, code, verifier)
	v.Set("redirect_uri", "http://127.0.0.1:50001/callback")
	w, tok := f.token(t, v)
	if w.Code != 200 || !strings.HasPrefix(tok.Access, "dya_") || !strings.HasPrefix(tok.Refresh, "dyr_") || tok.Type != "Bearer" ||
		tok.ExpiresIn != 3600 || tok.Scope != "admin" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	data, _ := os.ReadFile(f.srv.App.OAuthPath())
	if strings.Contains(string(data), tok.Access) || strings.Contains(string(data), tok.Refresh) || strings.Contains(string(data), code) {
		t.Fatal("a token is stored in the clear")
	}
	if fi, err := os.Stat(f.srv.App.OAuthPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("oauth.json mode: %v %v", fi, err)
	}

	// 7. The token works on /mcp, and its tools follow the config now rather
	// than the config at the moment of approval: turned off again, even an
	// admin token gets the read tools only.
	f.srv.App.Sys.Cfg.MCPAllowChanges = false
	names := toolNames(t, f, tok.Access)
	if !strings.Contains(names, `"name":"list_shares"`) || strings.Contains(names, `"name":"create_share"`) {
		t.Fatalf("tools %s", names)
	}
	f.srv.App.Sys.Cfg.MCPAllowChanges = true
	if names := toolNames(t, f, tok.Access); !strings.Contains(names, `"name":"create_share"`) {
		t.Fatalf("admin token with changes on: %s", names)
	}
	// ... and not on /api: it was approved for /mcp.
	w = f.do("GET", "/api/state", "", "", bearer(tok.Access)...)
	wantError(t, w, http.StatusUnauthorized, "unauthorized")
	if !strings.Contains(w.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("wrong resource: %q", w.Header().Get("WWW-Authenticate"))
	}

	// 8. The person sees the grant.
	var grants struct{ Grants []app.OAuthGrant }
	decodeBody(t, f.do("GET", "/api/oauth/grants", "", cookie), &grants)
	if len(grants.Grants) != 1 || grants.Grants[0].Client.Name != "Claude Code" || grants.Grants[0].Role != "admin" ||
		grants.Grants[0].ApprovedBy != "admin" || grants.Grants[0].Resource != pub+"/mcp" {
		t.Fatalf("grants %+v", grants)
	}
	gid := grants.Grants[0].ID

	// 9. An hour later the access token has expired; refresh.
	f.now = f.now.Add(time.Hour)
	w = f.do("POST", "/mcp", ping, "", bearer(tok.Access)...)
	wantError(t, w, http.StatusUnauthorized, "unauthorized")
	if !strings.Contains(w.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("expired: %q", w.Header().Get("WWW-Authenticate"))
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {cid}, "resource": {pub + "/mcp"}}
	w, tok2 := f.token(t, refresh)
	if w.Code != 200 || tok2.Access == tok.Access || tok2.Refresh == tok.Refresh {
		t.Fatalf("refresh: %d %s", w.Code, w.Body)
	}
	if w, r := f.rpc(t, tok2.Access, ping); w.Code != 200 || r.Error != nil {
		t.Fatalf("new token: %d %s", w.Code, w.Body)
	}

	// 10. The old refresh token again: someone has a copy, so the whole
	// grant goes, new tokens included.
	w, r := f.token(t, refresh)
	if w.Code != 400 || r.Error != "invalid_grant" {
		t.Fatalf("reuse: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/mcp", ping, "", bearer(tok2.Access)...), http.StatusUnauthorized, "unauthorized")
	refresh.Set("refresh_token", tok2.Refresh)
	if w, r := f.token(t, refresh); w.Code != 400 || r.Error != "invalid_grant" {
		t.Fatalf("refresh after reuse: %d %s", w.Code, w.Body)
	}
	decodeBody(t, f.do("GET", "/api/oauth/grants", "", cookie), &grants)
	if len(grants.Grants) != 0 {
		t.Fatalf("grant survived reuse: %+v", grants)
	}

	// 11. Connect again and revoke from the UI.
	_, tok3 := f.connect(t, cookie, "viewer")
	decodeBody(t, f.do("GET", "/api/oauth/grants", "", cookie), &grants)
	if w, r := f.rpc(t, tok3.Access, ping); w.Code != 200 || r.Error != nil || len(grants.Grants) != 1 {
		t.Fatalf("third token: %d %s", w.Code, w.Body)
	}
	if names := toolNames(t, f, tok3.Access); strings.Contains(names, `"name":"create_share"`) {
		t.Fatalf("viewer token offered changes: %s", names)
	}
	if w := f.do("DELETE", "/api/oauth/grants/"+grants.Grants[0].ID, "", cookie); w.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/mcp", ping, "", bearer(tok3.Access)...), http.StatusUnauthorized, "unauthorized")

	// The audit log has the approvals, the reuse and the revocation, and the
	// calls name the app and the person who approved it.
	var got []string
	for _, e := range auditOf(t, f, cookie) {
		if strings.HasPrefix(e.Action, "oauth.") {
			got = append(got, e.Actor+" | "+e.Action+" | "+e.Target+" | "+e.Outcome)
		}
	}
	wantAudit := []string{
		"admin | oauth.revoke | Test client (viewer) | ok",
		"admin | oauth.approve | Test client (viewer) | ok",
		"oauth:Claude Code (" + gid + ") for admin | oauth.reuse | Claude Code (admin) | revoked",
		"admin | oauth.approve | Claude Code (admin) | ok",
	}
	if strings.Join(got, "\n") != strings.Join(wantAudit, "\n") {
		t.Fatalf("audit:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantAudit, "\n"))
	}
}

// A code works once; presenting it again revokes what the first use made.
func TestOAuthCodeReuseRevokes(t *testing.T) {
	f := oauthFixture(t)
	cookie := f.login(t)
	cid := f.register(t, `{"client_name":"Twice","redirect_uris":["`+appRedirect+`"]}`)
	verifier, challenge := pkce("q")
	code := f.approve(t, cookie, f.authorize(t, authQuery(cid, challenge)), "viewer")
	w, tok := f.token(t, redeem(cid, code, verifier))
	if w.Code != 200 {
		t.Fatalf("first: %d %s", w.Code, w.Body)
	}
	if w, r := f.token(t, redeem(cid, code, verifier)); w.Code != 400 || r.Error != "invalid_grant" {
		t.Fatalf("second: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "", bearer(tok.Access)...), http.StatusUnauthorized, "unauthorized")
}

// With no public address, or in the demo, OAuth does not exist.
func TestOAuthOff(t *testing.T) {
	for _, demo := range []bool{false, true} {
		f := newFixture(t, true)
		if demo {
			f.srv.Demo = true
			f.srv.PublicURL = pub
			f.h = f.srv.Handler()
		}
		for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource/mcp", "/oauth/authorize?client_id=x"} {
			if w := f.do("GET", p, "", ""); w.Code != http.StatusNotFound {
				t.Errorf("demo %v GET %s: %d", demo, p, w.Code)
			}
		}
		if w := f.do("POST", "/oauth/register", `{}`, ""); w.Code != http.StatusNotFound {
			t.Errorf("demo %v register: %d", demo, w.Code)
		}
		cookie := f.forceSession(t)
		wantError(t, f.do("GET", "/api/oauth/grants", "", cookie), http.StatusNotFound, "not_found")
		var sess map[string]any
		decodeBody(t, f.do("GET", "/api/session", "", cookie), &sess)
		if sess["features"].(map[string]any)["oauth"] != false {
			t.Errorf("demo %v: features.oauth", demo)
		}
		// No resource_metadata to point at.
		if w := f.do("POST", "/mcp", `{}`, ""); strings.Contains(w.Header().Get("WWW-Authenticate"), "resource_metadata") {
			t.Errorf("demo %v: %q", demo, w.Header().Get("WWW-Authenticate"))
		}
	}
	f := oauthFixture(t)
	var sess map[string]any
	decodeBody(t, f.do("GET", "/api/session", "", ""), &sess)
	if sess["features"].(map[string]any)["oauth"] != true {
		t.Error("features.oauth is off with a public address")
	}
}

func TestOAuthRegisterRefusals(t *testing.T) {
	f := oauthFixture(t)
	tests := []struct{ body, ctype, code string }{
		{`{"redirect_uris":["` + appRedirect + `"]}`, "text/plain", "invalid_client_metadata"},
		{`{"redirect_uris":"` + appRedirect + `"}`, "application/json", "invalid_client_metadata"},
		{`{"redirect_uris":["` + appRedirect + `"]} {}`, "application/json", "invalid_client_metadata"},
		{`{"redirect_uris":[]}`, "application/json", "invalid_redirect_uri"},
		{`{}`, "application/json", "invalid_redirect_uri"},
		{`{"redirect_uris":["http://example.com/cb"]}`, "application/json", "invalid_redirect_uri"},
		{`{"redirect_uris":["com.example.app:/cb"]}`, "application/json", "invalid_redirect_uri"},
		{`{"redirect_uris":["https://example.com/cb#x"]}`, "application/json", "invalid_redirect_uri"},
		{`{"redirect_uris":["https://user:pw@example.com/cb"]}`, "application/json", "invalid_redirect_uri"},
		{`{"redirect_uris":["https://example.com/a b"]}`, "application/json", "invalid_redirect_uri"},
		{`{"redirect_uris":["javascript:alert(1)"]}`, "application/json", "invalid_redirect_uri"},
		{`{"redirect_uris":["` + strings.Repeat(`https://example.com/x","`, 10) + `https://example.com/y"]}`, "application/json", "invalid_redirect_uri"},
		{`{"redirect_uris":["` + appRedirect + `"],"grant_types":["client_credentials"]}`, "application/json", "invalid_client_metadata"},
		{`{"redirect_uris":["` + appRedirect + `"],"response_types":["token"]}`, "application/json", "invalid_client_metadata"},
		{`{"redirect_uris":["` + appRedirect + `"],"application_type":"daemon"}`, "application/json", "invalid_client_metadata"},
		{`{"redirect_uris":["` + appRedirect + `"],"client_name":"Evil‮edoC"}`, "application/json", "invalid_client_metadata"},
		{`{"redirect_uris":["` + appRedirect + `"],"client_name":"` + strings.Repeat("a", 101) + `"}`, "application/json", "invalid_client_metadata"},
		{`{"redirect_uris":["` + appRedirect + `"],"client_uri":"ftp://example.com/"}`, "application/json", "invalid_client_metadata"},
	}
	for i, tt := range tests {
		f.now = f.now.Add(time.Minute) // past the rate limit
		req := httptest.NewRequest("POST", "/oauth/register", strings.NewReader(tt.body))
		req.Header.Set("Content-Type", tt.ctype)
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, req)
		var r tokenReply
		decodeBody(t, w, &r)
		if w.Code != 400 || r.Error != tt.code || r.ErrorMessage == "" {
			t.Errorf("%d %s: %d %s", i, tt.body, w.Code, w.Body)
		}
	}
	// Too large.
	f.now = f.now.Add(time.Minute)
	if w := f.do("POST", "/oauth/register", `{"client_name":"`+strings.Repeat("a", 17<<10)+`"}`, ""); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: %d", w.Code)
	}
	// A secret-based method is replaced with none; the response says so.
	f.now = f.now.Add(time.Minute)
	f.register(t, `{"redirect_uris":["https://app.example.com/cb"],"token_endpoint_auth_method":"client_secret_basic"}`)
	// Ten a minute, then 429 for the rest of it.
	f.now = f.now.Add(time.Minute)
	for i := 0; i < registerPerMinute; i++ {
		f.register(t, `{"redirect_uris":["`+appRedirect+`"]}`)
	}
	w := f.do("POST", "/oauth/register", `{"redirect_uris":["`+appRedirect+`"]}`, "")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limit: %d %s", w.Code, w.Body)
	}
	// Called from a browser on another site, it is not refused as
	// cross-origin (no cookie is involved), and CORS lets it read the reply.
	f.now = f.now.Add(time.Minute)
	w = f.do("POST", "/oauth/register", `{"redirect_uris":["`+appRedirect+`"]}`, "", "Origin", "https://app.example.net", "Sec-Fetch-Site", "cross-site")
	if w.Code != http.StatusCreated || w.Header().Get("Access-Control-Allow-Origin") != "*" || w.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("cross-origin register: %d %v", w.Code, w.Header())
	}
	if w := f.do("OPTIONS", "/oauth/token", "", "", "Origin", "https://app.example.net"); w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight: %d", w.Code)
	}
}

func TestOAuthAuthorizeRefusals(t *testing.T) {
	f := oauthFixture(t)
	cookie := f.login(t)
	cid := f.register(t, `{"client_name":"Refused","redirect_uris":["`+appRedirect+`","https://app.example.com/cb?x=1"]}`)
	_, challenge := pkce("r")

	// Refusals before the redirect URI is trusted are shown in the UI.
	shown := []struct {
		name string
		edit func(url.Values)
		msg  string
	}{
		{"no client", func(q url.Values) { q.Del("client_id") }, "no client_id"},
		{"unknown client", func(q url.Values) { q.Set("client_id", strings.Repeat("a", 24)) }, "isn't registered"},
		{"unregistered redirect", func(q url.Values) { q.Set("redirect_uri", "https://evil.example.com/cb") }, "didn't register"},
		{"other loopback path", func(q url.Values) { q.Set("redirect_uri", "http://127.0.0.1:43210/other") }, "didn't register"},
		{"loopback to https", func(q url.Values) { q.Set("redirect_uri", "https://127.0.0.1:43210/callback") }, "didn't register"},
		{"query differs", func(q url.Values) { q.Set("redirect_uri", "https://app.example.com/cb?x=2") }, "didn't register"},
		{"no redirect with two registered", func(q url.Values) { q.Del("redirect_uri") }, "no redirect_uri"},
		{"repeated", func(q url.Values) { q.Add("state", "again") }, "more than once"},
		{"bad metadata URL", func(q url.Values) { q.Set("client_id", "https://example.com:8443/client.json") }, "can be fetched"},
	}
	for _, tt := range shown {
		q := authQuery(cid, challenge)
		tt.edit(q)
		id := f.authorize(t, q)
		w := f.do("GET", "/api/oauth/requests/"+id, "", cookie)
		wantError(t, w, http.StatusUnprocessableEntity, "invalid")
		if !strings.Contains(w.Body.String(), tt.msg) {
			t.Errorf("%s: %s", tt.name, w.Body)
		}
		wantError(t, f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"viewer"}`, cookie), http.StatusUnprocessableEntity, "invalid")
	}

	// Refusals from a client whose redirect URI is known are shown in the
	// UI as well: nothing goes to the redirect URI before a person answers,
	// so the endpoint cannot bounce a browser to the client's address.
	shownToo := []struct {
		name string
		edit func(url.Values)
		msg  string
	}{
		{"implicit", func(q url.Values) { q.Set("response_type", "token") }, "Only response_type=code"},
		{"no response type", func(q url.Values) { q.Del("response_type") }, "Only response_type=code"},
		{"no PKCE", func(q url.Values) { q.Del("code_challenge"); q.Del("code_challenge_method") }, "didn't use PKCE"},
		{"plain PKCE", func(q url.Values) { q.Set("code_challenge_method", "plain") }, "isn't S256"},
		{"no method", func(q url.Values) { q.Del("code_challenge_method") }, "isn't S256"},
		{"short challenge", func(q url.Values) { q.Set("code_challenge", "abc") }, "code_challenge"},
		{"other resource", func(q url.Values) { q.Set("resource", "https://other.example.com/mcp") }, "wrong resource"},
		{"resource with fragment", func(q url.Values) { q.Set("resource", pub+"/mcp#x") }, "wrong resource"},
		{"bad scope", func(q url.Values) { q.Set("scope", "a\"b") }, "scope"},
		{"long state", func(q url.Values) { q.Set("state", strings.Repeat("s", maxState+1)) }, "longer than 4096"},
	}
	for _, tt := range shownToo {
		q := authQuery(cid, challenge)
		tt.edit(q)
		w := f.do("GET", "/oauth/authorize?"+q.Encode(), "", "")
		loc := w.Header().Get("Location")
		if w.Code != http.StatusFound || !strings.HasPrefix(loc, "../#/authorize/") || strings.Contains(loc, "127.0.0.1") {
			t.Errorf("%s: %d %q", tt.name, w.Code, loc)
			continue
		}
		w = f.do("GET", "/api/oauth/requests/"+strings.TrimPrefix(loc, "../#/authorize/"), "", cookie)
		wantError(t, w, http.StatusUnprocessableEntity, "invalid")
		if !strings.Contains(w.Body.String(), tt.msg) {
			t.Errorf("%s: %s", tt.name, w.Body)
		}
	}
	// The resource may be spelled differently, and may be left out (then
	// it is the MCP endpoint).
	for _, res := range []string{"https://SHARES.example.com:443/mcp/", "", pub + "/api"} {
		q := authQuery(cid, challenge)
		q.Set("resource", res)
		f.authorize(t, q)
	}
	// The registered redirect's own query is kept beside the code.
	q := authQuery(cid, challenge)
	q.Set("redirect_uri", "https://app.example.com/cb?x=1")
	id := f.authorize(t, q)
	w := f.do("POST", "/api/oauth/requests/"+id+"/deny", "", cookie)
	var out struct{ Redirect string }
	decodeBody(t, w, &out)
	u, _ := url.Parse(out.Redirect)
	if w.Code != 200 || u.Host != "app.example.com" || u.Query().Get("x") != "1" || u.Query().Get("error") != "access_denied" ||
		u.Query().Get("state") != "st&ate=1" || u.Query().Get("iss") != pub {
		t.Fatalf("deny: %d %s", w.Code, w.Body)
	}
	if w := f.do("POST", "/oauth/authorize?"+authQuery(cid, challenge).Encode(), "", ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST authorize: %d", w.Code)
	}
}

func TestOAuthRequestRefusals(t *testing.T) {
	f := oauthFixture(t)
	admin := f.login(t)
	viewer, err := f.srv.newSession("sub:v1 <v@example.com>", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	cid := f.register(t, `{"client_name":"Asker","redirect_uris":["`+appRedirect+`"]}`)
	_, challenge := pkce("s")

	wantError(t, f.do("GET", "/api/oauth/requests/nosuchrequestxx", "", admin), http.StatusNotFound, "not_found")
	wantError(t, f.do("GET", "/api/oauth/requests/x", "", ""), http.StatusUnauthorized, "unauthorized")

	// A viewer may grant viewer only.
	id := f.authorize(t, authQuery(cid, challenge))
	var req map[string]any
	decodeBody(t, f.do("GET", "/api/oauth/requests/"+id, "", viewer), &req)
	if fmt.Sprint(req["roles"]) != "[viewer]" {
		t.Fatalf("viewer roles %v", req)
	}
	wantError(t, f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"admin"}`, viewer), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"monitor"}`, viewer), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"viewer","x":1}`, viewer), http.StatusUnprocessableEntity, "invalid")
	// Bound to the session that opened it.
	wantError(t, f.do("GET", "/api/oauth/requests/"+id, "", admin), http.StatusNotFound, "not_found")
	wantError(t, f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"viewer"}`, admin), http.StatusNotFound, "not_found")
	// Changing routes need the same-origin check like every other.
	wantError(t, f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"viewer"}`, viewer, "Origin", "https://evil.example.com", "Sec-Fetch-Site", "cross-site"), http.StatusForbidden, "forbidden")
	f.approve(t, viewer, id, "viewer")
	wantError(t, f.do("POST", "/api/oauth/requests/"+id+"/deny", "", viewer), http.StatusNotFound, "not_found")

	// Ten minutes and it is gone.
	id = f.authorize(t, authQuery(cid, challenge))
	f.now = f.now.Add(authRequestTTL)
	wantError(t, f.do("GET", "/api/oauth/requests/"+id, "", admin), http.StatusNotFound, "not_found")

	// Never with a key or a token, whatever its role.
	key := f.newKey(t, "robot", app.KeyRoleAdmin)
	f.now = f.now.Add(time.Minute)
	id = f.authorize(t, authQuery(cid, challenge))
	for _, p := range []string{"GET /api/oauth/requests/" + id, "POST /api/oauth/requests/" + id + "/approve", "GET /api/oauth/grants", "DELETE /api/oauth/grants/abcdefgh"} {
		m, path, _ := strings.Cut(p, " ")
		w := f.do(m, path, `{"role":"viewer"}`, admin, bearer(key)...)
		wantError(t, w, http.StatusForbidden, "forbidden")
	}
}

// While changes over MCP are off, an app pointed at /mcp can only look: the
// request says so instead of offering the person a choice.
func TestOAuthApprovalWithoutMCPChanges(t *testing.T) {
	f := oauthFixture(t)
	admin := f.login(t)
	cid := f.register(t, `{"client_name":"Quiet","redirect_uris":["`+appRedirect+`"]}`)
	_, challenge := pkce("s")

	ask := func(resource string) map[string]any {
		q := authQuery(cid, challenge)
		if resource != "" {
			q.Set("resource", resource)
		}
		var req map[string]any
		decodeBody(t, f.do("GET", "/api/oauth/requests/"+f.authorize(t, q), "", admin), &req)
		return req
	}
	if req := ask(""); fmt.Sprint(req["roles"]) != "[viewer]" || req["changesOff"] != true {
		t.Fatalf("MCP with changes off: %v", req)
	}
	// The HTTP API has routes of its own to change, so the choice stays
	// there; and with changes on, an MCP request is an ordinary one.
	f.srv.App.Sys.Cfg.MCPAllowChanges = true
	for _, r := range []string{"", pub + "/api"} {
		if req := ask(r); fmt.Sprint(req["roles"]) != "[viewer admin]" || req["changesOff"] != nil {
			t.Fatalf("roles for %q: %v", r, req)
		}
	}
}

// The same request answered: "admin" is refused while changes over MCP are
// off, and the request is left there to be answered as a viewer.
func TestOAuthApproveAdminWithoutMCPChanges(t *testing.T) {
	f := oauthFixture(t)
	admin := f.login(t)
	cid := f.register(t, `{"client_name":"Quiet","redirect_uris":["`+appRedirect+`"]}`)
	_, challenge := pkce("s")

	id := f.authorize(t, authQuery(cid, challenge))
	w := f.do("POST", "/api/oauth/requests/"+id+"/approve", `{"role":"admin"}`, admin)
	wantError(t, w, http.StatusUnprocessableEntity, "invalid")
	if !strings.Contains(w.Body.String(), "Changes over MCP are turned off") {
		t.Fatalf("sentence: %s", w.Body)
	}
	// A refusal is not an answer: the person can still connect the app as a
	// viewer, and with changes on again "admin" is accepted.
	f.approve(t, admin, id, "viewer")
	f.srv.App.Sys.Cfg.MCPAllowChanges = true
	f.approve(t, admin, f.authorize(t, authQuery(cid, challenge)), "admin")
}

// What a token may do: its role, its resource, and never manage keys or
// grants.
func TestOAuthTokenLimits(t *testing.T) {
	f := oauthFixture(t)
	admin := f.login(t)
	viewer, _ := f.srv.newSession("sub:v1 <v@example.com>", RoleViewer)

	// A viewer's token for the HTTP API.
	cid := f.register(t, `{"client_name":"Script","redirect_uris":["`+appRedirect+`"]}`)
	verifier, challenge := pkce("t")
	q := authQuery(cid, challenge)
	q.Set("resource", pub+"/api")
	code := f.approve(t, viewer, f.authorize(t, q), "viewer")
	v := redeem(cid, code, verifier)
	v.Set("resource", pub+"/api")
	w, tok := f.token(t, v)
	if w.Code != 200 {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	if w := f.do("GET", "/api/state", "", "", bearer(tok.Access)...); w.Code != 200 {
		t.Fatalf("read: %d %s", w.Code, w.Body)
	}
	w = f.do("POST", "/api/apply", `{"revision":0}`, "", bearer(tok.Access)...)
	wantError(t, w, http.StatusForbidden, "forbidden")
	if !strings.Contains(w.Body.String(), "This app is read-only") {
		t.Errorf("%s", w.Body)
	}
	for _, p := range []string{"GET /api/keys", "GET /api/oauth/grants"} {
		m, path, _ := strings.Cut(p, " ")
		wantError(t, f.do(m, path, "", "", bearer(tok.Access)...), http.StatusForbidden, "forbidden")
	}
	// Not on /mcp: approved for the API.
	wantError(t, f.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "", bearer(tok.Access)...), http.StatusUnauthorized, "unauthorized")
	var sess map[string]any
	decodeBody(t, f.do("GET", "/api/session", "", "", bearer(tok.Access)...), &sess)
	if sess["authenticated"] != true || sess["role"] != "viewer" {
		t.Fatalf("session %v", sess)
	}

	// An admin's token for the API can change shares; the audit actor names
	// the app and the person. (Over MCP an admin may only be asked for while
	// changes there are on.)
	f.srv.App.Sys.Cfg.MCPAllowChanges = true
	_, atok := f.connect(t, admin, "admin")
	if w := f.do("POST", "/api/apply", `{"revision":0}`, "", bearer(atok.Access)...); w.Code != http.StatusUnauthorized {
		t.Fatalf("an /mcp token on /api: %d", w.Code)
	}

	// The viewer sees and revokes only their own grant; the admin sees all.
	var grants struct{ Grants []app.OAuthGrant }
	decodeBody(t, f.do("GET", "/api/oauth/grants", "", viewer), &grants)
	if len(grants.Grants) != 1 || grants.Grants[0].ApprovedBy != "sub:v1 <v@example.com>" {
		t.Fatalf("viewer's grants %+v", grants)
	}
	mine := grants.Grants[0].ID
	decodeBody(t, f.do("GET", "/api/oauth/grants", "", admin), &grants)
	if len(grants.Grants) != 2 {
		t.Fatalf("admin's grants %+v", grants)
	}
	other := grants.Grants[0].ID
	if other == mine {
		other = grants.Grants[1].ID
	}
	wantError(t, f.do("DELETE", "/api/oauth/grants/"+other, "", viewer), http.StatusNotFound, "not_found")
	if w := f.do("DELETE", "/api/oauth/grants/"+mine, "", viewer); w.Code != http.StatusNoContent {
		t.Fatalf("viewer revokes own: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("DELETE", "/api/oauth/grants/"+mine, "", admin), http.StatusNotFound, "not_found")
	// Revoked from the command line (the app, as "diskyard oauth revoke"
	// does): the running server refuses the token at once.
	actx := app.WithActor(context.Background(), app.Actor{Name: "root", Via: "cli"})
	if err := f.srv.App.RevokeOAuthGrant(actx, other, "", true, f.now); err != nil {
		t.Fatal(err)
	}
	wantError(t, f.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "", bearer(atok.Access)...), http.StatusUnauthorized, "unauthorized")
}

func TestOAuthTokenRefusals(t *testing.T) {
	f := oauthFixture(t)
	cookie := f.login(t)
	cid := f.register(t, `{"client_name":"Token","redirect_uris":["`+appRedirect+`"]}`)
	other := f.register(t, `{"client_name":"Other","redirect_uris":["`+appRedirect+`"]}`)
	verifier, challenge := pkce("u")
	fresh := func() string { return f.approve(t, cookie, f.authorize(t, authQuery(cid, challenge)), "viewer") }

	tests := []struct {
		name   string
		edit   func(url.Values)
		status int
		code   string
	}{
		{"unknown code", func(v url.Values) { v.Set("code", "nope") }, 400, "invalid_grant"},
		{"other client", func(v url.Values) { v.Set("client_id", other) }, 400, "invalid_grant"},
		{"no client", func(v url.Values) { v.Del("client_id") }, 401, "invalid_client"},
		{"secret", func(v url.Values) { v.Set("client_secret", "x") }, 401, "invalid_client"},
		{"other redirect", func(v url.Values) { v.Set("redirect_uri", "http://127.0.0.1:43210/other") }, 400, "invalid_grant"},
		{"no redirect", func(v url.Values) { v.Del("redirect_uri") }, 400, "invalid_grant"},
		{"wrong verifier", func(v url.Values) { v.Set("code_verifier", strings.Repeat("x", 43)) }, 400, "invalid_grant"},
		{"short verifier", func(v url.Values) { v.Set("code_verifier", "short") }, 400, "invalid_grant"},
		{"no verifier", func(v url.Values) { v.Del("code_verifier") }, 400, "invalid_grant"},
		{"other resource", func(v url.Values) { v.Set("resource", pub+"/api") }, 400, "invalid_target"},
		{"grant type", func(v url.Values) { v.Set("grant_type", "password") }, 400, "unsupported_grant_type"},
		{"repeated", func(v url.Values) { v.Add("code", "again") }, 400, "invalid_request"},
	}
	for _, tt := range tests {
		f.now = f.now.Add(2 * time.Minute) // past the failure lockout, and the last code's life
		v := redeem(cid, fresh(), verifier)
		tt.edit(v)
		w, r := f.token(t, v)
		if w.Code != tt.status || r.Error != tt.code || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s", tt.name, w.Code, w.Body)
		}
	}
	// An expired code.
	f.now = f.now.Add(2 * time.Minute)
	code := fresh()
	f.now = f.now.Add(authCodeTTL)
	if w, r := f.token(t, redeem(cid, code, verifier)); w.Code != 400 || r.Error != "invalid_grant" {
		t.Errorf("expired code: %d %s", w.Code, w.Body)
	}
	// Basic authentication is a secret: refused.
	f.now = f.now.Add(2 * time.Minute)
	w := f.form("/oauth/token", redeem(cid, fresh(), verifier), "Authorization", "Basic eDp5")
	if w.Code != 401 || !strings.Contains(w.Body.String(), "invalid_client") {
		t.Errorf("basic: %d %s", w.Code, w.Body)
	}
	// JSON is not the token request's encoding.
	if w := f.do("POST", "/oauth/token", `{"grant_type":"refresh_token"}`, ""); w.Code != 400 {
		t.Errorf("JSON body: %d", w.Code)
	}
	// A refresh token from another client, or not a refresh token at all.
	f.now = f.now.Add(2 * time.Minute)
	w, tok := f.token(t, redeem(cid, fresh(), verifier))
	if w.Code != 200 {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	for _, v := range []url.Values{
		{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {other}},
		{"grant_type": {"refresh_token"}, "refresh_token": {tok.Access}, "client_id": {cid}},
		{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {cid}, "resource": {pub + "/api"}},
	} {
		f.now = f.now.Add(2 * time.Minute)
		if w, r := f.token(t, v); w.Code != 400 || (r.Error != "invalid_grant" && r.Error != "invalid_target") {
			t.Errorf("refresh %v: %d %s", v, w.Code, w.Body)
		}
	}
	// The original still refreshes: none of those used it up.
	if w, _ := f.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {cid}}); w.Code != 200 {
		t.Errorf("refresh: %d %s", w.Code, w.Body)
	}
	// Five refusals in a minute lock out refusals (429) for a minute; a good
	// request still works.
	f.now = f.now.Add(2 * time.Minute)
	good := redeem(cid, fresh(), verifier)
	bad := url.Values{"grant_type": {"authorization_code"}, "code": {"nope"}, "client_id": {cid}}
	for i := 0; i < maxFailures; i++ {
		if w, _ := f.token(t, bad); w.Code != 400 {
			t.Fatalf("failure %d: %d", i, w.Code)
		}
	}
	if w, _ := f.token(t, bad); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("lockout: %d", w.Code)
	}
	if w, _ := f.token(t, good); w.Code != 200 {
		t.Fatalf("good request during lockout: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(f.logs.String(), "oauth token from") || strings.Contains(f.logs.String(), tok.Refresh) || strings.Contains(f.logs.String(), tok.Access) {
		t.Errorf("log:\n%s", f.logs)
	}
}

// A client whose client_id is the URL of its metadata document.
func TestOAuthClientMetadataDocument(t *testing.T) {
	doc := `{"client_id":"https://example.com/client.json","client_name":"Metadata app","client_uri":"https://example.com/","redirect_uris":["` + appRedirect + `"],"token_endpoint_auth_method":"none"}`
	served := doc
	ctype := "application/json"
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/client.json":
			w.Header().Set("Content-Type", ctype)
			fmt.Fprint(w, served)
		case "/moved.json":
			http.Redirect(w, r, "/client.json", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	client := ts.Client()
	tr := client.Transport.(*http.Transport).Clone()
	// Every host name reaches the test server, whose certificate names
	// example.com. The real client's fence is tested below.
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
	}
	client.Transport = tr
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	f := oauthFixture(t)
	f.srv.MetadataClient = client
	cookie := f.login(t)
	cid := "https://example.com/client.json"
	verifier, challenge := pkce("m")
	id := f.authorize(t, authQuery(cid, challenge))
	var req map[string]any
	decodeBody(t, f.do("GET", "/api/oauth/requests/"+id, "", cookie), &req)
	c := req["client"].(map[string]any)
	if c["name"] != "Metadata app" || c["metadata"] != true || c["registeredAt"] != nil || c["id"] != cid || c["idHost"] != "example.com" {
		t.Fatalf("request %v", req)
	}
	code := f.approve(t, cookie, id, "viewer")
	w, tok := f.token(t, redeem(cid, code, verifier))
	if w.Code != 200 {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	var grants struct{ Grants []app.OAuthGrant }
	decodeBody(t, f.do("GET", "/api/oauth/grants", "", cookie), &grants)
	if len(grants.Grants) != 1 || grants.Grants[0].Client.Name != "Metadata app" {
		t.Fatalf("grants %+v", grants)
	}
	if w, _ := f.token(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {cid}}); w.Code != 200 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body)
	}

	bad := []struct{ name, doc, ctype, path, msg string }{
		{"names another id", strings.Replace(doc, `"client_id":"https://example.com/client.json"`, `"client_id":"https://example.com/other.json"`, 1), "application/json", "/client.json", "a client id other than"},
		{"wants a secret", strings.Replace(doc, `"none"`, `"client_secret_basic"`, 1), "application/json", "/client.json", "Only public clients are supported"},
		{"bad redirect", strings.Replace(doc, appRedirect, "http://example.com/cb", 1), "application/json", "/client.json", "isn't acceptable"},
		{"no name", strings.Replace(doc, `"client_name":"Metadata app",`, "", 1), "application/json", "/client.json", "isn't acceptable"},
		{"too large", strings.Replace(doc, `"Metadata app"`, `"Metadata app","pad":"`+strings.Repeat("x", 6000)+`"`, 1), "application/json", "/client.json", "larger than 5 KiB"},
		{"not JSON", doc, "text/html", "/client.json", "Couldn't load the app's description"},
		{"redirected", doc, "application/json", "/moved.json", "Couldn't load the app's description"},
		{"missing", doc, "application/json", "/gone.json", "Couldn't load the app's description"},
	}
	for _, tt := range bad {
		f.now = f.now.Add(time.Minute) // past the fetch limit
		served, ctype = tt.doc, tt.ctype
		id := strings.Replace(cid, "/client.json", tt.path, 1)
		served = strings.ReplaceAll(served, "https://example.com/client.json", id)
		if tt.name == "names another id" {
			served = tt.doc
		}
		rid := f.authorize(t, authQuery(id, challenge))
		w := f.do("GET", "/api/oauth/requests/"+rid, "", cookie)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), tt.msg) {
			t.Errorf("%s: %d %s", tt.name, w.Code, w.Body)
		}
	}
	// Ten fetches a minute.
	served, ctype = doc, "application/json"
	f.now = f.now.Add(time.Minute)
	for i := 0; i < fetchPerMinute; i++ {
		f.authorize(t, authQuery(cid, challenge))
	}
	rid := f.authorize(t, authQuery(cid, challenge))
	if w := f.do("GET", "/api/oauth/requests/"+rid, "", cookie); !strings.Contains(w.Body.String(), "Too many apps are connecting from this address") {
		t.Errorf("fetch limit: %s", w.Body)
	}
	// The limit is per address: another caller still connects.
	w = f.doFrom("198.51.100.7:4000", "GET", "/oauth/authorize?"+authQuery(cid, challenge).Encode())
	rid = strings.TrimPrefix(w.Header().Get("Location"), "../#/authorize/")
	if w := f.do("GET", "/api/oauth/requests/"+rid, "", cookie); w.Code != 200 || !strings.Contains(w.Body.String(), "Metadata app") {
		t.Errorf("another address: %d %s", w.Code, w.Body)
	}
}

// The fence around fetching a client's metadata document: only public
// unicast addresses on port 443, decided on the address actually dialled.
func TestMetadataFetchFence(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.100.1.1", "0.0.0.0",
		"::1", "fe80::1", "fd00::1", "::ffff:192.168.1.1", "::ffff:127.0.0.1", "64:ff9b::a00:1", "2002:c0a8:101::1", "224.0.0.1",
		"192.0.2.1", "198.18.0.1", "255.255.255.255", "::", "::c0a8:101", "::a00:1", "::8.8.8.8"} {
		if publicAddress(netip.MustParseAddr(a)) {
			t.Errorf("%s counts as public", a)
		}
		if dialPublicOnly("tcp", net.JoinHostPort(a, "443"), nil) == nil {
			t.Errorf("dial to %s allowed", a)
		}
	}
	for _, a := range []string{"93.184.215.14", "2606:2800:21f:cb07:6820:80da:af6b:8b2c", "1.1.1.1"} {
		if !publicAddress(netip.MustParseAddr(a)) {
			t.Errorf("%s does not count as public", a)
		}
		if err := dialPublicOnly("tcp", net.JoinHostPort(a, "443"), nil); err != nil {
			t.Errorf("dial to %s: %v", a, err)
		}
		if dialPublicOnly("tcp", net.JoinHostPort(a, "8443"), nil) == nil {
			t.Errorf("dial to %s:8443 allowed", a)
		}
	}
	// The real client, pointed at this machine, refuses before connecting.
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("the fenced client connected") }))
	defer ts.Close()
	if _, err := fetchMetadata(context.Background(), metadataClient(), ts.URL+"/client.json"); err == nil {
		t.Error("fetched from loopback")
	}
	if _, err := fetchMetadata(context.Background(), metadataClient(), "https://localhost/client.json"); err == nil {
		t.Error("fetched from localhost")
	}
}

// The single sign-on sign-in can come back to the request being approved.
func TestOIDCReturnsToTheRequest(t *testing.T) {
	if !authRequestIDRe.MatchString("abcdefgh23456723") || authRequestIDRe.MatchString("../../evil.example") {
		t.Fatal("request id pattern")
	}
	var b strings.Builder
	if err := oidcPage.Execute(&b, oidcPageData{Title: "Signed in", Message: "m", Link: backToTheUI, LinkText: "Continue", Refresh: true, Next: backToTheUI + "#/authorize/abcdefgh23456723"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), `content="0;url=../../#/authorize/abcdefgh23456723"`) || !strings.Contains(b.String(), `href="../../app.css"`) ||
		!strings.Contains(b.String(), `href="../../#/authorize/abcdefgh23456723"`) {
		t.Fatalf("page:\n%s", b.String())
	}
}

// The metadata is served below a public path too, in both of the forms
// clients try.
func TestOAuthBelowAPath(t *testing.T) {
	f := newFixture(t, true)
	f.srv.PublicURL = "https://example.com/diskyard"
	f.h = f.srv.Handler()
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/diskyard"} {
		var as map[string]any
		w := f.do("GET", p, "", "")
		decodeBody(t, w, &as)
		if w.Code != 200 || as["issuer"] != "https://example.com/diskyard" || as["token_endpoint"] != "https://example.com/diskyard/oauth/token" {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource/diskyard/mcp"} {
		var prm map[string]any
		w := f.do("GET", p, "", "")
		decodeBody(t, w, &prm)
		if w.Code != 200 || prm["resource"] != "https://example.com/diskyard/mcp" {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	w := f.do("GET", "/api/state", "", "")
	if got := w.Header().Get("WWW-Authenticate"); !strings.Contains(got, `resource_metadata="https://example.com/diskyard/.well-known/oauth-protected-resource/api"`) {
		t.Errorf("/api 401: %q", got)
	}
}

func TestCanonicalResource(t *testing.T) {
	for in, want := range map[string]string{
		"https://Shares.Example.com/mcp":     "https://shares.example.com/mcp",
		"https://shares.example.com:443/mcp": "https://shares.example.com/mcp",
		"https://shares.example.com/mcp/":    "https://shares.example.com/mcp",
		"http://127.0.0.1:8482/mcp":          "http://127.0.0.1:8482/mcp",
		"http://[::1]:80/mcp":                "http://[::1]/mcp",
	} {
		if got, ok := canonicalResource(in); !ok || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"/mcp", "shares.example.com/mcp", "https://shares.example.com/mcp#x", "https://shares.example.com/mcp?x=1", "https://u@shares.example.com/mcp"} {
		if got, ok := canonicalResource(in); ok {
			t.Errorf("%s accepted as %q", in, got)
		}
	}
}

// doFrom sends a request from the client address addr ("host:port").
func (f *fixture) doFrom(addr, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = addr
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

// A flood of authorization requests cannot take away a request a person
// has opened: refused and unopened requests make room first, and one
// address may only ask so often.
func TestOAuthPendingRequestsSurviveFlood(t *testing.T) {
	f := oauthFixture(t)
	cookie := f.login(t)
	cid := f.register(t, `{"client_name":"Wanted","redirect_uris":["`+appRedirect+`"]}`)
	verifier, challenge := pkce("f")
	opened := f.authorize(t, authQuery(cid, challenge))
	if w := f.do("GET", "/api/oauth/requests/"+opened, "", cookie); w.Code != 200 {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	waiting := f.authorize(t, authQuery(cid, challenge))

	// One address: 30 a minute, then 429 without storing anything.
	for i := 0; i < authorizePerMinute; i++ {
		if w := f.doFrom("203.0.113.9:1000", "GET", "/oauth/authorize"); w.Code != http.StatusFound {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	w := f.doFrom("203.0.113.9:1001", "GET", "/oauth/authorize")
	wantError(t, w, http.StatusTooManyRequests, "rate_limited")
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	// IPv6 is counted by /64.
	for i := 0; i < authorizePerMinute; i++ {
		f.doFrom(fmt.Sprintf("[2001:db8:1:2::%x]:1000", i+1), "GET", "/oauth/authorize")
	}
	wantError(t, f.doFrom("[2001:db8:1:2::ffff]:1000", "GET", "/oauth/authorize"), http.StatusTooManyRequests, "rate_limited")

	// Many addresses, well past the cap, all refused requests.
	for i := 0; i < maxAuthRequests+200; i++ {
		addr := fmt.Sprintf("10.%d.%d.1:1000", i/authorizePerMinute/250, i/authorizePerMinute%250)
		if w := f.doFrom(addr, "GET", "/oauth/authorize"); w.Code != http.StatusFound {
			t.Fatalf("flood %d from %s: %d", i, addr, w.Code)
		}
	}
	f.srv.oauth.mu.Lock()
	n := len(f.srv.oauth.requests)
	f.srv.oauth.mu.Unlock()
	if n > maxAuthRequests {
		t.Fatalf("%d requests kept", n)
	}
	// The opened request and the waiting one both survived: refused ones
	// went first.
	if w := f.do("GET", "/api/oauth/requests/"+waiting, "", cookie); w.Code != 200 {
		t.Fatalf("waiting request: %d %s", w.Code, w.Body)
	}
	code := f.approve(t, cookie, opened, "viewer")
	if w, _ := f.token(t, redeem(cid, code, verifier)); w.Code != 200 {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}

	// When every request is opened by someone, nothing is dropped: a new
	// one is refused instead.
	f.srv.oauth.mu.Lock()
	f.srv.oauth.requests = map[string]*authRequest{}
	for i := 0; len(f.srv.oauth.requests) < maxAuthRequests; i++ {
		id := fmt.Sprintf("bound%011d", i)
		f.srv.oauth.requests[id] = &authRequest{id: id, created: f.now, bound: true}
	}
	f.srv.oauth.mu.Unlock()
	wantError(t, f.doFrom("192.0.2.200:1", "GET", "/oauth/authorize"), http.StatusServiceUnavailable, "busy")
	wantError(t, f.doFrom("192.0.2.200:1", "GET", "/oauth/authorize?"+authQuery(cid, challenge).Encode()), http.StatusServiceUnavailable, "busy")
}

// Registration and metadata fetches are limited per address, with a larger
// limit over all as the backstop, and the table of addresses stays bounded.
func TestOAuthLimitsPerAddress(t *testing.T) {
	f := oauthFixture(t)
	reg := func(addr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/oauth/register", strings.NewReader(`{"redirect_uris":["`+appRedirect+`"]}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = addr
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, req)
		return w
	}
	for i := 0; i < registerPerMinute; i++ {
		if w := reg("192.0.2.1:1"); w.Code != http.StatusCreated {
			t.Fatalf("register %d: %d %s", i, w.Code, w.Body)
		}
	}
	if w := reg("192.0.2.1:2"); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "from this address") {
		t.Fatalf("eleventh from one address: %d %s", w.Code, w.Body)
	}
	// Someone else is not locked out by that caller.
	if w := reg("192.0.2.2:1"); w.Code != http.StatusCreated {
		t.Fatalf("another address: %d %s", w.Code, w.Body)
	}
	// The backstop: 60 a minute over all addresses.
	for i := registerPerMinute + 1; i < registerPerMinuteAll; i++ {
		if w := reg(fmt.Sprintf("198.51.100.%d:1", i)); w.Code != http.StatusCreated {
			t.Fatalf("register %d: %d %s", i, w.Code, w.Body)
		}
	}
	if w := reg("203.0.113.1:1"); w.Code != http.StatusTooManyRequests || strings.Contains(w.Body.String(), "from this address") {
		t.Fatalf("past the backstop: %d %s", w.Code, w.Body)
	}
	f.now = f.now.Add(time.Minute)
	if w := reg("203.0.113.1:1"); w.Code != http.StatusCreated {
		t.Fatalf("a minute later: %d %s", w.Code, w.Body)
	}

	// The table forgets idle addresses, and the oldest when none is idle.
	var l rateLimit
	now := f.now
	for i := 0; i < maxLimitAddrs+500; i++ {
		if ok, _, _ := l.allow(now, fmt.Sprintf("a%d", i), 1, 0); !ok {
			t.Fatalf("address %d refused", i)
		}
	}
	if n := l.addrs(); n > maxLimitAddrs {
		t.Fatalf("%d addresses remembered", n)
	}
	now = now.Add(time.Minute)
	l.allow(now, "fresh", 1, 0)
	if n := l.addrs(); n != 1 {
		t.Fatalf("%d addresses after a minute, want the one", n)
	}
	if limitKey("[2001:db8:1:2::5]:443") != limitKey("[2001:db8:1:2:ffff::1]:80") || limitKey("192.0.2.1:1") != "192.0.2.1" {
		t.Fatal("limit keys")
	}

	// Redirect URIs are capped together.
	long := `"https://app.example.com/` + strings.Repeat("a", 1500) + `"`
	f.now = f.now.Add(time.Minute)
	w := f.do("POST", "/oauth/register", `{"redirect_uris":[`+long+`,`+long+`,`+long+`]}`, "")
	var r tokenReply
	decodeBody(t, w, &r)
	if w.Code != 400 || r.Error != "invalid_redirect_uri" || !strings.Contains(r.ErrorMessage, "together") {
		t.Fatalf("long redirects: %d %s", w.Code, w.Body)
	}
}

// A code presented again while its first use is still making the grant:
// the grant is revoked as soon as it exists, and neither caller gets a
// working token.
func TestOAuthCodeReplayDuringGrant(t *testing.T) {
	f := oauthFixture(t)
	cookie := f.login(t)
	cid := f.register(t, `{"client_name":"Racer","redirect_uris":["`+appRedirect+`"]}`)
	verifier, challenge := pkce("z")
	code := f.approve(t, cookie, f.authorize(t, authQuery(cid, challenge)), "viewer")
	var second *httptest.ResponseRecorder
	f.srv.beforeGrant = func() {
		f.srv.beforeGrant = nil
		second = f.form("/oauth/token", redeem(cid, code, verifier))
	}
	w, r := f.token(t, redeem(cid, code, verifier))
	if second == nil || second.Code != 400 || !strings.Contains(second.Body.String(), "already used") {
		t.Fatalf("second: %v", second)
	}
	if w.Code != 400 || r.Error != "invalid_grant" || r.Access != "" {
		t.Fatalf("first: %d %s", w.Code, w.Body)
	}
	var grants struct{ Grants []app.OAuthGrant }
	decodeBody(t, f.do("GET", "/api/oauth/grants", "", cookie), &grants)
	if len(grants.Grants) != 0 {
		t.Fatalf("the grant survived the replay: %+v", grants)
	}
	found := false
	for _, e := range auditOf(t, f, cookie) {
		if e.Action == "oauth.reuse" && e.Outcome == "revoked" {
			found = true
		}
	}
	if !found {
		t.Error("no oauth.reuse in the audit log")
	}
}

// An event stream opened with an app's token for the HTTP API stays open
// across heartbeats, and ends once the app is disconnected.
func TestEventsWithOAuthToken(t *testing.T) {
	f := oauthFixture(t)
	admin := f.login(t)
	cid := f.register(t, `{"client_name":"Watcher","redirect_uris":["`+appRedirect+`"]}`)
	verifier, challenge := pkce("e")
	q := authQuery(cid, challenge)
	q.Set("resource", pub+"/api")
	code := f.approve(t, admin, f.authorize(t, q), "viewer")
	v := redeem(cid, code, verifier)
	v.Set("resource", pub+"/api")
	w, tok := f.token(t, v)
	if w.Code != 200 {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	safeClock(f)
	f.srv.heartbeat = 30 * time.Millisecond
	ts := streamServer(t, f)
	s, resp := openStream(t, ts, "", bearer(tok.Access)...)
	if s == nil {
		t.Fatalf("stream: %d", resp.StatusCode)
	}
	if ev := s.next(t, true); ev.name != "hello" {
		t.Fatalf("%+v", ev)
	}
	for i := 0; i < 3; i++ {
		if ev := s.next(t, false); ev.name != ":" || ev.data != "ping" {
			t.Fatalf("heartbeat %d: %+v", i, ev)
		}
	}
	var grants struct{ Grants []app.OAuthGrant }
	decodeBody(t, f.do("GET", "/api/oauth/grants", "", admin), &grants)
	if len(grants.Grants) != 1 {
		t.Fatalf("grants %+v", grants)
	}
	if w := f.do("DELETE", "/api/oauth/grants/"+grants.Grants[0].ID, "", admin); w.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d", w.Code)
	}
	s.ends(t, byeExpired)
}

// Junk tokens are refused before oauth.json is read: a token of the wrong
// shape always, any unknown one while the key throttle holds. A token that
// works keeps working during the lockout.
func TestOAuthJunkTokensDoNotReadTheFile(t *testing.T) {
	f := oauthFixture(t)
	cookie := f.login(t)
	_, tok := f.connect(t, cookie, "viewer")
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	junk := "dya_" + strings.Repeat("a", 52)
	good, err := os.ReadFile(f.srv.App.OAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	damage := func() {
		if err := os.WriteFile(f.srv.App.OAuthPath(), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// With the file damaged, a well-formed token reads it (500), a
	// malformed one does not (401).
	damage()
	if w := f.do("POST", "/mcp", ping, "", bearer(junk)...); w.Code != http.StatusInternalServerError {
		t.Fatalf("well-formed junk with a damaged file: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/mcp", ping, "", bearer("dya_x")...), http.StatusUnauthorized, "unauthorized")
	if err := os.WriteFile(f.srv.App.OAuthPath(), good, 0o600); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Minute)
	// Lock the throttle with junk.
	for i := 0; i < maxFailures; i++ {
		wantError(t, f.do("POST", "/mcp", ping, "", bearer(junk)...), http.StatusUnauthorized, "unauthorized")
	}
	// The good token still works.
	if w, r := f.rpc(t, tok.Access, ping); w.Code != 200 || r.Error != nil {
		t.Fatalf("good token during lockout: %d %s", w.Code, w.Body)
	}
	// Junk is 429 without reading the file: damaged, it would be 500.
	damage()
	for _, tk := range []string{junk, "dya_x", "dya_" + strings.Repeat("b", 52)} {
		wantError(t, f.do("POST", "/mcp", ping, "", bearer(tk)...), http.StatusTooManyRequests, "rate_limited")
	}
	// The good token is still looked up, so the damage shows.
	if w := f.do("POST", "/mcp", ping, "", bearer(tok.Access)...); w.Code != http.StatusInternalServerError {
		t.Fatalf("good token with a damaged file: %d %s", w.Code, w.Body)
	}
}
