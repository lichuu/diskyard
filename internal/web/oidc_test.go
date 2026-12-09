package web

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"diskyard/internal/devidp"
	"diskyard/internal/system"
)

const (
	testRedirect = "https://shares.example.com/api/oidc/callback"
	testClient   = "diskyard-test"
	testSecret   = "client-secret-value-xyz"
)

type oidcFixture struct {
	*fixture
	idp      *devidp.Provider
	cfg      *system.OIDCConfig
	idToken  string // the last ID token the provider issued
	idpURL   string
	authCode string // the last code the provider issued
}

// newOIDCFixture serves a fake provider over real HTTP and points the
// server's single sign-on at it. edit may change the config first.
func newOIDCFixture(t *testing.T, edit func(*system.OIDCConfig)) *oidcFixture {
	t.Helper()
	f := &oidcFixture{fixture: newFixture(t, true)}
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	f.idpURL = ts.URL
	issuer := ts.URL + "/dev-idp"
	idp, err := devidp.New(issuer, testClient, testRedirect)
	if err != nil {
		t.Fatal(err)
	}
	idp.ClientSecret = testSecret
	idp.Subject, idp.Email, idp.EmailVerified, idp.Groups = "user-123", "admin@example.com", true, []string{"staff"}
	idp.Token = func(tok string) string { f.idToken = tok; return tok }
	mux.Handle("/dev-idp/", idp)
	f.idp = idp
	f.cfg = &system.OIDCConfig{
		Name: "Test ID", Issuer: issuer, ClientID: testClient, RedirectURL: testRedirect,
		AllowedSubjects: []string{"user-123"},
	}
	if edit != nil {
		edit(f.cfg)
	}
	f.srv.OIDC = NewOIDC(f.cfg, testSecret)
	// The app is told the issuer too, as it is in a real config: a link to a
	// share account only counts for the provider the server is configured
	// with.
	f.srv.App.Sys.Cfg.OIDC = f.cfg
	f.h = f.srv.Handler()
	return f
}

