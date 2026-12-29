package auth_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// Guesses sent at the same time must not all pass before the first fails.
func TestRateLimitHoldsUnderConcurrency(t *testing.T) {
	rl := auth.NewRateLimiter(5, time.Minute, 4)
	var passed atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rl.Allow("192.0.2.1") {
				passed.Add(1)
			}
		}()
	}
	wg.Wait()
	if passed.Load() != 5 {
		t.Fatalf("%d attempts passed, want 5", passed.Load())
	}
	// Giving one back buys one, not five.
	rl.Release("192.0.2.1")
	if !rl.Allow("192.0.2.1") || rl.Allow("192.0.2.1") {
		t.Error("a released attempt did not buy exactly one more")
	}
	// One IPv6 host holds a /64.
	for range 5 {
		rl.Allow("2001:db8::1")
	}
	if rl.Allow("2001:db8::2") {
		t.Error("another address of the same /64 got its own attempts")
	}
	if !rl.Allow("2001:db8:0:1::1") {
		t.Error("another /64 was throttled")
	}
}

// An assistant never holds more than the person who approved it.
func TestDemotedAdminLosesAdminAssistants(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "d.db"), filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := auth.NewManager(st)
	for _, n := range []string{"root1", "alice"} {
		if _, err := m.CreateAccount(ctx, n, domain.RoleAdmin, "long-password"); err != nil {
			t.Fatal(err)
		}
	}
	full, _, err := m.ConnectAssistant(ctx, "c1", "Assistant", "alice", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	read, _, err := m.ConnectAssistant(ctx, "c2", "Reader", "alice", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetAccountRole(ctx, "alice", domain.RoleViewer); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AuthenticateBearer(ctx, full.AccessToken); err == nil {
		t.Error("the admin assistant of a demoted admin still works")
	}
	if _, _, err := m.RefreshAssistant(ctx, "c1", full.RefreshToken); err == nil {
		t.Error("the admin assistant of a demoted admin got new tokens")
	}
	if _, _, err := m.RefreshAssistant(ctx, "c2", read.RefreshToken); err != nil {
		t.Errorf("the read assistant was disconnected: %v", err)
	}

	// The role is checked at every refresh too, however it changed.
	late, _, err := m.ConnectAssistant(ctx, "c3", "Assistant", "alice", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.RefreshAssistant(ctx, "c3", late.RefreshToken); err == nil {
		t.Error("refresh gave a viewer's assistant admin")
	}
}

// A new password signs everyone else out, also whoever was signing in with the
// old one at that moment: checking a password takes a while.
func TestSignInDuringAPasswordChangeDoesNotOutliveIt(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "d.db"), filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := auth.NewManager(st)
	if _, err := m.CreateAccount(ctx, "alice", domain.RoleAdmin, "old-password"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var tokens []string
	var changed atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !changed.Load() {
				tok, _, err := m.LoginPassword(ctx, "192.0.2.1", "alice", "old-password")
				if err != nil {
					continue
				}
				mu.Lock()
				tokens = append(tokens, tok)
				mu.Unlock()
			}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	err = m.SetAccountPassword(ctx, "alice", "new-password", false, nil)
	changed.Store(true)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) == 0 {
		t.Fatal("nobody signed in before the change")
	}
	for _, tok := range tokens {
		if _, err := m.AuthenticateCookie(ctx, tok); err == nil {
			t.Error("a session opened with the old password outlived the change")
		}
	}
	if _, _, err := m.LoginPassword(ctx, "192.0.2.2", "alice", "new-password"); err != nil {
		t.Errorf("the new password does not sign in: %v", err)
	}
}

// What a person holds goes with the account: also the browsers that get its
// alerts and an assistant that was approved but not connected yet.
func TestDeletedAccountKeepsNothing(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "d.db")
	st, err := store.Open(path, filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := auth.NewManager(st)
	held := map[string]heldAccess{}
	for _, n := range []string{"alice", "bob"} {
		held[n] = giveAccess(t, st, m, path, n)
	}
	if err := m.DeleteAccount(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if got := held["alice"].left(t, st, m); len(got) != 0 {
		t.Errorf("a deleted account still has: %v", got)
	}
	if got := held["bob"].left(t, st, m); len(got) != 4 {
		t.Errorf("another account only has: %v", got)
	}
}

// A new password signs out and disconnects, but the person's own browsers keep
// getting alerts.
func TestNewPasswordKeepsBrowserAlerts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "d.db")
	st, err := store.Open(path, filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := auth.NewManager(st)
	held := giveAccess(t, st, m, path, "alice")
	if err := m.SetAccountPassword(ctx, "alice", "another-password", false, nil); err != nil {
		t.Fatal(err)
	}
	if got := held.left(t, st, m); !slices.Equal(got, []string{"browser alerts"}) {
		t.Errorf("after a new password the account has %v, want only browser alerts", got)
	}
}

// An approval given as an admin is not redeemable after losing that role.
func TestNewRoleDropsUnusedAssistantCodes(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "d.db")
	st, err := store.Open(path, filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := auth.NewManager(st)
	held := giveAccess(t, st, m, path, "alice")
	if err := m.SetAccountRole(ctx, "alice", domain.RoleViewer); err != nil {
		t.Fatal(err)
	}
	if got := held.left(t, st, m); !slices.Equal(got, []string{"session", "assistant", "browser alerts"}) {
		t.Errorf("after a new role the account has %v", got)
	}
}

// When a part cannot be removed, nothing is: an account that is gone while its
// assistants still work could not be deleted again.
func TestAccountChangesAreAllOrNothing(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "d.db")
	st, err := store.Open(path, filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := auth.NewManager(st)
	held := giveAccess(t, st, m, path, "alice")
	raw, err := store.OpenRawForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`CREATE TRIGGER broken BEFORE DELETE ON oauth_grants BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	_ = raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	for what, change := range map[string]func() error{
		"delete":   func() error { return m.DeleteAccount(ctx, "alice") },
		"password": func() error { return m.SetAccountPassword(ctx, "alice", "another-password", false, nil) },
		"passwd":   func() error { return m.SetAccountPassword(ctx, "alice", "another-password", true, nil) },
		"own password": func() error {
			return m.ChangeOwnPassword(ctx, "192.0.2.1", "alice", "long-password", "another-password", nil)
		},
	} {
		if err := change(); err == nil {
			t.Errorf("%s: no error", what)
		}
		if got := held.left(t, st, m); len(got) != 4 {
			t.Errorf("%s failed and left only: %v", what, got)
		}
		if _, _, err := m.LoginPassword(ctx, "192.0.2.1", "alice", "long-password"); err != nil {
			t.Errorf("%s failed, but the old password is gone: %v", what, err)
		}
	}
}

// An alert must not reach the browser of a revoked key.
func TestDeletedKeyLosesBrowserAlerts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "d.db"), filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := auth.NewManager(st)
	ids := map[string]string{}
	for _, n := range []string{"phone", "tablet"} {
		k, tok, err := m.CreateAPIKey(ctx, n, []string{"read"})
		if err != nil {
			t.Fatal(err)
		}
		who, err := m.AuthenticateBearer(ctx, tok)
		if err != nil {
			t.Fatal(err)
		}
		saveBrowser(t, st, who.Actor)
		ids[n] = k.ID
	}
	if err := st.DeleteAPIKey(ctx, ids["phone"]); err != nil {
		t.Fatal(err)
	}
	subs, err := st.ListPushSubscriptions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 1 || subs[0].Actor != "key:tablet" {
		t.Errorf("subscriptions left: %+v, want only the tablet's", subs)
	}
	if err := st.DeleteAPIKey(ctx, ids["phone"]); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting it again: %v, want not found", err)
	}
}

// heldAccess is one of each thing an account can hold.
type heldAccess struct{ db, actor, session, assistant string }

func giveAccess(t *testing.T, st *store.Store, m *auth.Manager, db, name string) heldAccess {
	t.Helper()
	ctx := context.Background()
	if _, err := m.CreateAccount(ctx, name, domain.RoleAdmin, "long-password"); err != nil {
		t.Fatal(err)
	}
	// Someone else stays admin when name goes.
	if _, err := st.GetAccount(ctx, "root1"); err != nil {
		if _, err := m.CreateAccount(ctx, "root1", domain.RoleAdmin, "long-password"); err != nil {
			t.Fatal(err)
		}
	}
	h := heldAccess{db: db, actor: name}
	var err error
	if h.session, _, err = m.LoginPassword(ctx, "192.0.2.9", name, "long-password"); err != nil {
		t.Fatal(err)
	}
	toks, _, err := m.ConnectAssistant(ctx, "c-"+name, "Assistant", name, []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	h.assistant = toks.AccessToken
	if _, err := st.CreateOAuthCode(ctx, store.OAuthCode{
		ClientID: "c-" + name, RedirectURI: "http://127.0.0.1/cb", CodeChallenge: "x", Scopes: []string{"read"}, Actor: name,
	}); err != nil {
		t.Fatal(err)
	}
	saveBrowser(t, st, name)
	return h
}

func saveBrowser(t *testing.T, st *store.Store, actor string) {
	t.Helper()
	if _, err := st.SavePushSubscription(context.Background(), store.PushSubscription{
		Actor: actor, Endpoint: "https://push.example.com/" + actor, P256DH: "p", Auth: "a",
	}); err != nil {
		t.Fatal(err)
	}
}

// left names what still works. It uses nothing up.
func (h heldAccess) left(t *testing.T, st *store.Store, m *auth.Manager) []string {
	t.Helper()
	ctx := context.Background()
	var out []string
	if _, err := m.AuthenticateCookie(ctx, h.session); err == nil {
		out = append(out, "session")
	}
	if _, err := m.AuthenticateBearer(ctx, h.assistant); err == nil {
		out = append(out, "assistant")
	}
	raw, err := store.OpenRawForTest(h.db)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM oauth_codes WHERE actor = ?`, h.actor).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n > 0 {
		out = append(out, "assistant code")
	}
	subs, err := st.ListPushSubscriptions(ctx, h.actor)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) > 0 {
		out = append(out, "browser alerts")
	}
	return out
}
