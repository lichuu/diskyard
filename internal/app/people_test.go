package app

import (
	"os"
	"strings"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// The provider these tests say is configured, and the person it signs in.
const testIssuer = "https://id.example.com"

// personFixture is an ordinary fixture with single sign-on configured: with no
// issuer, no link counts.
func personFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.app.Sys.Cfg.OIDC = &system.OIDCConfig{Issuer: testIssuer, ClientID: "x", RedirectURL: "https://shares.example.com/api/oidc/callback"}
	return f
}

// danaPerson is the person the fake provider signs in here: the name of the
// account they would get is the claim in another case on purpose.
func danaPerson() Person {
	return Person{
		Issuer: testIssuer, Subject: "user-1", Email: "dana@example.com",
		Username: "Dana", EmailVerified: true,
	}
}

// userPerson is what the user list says about one share user: nil when no
// person is linked to it.
func userPerson(t *testing.T, f *fixture, name string) *PersonInfo {
	t.Helper()
	users, err := f.app.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if u.Name == name {
			return u.Person
		}
	}
	t.Fatalf("no share user %q in %+v", name, users)
	return nil
}

func TestFirstPasswordMakesTheUserAndTheLink(t *testing.T) {
	f := personFixture(t)
	p := danaPerson()
	actx := WithActor(ctx, Actor{Name: "sub:user-1 <dana@example.com>", Via: "web"})
	if err := f.app.SetMyPassword(actx, p, "a good password"); err != nil {
		t.Fatal(err)
	}
	users, err := f.app.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 || users[0].Name != "dana" || !users[0].Managed {
		t.Fatalf("users %+v", users)
	}
	if users[0].Person == nil || users[0].Person.Email != "dana@example.com" ||
		!users[0].Person.SignedIn || users[0].Person.LastSeen == "" {
		t.Fatalf("person %+v", users[0].Person)
	}
	if fi, err := os.Stat(f.app.PeoplePath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("people.json mode: %v %v", fi, err)
	}
	// The account is the claim in lower case, and the audit line says who did
	// it. The password is in no line of the log.
	if strings.Contains(fileOrEmpty(f.app.AuditPath()), "a good password") {
		t.Fatal("the password is in the audit log")
	}
	entries, err := f.app.AuditEntries(20)
	if err != nil {
		t.Fatal(err)
	}
	var added bool
	for _, e := range entries {
		if e.Action == "user.add" {
			added = true
			if e.Target != "dana" || e.Outcome != "ok" || e.Actor != "sub:user-1 <dana@example.com>" || e.Via != "web" {
				t.Fatalf("audit line %+v", e)
			}
		}
	}
	if !added {
		t.Fatalf("no user.add line: %+v", entries)
	}

	// The next time, the same account's password is what changes.
	if err := f.app.SetMyPassword(actx, p, "another good password"); err != nil {
		t.Fatal(err)
	}
	if users, err := f.app.Users(ctx); err != nil || len(users) != 1 {
		t.Fatalf("users %+v %v", users, err)
	}
	entries, _ = f.app.AuditEntries(20)
	var changed bool
	for _, e := range entries {
		if e.Action == "user.password" && e.Target == "dana" {
			changed = true
		}
	}
	if !changed {
		t.Fatalf("no user.password line: %+v", entries)
	}

	// A password that is too short is refused and changes nothing.
	if err := f.app.SetMyPassword(actx, p, "short"); err == nil {
		t.Fatal("a short password was accepted")
	}

	// Removing the person's own account is an admin's act, and it removes the
	// link with it.
	if err := f.app.DeleteUser(actx, "dana"); err != nil {
		t.Fatal(err)
	}
	if data := fileOrEmpty(f.app.PeoplePath()); strings.Contains(data, "dana") {
		t.Fatalf("the link outlived the user: %s", data)
	}
}

