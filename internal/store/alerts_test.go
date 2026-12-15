package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func TestAlertSettingsDefaultsSaveAndBundle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "a.db"), filepath.Join(dir, "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got, _ := st.GetAlertSettings(ctx); got.RemindHours != 24 {
		t.Fatalf("default remind: %+v", got)
	} else if got.Limits == nil || *got.Limits != domain.DefaultAlertLimits() {
		t.Fatalf("default limits: %+v", got.Limits)
	}
	if err := st.SaveAlertSettings(ctx, domain.AlertSettings{RemindHours: -1}); err == nil {
		t.Fatal("negative remind accepted")
	}
	limits := domain.DefaultAlertLimits()
	limits.HDDWarnC = 45
	if err := st.SaveAlertSettings(ctx, domain.AlertSettings{RemindHours: 0, PushContact: "mailto:me@example.com", Limits: &limits}); err != nil {
		t.Fatal(err)
	}
	b, err := st.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b.AlertSettings == nil || b.AlertSettings.RemindHours != 0 || b.AlertSettings.PushContact != "mailto:me@example.com" {
		t.Fatalf("bundle settings: %+v", b.AlertSettings)
	}

	st2, err := store.Open(filepath.Join(dir, "b.db"), filepath.Join(dir, "b.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if _, err := st2.ImportConfigBundle(ctx, driver.NewMock(), b, "t"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st2.GetAlertSettings(ctx); got.RemindHours != 0 || got.PushContact != "mailto:me@example.com" || *got.Limits != limits {
		t.Fatalf("imported settings: %+v", got)
	}
}

// A raised alert is listed; one seen once (debouncing) is not; resolving
// keeps it in history.
func TestAlertStatesListing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "a.db"), filepath.Join(dir, "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := st.SaveAlertChanges(ctx, store.AlertChanges{Upsert: []store.AlertState{
		{ActiveAlert: domain.ActiveAlert{Key: "a", Source: "jobs", Level: "warning", Message: "a", FirstSeen: now, LastSeen: now}, Raised: true, LastAnnounced: now},
		{ActiveAlert: domain.ActiveAlert{Key: "b", Source: "jobs", Level: "warning", Message: "b", FirstSeen: now, LastSeen: now}, Seen: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	list, _ := st.ListAlerts(ctx, false)
	if len(list) != 1 || list[0].Key != "a" {
		t.Fatalf("listed %+v", list)
	}
	states, _ := st.ListAlertStates(ctx)
	if len(states) != 2 {
		t.Fatalf("states %+v", states)
	}
	if err := st.SaveAlertChanges(ctx, store.AlertChanges{Resolve: []string{"a"}, Forget: []string{"b"}}); err != nil {
		t.Fatal(err)
	}
	if list, _ := st.ListAlerts(ctx, false); len(list) != 0 {
		t.Fatalf("still active %+v", list)
	}
	if all, _ := st.ListAlerts(ctx, true); len(all) != 1 || all[0].ResolvedAt == "" {
		t.Fatalf("history %+v", all)
	}
}
