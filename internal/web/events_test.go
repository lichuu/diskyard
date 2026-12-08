package web

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/app"
)

// sse is one event read from a stream; a comment line is name ":".
type sse struct{ name, data string }

// stream is an open GET /api/events, read in the background.
type stream struct {
	resp   *http.Response
	events chan sse
	cancel context.CancelFunc
}

// streamServer serves the fixture over real HTTP, with the read and write
// timeouts short, so a test shows the stream outlives them, and Shutdown
// wired as HTTPServer wires it.
func streamServer(t *testing.T, f *fixture) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(f.h)
	ts.Config.ReadTimeout = 200 * time.Millisecond
	ts.Config.WriteTimeout = 200 * time.Millisecond
	ts.Config.RegisterOnShutdown(f.srv.streams.stopAll)
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// safeClock makes the fixture's clock safe to move while streams read it.
func safeClock(f *fixture) (set func(time.Time)) {
	var mu sync.Mutex
	now := f.now
	f.srv.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	return func(t time.Time) { mu.Lock(); now = t; mu.Unlock() }
}

func openStream(t *testing.T, ts *httptest.Server, cookie string, headers ...string) (*stream, *http.Response) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/events", nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		return nil, resp
	}
	s := &stream{resp: resp, events: make(chan sse, 100), cancel: cancel}
	// Cleanups run last first: the stream closes before the server does.
	t.Cleanup(func() { cancel(); _ = resp.Body.Close() })
	go func() {
		defer close(s.events)
		r := bufio.NewReader(resp.Body)
		var ev sse
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSuffix(line, "\n")
			switch {
			case line == "":
				if ev.name != "" {
					s.events <- ev
				}
				ev = sse{}
			case strings.HasPrefix(line, ":"):
				s.events <- sse{name: ":", data: strings.TrimSpace(line[1:])}
			case strings.HasPrefix(line, "event: "):
				ev.name = line[len("event: "):]
			case strings.HasPrefix(line, "data: "):
				ev.data = line[len("data: "):]
			}
		}
	}()
	return s, resp
}

// next returns the next event other than a comment (skip false keeps them).
func (s *stream) next(t *testing.T, skipComments bool) sse {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-s.events:
			if !ok {
				t.Fatal("the stream ended")
			}
			if ev.name == ":" && skipComments {
				continue
			}
			return ev
		case <-timeout:
			t.Fatal("no event in 5 seconds")
		}
	}
}

// ends checks that the stream ends after a bye with reason.
func (s *stream) ends(t *testing.T, reason string) {
	t.Helper()
	ev := s.next(t, true)
	if ev.name != "bye" || ev.data != `{"reason":"`+reason+`"}` {
		t.Fatalf("got %+v, want bye %s", ev, reason)
	}
	select {
	case _, ok := <-s.events:
		if ok {
			t.Fatal("more after bye")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end after bye")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEventsAuth(t *testing.T) {
	f := newFixture(t, false)
	wantError(t, f.do("GET", "/api/events", "", ""), http.StatusUnauthorized, "unauthorized")
	monitor, _, err := f.srv.App.CreateKey(context.Background(), "prom", "monitor")
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, f.do("GET", "/api/events", "", "", bearer(monitor)...), http.StatusForbidden, "forbidden")

	// A viewer key may follow the events; revoking it ends the stream at
	// the next heartbeat.
	f.srv.heartbeat = 30 * time.Millisecond
	ts := streamServer(t, f)
	viewer, info, err := f.srv.App.CreateKey(context.Background(), "reader", "viewer")
	if err != nil {
		t.Fatal(err)
	}
	s, resp := openStream(t, ts, "", bearer(viewer)...)
	if s == nil {
		t.Fatalf("viewer key: %d", resp.StatusCode)
	}
	if ev := s.next(t, true); ev.name != "hello" {
		t.Fatalf("%+v", ev)
	}
	if err := f.srv.App.RevokeKey(context.Background(), info.ID); err != nil {
		t.Fatal(err)
	}
	s.ends(t, byeExpired)
}

func TestEventsStream(t *testing.T) {
	f := newFixture(t, false)
	safeClock(f)
	ts := streamServer(t, f)
	cookie := f.login(t)
	s, resp := openStream(t, ts, cookie)
	if s == nil {
		t.Fatalf("%d", resp.StatusCode)
	}
	for k, want := range map[string]string{"Content-Type": "text/event-stream; charset=utf-8", "Cache-Control": "no-store", "X-Accel-Buffering": "no"} {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}
	if ev := s.next(t, true); ev.name != "hello" || ev.data != `{"version":"test-version"}` {
		t.Fatalf("hello: %+v", ev)
	}
	// Past the server's read and write timeouts the stream still works.
	time.Sleep(500 * time.Millisecond)

	// Saving a share through the API delivers a state event.
	share := `{"revision":0,"share":{"name":"media","path":"` + f.dir + `/mnt/media","smb":{"enabled":true,"browseable":true,"access":"public","users":{}},"nfs":{"enabled":false,"clients":[]}}}`
	if w := f.do("POST", "/api/shares", share, cookie); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("create share: %d %s", w.Code, w.Body)
	}
	if ev := s.next(t, true); ev.name != "state" || ev.data != `{"revision":1}` {
		t.Fatalf("after saving a share: %+v", ev)
	}
	// Anything published reaches it, data as given.
	f.srv.App.Publish(app.EventBackups, map[string]string{"name": "offsite"})
	if ev := s.next(t, true); ev.name != "backups" || ev.data != `{"name":"offsite"}` {
		t.Fatalf("backups: %+v", ev)
	}
	if f.streamCount() != 1 || f.srv.App.Subscribers() != 1 {
		t.Fatalf("%d streams, %d subscribers", f.streamCount(), f.srv.App.Subscribers())
	}
	// The client going away ends the handler and frees its place.
	s.cancel()
	waitFor(t, "the stream to close", func() bool { return f.streamCount() == 0 && f.srv.App.Subscribers() == 0 })
}

