package alert

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestFlushKeepsWhatFailed(t *testing.T) {
	good, _, goodFile := endpoint(t)
	bad, _, badFile := endpoint(t, 400, 400, 200)
	cfg := Config{Webhooks: []Webhook{
		{Name: "good", URLFile: goodFile, Format: "json"},
		{Name: "bad", URLFile: badFile, Format: "json"},
	}}
	n := testNotifier(cfg)
	st := NewState()

	err := n.Flush(context.Background(), &st, []Event{evRaised})
	if err == nil || !strings.HasPrefix(err.Error(), "webhook:bad: ") || strings.Contains(err.Error(), "webhook:good") {
		t.Fatalf("error %v", err)
	}
	if good.count() != 1 || bad.count() != 1 {
		t.Fatalf("good %d bad %d", good.count(), bad.count())
	}
	if len(st.Outbox) != 1 || !reflect.DeepEqual(st.Outbox[0].To, []string{"webhook:bad"}) {
		t.Fatalf("outbox %+v", st.Outbox)
	}

	// Next cycle: the queued event goes to bad only, the new one to both.
	if err := n.Flush(context.Background(), &st, []Event{evResolved}); err == nil {
		t.Fatal("bad still answers 400")
	}
	// json is one request per event; the first one fails, so the rest wait.
	if good.count() != 2 || bad.count() != 2 {
		t.Fatalf("good %d bad %d", good.count(), bad.count())
	}
	if !strings.Contains(good.all()[1].body, `"event":"resolved"`) {
		t.Fatalf("good got %s", good.all()[1].body)
	}
	if len(st.Outbox) != 2 {
		t.Fatalf("outbox %+v", st.Outbox)
	}

	// bad recovers: everything it is owed goes in order, outbox empties.
	if err := n.Flush(context.Background(), &st, nil); err != nil {
		t.Fatal(err)
	}
	hits := bad.all()
	if len(hits) != 4 || !strings.Contains(hits[2].body, `"event":"raised"`) || !strings.Contains(hits[3].body, `"event":"resolved"`) {
		t.Fatalf("bad got %d: %+v", len(hits), hits)
	}
	if len(st.Outbox) != 0 || good.count() != 2 {
		t.Fatalf("outbox %+v, good %d", st.Outbox, good.count())
	}
}

func TestFlushBatchesPerDestination(t *testing.T) {
	rec, _, file := endpoint(t)
	n := testNotifier(hookConfig("phone", file, "ntfy"))
	st := NewState()
	st.Outbox = []Queued{{Event: evRaised, To: []string{"webhook:phone"}}}
	if err := n.Flush(context.Background(), &st, []Event{evResolved}); err != nil {
		t.Fatal(err)
	}
	if rec.count() != 1 || rec.all()[0].header.Get("Title") != "diskyard on nas: 1 new problem, 1 problem resolved" {
		t.Fatalf("%d requests", rec.count())
	}
}

func TestFlushDropsRemovedDestinations(t *testing.T) {
	rec, _, file := endpoint(t)
	n := testNotifier(hookConfig("phone", file, "ntfy"))
	st := NewState()
	st.Outbox = []Queued{{Event: evRaised, To: []string{"webhook:old"}}}
	if err := n.Flush(context.Background(), &st, nil); err != nil {
		t.Fatal(err)
	}
	if len(st.Outbox) != 0 || rec.count() != 0 {
		t.Fatalf("outbox %+v, %d requests", st.Outbox, rec.count())
	}
}

func TestFlushNoteWhenDropped(t *testing.T) {
	rec, _, file := endpoint(t, 500)
	n := testNotifier(hookConfig("phone", file, "json"))
	n.backoff = nil
	st := NewState()
	for range MaxOutbox {
		st.Outbox = append(st.Outbox, Queued{Event: evReminder, To: []string{"webhook:phone"}})
	}
	if err := n.Flush(context.Background(), &st, []Event{evRaised}); err == nil {
		t.Fatal("expected failure")
	}
	if len(st.Outbox) != MaxOutbox || st.Outbox[0].Event.Kind != Note || st.Outbox[0].Dropped != 2 {
		t.Fatalf("outbox head %+v len %d", st.Outbox[0], len(st.Outbox))
	}
	if st.Outbox[MaxOutbox-1].Event != evRaised {
		t.Fatal("newest event lost")
	}
	// One request (the first event) failed; the json format stops at the
	// first failure rather than sending later events out of order.
	if rec.count() != 1 || !strings.Contains(rec.all()[0].body, `"event":"note"`) {
		t.Fatalf("%d requests, first %s", rec.count(), rec.all()[0].body)
	}
}

func TestTestReports(t *testing.T) {
	ok, _, okFile := endpoint(t)
	_, _, badFile := endpoint(t, 400)
	fake := startSMTP(t, smtpOptions{})
	cfg := Config{
		Webhooks: []Webhook{
			{Name: "phone", URLFile: okFile, Format: "ntfy"},
			{Name: "broken", URLFile: badFile, Format: "json"},
		},
		Email: &Email{Host: "127.0.0.1", Port: fake.port, From: "nas@example.com", To: []string{"me@example.com"}, TLS: "none"},
	}
	res := Test(context.Background(), cfg)
	if len(res) != 3 {
		t.Fatalf("%+v", res)
	}
	if res[0].Destination != "webhook:phone" || !res[0].OK || res[0].Error != "" {
		t.Errorf("phone %+v", res[0])
	}
	if res[1].Destination != "webhook:broken" || res[1].OK || !strings.Contains(res[1].Error, "HTTP 400") || strings.Contains(res[1].Error, "SECRET") {
		t.Errorf("broken %+v", res[1])
	}
	if res[2].Destination != "email" || !res[2].OK {
		t.Errorf("email %+v", res[2])
	}
	h := ok.all()[0]
	if !strings.HasSuffix(h.header.Get("Title"), ": test alert") || !strings.HasPrefix(h.body, "This is a test alert from diskyard on ") {
		t.Errorf("ntfy test message %v %q", h.header, h.body)
	}
	if s := fake.sessions(); len(s) != 1 || !strings.Contains(s[0].data, ": test alert") || !strings.Contains(s[0].data, "This is a test alert") {
		t.Errorf("email test message %+v", s)
	}

	bad := cfg
	bad.Webhooks = []Webhook{{Name: "Phone!", URLFile: okFile, Format: "ntfy"}}
	res = Test(context.Background(), bad)
	if len(res) != 1 || res[0].Destination != "config" || res[0].OK || !strings.Contains(res[0].Error, "webhook name") {
		t.Errorf("invalid config %+v", res)
	}
}
