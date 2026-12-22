package alerts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// A failed delivery waits for its backoff, then succeeds, and the
// destination's error is cleared. Order within a destination is kept.
func TestOutboxRetryWithBackoff(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	var mu sync.Mutex
	fail := true
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		bodies = append(bodies, r.URL.Path)
	}))
	defer srv.Close()
	if err := st.UpsertAlertRoute(ctx, domain.AlertRoute{ID: "r", Name: "r", Kind: "webhook", Enabled: true, Endpoint: srv.URL + "/x", MinLevel: "warning"}, ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	created := now.Format(time.RFC3339Nano)
	e := NewEngine(st, driver.NewMock(), nil)
	e.now = func() time.Time { return now }
	if err := st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: []store.AlertDelivery{
		{RouteID: "r", Kind: eventRaised, Level: "warning", AlertKey: "a", Message: "one", CreatedAt: created},
		{RouteID: "r", Kind: eventRaised, Level: "warning", AlertKey: "b", Message: "two", CreatedAt: created},
	}}); err != nil {
		t.Fatal(err)
	}

	e.Flush(ctx)
	r, _ := st.GetAlertRoute(ctx, "r")
	if r.LastError == "" || r.Queued != 2 {
		t.Fatalf("failure not recorded: %+v", r)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	now = now.Add(10 * time.Second)
	e.Flush(ctx)
	if len(bodies) != 0 {
		t.Fatal("retried before the backoff")
	}
	now = now.Add(time.Minute)
	e.Flush(ctx)
	r, _ = st.GetAlertRoute(ctx, "r")
	if len(bodies) != 2 || r.LastError != "" || r.LastOKAt == "" || r.Queued != 0 {
		t.Fatalf("after backoff: bodies=%v route=%+v", bodies, r)
	}
}

// A delivery that keeps failing is dropped after a day, with the reason on
// the destination, so the outbox cannot grow forever.
func TestOutboxGivesUpAfterADay(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer srv.Close()
	_ = st.UpsertAlertRoute(ctx, domain.AlertRoute{ID: "r", Name: "r", Kind: "webhook", Enabled: true, Endpoint: srv.URL, MinLevel: "warning"}, "")
	start := time.Now().UTC()
	_ = st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: []store.AlertDelivery{{RouteID: "r", Kind: eventRaised, Level: "warning", Message: "m", CreatedAt: start.Format(time.RFC3339Nano)}}})
	e := NewEngine(st, driver.NewMock(), nil)
	now := start.Add(25 * time.Hour)
	e.now = func() time.Time { return now }
	e.Flush(ctx)
	r, _ := st.GetAlertRoute(ctx, "r")
	if r.Queued != 0 || r.LastError == "" {
		t.Fatalf("not given up: %+v", r)
	}
}

// Disabling or deleting a destination drops what was queued for it.
func TestOutboxDroppedForDisabledRoute(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	_ = st.UpsertAlertRoute(ctx, domain.AlertRoute{ID: "r", Name: "r", Kind: "webhook", Enabled: false, Endpoint: "https://example.invalid", MinLevel: "warning"}, "")
	_ = st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: []store.AlertDelivery{{RouteID: "r", Kind: eventRaised, Level: "warning", Message: "m", CreatedAt: "2000-01-01T00:00:00Z"}}})
	NewEngine(st, driver.NewMock(), nil).Flush(ctx)
	if r, _ := st.GetAlertRoute(ctx, "r"); r.Queued != 0 {
		t.Fatalf("queued for a disabled route: %+v", r)
	}
}

func TestBackgroundHeartbeatFailureRecorded(t *testing.T) {
	ctx := t.Context()
	st := openStore(t)
	r := domain.AlertRoute{ID: "hb", Name: "hb", Kind: "heartbeat", Enabled: true, Endpoint: "https://example.invalid"}
	if err := st.UpsertAlertRoute(ctx, r, ""); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(st, driver.NewMock(), nil)
	e.client.Transport = failingTransport{}
	e.setHealth(e.clock(), nil)
	if err := e.startDueHeartbeats(ctx, false); err != nil {
		t.Fatalf("background dispatch: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.hbMu.Lock()
		busy := e.hbBusy[r.ID]
		e.hbMu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("heartbeat did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	if got, err := st.GetAlertRoute(ctx, r.ID); err != nil || got.LastError == "" {
		t.Fatalf("missing background failure: %+v, %v", got, err)
	}
	if err := e.HeartbeatNow(ctx); err == nil {
		t.Fatal("synchronous ping did not return its error")
	}
}

func TestOutboxRetriesWhenPushSubscriptionsCannotBeRead(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st := openPushStore(t, dir)
	defer st.Close()
	if _, err := st.SavePushSubscription(ctx, store.PushSubscription{
		Actor: "user", Endpoint: "https://example.invalid/push", P256DH: "key", Auth: "auth",
	}); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenRawForTest(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: []store.AlertDelivery{
		{RouteID: webPushRoute, Kind: eventRaised, Level: "warning", Message: "disk hot", CreatedAt: now.Format(time.RFC3339Nano)},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ALTER TABLE push_subscriptions RENAME COLUMN id TO unavailable"); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(st, driver.NewMock(), nil)
	e.now = func() time.Time { return now }
	e.Flush(ctx)
	due, err := st.DueAlertDeliveries(ctx, webPushRoute, now.Add(retryFirst), 1)
	if err != nil || len(due) != 1 || due[0].Attempts != 1 {
		t.Fatalf("expected a retry after the subscription read failed, got %+v, %v", due, err)
	}
}

func TestOutboxStopsWhenAcknowledgementFails(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	st, err := store.Open(path, filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err := store.OpenRawForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER refuse_ack BEFORE DELETE ON alert_outbox BEGIN SELECT RAISE(ABORT, 'write failed'); END"); err != nil {
		t.Fatal(err)
	}
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sent.Add(1) > 1 {
			cancel() // bound the test if the worker keeps re-sending
		}
	}))
	defer srv.Close()
	r := domain.AlertRoute{ID: "r", Name: "r", Kind: "webhook", Enabled: true, Endpoint: srv.URL}
	if err := st.UpsertAlertRoute(ctx, r, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAlertChanges(ctx, store.AlertChanges{Outbox: []store.AlertDelivery{
		{RouteID: r.ID, Kind: eventRaised, Level: "warning", Message: "disk hot"},
	}}); err != nil {
		t.Fatal(err)
	}
	NewEngine(st, driver.NewMock(), nil).Flush(ctx)
	if sent.Load() != 1 {
		t.Fatalf("sent %d notifications in one flush", sent.Load())
	}
	if got, err := st.GetAlertRoute(ctx, r.ID); err != nil || got.LastError == "" || got.Queued != 1 {
		t.Fatalf("missing acknowledgement error: %+v, %v", got, err)
	}
}