func (f *fixture) streamCount() int { return f.srv.streamCount() }

// Comment heartbeats; the session is checked on each, and its expiry ends
// the stream.
func TestEventsHeartbeatAndExpiry(t *testing.T) {
	f := newFixture(t, false)
	setNow := safeClock(f)
	f.srv.heartbeat = 30 * time.Millisecond
	ts := streamServer(t, f)
	cookie := f.login(t)
	s, _ := openStream(t, ts, cookie)
	if ev := s.next(t, true); ev.name != "hello" {
		t.Fatalf("%+v", ev)
	}
	if ev := s.next(t, false); ev.name != ":" || ev.data != "ping" {
		t.Fatalf("heartbeat: %+v", ev)
	}
	setNow(f.now.Add(sessionLifetime + time.Second))
	s.ends(t, byeExpired)
}

func TestEventsEndOnSignOutAndShutdown(t *testing.T) {
	f := newFixture(t, false)
	safeClock(f)
	ts := streamServer(t, f)
	cookie := f.login(t)
	other := f.login(t)
	s, _ := openStream(t, ts, cookie)
	s2, _ := openStream(t, ts, other)
	s.next(t, true)
	s2.next(t, true)
	if w := f.do("POST", "/api/logout", "", cookie); w.Code != http.StatusNoContent {
		t.Fatalf("logout: %d", w.Code)
	}
	s.ends(t, byeSignedOut)
	// The other session's stream goes on until the server shuts down.
	f.srv.App.Publish(app.EventStorage, nil)
	if ev := s2.next(t, true); ev.name != "storage" {
		t.Fatalf("%+v", ev)
	}
	shut := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shut <- ts.Config.Shutdown(ctx)
	}()
	s2.ends(t, byeShutdown)
	if err := <-shut; err != nil {
		t.Fatalf("shutdown waited on the stream: %v", err)
	}
}

func TestEventsCap(t *testing.T) {
	f := newFixture(t, false)
	f.srv.streams.cap = 2
	ts := streamServer(t, f)
	cookie := f.login(t)
	a, _ := openStream(t, ts, cookie)
	b, _ := openStream(t, ts, cookie)
	a.next(t, true)
	b.next(t, true)
	if s, resp := openStream(t, ts, cookie); s != nil || resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("over the cap: %v %d", s != nil, resp.StatusCode)
	} else {
		var e errorBody
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if json.Unmarshal(data, &e) != nil || e.Code != "too_many_streams" {
			t.Fatalf("%s", data)
		}
	}
	a.cancel()
	waitFor(t, "a place to free", func() bool { return f.streamCount() == 1 })
	if c, resp := openStream(t, ts, cookie); c == nil {
		t.Fatalf("after one closed: %d", resp.StatusCode)
	}
}

// The demo's visitors get the stream too.
func TestEventsInDemo(t *testing.T) {
	f := newFixture(t, false)
	f.srv.Demo, f.srv.PasswordHash = true, ""
	f.h = f.srv.Handler()
	ts := streamServer(t, f)
	s, resp := openStream(t, ts, f.login(t))
	if s == nil {
		t.Fatalf("%d", resp.StatusCode)
	}
	if ev := s.next(t, true); ev.name != "hello" {
		t.Fatalf("%+v", ev)
	}
	f.srv.App.Publish(app.EventState, map[string]int{"revision": 9})
	if ev := s.next(t, true); ev.data != `{"revision":9}` {
		t.Fatalf("%+v", ev)
	}
}
