package app

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"diskyard/internal/clients"
	"diskyard/internal/storage"
)

// take waits for the subscription to be ready and takes its events.
func take(t *testing.T, s *Subscription) []Event {
	t.Helper()
	select {
	case <-s.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return s.Take()
}

func names(evs []Event) string {
	var out string
	for _, e := range evs {
		out += e.Name + string(e.Data) + " "
	}
	return out
}

func TestBroker(t *testing.T) {
	f := newFixture(t)
	a, b := f.app.SubscribeEvents(), f.app.SubscribeEvents()
	if f.app.Subscribers() != 2 {
		t.Fatalf("%d subscribers", f.app.Subscribers())
	}
	f.app.Publish(EventState, map[string]int{"revision": 3})
	f.app.Publish(EventStorage, nil)
	for _, s := range []*Subscription{a, b} {
		if got := names(take(t, s)); got != `state{"revision":3} storage{} ` {
			t.Fatalf("got %s", got)
		}
	}
	// Nothing more is queued.
	if evs := a.Take(); len(evs) != 0 {
		t.Fatalf("left over %v", evs)
	}

	// A subscriber that falls behind loses its queue and gets one resync;
	// publishing never waits for it, and the other subscriber gets all.
	for i := 0; i < subscriptionQueue+10; i++ {
		f.app.Publish(EventBackups, map[string]string{"name": fmt.Sprint(i)})
		b.Take()
	}
	if got := names(take(t, a)); got != "resync{} " {
		t.Fatalf("slow subscriber got %s", got)
	}
	f.app.Publish(EventAlerts, map[string]int{"count": 2})
	if got := names(take(t, a)); got != `alerts{"count":2} ` {
		t.Fatalf("after resync: %s", got)
	}

	a.Close()
	a.Close() // twice is fine
	f.app.Publish(EventState, nil)
	if evs := a.Take(); len(evs) != 0 || f.app.Subscribers() != 1 {
		t.Fatalf("closed subscription got %v; %d subscribers", evs, f.app.Subscribers())
	}
	b.Close()
}

// Changes made through the app publish what they touched.
func TestChangesPublish(t *testing.T) {
	f := newFixture(t)
	s := f.app.SubscribeEvents()
	defer s.Close()
	res, err := f.app.CreateShare(ctx, 0, f.share("media", "media"))
	if err != nil {
		t.Fatal(err)
	}
	if got := names(take(t, s)); got != fmt.Sprintf(`state{"revision":%d} `, res.Revision) {
		t.Fatalf("create: %s", got)
	}
	f.addUser(t, "alice")
	if got := names(take(t, s)); got != fmt.Sprintf(`state{"revision":%d} `, res.Revision) {
		t.Fatalf("user add: %s", got)
	}
	// A refused change publishes nothing.
	if _, err := f.app.CreateShare(ctx, 0, f.share("other", "photos")); err == nil {
		t.Fatal("stale revision accepted")
	}
	if evs := s.Take(); len(evs) != 0 {
		t.Fatalf("refused change published %v", names(evs))
	}
	// Keys and folders are not part of the state.
	if _, _, err := f.app.CreateKey(ctx, "script", ""); err != nil {
		t.Fatal(err)
	}
	if evs := s.Take(); len(evs) != 0 {
		t.Fatalf("key published %v", names(evs))
	}
}

// A fresh storage or clients read publishes only when it differs from the
// last one.
func TestReportsPublishWhenChanged(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	f.app.health.clock = func() time.Time { return now }
	rep := storage.Report{Sources: []storage.Source{{Name: "smartctl", Available: true}}}
	f.app.health.probe = func(context.Context) storage.Report { return rep }
	f.app.health.clientsProbe = func(context.Context) clients.Report { return clients.Report{} }
	s := f.app.SubscribeEvents()
	defer s.Close()

	if _, err := f.app.Storage(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := names(s.Take()); got != "storage{} " {
		t.Fatalf("first read: %q", got)
	}
	now = now.Add(time.Minute)
	if _, err := f.app.Storage(ctx, true); err != nil {
		t.Fatal(err)
	}
	if evs := s.Take(); len(evs) != 0 {
		t.Fatalf("same report published %v", names(evs))
	}
	rep.Problems = []string{"Disk sda is failing."}
	now = now.Add(time.Minute)
	if _, err := f.app.Storage(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := names(s.Take()); got != "storage{} " {
		t.Fatalf("changed report: %q", got)
	}
	if _, err := f.app.Clients(ctx); err != nil {
		t.Fatal(err)
	}
	if got := names(s.Take()); got != "clients{} " {
		t.Fatalf("clients: %q", got)
	}
}

// A health look whose problems differ from the last publishes alerts with
// the count.
func TestHealthPublishesAlerts(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	f.app.health.clock = func() time.Time { return now }
	rep := storage.Report{Sources: []storage.Source{{Name: "smartctl", Available: true}}}
	f.app.health.probe = func(context.Context) storage.Report { return rep }
	s := f.app.SubscribeEvents()
	defer s.Close()
	if _, err := f.app.Health(ctx); err != nil {
		t.Fatal(err)
	}
	for _, e := range s.Take() {
		if e.Name == EventAlerts {
			t.Fatalf("no problems, yet %s", e.Data)
		}
	}
	rep.Alerts = []storage.Alert{{Key: "disk:WD-1:failing", Text: "Disk sda is failing."}}
	now = now.Add(2 * time.Minute)
	if _, err := f.app.Health(ctx); err != nil {
		t.Fatal(err)
	}
	var got map[string]int
	for _, e := range s.Take() {
		if e.Name == EventAlerts {
			if err := json.Unmarshal(e.Data, &got); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got["count"] != 1 {
		t.Fatalf("alerts event %v", got)
	}
}
