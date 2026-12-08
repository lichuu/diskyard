package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/alert"
)

// pushSink stands in for every push service and keeps each request's
// headers.
type pushSink struct {
	mu  sync.Mutex
	got []http.Header
}

func (p *pushSink) start(t *testing.T, a *App) {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.got = append(p.got, r.Header.Clone())
		p.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(ts.Close)
	base, host := ts.Client().Transport, strings.TrimPrefix(ts.URL, "https://")
	a.PushClient = &http.Client{Transport: rewriteHost{host, base}}
}

func (p *pushSink) headers() []http.Header {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]http.Header(nil), p.got...)
}

type rewriteHost struct {
	host string
	rt   http.RoundTripper
}

func (h rewriteHost) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Host = h.host
	return h.rt.RoundTrip(r)
}

// With no alerts block, a browser with notifications on still hears of a
// problem: high urgency when raised, normal when resolved, and nothing owed
// to any other destination.
func TestAlertCyclePushesWithoutAlertsBlock(t *testing.T) {
	f := newAlertFixture(t)
	f.app.Sys.Cfg.Alerts = nil
	var sink pushSink
	sink.start(t, f.app)
	_, created, err := f.app.SubscribePush(context.Background(), PushInput{
		Endpoint: "https://fcm.googleapis.com/fcm/send/device-1",
		P256DH:   "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
		Auth:     "BTBZMqHH6r4Tts7J_aSIgg", Label: "Phone"})
	if err != nil || !created {
		t.Fatal(created, err)
	}

	f.set(failingDisk)
	f.cycle(nil)
	f.cycle(nil)
	got := sink.headers()
	if len(got) != 1 || got[0].Get("Urgency") != "high" || got[0].Get("Topic") != "" {
		t.Fatalf("raise: %v", got)
	}
	st, err := alert.Load(f.app.AlertsPath())
	if err != nil || len(st.Outbox) != 0 {
		t.Fatalf("outbox %+v %v", st.Outbox, err)
	}
	v, err := f.app.Alerts(context.Background())
	if err != nil || v.PushSubscriptions != 1 || len(v.Current) != 1 || !v.Current[0].Announced {
		t.Fatalf("%+v %v", v, err)
	}

	f.set(healthy)
	f.cycle(nil)
	f.cycle(nil)
	got = sink.headers()
	if len(got) != 2 || got[1].Get("Urgency") != "normal" {
		t.Fatalf("resolve: %v", got)
	}
	if p, _ := f.app.Push(context.Background(), true); len(p.Subscriptions) != 1 || p.Subscriptions[0].LastOK == nil {
		t.Fatalf("not recorded: %+v", p.Subscriptions)
	}
	if strings.Contains(f.logs.String(), "device-1") {
		t.Errorf("the endpoint was logged:\n%s", f.logs)
	}
	if data, _ := os.ReadFile(f.app.AuditPath()); strings.Count(string(data), "\n") != 1 {
		t.Errorf("the alert loop wrote the audit log beyond the subscription: %s", data)
	}
}

// PushOff (demo) answers unavailable and sends nothing.
func TestPushOff(t *testing.T) {
	f := newFixture(t)
	f.app.PushOff = true
	v, err := f.app.Push(context.Background(), true)
	if err != nil || v.Available || v.PublicKey != "" {
		t.Fatalf("%+v %v", v, err)
	}
	if _, _, err := f.app.SubscribePush(context.Background(), PushInput{Endpoint: "https://fcm.googleapis.com/x"}); err == nil {
		t.Fatal("subscribed with push off")
	}
	if _, err := os.Stat(f.app.VAPIDPath()); !os.IsNotExist(err) {
		t.Fatalf("made a key: %v", err)
	}
}
