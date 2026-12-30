package auth_test

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"diskyard/internal/auth"
	"diskyard/internal/store"
)

// A copy of a spent refresh token ends the connection. When it arrives in the
// middle of the exchange it is a copy of, no access token may be stored
// afterwards: nothing would end that one.
func TestARefreshTokenPresentedTwiceAtOnceLeavesNoAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "diskyard.db")
	st, err := store.Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m := auth.NewManager(st)
	ctx := t.Context()
	if err := m.SetAdminPassword(ctx, "a-long-password-1"); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenRawForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 150 {
		tok, _, err := m.ConnectAssistant(ctx, "client", "Helper", "admin", []string{"read"})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				_, _, err := m.RefreshAssistant(ctx, "client", tok.RefreshToken)
				if err != nil && !errors.Is(err, store.ErrOAuthRefreshReused) && !errors.Is(err, store.ErrNotFound) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		var grants, keys int
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM oauth_grants), (SELECT COUNT(*) FROM api_keys)`).Scan(&grants, &keys); err != nil {
			t.Fatal(err)
		}
		if grants != 0 || keys != 0 {
			t.Fatalf("after a replay %d connections and %d access tokens are left", grants, keys)
		}
	}

	// While the database refuses the revocation, nobody is told that it happened.
	tok, _, err := m.ConnectAssistant(ctx, "client", "Helper", "admin", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.RefreshAssistant(ctx, "client", tok.RefreshToken); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER keep BEFORE DELETE ON oauth_grants BEGIN SELECT RAISE(ABORT, 'kept'); END"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.RefreshAssistant(ctx, "client", tok.RefreshToken); err == nil || errors.Is(err, store.ErrOAuthRefreshReused) {
		t.Errorf("a revocation that failed: %v", err)
	}
}
