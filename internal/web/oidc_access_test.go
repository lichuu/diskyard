package web_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/web"
)

// oidcServer is a test server with an admin session and single sign-on
// pointed at a fake provider, with rules set by configure.
func oidcServer(t *testing.T, configure func(*domain.OIDCConfig)) (*web.Server, *fakeIdP, *http.Cookie) {
	t.Helper()
	srv, _ := newTestServer(t, false)
	admin := setupAdmin(t, srv)
	idp := newFakeIdP(t, "diskyard-test")
	cfg, err := srv.Store.GetConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	oc := &domain.OIDCConfig{
		Enabled:     true,
		Name:        "Test IdP",
		Issuer:      idp.URL(),
		ClientID:    "diskyard-test",
		RedirectURL: "http://127.0.0.1/api/v1/auth/oidc/callback",
	}
	if configure != nil {
		configure(oc)
	}
	cfg.OIDC = oc
	// Stored directly, as a migrated or older database would hold it: the
	// sign-in itself must enforce the rules, not only the settings form.
	if err := srv.Store.SaveConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	return srv, idp, admin
}

func sessionRole(t *testing.T, h http.Handler, c *http.Cookie) (string, string) {
	t.Helper()
	rec := doJSON(h, http.MethodGet, "/api/v1/session", nil, c, "")
	var out domain.SessionInfo
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Role, out.Actor
}

func TestOIDCDeniesEveryoneWhenNoRuleIsConfigured(t *testing.T) {
	srv, idp, _ := oidcServer(t, nil)
	rec, cookie := oidcSignIn(t, srv.Handler(), idp, map[string]any{
		"sub": "stranger-1", "email": "stranger@example.com", "email_verified": true,
	})
	if cookie != nil {
		role, _ := sessionRole(t, srv.Handler(), cookie)
		t.Fatalf("an account matching no rule got a %q session (callback %d)", role, rec.Code)
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("callback for an unknown account: %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

func TestOIDCRefusesAccountOutsideTheRules(t *testing.T) {
	srv, idp, _ := oidcServer(t, func(o *domain.OIDCConfig) { o.AdminGroups = []string{"nas-admins"} })
	rec, cookie := oidcSignIn(t, srv.Handler(), idp, map[string]any{
		"sub": "u-family", "email": "kid@example.com", "email_verified": true, "groups": []string{"family"},
	})
	if cookie != nil {
		role, _ := sessionRole(t, srv.Handler(), cookie)
		t.Fatalf("an account in no allowed group got a %q session", role)
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("callback: %d, want 403", rec.Code)
	}
	_, cookie = oidcSignIn(t, srv.Handler(), idp, map[string]any{
		"sub": "u-admin", "email": "boss@example.com", "email_verified": true, "groups": []string{"nas-admins"},
	})
	if role, _ := sessionRole(t, srv.Handler(), cookie); role != "admin" {
		t.Fatalf("admin group member got role %q", role)
	}
}

// The provider takes a while to answer. A sign-in that began under rules that
// are gone by then opens no session.
func TestOIDCRefusedCodeShowsNoSecrets(t *testing.T) {
	const secret = "s3cr3t/with+signs"
	srv, idp, _ := oidcServer(t, nil)
	if err := srv.Store.PutSecret(t.Context(), auth.OIDCSecretName, []byte(secret)); err != nil {
		t.Fatal(err)
	}
	answers := map[string]struct {
		kind string
		say  func(form url.Values) string
		want string
	}{
		"a page": {"text/html", func(f url.Values) string {
			return "<h1>No</h1>" + f.Encode() + f.Get("client_secret")
		}, "cannot fetch token: 400 Bad Request"},
		"an error": {"application/json", func(f url.Values) string {
			b, _ := json.Marshal(map[string]string{"error": "invalid_grant", "error_description": "bad request " + f.Encode() + " " + f.Get("code_verifier")})
			return string(b)
		}, `"invalid_grant" "bad request`},
	}
	for name, a := range answers {
		var form url.Values
		idp.refuse = func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			form = r.PostForm
			if _, pw, ok := r.BasicAuth(); ok {
				form.Set("client_secret", pw)
			}
			w.Header().Set("Content-Type", a.kind)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, a.say(form))
		}
		rec, cookie := oidcSignIn(t, srv.Handler(), idp, nil)
		audit, err := srv.Store.ListAudit(t.Context(), 1)
		if err != nil || len(audit) == 0 {
			t.Fatal(err)
		}
		if cookie != nil || rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", name, rec.Code)
		}
		for _, text := range []string{rec.Body.String(), audit[0].Detail} {
			if !strings.Contains(text, a.want) || strings.Contains(text, "<h1>") {
				t.Errorf("%s: %s", name, text)
			}
			for _, s := range []string{secret, url.QueryEscape(secret), "fake-code", form.Get("code_verifier")} {
				if s == "" || strings.Contains(text, s) {
					t.Errorf("%s shows %q: %s", name, s, text)
				}
			}
		}
	}
}

