package store_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

func TestDismissedNoticesArePerUser(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()

	got, err := st.GetDismissedNotices(ctx, "alice")
	if err != nil || len(got) != 0 {
		t.Fatalf("nothing stored yet: got %v, %v", got, err)
	}
	tomorrow := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	saved, err := st.SetDismissedNotices(ctx, "alice", []domain.DismissedNotice{
		{Key: "hold:abc"},
		{Key: "broken:def", Until: tomorrow},
		{Key: "broken:old", Until: past},
		{Key: "hold:abc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.DismissedNotice{{Key: "hold:abc"}, {Key: "broken:def", Until: tomorrow}}
	if !equalDismissed(saved, want) {
		t.Fatalf("saved %v, want %v", saved, want)
	}
	if got, _ := st.GetDismissedNotices(ctx, "alice"); !equalDismissed(got, want) {
		t.Fatalf("alice reads %v, want %v", got, want)
	}
	if got, _ := st.GetDismissedNotices(ctx, "bob"); len(got) != 0 {
		t.Fatalf("bob sees alice's dismissals: %v", got)
	}

	if _, err := st.SetDismissedNotices(ctx, "alice", []domain.DismissedNotice{{Key: strings.Repeat("x", 201)}}); err == nil {
		t.Fatal("a key longer than 200 characters was stored")
	}
	if _, err := st.SetDismissedNotices(ctx, "alice", []domain.DismissedNotice{{Key: "a", Until: "tomorrow"}}); err == nil {
		t.Fatal("an until that is not a time was stored")
	}
	if _, err := st.SetDismissedNotices(ctx, "", []domain.DismissedNotice{{Key: "a"}}); err == nil {
		t.Fatal("dismissals were stored without a user")
	}
	if got, _ := st.GetDismissedNotices(ctx, "alice"); !equalDismissed(got, want) {
		t.Fatalf("a refused write changed the list: %v", got)
	}

	if _, err := st.SetDismissedNotices(ctx, "alice", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetDismissedNotices(ctx, "alice"); len(got) != 0 {
		t.Fatalf("cleared list still reads %v", got)
	}
}

func equalDismissed(a, b []domain.DismissedNotice) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
