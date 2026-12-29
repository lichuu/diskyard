package web

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
)

// liveServer is the console on a real listener with a server's timeouts, only
// shorter, and the live connection of a signed-in viewer to it.
func liveServer(t *testing.T, https bool, ping, timeout time.Duration) (events *EventBroker, authMgr *auth.Manager, db string, token string, lines chan string) {
	t.Helper()
	dir := t.TempDir()
	db = filepath.Join(dir, "db.sqlite")
	st, err := store.Open(db, filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	host := driver.NewMock()
	events = NewEventBroker()
	events.ping = ping
	authMgr = auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, events.Publish)
	srv := NewServer(st, host, authMgr, jobEng, alerts.NewEngine(st, host, events.Publish), metrics.NewCollector(st, host, true), events, "test", "mock", false)
	if _, err := authMgr.CreateAccount(context.Background(), "vera", domain.RoleViewer, "password-1"); err != nil {
		t.Fatal(err)
	}
	if token, err = authMgr.IssueSession(context.Background(), "vera", domain.RoleViewer, "password"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Config.ReadTimeout, ts.Config.WriteTimeout = timeout, timeout
	if https {
		ts.EnableHTTP2 = true
		ts.StartTLS()
	} else {
		ts.Start()
	}
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/v1/events", nil)
	req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: token})
	res, err := ts.Client().Do(req)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("live connection: %v %v", res, err)
	}
	t.Cleanup(func() { res.Body.Close() })
	lines = make(chan string, 256)
	go func() {
		defer close(lines)
		for sc := bufio.NewScanner(res.Body); sc.Scan(); {
			lines <- sc.Text()
		}
	}()
	return events, authMgr, db, token, lines
}

// waitLine reads until a line has want, and says whether one came before the
// connection ended.
func waitLine(t *testing.T, lines chan string, want string) bool {
	t.Helper()
	late := time.After(10 * time.Second)
	for {
		select {
		case line, open := <-lines:
			if !open {
				return false
			}
			if strings.Contains(line, want) {
				return true
			}
		case <-late:
			t.Fatalf("no %q and no end of the connection", want)
		}
	}
}

func TestLiveConnectionOutlivesTheServerTimeouts(t *testing.T) {
	for name, https := range map[string]bool{"HTTP/1.1": false, "HTTP/2": true} {
		t.Run(name, func(t *testing.T) {
			events, _, _, _, lines := liveServer(t, https, 50*time.Millisecond, 300*time.Millisecond)
			if !waitLine(t, lines, "event: hello") {
				t.Fatal("no hello")
			}
			time.Sleep(900 * time.Millisecond)
			events.Publish("shares")
			if !waitLine(t, lines, "event: shares") {
				t.Fatal("the live connection was cut by the server's timeouts")
			}
		})
	}
}

func TestLiveConnectionEndsWithItsSession(t *testing.T) {
	_, authMgr, _, token, lines := liveServer(t, false, 50*time.Millisecond, time.Minute)
	if !waitLine(t, lines, "event: ping") {
		t.Fatal("the connection of a signed-in viewer ended")
	}
	if err := authMgr.RevokeCookie(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	waitLine(t, lines, "the end of the connection")
}

// An account that cannot be read for a moment is not one that is gone.
func TestLiveConnectionOutlivesAPassingDatabaseError(t *testing.T) {
	events, authMgr, path, token, lines := liveServer(t, false, 20*time.Millisecond, time.Minute)
	db, err := store.OpenRawForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE accounts RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	if _, err := authMgr.AuthenticateCookie(context.Background(), token); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the account could still be read, or counts as gone: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := db.Exec(`ALTER TABLE away RENAME TO accounts`); err != nil {
		t.Fatal(err)
	}
	events.Publish("shares")
	if !waitLine(t, lines, "event: shares") {
		t.Fatal("the live connection ended")
	}
	if _, err := authMgr.AuthenticateCookie(context.Background(), token); err != nil {
		t.Fatalf("the session is gone: %v", err)
	}
}

// The hello of a new connection names the newest event, so a browser that was
// away knows whether it missed one.
func TestLiveConnectionSaysWhatTheNewestEventIs(t *testing.T) {
	events, _, _, _, lines := liveServer(t, false, time.Minute, time.Minute)
	id := func() string {
		t.Helper()
		select {
		case line := <-lines:
			for ; !strings.HasPrefix(line, "id: "); line = <-lines {
			}
			return line
		case <-time.After(10 * time.Second):
			t.Fatal("no event")
			return ""
		}
	}
	hello := id()
	events.Publish("shares")
	shares := id()
	events.Publish("jobs")
	if jobs := id(); hello == shares || shares == jobs || jobs != "id: "+events.newestID() {
		t.Fatalf("ids %q, %q, %q, newest %q", hello, shares, jobs, events.newestID())
	}
	if other := NewEventBroker(); other.newestID() == hello[4:] {
		t.Fatal("a restarted server gives the same ids again")
	}
}

// Other open pages list the snapshots again when one is made and when one is deleted.
func TestSnapshotChangesAreLiveEvents(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.UpsertShareDirect(t.Context(), domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}); err != nil {
		t.Fatal(err)
	}
	host, events, authMgr := driver.NewMock(), NewEventBroker(), auth.NewManager(st)
	_, key, err := authMgr.CreateAPIKey(t.Context(), "all", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	h := NewServer(st, host, authMgr, jobs.NewEngine(st, host, events.Publish), alerts.NewEngine(st, host, events.Publish), metrics.NewCollector(st, host, true), events, "test", "mock", false).Handler()
	var topics []string
	events.onPublish(func(topic string) { topics = append(topics, topic) })
	for _, r := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/shares/media/snapshots", `{"snapName":"one"}`},
		{http.MethodDelete, "/api/v1/shares/media/snapshots/one", ""},
	} {
		topics = nil
		req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || len(topics) != 1 || topics[0] != "jobs" {
			t.Errorf("%s %s: %d %s, events %q", r.method, r.path, rec.Code, rec.Body, topics)
		}
	}
}
