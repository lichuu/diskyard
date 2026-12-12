package auth_test

import (
	"context"
	"path/filepath"
	"testing"

	"diskyard/internal/auth"
	"diskyard/internal/store"
)

func TestArgon2AndPerIPRateLimit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	mgr := auth.NewManager(st)
	if err := mgr.SetAdminPassword(ctx, "correct-horse-battery"); err != nil {
		t.Fatalf("set password: %v", err)
	}

	// Exhaust attempts from attacker IP
	for i := 0; i < 5; i++ {
		if _, _, err := mgr.LoginPassword(ctx, "198.51.100.99", "admin", "wrong-password"); err == nil {
			t.Fatal("expected failure on wrong password")
		}
	}
	// Attacker IP is now throttled
	if _, _, err := mgr.LoginPassword(ctx, "198.51.100.99", "admin", "correct-horse-battery"); err == nil {
		t.Fatal("expected attacker IP to be throttled")
	}
	// Legitimate admin from another IP is NOT locked out (fixes v1 global lockout / loginMu)
	tok, _, err := mgr.LoginPassword(ctx, "192.0.2.10", "admin", "correct-horse-battery")
	if err != nil || tok == "" {
		t.Fatalf("expected legitimate IP login to succeed, got err=%v", err)
	}
	p, err := mgr.AuthenticateCookie(ctx, tok)
	if err != nil || p.Actor != "admin" || !p.Can("storage:write") {
		t.Fatalf("unexpected principal: %+v err=%v", p, err)
	}

	// Scoped API keys
	_, rawKey, err := mgr.CreateAPIKey(ctx, "ci-reader", []string{"read"})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	kp, err := mgr.AuthenticateBearer(ctx, rawKey)
	if err != nil || !kp.Can("read") || kp.Can("storage:write") {
		t.Fatalf("unexpected key principal: %+v err=%v", kp, err)
	}
}
