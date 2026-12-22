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

// SQLite failures after writing the route must roll back the whole change.
// Otherwise a new destination can end up using an old token or old messages.
func TestAlertRouteWriteRollsBack(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		change, failOn string
	}{
		{"replace token", "UPDATE ON secrets"},
		{"change kind", "DELETE ON secrets"},
		{"disable", "DELETE ON alert_outbox"},
		{"delete", "DELETE ON secrets"},
		{"delete", "DELETE ON alert_outbox"},
	} {
		t.Run(tc.change+"/"+tc.failOn, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.db")
			st, err := store.Open(path, filepath.Join(dir, "a.key"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			original := domain.AlertRoute{ID: "a", Name: "Alerts", Kind: "ntfy", Endpoint: "https://example.invalid/topic", Enabled: true}
			if err := st.UpsertAlertRoute(ctx, original, "original"); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: []store.AlertDelivery{{RouteID: original.ID, Message: "test"}}}); err != nil {
				t.Fatal(err)
			}
			db, err := store.OpenRawForTest(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TRIGGER fail BEFORE " + tc.failOn + " BEGIN SELECT RAISE(ABORT, 'test failure'); END"); err != nil {
				t.Fatal(err)
			}
			edit := original
			switch tc.change {
			case "replace token":
				edit.Endpoint = "https://other.invalid/topic"
				err = st.UpsertAlertRoute(ctx, edit, "replacement")
			case "change kind":
				edit.Kind = "webhook"
				err = st.UpsertAlertRoute(ctx, edit, "")
			case "disable":
				edit.Enabled = false
				err = st.UpsertAlertRoute(ctx, edit, "")
			case "delete":
				err = st.DeleteAlertRoute(ctx, edit.ID)
			}
			if err == nil {
				t.Error("change succeeded despite failed cleanup or credential write")
			}
			got, err := st.GetAlertRoute(ctx, original.ID)
			if err != nil || got.Kind != original.Kind || got.Endpoint != original.Endpoint || !got.Enabled || got.Queued != 1 {
				t.Errorf("original route and queued message were not preserved: %+v, %v", got, err)
			}
			if token, err := st.GetSecret(ctx, "alert_route:a"); err != nil || string(token) != "original" {
				t.Errorf("original secret was not preserved: %v", err)
			}
		})
	}
}

func TestAlertRouteKindChangeDropsOldTokenAndDeliveries(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "a.db"), filepath.Join(dir, "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := domain.AlertRoute{ID: "a", Name: "Alerts", Kind: "ntfy", Endpoint: "https://example.invalid/topic", Enabled: true}
	if err := st.UpsertAlertRoute(ctx, r, "token"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: []store.AlertDelivery{{RouteID: r.ID, Message: "test"}}}); err != nil {
		t.Fatal(err)
	}
	r.Kind = "webhook"
	if err := st.UpsertAlertRoute(ctx, r, ""); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetAlertRoute(ctx, r.ID)
	if err != nil || got.Kind != r.Kind || got.HasSecret || got.Queued != 0 {
		t.Fatalf("old credentials or messages survived kind change: %+v, %v", got, err)
	}
}

func TestRestoreOnlyKeepsDeliveriesForUnchangedDestinations(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "a.db"), filepath.Join(dir, "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := store.ConfigBundle{Version: store.ConfigBundleVersion, Config: domain.DefaultConfig()}
	var pending []store.AlertDelivery
	for _, id := range []string{"same", "off", "removed", "moved", "@webpush"} {
		pending = append(pending, store.AlertDelivery{RouteID: id, Message: "queued"})
		if id == "@webpush" {
			continue
		}
		r := domain.AlertRoute{ID: id, Name: id, Kind: "webhook", Endpoint: "https://example.invalid/old", Enabled: true}
		if err := st.UpsertAlertRoute(ctx, r, ""); err != nil {
			t.Fatal(err)
		}
		switch id {
		case "off":
			r.Enabled = false
		case "removed":
			continue
		case "moved":
			r.Endpoint = "https://example.invalid/new"
		case "same":
			r = r.ForBackup()
		}
		b.AlertRoutes = append(b.AlertRoutes, r)
	}
	if err := st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: pending}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportConfigBundle(ctx, driver.NewMock(), b, "test"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int{"same": 1, "off": 0, "removed": 0, "moved": 0, "@webpush": 1} {
		due, err := st.DueAlertDeliveries(ctx, id, time.Now().Add(time.Hour), 10)
		if err != nil || len(due) != want {
			t.Errorf("pending for %s = %d, want %d, err %v", id, len(due), want, err)
		}
	}
}

func TestAlertRouteEditDoesNotRedirectQueuedMessages(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	r := domain.AlertRoute{ID: "chat", Name: "Chat", Kind: "telegram", Enabled: true,
		Endpoint: "https://example.invalid/send", Config: map[string]string{"chatId": "1"}}
	if err := st.UpsertAlertRoute(ctx, r, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: []store.AlertDelivery{{RouteID: r.ID, Message: "test"}}}); err != nil {
		t.Fatal(err)
	}
	r.Name = "Renamed"
	for _, tc := range []struct {
		chat string
		want int
	}{{"1", 1}, {"2", 0}} {
		r.Config["chatId"] = tc.chat
		if err := st.UpsertAlertRoute(ctx, r, ""); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetAlertRoute(ctx, r.ID); err != nil || got.Queued != tc.want {
			t.Fatalf("chat %s: queued = %d, want %d, err %v", tc.chat, got.Queued, tc.want, err)
		}
	}
}
