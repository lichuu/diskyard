package auth_test

import (
	"context"
	"path/filepath"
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

// Only an account that is gone ends its sessions. One that could not be read
// right now refuses the request and leaves the session alone.
func TestAnUnreadableAccountDoesNotSignOut(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "d.db")
	st, err := store.Open(dbPath, filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := auth.NewManager(st)
	if _, err := m.CreateAccount(ctx, "alice", domain.RoleAdmin, "long-password"); err != nil {
		t.Fatal(err)
	}
	tok, err := m.IssueSession(ctx, "alice", domain.RoleAdmin, "password")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := store.OpenRawForTest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`ALTER TABLE accounts RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AuthenticateCookie(ctx, tok); err == nil {
		t.Error("signed in without a readable account")
	}
	if _, err := raw.Exec(`ALTER TABLE away RENAME TO accounts`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AuthenticateCookie(ctx, tok); err != nil {
		t.Errorf("the session was ended: %v", err)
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
