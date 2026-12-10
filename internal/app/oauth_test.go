package app

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

var oauthNow = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func (f *fixture) oauthClient(t *testing.T, name string, now time.Time) OAuthClient {
	t.Helper()
	c, err := f.app.RegisterOAuthClient(ctx, OAuthClientInput{Name: name, RedirectURIs: []string{"http://127.0.0.1:1234/cb"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *fixture) oauthGrant(t *testing.T, c OAuthClient, role string, now time.Time) OAuthTokens {
	t.Helper()
	tok, err := f.app.CreateOAuthGrant(ctx, OAuthGrantInput{Client: c, Role: role, ApprovedBy: "admin", Resource: "https://shares.example.com/mcp"}, now)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestRedirectURIRules(t *testing.T) {
	for _, ok := range []string{"https://app.example.com/cb", "https://app.example.com/cb?x=1", "http://127.0.0.1:43210/callback",
		"http://localhost:1234/cb", "http://[::1]:9/cb", "https://app.example.com:8443/cb"} {
		if err := CheckRedirectURI(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "http://app.example.com/cb", "com.example.app:/cb", "myapp://cb", "https://app.example.com/cb#x",
		"https://u:p@app.example.com/cb", "https:///cb", "/cb", "https://app.example.com/a b", "https://app.example.com/é",
		"javascript:alert(1)", "data:text/html,x", "http://127.0.0.1.example.com/cb", "https://" + strings.Repeat("a", 2000) + ".example.com/"} {
		if err := CheckRedirectURI(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	reg := []string{"http://127.0.0.1:1234/cb", "https://app.example.com/cb?x=1"}
	for p, want := range map[string]bool{
		"http://127.0.0.1:1234/cb":           true,
		"http://127.0.0.1:5555/cb":           true, // a loopback port may change
		"http://127.0.0.1/cb":                true,
		"http://localhost:1234/cb":           false, // another host
		"http://127.0.0.1:1234/cb2":          false,
		"http://127.0.0.1:1234/cb?x=1":       false,
		"https://127.0.0.1:1234/cb":          false,
		"https://app.example.com/cb?x=1":     true,
		"https://app.example.com/cb":         false, // https compares exactly
		"https://app.example.com:443/cb?x=1": false,
		"https://APP.example.com/cb?x=1":     false,
	} {
		if MatchRedirectURI(reg, p) != want {
			t.Errorf("match %s: want %v", p, want)
		}
	}
	for _, bad := range []string{"", " lead", "trail ", "a\u0000b", "bell\u0007", "rtl‮override", "zero​width", strings.Repeat("x", 101)} {
		if CheckClientName(bad) == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if err := CheckClientName("Claude Code (Mac) – ünïcode"); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"http://example.com/c.json", "https://example.com", "https://example.com/", "https://example.com:8443/c.json",
		"https://example.com/a/../c.json", "https://example.com/c.json?x=1", "https://example.com/c.json#x", "https://u@example.com/c.json"} {
		if CheckClientMetadataURL(bad) == nil {
			t.Errorf("metadata URL %q accepted", bad)
		}
	}
	if err := CheckClientMetadataURL("https://example.com/oauth/client.json"); err != nil {
		t.Error(err)
	}
}

func TestOAuthStore(t *testing.T) {
	f := newFixture(t)
	if grants, err := f.app.OAuthGrants("", true, oauthNow); err != nil || len(grants) != 0 {
		t.Fatalf("no file is no grants: %v %v", grants, err)
	}
	c := f.oauthClient(t, "Client", oauthNow)
	tok := f.oauthGrant(t, c, KeyRoleAdmin, oauthNow)
	fi, err := os.Stat(f.app.OAuthPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	data, _ := os.ReadFile(f.app.OAuthPath())
	if strings.Contains(string(data), tok.Access) || strings.Contains(string(data), tok.Refresh[4:]) {
		t.Fatal("a token is stored")
	}
	p, st, err := f.app.AuthenticateOAuth(tok.Access, oauthNow.Add(time.Minute))
	if err != nil || st != OAuthTokenOK || p.Role != KeyRoleAdmin || p.Actor() != "oauth:Client ("+tok.GrantID+") for admin" {
		t.Fatalf("authenticate: %+v %v %v", p, st, err)
	}
	for _, wrong := range []string{"", tok.Refresh, tok.Access + "x", tok.Access[:len(tok.Access)-1], strings.ToUpper(tok.Access)} {
		if _, st, err := f.app.AuthenticateOAuth(wrong, oauthNow); st != OAuthTokenUnknown || err != nil {
			t.Errorf("%q: %v %v", wrong, st, err)
		}
	}
	if _, st, _ := f.app.AuthenticateOAuth(tok.Access, oauthNow.Add(OAuthAccessLife)); st != OAuthTokenExpired {
		t.Errorf("an hour later: %v", st)
	}
	// Rotation: each refresh retires the last; only the last eight are
	// remembered, so presenting one of those revokes the grant.
	refresh := tok.Refresh
	var old []string
	now := oauthNow
	for i := 0; i < 10; i++ {
		now = now.Add(time.Hour)
		next, err := f.app.RefreshOAuth(ctx, refresh, c.ID, "", now)
		if err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
		old = append(old, refresh)
		refresh = next.Refresh
	}
	// The oldest two are forgotten: invalid, but no revocation.
	if _, err := f.app.RefreshOAuth(ctx, old[0], c.ID, "", now); err == nil || !strings.Contains(err.Error(), "isn't valid") {
		t.Fatalf("forgotten token: %v", err)
	}
	if grants, _ := f.app.OAuthGrants("", true, now); len(grants) != 1 {
		t.Fatal("a forgotten token revoked the grant")
	}
	if _, err := f.app.RefreshOAuth(ctx, old[5], c.ID, "", now); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("reused token: %v", err)
	}
	if grants, _ := f.app.OAuthGrants("", true, now); len(grants) != 0 {
		t.Fatal("reuse left the grant")
	}

	// A refresh token lasts 90 days unused; then the grant is gone, and
	// the client goes with it once it has been idle as long.
	c2 := f.oauthClient(t, "Idle", now)
	tok2 := f.oauthGrant(t, c2, KeyRoleViewer, now)
	later := now.Add(OAuthRefreshIdle)
	if _, err := f.app.RefreshOAuth(ctx, tok2.Refresh, c2.ID, "", later); err == nil {
		t.Fatal("a refresh token outlived 90 days")
	}
	if _, ok, _ := f.app.LookupOAuthClient(c2.ID, later.Add(time.Second)); ok {
		t.Error("an idle client was kept")
	}
	// A client that never completed an authorization goes after a day.
	c3 := f.oauthClient(t, "Never", later)
	if _, ok, _ := f.app.LookupOAuthClient(c3.ID, later.Add(23*time.Hour)); !ok {
		t.Error("a new client went too soon")
	}
	if _, ok, _ := f.app.LookupOAuthClient(c3.ID, later.Add(24*time.Hour)); ok {
		t.Error("an unused client was kept past a day")
	}
}

func TestOAuthCaps(t *testing.T) {
	f := newFixture(t)
	now := oauthNow
	var first OAuthClient
	for i := 0; i < MaxOAuthClients; i++ {
		c := f.oauthClient(t, fmt.Sprintf("c%d", i), now)
		if i == 0 {
			first = c
			f.oauthGrant(t, c, KeyRoleViewer, now)
		}
		now = now.Add(time.Second)
	}
	// Full: a newcomer pushes out the oldest client that never had a grant,
	// once it is ten minutes old, and never one with a grant.
	if _, err := f.app.RegisterOAuthClient(ctx, OAuthClientInput{Name: "late", RedirectURIs: []string{"https://example.com/cb"}}, now); err == nil {
		t.Fatal("registered past the cap with every client younger than ten minutes")
	}
	now = now.Add(10 * time.Minute)
	if _, err := f.app.RegisterOAuthClient(ctx, OAuthClientInput{Name: "late", RedirectURIs: []string{"https://example.com/cb"}}, now); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := f.app.LookupOAuthClient(first.ID, now); !ok {
		t.Error("the client with a grant was dropped")
	}
	actx := WithActor(ctx, Actor{Name: "admin", Via: "web"})
	for i := 1; i < MaxOAuthGrants; i++ {
		f.oauthGrant(t, first, KeyRoleViewer, now)
	}
	if err := f.app.ApproveOAuth(actx, "x", KeyRoleViewer, now); codeOf(err) != CodeInvalid {
		t.Fatalf("approve past the cap: %v", err)
	}
	if _, err := f.app.CreateOAuthGrant(ctx, OAuthGrantInput{Client: first, Role: KeyRoleViewer, ApprovedBy: "admin", Resource: "r"}, now); err == nil {
		t.Fatal("grant past the cap")
	}
	if err := f.app.ApproveOAuth(actx, "x", "monitor", now); codeOf(err) != CodeInvalid {
		t.Fatalf("monitor role: %v", err)
	}
}

// A client whose app was disconnected no longer holds a place: when the list
// is full it makes room like one that never connected.
func TestOAuthCapDropsDisconnectedClient(t *testing.T) {
	f := newFixture(t)
	now := oauthNow
	gone := f.oauthClient(t, "gone", now)
	tok := f.oauthGrant(t, gone, KeyRoleViewer, now)
	if err := f.app.RevokeOAuthGrant(WithActor(ctx, Actor{Name: "admin", Via: "web"}), tok.GrantID, "", true, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(11 * time.Minute)
	for i := 1; i < MaxOAuthClients; i++ {
		f.oauthClient(t, fmt.Sprintf("c%d", i), now)
	}
	if _, err := f.app.RegisterOAuthClient(ctx, OAuthClientInput{Name: "late", RedirectURIs: []string{"https://example.com/cb"}}, now); err != nil {
		t.Fatalf("a disconnected client kept its place: %v", err)
	}
	if _, ok, _ := f.app.LookupOAuthClient(gone.ID, now); ok {
		t.Error("the disconnected client is still registered")
	}
}

// A damaged oauth.json is an error, never an empty list, and nothing is
// saved over it.
func TestOAuthFileDamaged(t *testing.T) {
	good := func() string {
		f := newFixture(t)
		f.oauthGrant(t, f.oauthClient(t, "Client", oauthNow), KeyRoleViewer, oauthNow)
		data, _ := os.ReadFile(f.app.OAuthPath())
		return string(data)
	}()
	for name, content := range map[string]string{
		"not JSON":       "{",
		"null":           "null",
		"no lists":       "{}",
		"unknown field":  strings.Replace(good, `"clients"`, `"extra": 1, "clients"`, 1),
		"trailing data":  good + "{}",
		"bad role":       strings.Replace(good, `"role": "viewer"`, `"role": "monitor"`, 1),
		"bad hash":       strings.Replace(good, `"accessHash": "`, `"accessHash": "x`, 1),
		"unknown client": strings.Replace(good, `"clientId": "`, `"clientId": "x`, 1),
		"bad redirect":   strings.Replace(good, `http://127.0.0.1:1234/cb`, `http://example.com/cb`, 1),
	} {
		f := newFixture(t)
		if err := os.WriteFile(f.app.OAuthPath(), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.OAuthGrants("", true, oauthNow); codeOf(err) != CodeInternal || !strings.Contains(err.Error(), "damaged") {
			t.Errorf("%s: list: %v", name, err)
		}
		if _, _, err := f.app.AuthenticateOAuth("dya_"+strings.Repeat("a", 52), oauthNow); err == nil {
			t.Errorf("%s: a damaged file authenticated as no grants", name)
		}
		// A token of the wrong shape cannot match, so the file is not read.
		if _, st, err := f.app.AuthenticateOAuth("dya_x", oauthNow); err != nil || st != OAuthTokenUnknown {
			t.Errorf("%s: a malformed token read the file: %v %v", name, st, err)
		}
		if _, err := f.app.RegisterOAuthClient(ctx, OAuthClientInput{Name: "n", RedirectURIs: []string{"https://example.com/cb"}}, oauthNow); err == nil {
			t.Errorf("%s: registered over a damaged file", name)
		}
		if data, _ := os.ReadFile(f.app.OAuthPath()); string(data) != content {
			t.Errorf("%s: the damaged file was changed", name)
		}
	}
}

func TestOAuthRevoke(t *testing.T) {
	f := newFixture(t)
	c := f.oauthClient(t, "Client", oauthNow)
	tok := f.oauthGrant(t, c, KeyRoleViewer, oauthNow)
	viewer := WithActor(ctx, Actor{Name: "sub:v", Via: "web"})
	if err := f.app.RevokeOAuthGrant(viewer, tok.GrantID, "sub:v", false, oauthNow); codeOf(err) != CodeNotFound {
		t.Fatalf("another's grant: %v", err)
	}
	if grants, _ := f.app.OAuthGrants("sub:v", false, oauthNow); len(grants) != 0 {
		t.Fatal("a viewer sees another's grant")
	}
	admin := WithActor(ctx, Actor{Name: "root", Via: "cli"})
	if err := f.app.RevokeOAuthGrant(admin, tok.GrantID, "", true, oauthNow); err != nil {
		t.Fatal(err)
	}
	if _, st, _ := f.app.AuthenticateOAuth(tok.Access, oauthNow); st != OAuthTokenUnknown {
		t.Fatal("a revoked token works")
	}
	entries, _ := f.app.AuditEntries(10)
	if len(entries) == 0 || entries[0].Action != "oauth.revoke" || entries[0].Target != "Client (viewer)" || entries[0].Actor != "root" || entries[0].Outcome != "ok" {
		t.Fatalf("audit %+v", entries)
	}
}

// A grant lasts a year from its approval, however often it is refreshed:
// then refresh fails with invalid_grant and the grant is gone.
func TestOAuthGrantLife(t *testing.T) {
	f := newFixture(t)
	c := f.oauthClient(t, "Yearly", oauthNow)
	tok := f.oauthGrant(t, c, KeyRoleViewer, oauthNow)
	refresh := tok.Refresh
	end := oauthNow.Add(OAuthGrantLife)
	now := oauthNow
	for now.Add(60 * 24 * time.Hour).Before(end) {
		now = now.Add(60 * 24 * time.Hour)
		next, err := f.app.RefreshOAuth(ctx, refresh, c.ID, "", now)
		if err != nil {
			t.Fatalf("refresh at %s: %v", now, err)
		}
		refresh = next.Refresh
		tok = next
	}
	// The last refresh before the end: the access token stops at the end.
	now = end.Add(-30 * time.Minute)
	next, err := f.app.RefreshOAuth(ctx, refresh, c.ID, "", now)
	if err != nil || next.ExpiresIn != 1800 {
		t.Fatalf("refresh near the end: %+v %v", next, err)
	}
	if _, st, _ := f.app.AuthenticateOAuth(next.Access, end.Add(-time.Second)); st != OAuthTokenOK {
		t.Fatalf("before the end: %v", st)
	}
	if _, st, _ := f.app.AuthenticateOAuth(next.Access, end); st == OAuthTokenOK {
		t.Fatal("an access token outlived its grant")
	}
	_, err = f.app.RefreshOAuth(ctx, next.Refresh, c.ID, "", end)
	var oe *OAuthError
	if !errors.As(err, &oe) || oe.Code != "invalid_grant" || !strings.Contains(oe.Desc, "approved more than 365 days ago") {
		t.Fatalf("refresh after a year: %v", err)
	}
	if grants, _ := f.app.OAuthGrants("", true, end); len(grants) != 0 {
		t.Fatalf("the grant outlived a year: %+v", grants)
	}
	if _, err := f.app.RefreshOAuth(ctx, next.Refresh, c.ID, "", end); err == nil {
		t.Fatal("refreshed a pruned grant")
	}
}

// Every grant one person approved goes at once, audited; others stay.
func TestRevokeOAuthGrantsApprovedBy(t *testing.T) {
	f := newFixture(t)
	c := f.oauthClient(t, "Mine", oauthNow)
	f.oauthGrant(t, c, KeyRoleAdmin, oauthNow)
	f.oauthGrant(t, c, KeyRoleViewer, oauthNow)
	other, err := f.app.CreateOAuthGrant(ctx, OAuthGrantInput{Client: c, Role: KeyRoleViewer, ApprovedBy: "sub:v", Resource: "https://shares.example.com/mcp"}, oauthNow)
	if err != nil {
		t.Fatal(err)
	}
	cli := WithActor(ctx, Actor{Name: "root", Via: "cli"})
	n, err := f.app.RevokeOAuthGrantsApprovedBy(cli, "admin", oauthNow)
	if err != nil || n != 2 {
		t.Fatalf("revoked %d: %v", n, err)
	}
	grants, _ := f.app.OAuthGrants("", true, oauthNow)
	if len(grants) != 1 || grants[0].ID != other.GrantID {
		t.Fatalf("left %+v", grants)
	}
	entries, _ := f.app.AuditEntries(10)
	revokes := 0
	for _, e := range entries {
		if e.Action == "oauth.revoke" && e.Actor == "root" && e.Outcome == "ok" && strings.HasPrefix(e.Target, "Mine (") {
			revokes++
		}
	}
	if revokes != 2 {
		t.Fatalf("audit %+v", entries)
	}
	if n, err := f.app.RevokeOAuthGrantsApprovedBy(cli, "admin", oauthNow); err != nil || n != 0 {
		t.Fatalf("again: %d %v", n, err)
	}
}

// A client's redirect URIs are capped together, so oauth.json stays small.
func TestOAuthRedirectBytesCap(t *testing.T) {
	long := "https://app.example.com/" + strings.Repeat("a", 1500)
	if err := CheckOAuthClient("n", "", []string{long, long}); err != nil {
		t.Fatalf("two long URIs: %v", err)
	}
	if err := CheckOAuthClient("n", "", []string{long, long, long}); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("three long URIs: %v", err)
	}
}