func (f *oidcFixture) get(path string, cookies []*http.Cookie, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

func cookieNamed(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// start runs /api/oidc/login and the provider's authorize step, returning the
// state cookie and the callback query the provider sends the browser back with.
func (f *oidcFixture) start(t *testing.T) (*http.Cookie, url.Values) {
	t.Helper()
	w := f.get("/api/oidc/login", nil)
	if w.Code != http.StatusFound {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	c := cookieNamed(w, oidcCookie)
	if c == nil {
		t.Fatal("no state cookie")
	}
	resp, err := noRedirects.Get(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close() // only the redirect matters
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: %d", resp.StatusCode)
	}
	back, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if back.Scheme+"://"+back.Host+back.Path != testRedirect {
		t.Fatalf("provider sent the browser to %s", back)
	}
	f.authCode = back.Query().Get("code")
	return c, back.Query()
}

func (f *oidcFixture) callback(cookie *http.Cookie, q url.Values) *httptest.ResponseRecorder {
	var cookies []*http.Cookie
	if cookie != nil {
		cookies = []*http.Cookie{cookie}
	}
	return f.get("/api/oidc/callback?"+q.Encode(), cookies)
}

// signIn runs the whole flow and returns the callback response.
func (f *oidcFixture) signIn(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	c, q := f.start(t)
	return f.callback(c, q)
}

func wantRefused(t *testing.T, w *httptest.ResponseRecorder, status int, sentence string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
	}
	if c := cookieNamed(w, cookieName); c != nil && c.Value != "" {
		t.Fatal("a refused sign-in set a session cookie")
	}
	body := w.Body.String()
	if !strings.Contains(body, sentence) || !strings.Contains(body, `href="../../"`) || !strings.Contains(body, "Back to sign in") {
		t.Fatalf("error page lacks %q or the way back:\n%s", sentence, body)
	}
	if strings.Contains(body, "http-equiv") {
		t.Fatal("an error page must not redirect on its own")
	}
}

func TestOIDCHappyPath(t *testing.T) {
	f := newOIDCFixture(t, nil)
	login := f.get("/api/oidc/login", nil)
	if login.Code != http.StatusFound {
		t.Fatalf("login: %d", login.Code)
	}
	sc := cookieNamed(login, oidcCookie)
	if sc == nil || !sc.HttpOnly || sc.SameSite != http.SameSiteLaxMode || !sc.Secure || sc.Path != "/" || sc.MaxAge != 600 {
		t.Fatalf("state cookie %+v", sc)
	}
	auth, err := url.Parse(login.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := auth.Query()
	if q.Get("state") != sc.Value || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" ||
		q.Get("nonce") == "" || q.Get("scope") != "openid profile email groups" || q.Get("redirect_uri") != testRedirect ||
		q.Get("client_id") != testClient || q.Get("response_type") != "code" {
		t.Fatalf("authorize URL %s", auth)
	}

	c, back := f.start(t)
	w := f.callback(c, back)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("callback: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{`<meta http-equiv="refresh" content="0;url=../../">`, `href="../../">Continue</a>`} {
		if !strings.Contains(body, want) {
			t.Fatalf("page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<script") {
		t.Fatal("page has a script")
	}
	if got := w.Header().Get("Content-Security-Policy"); got != csp {
		t.Fatalf("CSP %q", got)
	}
	session := cookieNamed(w, cookieName)
	if session == nil || session.Value == "" || session.SameSite != http.SameSiteStrictMode || !session.HttpOnly {
		t.Fatalf("session cookie %+v", session)
	}
	if gone := cookieNamed(w, oidcCookie); gone == nil || gone.MaxAge >= 0 {
		t.Fatalf("state cookie not cleared: %+v", gone)
	}
	if st := f.do("GET", "/api/state", "", session.Value); st.Code != 200 {
		t.Fatalf("session does not work: %d", st.Code)
	}
	if !strings.Contains(f.logs.String(), `login via oidc sub="user-123" as admin: ok`) {
		t.Fatalf("log:\n%s", f.logs)
	}
}

func TestOIDCWithRS256Key(t *testing.T) {
	f := newOIDCFixture(t, nil)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.idp.SetKey(key); err != nil {
		t.Fatal(err)
	}
	if w := f.signIn(t); w.Code != 200 {
		t.Fatalf("RS256: %d %s", w.Code, w.Body)
	}
}

func TestOIDCStateChecks(t *testing.T) {
	f := newOIDCFixture(t, nil)

	c, q := f.start(t)
	wantRefused(t, f.callback(nil, q), 400, "not started in this browser")

	c, q = f.start(t)
	other := *c
	other.Value = "someone-elses-state"
	wantRefused(t, f.callback(&other, q), 400, "does not match")

	c, q = f.start(t)
	if w := f.callback(c, q); w.Code != 200 {
		t.Fatalf("first use: %d", w.Code)
	}
	wantRefused(t, f.callback(c, q), 400, "expired or was already used")

	// Ten minutes later the state is gone.
	c, q = f.start(t)
	f.now = f.now.Add(10 * time.Minute)
	wantRefused(t, f.callback(c, q), 400, "expired or was already used")
}

func TestOIDCProviderError(t *testing.T) {
	f := newOIDCFixture(t, nil)
	c, q := f.start(t)
	q.Del("code")
	q.Set("error", "access_denied")
	q.Set("error_description", `<script>alert(1)</script> said no`)
	w := f.callback(c, q)
	wantRefused(t, w, 403, "The sign-in provider refused: access_denied")
	if strings.Contains(w.Body.String(), "<script>") {
		t.Fatal("provider text not escaped")
	}
	// The state was consumed.
	q.Set("code", "x")
	q.Del("error")
	wantRefused(t, f.callback(c, q), 400, "expired or was already used")
}

func flipSignature(tok string) string {
	parts := strings.Split(tok, ".")
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sig[len(sig)/2] ^= 0xff
	return parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestOIDCTokenChecks(t *testing.T) {
	tests := []struct {
		name  string
		setup func(f *oidcFixture)
		want  string
	}{
		{"bad signature", func(f *oidcFixture) {
			f.idp.Token = flipSignature
		}, "signature is not valid"},
		{"alg none", func(f *oidcFixture) {
			f.idp.Token = func(tok string) string {
				h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
				return h + "." + strings.Split(tok, ".")[1] + "."
			}
		}, `signature algorithm &#34;none&#34;`},
		{"alg HS256", func(f *oidcFixture) {
			f.idp.Header = func(h map[string]any) { h["alg"] = "HS256" }
		}, `signature algorithm &#34;HS256&#34;`},
		{"wrong issuer", func(f *oidcFixture) {
			f.idp.Claims = func(c map[string]any) { c["iss"] = "https://evil.example" }
		}, "not the configured provider"},
		{"wrong audience", func(f *oidcFixture) {
			f.idp.Claims = func(c map[string]any) { c["aud"] = "someone-else" }
		}, "not meant for this client"},
		{"several audiences without azp", func(f *oidcFixture) {
			f.idp.Claims = func(c map[string]any) { c["aud"] = []string{testClient, "other"} }
		}, "another party"},
		{"azp of another client", func(f *oidcFixture) {
			f.idp.Claims = func(c map[string]any) { c["azp"] = "other" }
		}, "another party"},
		{"wrong nonce", func(f *oidcFixture) {
			f.idp.Claims = func(c map[string]any) { c["nonce"] = "replayed-nonce" }
		}, "nonce mismatch"},
		{"expired", func(f *oidcFixture) {
			f.idp.Claims = func(c map[string]any) { c["exp"] = time.Now().Add(-61 * time.Second).Unix() }
		}, "has expired"},
		{"issued in the future", func(f *oidcFixture) {
			f.idp.Claims = func(c map[string]any) { c["iat"] = time.Now().Add(5 * time.Minute).Unix() }
		}, "in the future"},
		{"no subject", func(f *oidcFixture) {
			f.idp.Claims = func(c map[string]any) { delete(c, "sub") }
		}, "no subject"},
		{"wrong client secret", func(f *oidcFixture) {
			f.idp.ClientSecret = "not-the-configured-one"
		}, "invalid_client"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newOIDCFixture(t, nil)
			tt.setup(f)
			status := 403
			if tt.name == "wrong client secret" {
				status = 502
			}
			wantRefused(t, f.signIn(t), status, tt.want)
		})
	}
}

func TestOIDCExpiryLeeway(t *testing.T) {
	f := newOIDCFixture(t, nil)
	f.idp.Claims = func(c map[string]any) { c["exp"] = time.Now().Add(-30 * time.Second).Unix() }
	if w := f.signIn(t); w.Code != 200 {
		t.Fatalf("within the 60 s leeway: %d %s", w.Code, w.Body)
	}
}

func TestOIDCKeyRotation(t *testing.T) {
	f := newOIDCFixture(t, nil)
	offset := time.Duration(0)
	f.srv.OIDC.Provider.Now = func() time.Time { return time.Now().Add(offset) }
	if w := f.signIn(t); w.Code != 200 {
		t.Fatalf("first sign-in: %d", w.Code)
	}
	if n := f.idp.JWKSServed(); n != 1 {
		t.Fatalf("key set fetched %d times", n)
	}
	if err := f.idp.Rotate(); err != nil {
		t.Fatal(err)
	}
	// Within a minute of the last fetch, an unknown kid does not refetch.
	wantRefused(t, f.signIn(t), 403, "key the provider does not publish")
	if n := f.idp.JWKSServed(); n != 1 {
		t.Fatalf("refetched within the rate limit: %d", n)
	}
	offset = 61 * time.Second
	if w := f.signIn(t); w.Code != 200 {
		t.Fatalf("after rotation: %d %s", w.Code, w.Body)
	}
	if n := f.idp.JWKSServed(); n != 2 {
		t.Fatalf("key set fetched %d times, want 2", n)
	}
}

func TestOIDCAuthorization(t *testing.T) {
	tests := []struct {
		name    string
		allow   func(*system.OIDCConfig)
		account func(*devidp.Provider)
		ok      bool
	}{
		{"subject", func(c *system.OIDCConfig) { c.AllowedSubjects = []string{"user-123"} }, nil, true},
		{"other subject", func(c *system.OIDCConfig) { c.AllowedSubjects = []string{"user-999"} }, nil, false},
		{"verified email", func(c *system.OIDCConfig) {
			c.AllowedSubjects, c.AllowedEmails = nil, []string{"Admin@Example.com"}
		}, nil, true},
		{"unverified email", func(c *system.OIDCConfig) {
			c.AllowedSubjects, c.AllowedEmails = nil, []string{"admin@example.com"}
		}, func(p *devidp.Provider) { p.EmailVerified = false }, false},
		{"group", func(c *system.OIDCConfig) {
			c.AllowedSubjects, c.AllowedGroups = nil, []string{"admins", "staff"}
		}, nil, true},
		{"no matching group", func(c *system.OIDCConfig) {
			c.AllowedSubjects, c.AllowedGroups = nil, []string{"admins"}
		}, nil, false},
		{"no groups claim", func(c *system.OIDCConfig) {
			c.AllowedSubjects, c.AllowedGroups = nil, []string{"staff"}
		}, func(p *devidp.Provider) { p.Groups = nil }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newOIDCFixture(t, tt.allow)
			if tt.account != nil {
				tt.account(f.idp)
			}
			w := f.signIn(t)
			if tt.ok {
				if w.Code != 200 || cookieNamed(w, cookieName) == nil {
					t.Fatalf("want allowed: %d %s", w.Code, w.Body)
				}
				return
			}
			wantRefused(t, w, 403, "is not allowed to manage this host")
			if !strings.Contains(f.logs.String(), `login via oidc sub="user-123" email="admin@example.com": refused`) {
				t.Fatalf("log:\n%s", f.logs)
			}
		})
	}
}

func TestOIDCSessionMethodsAndDisablePassword(t *testing.T) {
	f := newOIDCFixture(t, nil)
	var got struct {
		SetupNeeded bool           `json:"setupNeeded"`
		Methods     map[string]any `json:"methods"`
	}
	decodeBody(t, f.do("GET", "/api/session", "", ""), &got)
	if got.SetupNeeded || got.Methods["password"] != true || got.Methods["oidc"] != true || got.Methods["oidcName"] != "Test ID" {
		t.Fatalf("%+v", got)
	}

	f = newOIDCFixture(t, func(c *system.OIDCConfig) { c.DisablePassword = true })
	decodeBody(t, f.do("GET", "/api/session", "", ""), &got)
	if got.SetupNeeded || got.Methods["password"] != false || got.Methods["oidc"] != true {
		t.Fatalf("%+v", got)
	}
	w := f.do("POST", "/api/login", `{"password":"`+testPassword+`"}`, "")
	wantError(t, w, 404, "not_found")
	if !strings.Contains(w.Body.String(), "sign in with Test ID") {
		t.Fatalf("body %s", w.Body)
	}
	if w := f.signIn(t); w.Code != 200 {
		t.Fatalf("oidc with password disabled: %d", w.Code)
	}

	// Neither method usable: setup is needed.
	plain := newFixture(t, true)
	plain.srv.PasswordHash = ""
	decodeBody(t, plain.do("GET", "/api/session", "", ""), &got)
	if !got.SetupNeeded || got.Methods["oidc"] != false || got.Methods["oidcName"] != "" {
		t.Fatalf("%+v", got)
	}
	wantError(t, plain.do("GET", "/api/oidc/login", "", ""), 404, "not_found")
	wantError(t, plain.do("GET", "/api/oidc/callback?state=x&code=y", "", ""), 404, "not_found")
}

func TestOIDCRoutesPassCrossOriginProtection(t *testing.T) {
	f := newOIDCFixture(t, nil)
	w := f.get("/api/oidc/login", nil, "Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example")
	if w.Code != http.StatusFound {
		t.Fatalf("login: %d", w.Code)
	}
	c, q := f.start(t)
	w = f.get("/api/oidc/callback?"+q.Encode(), []*http.Cookie{c}, "Sec-Fetch-Site", "cross-site")
	if w.Code != 200 {
		t.Fatalf("callback arriving from the provider's site: %d %s", w.Code, w.Body)
	}
}

func TestOIDCProviderUnreachable(t *testing.T) {
	f := newOIDCFixture(t, func(c *system.OIDCConfig) { c.Issuer = "http://127.0.0.1:1/dev-idp" })
	wantRefused(t, f.get("/api/oidc/login", nil), 502, "could not be reached")
}

func TestOIDCNoSecretsInLogsOrPages(t *testing.T) {
	f := newOIDCFixture(t, nil)
	var pages strings.Builder
	c, q := f.start(t)
	w := f.callback(c, q)
	pages.WriteString(w.Body.String())
	session := cookieNamed(w, cookieName)
	// A refused one too, so failure paths are covered.
	f.idp.Token = func(tok string) string { f.idToken = tok; return flipSignature(tok) }
	c2, q2 := f.start(t)
	pages.WriteString(f.callback(c2, q2).Body.String())

	logs := f.logs.String()
	for name, secret := range map[string]string{
		"client secret": testSecret, "id token": f.idToken, "code": q.Get("code"), "state": q.Get("state"),
		"second state": q2.Get("state"), "second code": q2.Get("code"), "session": session.Value,
	} {
		if secret == "" {
			t.Fatalf("%s not captured", name)
		}
		if strings.Contains(logs, secret) {
			t.Errorf("log contains the %s", name)
		}
		if strings.Contains(pages.String(), secret) {
			t.Errorf("a page contains the %s", name)
		}
	}
	// Token parts, in case only a fragment leaked.
	for _, part := range strings.Split(f.idToken, ".") {
		if len(part) > 16 && strings.Contains(logs, part) {
			t.Error("log contains part of the ID token")
		}
	}
}

func TestPendingTable(t *testing.T) {
	o := NewOIDC(&system.OIDCConfig{Issuer: "https://id.example.com", ClientID: "c", RedirectURL: testRedirect, AllowedSubjects: []string{"s"}}, "")
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < maxPending+5; i++ {
		o.put("state-"+itoa(i), pendingLogin{created: t0.Add(time.Duration(i) * time.Millisecond)})
	}
	if len(o.pending) != maxPending {
		t.Fatalf("table holds %d", len(o.pending))
	}
	if _, ok := o.take("state-0", t0); ok {
		t.Fatal("oldest entry not evicted")
	}
	if _, ok := o.take("state-"+itoa(maxPending+4), t0); !ok {
		t.Fatal("newest entry missing")
	}
	if _, ok := o.take("state-"+itoa(maxPending+4), t0); ok {
		t.Fatal("state usable twice")
	}
	// Expired entries are dropped on the next put.
	o.put("late", pendingLogin{created: t0.Add(11 * time.Minute)})
	if len(o.pending) != 1 {
		t.Fatalf("expired entries kept: %d", len(o.pending))
	}
}

func TestOIDCAuditActor(t *testing.T) {
	f := newOIDCFixture(t, nil)
	w := f.signIn(t)
	c := cookieNamed(w, cookieName)
	if c == nil {
		t.Fatalf("no session: %d %s", w.Code, w.Body)
	}
	f.do("POST", "/api/apply", `{"revision":0}`, c.Value)
	entries, err := f.srv.App.AuditEntries(10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("%+v %v", entries, err)
	}
	for _, e := range entries {
		if e.Actor != "sub:user-123 <admin@example.com>" || e.Via != "web" {
			t.Errorf("%+v", e)
		}
	}
	if entries[1].Action != "login" || entries[0].Action != "apply" {
		t.Errorf("%+v", entries)
	}
	f.idp.Subject = "someone-else"
	f.signIn(t)
	entries, _ = f.srv.App.AuditEntries(1)
	if entries[0].Action != "login.failed" || entries[0].Outcome != "forbidden" || entries[0].Actor != "sub:someone-else <admin@example.com>" {
		t.Errorf("refused sign-in: %+v", entries[0])
	}
}

// Refused single sign-on callbacks are bounded in the audit log like
// refused requests: the first few one line each, then a summary without an
// actor, since it may cover many accounts.
func TestOIDCFailuresBounded(t *testing.T) {
	f := newOIDCFixture(t, nil)
	f.idp.Subject = "someone-else"
	for i := 0; i < refusalsLogged+3; i++ {
		wantRefused(t, f.signIn(t), http.StatusForbidden, "is not allowed to manage this host")
	}
	entries, err := f.srv.App.AuditEntries(100)
	if err != nil || len(entries) != refusalsLogged {
		t.Fatalf("%d entries, want %d: %+v %v", len(entries), refusalsLogged, entries, err)
	}
	f.now = f.now.Add(refusalWindow)
	wantRefused(t, f.signIn(t), http.StatusForbidden, "is not allowed to manage this host")
	entries, _ = f.srv.App.AuditEntries(2)
	if len(entries) != 2 {
		t.Fatalf("%+v", entries)
	}
	sum, one := entries[1], entries[0]
	if sum.Action != "login.failed" || sum.Target != "3 attempts" || sum.Outcome != "forbidden" || sum.Actor != "" {
		t.Errorf("summary: %+v", sum)
	}
	if one.Target != "" || one.Outcome != "forbidden" || one.Actor != "sub:someone-else <admin@example.com>" {
		t.Errorf("after the summary: %+v", one)
	}
}