func TestOIDCRulesChangedDuringASignInGiveNoSession(t *testing.T) {
	srv, idp, admin := oidcServer(t, func(o *domain.OIDCConfig) { o.AdminGroups = []string{"nas-admins"} })
	h := srv.Handler()
	claims := map[string]any{"sub": "u", "email": "ex@example.com", "email_verified": true, "groups": []string{"nas-admins"}}
	idp.onToken = func() {
		cfg, err := srv.Store.GetConfig(context.Background())
		if err != nil {
			t.Error(err)
			return
		}
		cfg.OIDC.AdminGroups = []string{"others"}
		if rec := doJSON(h, http.MethodPut, "/api/v1/config", map[string]any{"config": cfg}, admin, ""); rec.Code != http.StatusOK {
			t.Errorf("save settings: %d %s", rec.Code, rec.Body)
		}
	}
	rec, cookie := oidcSignIn(t, h, idp, claims)
	if cookie != nil {
		role, _ := sessionRole(t, h, cookie)
		t.Fatalf("a sign-in under the old rules got a %q session", role)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("callback: %d, want 401: %s", rec.Code, rec.Body)
	}
	idp.onToken = nil
	if rec, _ := oidcSignIn(t, h, idp, claims); rec.Code != http.StatusForbidden {
		t.Errorf("the next sign-in: %d, want 403", rec.Code)
	}
}

// Anyone can start a sign-in. However many strangers start, the person at the
// provider meanwhile still gets in.
func TestOIDCManyStartedSignInsPushNobodyOut(t *testing.T) {
	srv, idp, _ := oidcServer(t, func(o *domain.OIDCConfig) { o.AdminGroups = []string{"a"} })
	h := srv.Handler()
	crowded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/callback") {
			for range 1100 {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?home", nil))
				if rec.Code != http.StatusFound {
					t.Fatalf("a stranger's start: %d", rec.Code)
				}
			}
		}
		h.ServeHTTP(w, r)
	})
	rec, cookie := oidcSignIn(t, crowded, idp, map[string]any{"sub": "u", "email": "a@example.com", "email_verified": true, "groups": []string{"a"}})
	if cookie == nil {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
}

func TestOIDCEmailRulesRequireAVerifiedEmail(t *testing.T) {
	srv, idp, _ := oidcServer(t, func(o *domain.OIDCConfig) { o.AdminEmails = []string{"boss@example.com"} })
	_, cookie := oidcSignIn(t, srv.Handler(), idp, map[string]any{
		"sub": "attacker", "email": "boss@example.com", "email_verified": false,
	})
	if cookie != nil {
		role, _ := sessionRole(t, srv.Handler(), cookie)
		t.Fatalf("an unverified copy of the admin's email got a %q session", role)
	}
	_, cookie = oidcSignIn(t, srv.Handler(), idp, map[string]any{
		"sub": "boss", "email": "Boss@Example.com", "email_verified": true,
	})
	if role, _ := sessionRole(t, srv.Handler(), cookie); role != "admin" {
		t.Fatalf("verified admin email got role %q", role)
	}
}

