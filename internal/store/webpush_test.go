package store_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"diskyard/internal/store"
)

func TestSavePushSubscriptionCapsPerActor(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	save := func(actor string, i int) {
		t.Helper()
		if _, err := st.SavePushSubscription(ctx, store.PushSubscription{
			Actor: actor, Endpoint: fmt.Sprintf("https://push.example.com/%s/%03d", actor, i), P256DH: "k", Auth: "a",
		}); err != nil {
			t.Fatal(err)
		}
	}
	save("bob", 0)
	for i := 0; i < store.MaxPushSubscriptionsPerActor+15; i++ {
		save("alice", i)
	}
	// Re-saving an existing endpoint at the cap must not evict anything else.
	save("alice", store.MaxPushSubscriptionsPerActor+14)

	alice, err := st.ListPushSubscriptions(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(alice) != store.MaxPushSubscriptionsPerActor {
		t.Fatalf("alice has %d subscriptions, want %d", len(alice), store.MaxPushSubscriptionsPerActor)
	}
	seen := map[string]bool{}
	for _, s := range alice {
		seen[s.Endpoint] = true
	}
	newest := fmt.Sprintf("https://push.example.com/alice/%03d", store.MaxPushSubscriptionsPerActor+14)
	if !seen[newest] {
		t.Fatalf("newest subscription was evicted: %v", seen)
	}
	bob, err := st.ListPushSubscriptions(ctx, "bob")
	if err != nil || len(bob) != 1 {
		t.Fatalf("another actor's subscriptions were affected: %v %v", bob, err)
	}
}
