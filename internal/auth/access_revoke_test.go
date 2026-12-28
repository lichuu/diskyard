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
