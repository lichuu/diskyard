package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

// ownPasswordOnly is what every refusal to a member says.
const ownPasswordOnly = "This account can only manage its own share password."

// memberSignIn points the fake provider at one person who is a member and
// nothing else, signs them in, and returns them and their session cookie.
func memberSignIn(t *testing.T) (*oidcFixture, string) {
	t.Helper()
	f := newOIDCFixture(t, func(cfg *system.OIDCConfig) {
		cfg.AllowedSubjects = nil
		cfg.MemberSubjects = []string{"user-123"}
	})
	f.idp.Username = "dana"
	w := f.signIn(t)
	c := cookieNamed(w, cookieName)
	if c == nil {
		t.Fatalf("signing in as a member: %d %s", w.Code, w.Body)
	}
	return f, c.Value
}

// A person whose allow list says member signs in as a member, and the session
// says so: they have a share account of their own and nothing else.
func TestSignInAsAMember(t *testing.T) {
	f, cookie := memberSignIn(t)
	var sess map[string]any
	w := f.do("GET", "/api/session", "", cookie)
	decodeBody(t, w, &sess)
	if w.Code != http.StatusOK || sess["role"] != "member" || sess["person"] != true {
		t.Fatalf("session: %d %v", w.Code, sess)
	}
	// Signing in makes nothing. The name the provider sends is the one they
	// would get, and there are no shares until there is an account.
	var acct struct {
		User, Suggested, Blocked, Host string
		Shares                         []map[string]any
	}
	w = f.do("GET", "/api/me/share-account", "", cookie)
	decodeBody(t, w, &acct)
	if w.Code != http.StatusOK || acct.User != "" || acct.Suggested != "dana" ||
		acct.Blocked != "" || acct.Host == "" || len(acct.Shares) != 0 {
		t.Fatalf("own account after signing in: %d %+v", w.Code, acct)
	}
}

// The person's first password makes their own share account; after that they
// see the shares their account may open, and the user list shows the person.
func TestMemberMakesAndManagesTheirOwnShareAccount(t *testing.T) {
	f, cookie := memberSignIn(t)
	sh := model.Share{Name: "media", Path: filepath.Join(f.dir, "mnt", "media"),
		SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic}}
	if _, err := f.srv.App.CreateShareLatest(context.Background(), sh); err != nil {
		t.Fatal(err)
	}
	if w := f.do("PUT", "/api/me/share-account/password", `{"password":"a good password"}`, cookie); w.Code != http.StatusNoContent {
		t.Fatalf("first password: %d %s", w.Code, w.Body)
	}
	var acct struct {
		User, Suggested string
		Shares          []struct{ Name, Comment, Access string }
	}
	w := f.do("GET", "/api/me/share-account", "", cookie)
	decodeBody(t, w, &acct)
	if w.Code != http.StatusOK || acct.User != "dana" || acct.Suggested != "" ||
		len(acct.Shares) != 1 || acct.Shares[0].Name != "media" || acct.Shares[0].Access != "write" {
		t.Fatalf("own account after the password: %d %+v", w.Code, acct)
	}
	// The account is in the user list with the person on it, because the same
	// person is signed in.
	admin := f.login(t)
	if p := personInList(t, f.fixture, admin, "dana"); p == nil || p.Email != "admin@example.com" ||
		!p.SignedIn || p.LastSeen == "" {
		t.Fatalf("the user list: %+v", p)
	}
	// A second password changes the same account and makes no new one.
	if w := f.do("PUT", "/api/me/share-account/password", `{"password":"a second good password"}`, cookie); w.Code != http.StatusNoContent {
		t.Fatalf("second password: %d %s", w.Code, w.Body)
	}
	if p := personInList(t, f.fixture, admin, "dana"); p == nil {
		t.Fatal("the second password lost the link")
	}
	// A password that is too short is refused with what to do about it.
	wantError(t, f.do("PUT", "/api/me/share-account/password", `{"password":"short"}`, cookie),
		http.StatusUnprocessableEntity, "invalid")
	// The audit log says who made the account and never says the password.
	data, _ := os.ReadFile(f.srv.App.AuditPath())
	if !strings.Contains(string(data), `"user.add"`) || !strings.Contains(string(data), "dana") ||
		strings.Contains(string(data), "good password") {
		t.Fatalf("audit log:\n%s", data)
	}
}

