package web_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// blackHole accepts connections and never says a word, like an implicit-TLS
// mail port spoken to in plain text or a firewall that swallows packets.
func blackHole(t *testing.T) (addr string, accepted func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	return ln.Addr().String(), func() int { mu.Lock(); defer mu.Unlock(); return len(conns) }
}

type hits struct {
	mu    sync.Mutex
	times []time.Time
	paths []string
	ch    chan struct{}
}

func newHitServer(t *testing.T) (*httptest.Server, *hits) {
	h := &hits{ch: make(chan struct{}, 100)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		h.mu.Lock()
		h.times = append(h.times, time.Now())
		h.paths = append(h.paths, r.URL.Path)
		h.mu.Unlock()
		h.ch <- struct{}{}
	}))
	t.Cleanup(srv.Close)
	return srv, h
}

// One destination that never answers must not delay another destination,
// the heartbeat, or GET /api/v1/alerts (which the System page loads).
func TestBlackHoleDestinationDoesNotBlockOthers(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	h := srv.Handler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, tok, err := authMgr.CreateAPIKey(ctx, "admin", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	holeAddr, accepted := blackHole(t)
	hook, hookHits := newHitServer(t)
	hb, hbHits := newHitServer(t)

	for _, r := range []map[string]any{
		{"name": "mail", "kind": "smtp", "enabled": true, "endpoint": holeAddr, "config": map[string]string{"from": "nas@example.com", "to": "a@example.com", "tls": "none"}},
		{"name": "hook", "kind": "webhook", "enabled": true, "endpoint": hook.URL + "/hook"},
		{"name": "beat", "kind": "heartbeat", "enabled": true, "endpoint": hb.URL + "/beat"},
	} {
		if rec := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{"route": r}, nil, tok); rec.Code != http.StatusOK {
			t.Fatalf("save %v: %d %s", r["name"], rec.Code, rec.Body.String())
		}
	}
	// A configured remote folder that is not mounted is a problem the mock
	// can produce.
	if err := srv.Store.UpsertRemoteMount(ctx, domain.RemoteMount{ID: "m1", Name: "media", Protocol: "nfs", Source: "nas2:/media", Mountpoint: "/mnt/media"}); err != nil {
		t.Fatal(err)
	}

	eng := srv.Alerts
	eng.Confirm = 1
	// The black hole holds its worker for hang. Whatever waits for it takes at
	// least that long, so a busy machine stays well inside limit.
	const hang, limit = time.Minute, 15 * time.Second
	eng.SendTimeout = hang
	eng.Tick = 50 * time.Millisecond
	eng.EvalInterval = time.Hour
	start := time.Now()
	eng.Start(ctx)

	// Mock storage already has a warning disk (sdb) in addition to the
	// unmounted remote folder, so the healthy webhook receives both alerts.
	for range 2 {
		select {
		case <-hookHits.ch:
		case <-time.After(limit):
			t.Fatalf("healthy webhook got nothing while the mail server hangs (accepted mail connections: %d)", accepted())
		}
	}
	hookHits.mu.Lock()
	body := strings.Join(hookHits.paths, ",")
	hookHits.mu.Unlock()
	if body != "/hook,/hook" {
		t.Fatalf("webhook hits %q", body)
	}
	select {
	case <-hbHits.ch:
	case <-time.After(limit):
		t.Fatal("heartbeat stopped while the mail server hangs")
	}
	// Wait until the mail worker is stuck in the black hole, then ask for the list.
	deadline := time.Now().Add(limit)
	for accepted() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if accepted() == 0 {
		t.Fatal("mail destination was never tried")
	}
	t0 := time.Now()
	rec := doJSON(h, http.MethodGet, "/api/v1/alerts", nil, nil, tok)
	if d := time.Since(t0); d > limit {
		t.Fatalf("GET /api/v1/alerts took %s while a destination hangs", d)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "remote:m1:down") {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if d := time.Since(start); d >= hang {
		t.Fatalf("test took %s, so the mail server may no longer have been hanging", d)
	}
}

// A failed delivery is retried later and its error is shown on the
// destination; it does not stop the others.
func TestFailedDeliveryRecordedAndRetried(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	h := srv.Handler()
	ctx := context.Background()
	_, tok, _ := authMgr.CreateAPIKey(ctx, "admin", []string{"admin"})
	var mu sync.Mutex
	fail := true
	got := 0
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		got++
	}))
	defer flaky.Close()
	rec := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", map[string]any{"route": map[string]any{"name": "flaky", "kind": "webhook", "enabled": true, "endpoint": flaky.URL}}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	if err := srv.Store.UpsertRemoteMount(ctx, domain.RemoteMount{ID: "m1", Name: "media", Protocol: "nfs", Source: "nas2:/media", Mountpoint: "/mnt/media"}); err != nil {
		t.Fatal(err)
	}
	eng := srv.Alerts
	eng.Confirm = 1
	active, err := eng.Evaluate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Mock storage has the warning disk (disk:sdb:warning) plus remote:m1:down.
	if len(active) != 2 {
		t.Fatalf("expected mock warning disk and remote mount alerts, got %+v", active)
	}
	eng.Flush(ctx)

	var list struct {
		Routes []domain.AlertRoute `json:"routes"`
	}
	rec = doJSON(h, http.MethodGet, "/api/v1/alerts", nil, nil, tok)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Routes) != 1 || !strings.Contains(list.Routes[0].LastError, "HTTP 503") || list.Routes[0].Queued != len(active) {
		t.Fatalf("destination should show the error and %d queued alerts: %+v", len(active), list.Routes)
	}

	// The retry is not due yet: nothing is sent again right away.
	mu.Lock()
	fail = false
	mu.Unlock()
	eng.Flush(ctx)
	mu.Lock()
	if got != 0 {
		t.Fatal("retried before its backoff")
	}
	mu.Unlock()
}