func TestOIDCRulesGiveAdminViewerAndMemberRoles(t *testing.T) {
	srv, idp, _ := oidcServer(t, func(o *domain.OIDCConfig) {
		o.AdminSubjects = []string{"sub-owner"}
		o.ViewerGroups = []string{"auditors"}
		o.MemberEmails = []string{"kid@example.com"}
	})
	h := srv.Handler()
	_, owner := oidcSignIn(t, h, idp, map[string]any{"sub": "sub-owner"})
	if role, _ := sessionRole(t, h, owner); role != "admin" {
		t.Fatalf("admin subject got role %q", role)
	}
	_, viewer := oidcSignIn(t, h, idp, map[string]any{"sub": "sub-aud", "groups": []string{"auditors"}})
	if role, _ := sessionRole(t, h, viewer); role != "viewer" {
		t.Fatalf("viewer group got role %q", role)
	}
	if r := doJSON(h, http.MethodGet, "/api/v1/shares", nil, viewer, ""); r.Code != http.StatusOK {
		t.Fatalf("viewer cannot read shares: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodDelete, "/api/v1/shares/media", nil, viewer, ""); r.Code != http.StatusForbidden {
		t.Fatalf("viewer deleted a share: %d %s", r.Code, r.Body.String())
	}
	_, member := oidcSignIn(t, h, idp, map[string]any{"sub": "sub-kid", "email": "kid@example.com", "email_verified": true})
	if role, _ := sessionRole(t, h, member); role != "member" {
		t.Fatalf("member email got role %q", role)
	}
	if r := doJSON(h, http.MethodGet, "/api/v1/shares", nil, member, ""); r.Code != http.StatusForbidden {
		t.Fatalf("member read shares: %d", r.Code)
	}
}

func TestOIDCUnverifiedEmailCannotTakeOverALinkedShareUser(t *testing.T) {
	srv, idp, admin := oidcServer(t, func(o *domain.OIDCConfig) { o.MemberSubjects = []string{"sub-attacker", "sub-alice"} })
	h := srv.Handler()
	if r := doJSON(h, http.MethodPut, "/api/v1/users/alice/link", map[string]string{"email": "alice@example.com"}, admin, ""); r.Code != http.StatusOK {
		t.Fatalf("link alice: %d %s", r.Code, r.Body.String())
	}
	_, attacker := oidcSignIn(t, h, idp, map[string]any{"sub": "sub-attacker", "email": "alice@example.com", "email_verified": false})
	if attacker == nil {
		t.Fatal("member subject was refused")
	}
	acct := doJSON(h, http.MethodGet, "/api/v1/me/share-account", nil, attacker, "")
	if strings.Contains(acct.Body.String(), `"linked":true`) {
		t.Fatalf("an unverified email was matched to a linked share user: %s", acct.Body.String())
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": "taken-over-123"}, attacker, ""); r.Code == http.StatusOK {
		t.Fatalf("an unverified email changed alice's Samba password: %s", r.Body.String())
	}
	_, alice := oidcSignIn(t, h, idp, map[string]any{"sub": "sub-alice", "email": "alice@example.com", "email_verified": true})
	if r := doJSON(h, http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": "alice-new-123"}, alice, ""); r.Code != http.StatusOK {
		t.Fatalf("verified alice could not set her password: %d %s", r.Code, r.Body.String())
	}
}

func TestEnablingOIDCWithoutAnyoneInChargeIsRefused(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	idp := newFakeIdP(t, "diskyard-test")
	put := func(o map[string]any) int {
		t.Helper()
		cur := doJSON(h, http.MethodGet, "/api/v1/config", nil, admin, "")
		var cfg map[string]any
		_ = json.Unmarshal(cur.Body.Bytes(), &cfg)
		base := map[string]any{"enabled": true, "name": "IdP", "issuer": idp.URL(), "clientId": "c", "redirectUrl": "http://127.0.0.1/api/v1/auth/oidc/callback", "hasSecret": false}
		for k, v := range o {
			base[k] = v
		}
		cfg["oidc"] = base
		return doJSON(h, http.MethodPut, "/api/v1/config", map[string]any{"config": cfg}, admin, "").Code
	}
	if code := put(nil); code != http.StatusBadRequest {
		t.Fatalf("enabling OIDC with no rule at all: %d, want 400", code)
	}
	if code := put(map[string]any{"viewerGroups": []string{"family"}, "disablePassword": true}); code != http.StatusBadRequest {
		t.Fatalf("password off and no admin rule: %d, want 400", code)
	}
	if code := put(map[string]any{"viewerGroups": []string{"family"}}); code != http.StatusOK {
		t.Fatalf("viewer rule with a local admin still able to sign in: %d, want 200", code)
	}
}

// With no local admin, the first-run screen shows only while nothing else
// can make someone admin: a single sign-on admin rule is a way in already.
func TestFirstRunSetupIsNotAskedWhenSingleSignOnGrantsAdmin(t *testing.T) {
	setupRequired := func(srv *web.Server) bool {
		rec := doJSON(srv.Handler(), http.MethodGet, "/api/v1/session", nil, nil, "")
		var out domain.SessionInfo
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.SetupRequired
	}
	save := func(srv *web.Server, oc *domain.OIDCConfig) {
		cfg, err := srv.Store.GetConfig(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		cfg.OIDC = oc
		if err := srv.Store.SaveConfig(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	srv, _ := newTestServer(t, false)
	if !setupRequired(srv) {
		t.Fatal("a new server without single sign-on must ask for first-run setup")
	}
	oc := &domain.OIDCConfig{Enabled: true, Name: "Test IdP", Issuer: "https://idp.example", ClientID: "c",
		RedirectURL: "https://nas.example/api/v1/auth/oidc/callback", ViewerGroups: []string{"family"}}
	save(srv, oc)
	if !setupRequired(srv) {
		t.Fatal("single sign-on without an admin rule leaves nobody in charge: setup must still be asked")
	}
	oc.AdminGroups = []string{"admin"}
	save(srv, oc)
	if setupRequired(srv) {
		t.Fatal("single sign-on with an admin rule is a way in: setup must not be asked")
	}
}

func TestOIDCDiscoveryErrorHidesLogin(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no page for "+r.Host+" and "+r.Header.Get("Authorization"), http.StatusNotFound)
	}))
	defer other.Close()
	for issuer, why := range map[string]string{
		"https://alice:private-key@127.0.0.1:bad-port":                               "address of the identity provider is wrong",
		"https://alice:private-key@127.0.0.1:1":                                      "connection refused",
		strings.Replace(other.URL, "http://", "http://alice:private-key@", 1) + "/x": "gave no valid answer",
	} {
		srv, _, _ := oidcServer(t, func(o *domain.OIDCConfig) { o.Issuer = issuer })
		rec := doJSON(srv.Handler(), http.MethodGet, "/api/v1/auth/oidc/login?home", nil, nil, "")
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest || !strings.Contains(body, why) || strings.Contains(body, "alice") || strings.Contains(body, "private-key") || strings.Contains(body, "no page") {
			t.Errorf("%s: %d %s", issuer, rec.Code, body)
		}
	}
}