// personInList is what the user list says about one share user: nil when no
// person is linked to it.
type personInfo struct {
	Email    string
	SignedIn bool
	LastSeen string
}

func personInList(t *testing.T, f *fixture, cookie, name string) *personInfo {
	t.Helper()
	var state struct {
		Users []struct {
			Name   string
			Person *personInfo
		}
	}
	w := f.do("GET", "/api/state", "", cookie)
	decodeBody(t, w, &state)
	for _, u := range state.Users {
		if u.Name == name {
			return u.Person
		}
	}
	b, _ := json.Marshal(state.Users)
	t.Fatalf("no share user %q in %s", name, b)
	return nil
}

// An account with a password of their own is not a way into the console: the
// same person who is a member is refused everything else.
func TestMemberRefusedEverywhereElse(t *testing.T) {
	f, cookie := memberSignIn(t)
	wantError(t, f.do("GET", "/api/state", "", cookie), http.StatusForbidden, "forbidden")
	wantError(t, f.do("GET", "/api/audit", "", cookie), http.StatusForbidden, "forbidden")
	wantError(t, f.do("POST", "/api/apply", "{}", cookie), http.StatusForbidden, "forbidden")
	wantError(t, f.do("PUT", "/api/users/media/person", `{"email":"dana@example.com"}`, cookie),
		http.StatusForbidden, "forbidden")
	// The sentence says what the account is for.
	if w := f.do("GET", "/api/state", "", cookie); !strings.Contains(w.Body.String(), ownPasswordOnly) {
		t.Fatalf("refusal: %s", w.Body)
	}
	// Their own routes are not refused that way, and signing out works.
	if w := f.do("GET", "/api/me/share-account", "", cookie); w.Code == http.StatusForbidden {
		t.Fatalf("their own account: %d %s", w.Code, w.Body)
	}
	if w := f.do("POST", "/api/logout", "", cookie); w.Code != http.StatusNoContent {
		t.Fatalf("logout: %d %s", w.Code, w.Body)
	}
	// The refusal is in the audit log, as every refusal is.
	data, _ := os.ReadFile(f.srv.App.AuditPath())
	var line map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err)
		}
		if e["action"] == "request" && e["target"] == "GET /api/state" {
			line = e
		}
	}
	if line == nil || line["outcome"] != "forbidden" || line["actor"] != "sub:user-123 <admin@example.com>" {
		t.Fatalf("no audit line for the refusal:\n%s", data)
	}
}

// Only a session that came from a person has a share account of their own: a
// key is not a person. (An app's token cannot reach these routes at all: it
// is issued for /mcp and refused here, as "Only a person who signs in".)
func TestNotAPersonHasNoShareAccount(t *testing.T) {
	f := newFixture(t, true)
	key, _, err := f.srv.App.CreateKey(app.WithActor(context.Background(), app.Actor{Name: "test", Via: "cli"}),
		"own-account-probe", app.KeyRoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2]string{{"GET", "/api/me/share-account"}, {"PUT", "/api/me/share-account/password"}} {
		w := f.do(r[0], r[1], `{"password":"a good password"}`, "", bearer(key)...)
		wantError(t, w, http.StatusNotFound, "not_found")
		if !strings.Contains(w.Body.String(), "has a share account of their own") {
			t.Errorf("%s %s: %s", r[0], r[1], w.Body)
		}
	}
	o := oauthFixture(t)
	_, tok := o.connect(t, o.login(t), "viewer")
	wantError(t, o.do("GET", "/api/me/share-account", "", "", bearer(tok.Access)...),
		http.StatusUnauthorized, "unauthorized")
	// A viewer signed in with a password is not a person either, and still
	// cannot change anything else.
	v := newFixture(t, true)
	token, err := v.srv.newSession("sub:viewer-1 <v@example.com>", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	w := v.do("PUT", "/api/me/share-account/password", `{"password":"a good password"}`, token)
	wantError(t, w, http.StatusNotFound, "not_found")
}

// A person in the viewer lists is a viewer first: their own password is
// something even a viewer may change, and nothing else opens up for them.
func TestViewerPersonManagesTheirOwnPasswordToo(t *testing.T) {
	f := newOIDCFixture(t, func(cfg *system.OIDCConfig) {
		cfg.AllowedSubjects = nil
		cfg.ViewerSubjects = []string{"user-123"}
	})
	f.idp.Username = "dana"
	w := f.signIn(t)
	c := cookieNamed(w, cookieName)
	if c == nil {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body)
	}
	if sess := f.do("GET", "/api/session", "", c.Value); !strings.Contains(sess.Body.String(), `"role":"viewer"`) {
		t.Fatalf("a person in the viewer lists: %s", sess.Body)
	}
	if w := f.do("PUT", "/api/me/share-account/password", `{"password":"a good password"}`, c.Value); w.Code != http.StatusNoContent {
		t.Fatalf("own password as a viewer: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/api/apply", "{}", c.Value), http.StatusForbidden, "forbidden")
	wantError(t, f.do("POST", "/api/users", `{"name":"other","password":"a good password"}`, c.Value),
		http.StatusForbidden, "forbidden")
	// The account they made is theirs, and still shows the person.
	if p := personInList(t, f.fixture, f.login(t), "dana"); p == nil || !p.SignedIn {
		t.Fatalf("the viewer's own account: %+v", p)
	}
}

