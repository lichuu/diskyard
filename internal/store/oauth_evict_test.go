package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"diskyard/internal/store"
)

// Registration is open to anyone, so it must not push out an assistant in use.
func TestRegistrationsKeepConnectedClients(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "d.db"), filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	reg := func() store.OAuthClient {
		c, err := st.CreateOAuthClient(ctx, "App", []string{"https://app.example/cb"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	used, unused := reg(), reg()
	end := store.OAuthTime(time.Now().Add(time.Hour))
	if err := st.CreateOAuthGrant(ctx, store.OAuthGrant{ID: "g", ClientID: used.ClientID, ClientName: "App", Actor: "admin",
		Scopes: []string{"read"}, CreatedAt: store.OAuthTime(time.Now()), ExpiresAt: end, RefreshExpiresAt: end}, "hash"); err != nil {
		t.Fatal(err)
	}
	for range store.MaxOAuthClients {
		reg()
	}
	if _, err := st.GetOAuthClient(ctx, used.ClientID); err != nil {
		t.Errorf("a connected client was dropped: %v", err)
	}
	if _, err := st.GetOAuthClient(ctx, unused.ClientID); err == nil {
		t.Error("the oldest unused client was kept past the cap")
	}
}