func TestOwnAccountNameRefused(t *testing.T) {
	f := personFixture(t)
	actx := WithActor(ctx, Actor{Name: "admin", Via: "web"})
	f.addUser(t, "taken")
	for _, tt := range []struct{ name, username, want string }{
		{"no claim", "", "didn't send a user name"},
		{"a name with a space", "dana smith", "can't be used as a share account name"},
		{"a system account", "root", "already exists on the server"},
		{"an existing share user", "taken", "already exists on the server"},
		{"too long", strings.Repeat("dana", 20), "can't be used as a share account name"},
	} {
		p := danaPerson()
		p.Username = tt.username
		err := f.app.SetMyPassword(actx, p, "a good password")
		wantCode(t, err, CodeInvalid, tt.want)
		// And nothing was made: no share user, no link.
		if data := fileOrEmpty(f.app.PeoplePath()); data != "" {
			t.Errorf("%s: people.json is %s", tt.name, data)
		}
	}
	if users, err := f.app.Users(ctx); err != nil || len(users) != 1 || users[0].Name != "taken" {
		t.Fatalf("a refused name still made something: %+v %v", users, err)
	}
}

func TestAdminLinkIsTakenOnceByAVerifiedAddress(t *testing.T) {
	f := personFixture(t)
	f.addUser(t, "dana")
	f.addUser(t, "bob")
	actx := WithActor(ctx, Actor{Name: "admin", Via: "web"})
	if err := f.app.LinkUser(actx, "dana", "Dana@Example.com"); err != nil {
		t.Fatal(err)
	}
	// The link is there, and nobody has signed in to it.
	if p := userPerson(t, f, "dana"); p == nil || p.SignedIn || p.LastSeen != "" || !strings.EqualFold(p.Email, "Dana@Example.com") {
		t.Fatalf("link before any sign-in: %+v", p)
	}
	// Refused: the same user twice, an address another link holds, a user
	// there is not, and something that is not an address.
	for _, bad := range [][2]string{
		{"dana", "dana@example.com"},     // already linked
		{"bob", "dana@example.com"},      // the address is taken
		{"ghost", "someone@example.com"}, // no such share user
		{"bob", "not an address"},
		{"bob", ""},
	} {
		if err := f.app.LinkUser(actx, bad[0], bad[1]); err == nil {
			t.Errorf("linking %q to %q was accepted", bad[0], bad[1])
		}
	}

	// An address the provider does not vouch for does not take the link.
	p := danaPerson()
	p.Subject, p.EmailVerified = "someone-else", false
	if err := f.app.NoteSignIn(ctx, p); err != nil {
		t.Fatal(err)
	}
	if p := userPerson(t, f, "dana"); p == nil || p.SignedIn {
		t.Fatal("an unverified address took the link")
	}

	// A verified address does, however the address is spelled, and only for
	// the person who took it.
	p.Subject, p.Email, p.EmailVerified = "user-1", "DANA@example.com", true
	if err := f.app.NoteSignIn(ctx, p); err != nil {
		t.Fatal(err)
	}
	if p := userPerson(t, f, "dana"); p == nil || !p.SignedIn || p.LastSeen == "" {
		t.Fatalf("the verified address did not take the link: %+v", p)
	}
	// Another person with the same address gets nothing: the link is bound.
	other := danaPerson()
	other.Subject, other.Username = "user-2", "someone-else"
	if err := f.app.NoteSignIn(ctx, other); err != nil {
		t.Fatal(err)
	}
	acct, err := f.app.MyShareAccount(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if acct.User != "" {
		t.Fatalf("another person has the same share account: %+v", acct)
	}
	// The person who owns it keeps it, and their sign-in updates it.
	if acct, err = f.app.MyShareAccount(ctx, p); err != nil || acct.User != "dana" {
		t.Fatalf("the person who took the link lost it: %+v %v", acct, err)
	}

	// Unlinking leaves the share user alone.
	if err := f.app.UnlinkUser(actx, "dana"); err != nil {
		t.Fatal(err)
	}
	if p := userPerson(t, f, "dana"); p != nil {
		t.Fatalf("the link outlived the unlink: %+v", p)
	}
	if users, err := f.app.Users(ctx); err != nil || len(users) != 2 {
		t.Fatalf("unlinking removed a share user: %+v %v", users, err)
	}
	if err := f.app.UnlinkUser(actx, "dana"); err == nil {
		t.Fatal("unlinking twice worked")
	}
}

func TestLinkFromAnotherProviderIsIgnored(t *testing.T) {
	f := personFixture(t)
	p := danaPerson()
	if err := f.app.SetMyPassword(ctx, p, "a good password"); err != nil {
		t.Fatal(err)
	}
	// The provider changes: the same subject at another issuer has no share
	// account, and the old link goes at the next write.
	f.app.Sys.Cfg.OIDC.Issuer = "https://id.new.example.com"
	acct, err := f.app.MyShareAccount(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if acct.User != "" {
		t.Fatalf("a link from another provider counted: %+v", acct)
	}
	if p := userPerson(t, f, "dana"); p != nil {
		t.Fatalf("the user list still shows the old link: %+v", p)
	}
	f.addUser(t, "bob")
	if err := f.app.LinkUser(ctx, "bob", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	if data := fileOrEmpty(f.app.PeoplePath()); strings.Contains(data, testIssuer) {
		t.Fatalf("the old link was not removed: %s", data)
	}
}

func TestMyShareAccountListsWhatTheUserMayOpen(t *testing.T) {
	f := personFixture(t)
	p := danaPerson()
	if err := f.app.SetMyPassword(ctx, p, "a good password"); err != nil {
		t.Fatal(err)
	}
	// One share of each kind, with and without dana listed.
	shares := []model.Share{}
	f.addUser(t, "other") // a private share lists at least one user
	for _, sh := range []struct {
		name   string
		access string
		perm   string
		smb    bool
	}{
		{"public", model.AccessPublic, "", true},
		{"secure", model.AccessSecure, "", true},
		{"securerw", model.AccessSecure, model.PermRW, true},
		{"privatenone", model.AccessPrivate, "", true},
		{"privatero", model.AccessPrivate, model.PermRO, true},
		{"privaterw", model.AccessPrivate, model.PermRW, true},
		{"off", model.AccessSecure, "", false},
	} {
		s := f.share(sh.name, sh.name)
		if err := os.MkdirAll(s.Path, 0o755); err != nil {
			t.Fatal(err)
		}
		s.SMB.Access, s.SMB.Enabled = sh.access, sh.smb
		if sh.access != model.AccessPublic {
			// A private share lists at least one user, and only a secure or
			// private one lists any.
			s.SMB.Users = map[string]string{"other": model.PermRW}
			if sh.perm != "" {
				s.SMB.Users["dana"] = sh.perm
			}
		}
		shares = append(shares, s)
	}
	for _, sh := range shares {
		if _, err := f.app.CreateShareLatest(ctx, sh); err != nil {
			t.Fatal(err)
		}
	}
	acct, err := f.app.MyShareAccount(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if acct.User != "dana" || acct.Suggested != "" || acct.Blocked != "" || acct.Host == "" {
		t.Fatalf("account %+v", acct)
	}
	want := map[string]string{
		"public": "write", "secure": "read", "securerw": "write",
		"privatero": "read", "privaterw": "write",
	}
	if len(acct.Shares) != len(want) {
		t.Fatalf("shares %+v, want %d", acct.Shares, len(want))
	}
	for _, s := range acct.Shares {
		if want[s.Name] != s.Access {
			t.Errorf("share %q is %q, want %q", s.Name, s.Access, want[s.Name])
		}
	}
	// Without a share account there are no shares, and a name to make one with.
	other := danaPerson()
	other.Subject, other.Username = "user-2", "eve"
	if acct, err := f.app.MyShareAccount(ctx, other); err != nil ||
		acct.User != "" || acct.Suggested != "eve" || len(acct.Shares) != 0 {
		t.Fatalf("account without a user: %+v %v", acct, err)
	}
}

func TestDamagedPeopleFileIsAnError(t *testing.T) {
	f := personFixture(t)
	if err := os.WriteFile(f.app.PeoplePath(), []byte(`{"people": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Users(ctx); err == nil {
		t.Fatal("a damaged file read as no links")
	}
	if err := f.app.SetMyPassword(ctx, danaPerson(), "a good password"); err == nil {
		t.Fatal("a damaged file was written over")
	}
	// A link twice to the same share user is damage too: a person may have
	// only one account, and an account only one person.
	for _, body := range []string{
		`{"people": [{"user":"dana","email":"d@example.com","issuer":"","subject":"","by":"admin","linkedAt":"2026-01-01T00:00:00Z","lastSeen":""},{"user":"dana","email":"other@example.com","issuer":"","subject":"","by":"admin","linkedAt":"2026-01-01T00:00:00Z","lastSeen":""}]}`,
		`{"people": [{"user":"dana","email":"d@example.com","issuer":"https://x","subject":"s","by":"self","linkedAt":"2026-01-01T00:00:00Z","lastSeen":""},{"user":"bob","email":"other@example.com","issuer":"https://x","subject":"s","by":"self","linkedAt":"2026-01-01T00:00:00Z","lastSeen":""}]}`,
		`{"people": [{"user":"dana","email":"d@example.com","issuer":"","subject":"","by":"someone","linkedAt":"2026-01-01T00:00:00Z","lastSeen":""}]}`,
		`{"people": [{"user":"dana","email":"d@example.com","issuer":"","subject":"","by":"admin","linkedAt":"","lastSeen":""}]}`,
	} {
		if err := os.WriteFile(f.app.PeoplePath(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.Users(ctx); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

// An address an admin linked is nobody's until that person signs in: a
// session that was already open does not get the account by its address.
func TestAdminLinkWaitsForASignIn(t *testing.T) {
	f := personFixture(t)
	f.addUser(t, "shared")
	if err := f.app.LinkUser(ctx, "shared", "dana@example.com"); err != nil {
		t.Fatal(err)
	}
	p := danaPerson()
	acct, err := f.app.MyShareAccount(ctx, p)
	if err != nil || acct.User != "" {
		t.Fatalf("the link counted before a sign-in: %+v %v", acct, err)
	}
	if err := f.app.NoteSignIn(ctx, p); err != nil {
		t.Fatal(err)
	}
	if acct, err = f.app.MyShareAccount(ctx, p); err != nil || acct.User != "shared" {
		t.Fatalf("the sign-in did not take the link: %+v %v", acct, err)
	}
}

// A person whose address changes to one another link holds keeps their old
// address in the file: two links to one address would read as damage and
// take the whole user list down with it.
func TestSignInNeverTakesAnAddressAnotherLinkHolds(t *testing.T) {
	f := personFixture(t)
	p := danaPerson()
	if err := f.app.SetMyPassword(ctx, p, "a good password"); err != nil {
		t.Fatal(err)
	}
	f.addUser(t, "bob")
	if err := f.app.LinkUser(ctx, "bob", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	// Verified or not, the address of someone else's link is not theirs.
	for _, verified := range []bool{false, true} {
		p.Email, p.EmailVerified = "Bob@example.com", verified
		if err := f.app.NoteSignIn(ctx, p); err != nil {
			t.Fatal(err)
		}
		if got := userPerson(t, f, "dana"); got == nil || got.Email != "dana@example.com" {
			t.Fatalf("verified=%v: dana's link is now %+v", verified, got)
		}
		if got := userPerson(t, f, "bob"); got == nil || got.SignedIn {
			t.Fatalf("verified=%v: someone with a share account of their own took bob's link: %+v", verified, got)
		}
	}
	// An address nobody holds does follow the provider.
	p.Email = "dana@new.example.com"
	if err := f.app.NoteSignIn(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := userPerson(t, f, "dana"); got == nil || got.Email != "dana@new.example.com" {
		t.Fatalf("the address did not follow the provider: %+v", got)
	}
}

// A share user removed behind diskyard's back takes its link with it: the
// person is offered a new account, not a password change that cannot work.
func TestLinkToAVanishedUserDoesNotCount(t *testing.T) {
	f := personFixture(t)
	p := danaPerson()
	if err := f.app.SetMyPassword(ctx, p, "a good password"); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Sys.DeleteUser(ctx, "dana"); err != nil {
		t.Fatal(err)
	}
	acct, err := f.app.MyShareAccount(ctx, p)
	if err != nil || acct.User != "" || acct.Suggested != "dana" {
		t.Fatalf("after the user vanished: %+v %v", acct, err)
	}
	if err := f.app.SetMyPassword(ctx, p, "another good password"); err != nil {
		t.Fatal(err)
	}
	if acct, err = f.app.MyShareAccount(ctx, p); err != nil || acct.User != "dana" {
		t.Fatalf("the account was not made again: %+v %v", acct, err)
	}
	if _, err := f.app.Users(ctx); err != nil {
		t.Fatalf("the links file no longer reads: %v", err)
	}
}

// A name typed in another case is stored as the host has it, so the file
// still reads afterwards.
func TestLinkStoresTheNameAsTheHostHasIt(t *testing.T) {
	f := personFixture(t)
	f.addUser(t, "dana")
	if err := f.app.LinkUser(ctx, "DANA", "dana@example.com"); err != nil {
		t.Fatal(err)
	}
	if got := userPerson(t, f, "dana"); got == nil || got.Email != "dana@example.com" {
		t.Fatalf("link: %+v", got)
	}
}