// An admin links a share user to an address; the person takes the link by
// signing in with that address vouched for, and the admin can take it away
// again. The share user and their password stay either way.
func TestAdminLinksAPersonToAShareUser(t *testing.T) {
	f, _ := memberSignIn(t)
	admin := f.login(t)
	if err := f.srv.App.AddUser(context.Background(), "dana", "an existing password"); err != nil {
		t.Fatal(err)
	}
	// Refused: no such share user, and not an address.
	wantError(t, f.do("PUT", "/api/users/nobody/person", `{"email":"someone@example.com"}`, admin),
		http.StatusNotFound, "not_found")
	wantError(t, f.do("PUT", "/api/users/dana/person", `{"email":"dana at home"}`, admin),
		http.StatusUnprocessableEntity, "invalid")
	if w := f.do("PUT", "/api/users/dana/person", `{"email":"Dana@Example.com"}`, admin); w.Code != http.StatusNoContent {
		t.Fatalf("link: %d %s", w.Code, w.Body)
	}
	// The link waits: nobody has signed in with that address yet.
	if p := personInList(t, f.fixture, admin, "dana"); p == nil || p.SignedIn || p.LastSeen != "" {
		t.Fatalf("a link nobody has taken: %+v", p)
	}
	// The provider vouches for the address and the person signs in.
	f.idp.Email, f.idp.EmailVerified = "dana@example.com", true
	w := f.signIn(t)
	c := cookieNamed(w, cookieName)
	if c == nil {
		t.Fatalf("sign-in after the link: %d %s", w.Code, w.Body)
	}
	if got := f.do("GET", "/api/me/share-account", "", c.Value); !strings.Contains(got.Body.String(), `"user":"dana"`) {
		t.Fatalf("the link was not taken: %d %s", got.Code, got.Body)
	}
	if p := personInList(t, f.fixture, admin, "dana"); p == nil || !p.SignedIn || p.LastSeen == "" {
		t.Fatalf("after the sign-in: %+v", p)
	}
	// Removing the link leaves the share user alone, and twice is too often.
	if w := f.do("DELETE", "/api/users/dana/person", "", admin); w.Code != http.StatusNoContent {
		t.Fatalf("unlink: %d %s", w.Code, w.Body)
	}
	if p := personInList(t, f.fixture, admin, "dana"); p != nil {
		t.Fatalf("the link outlived the unlink: %+v", p)
	}
	wantError(t, f.do("DELETE", "/api/users/dana/person", "", admin), http.StatusNotFound, "not_found")
	if users, err := f.srv.App.Users(context.Background()); err != nil || len(users) != 1 || users[0].Name != "dana" {
		t.Fatalf("the share user: %+v %v", users, err)
	}
}
