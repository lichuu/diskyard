package alert

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

type hit struct {
	method string
	path   string
	header http.Header
	body   string
}

// recorder is a webhook endpoint that records every request and answers
// with the next status in statuses (the last one repeats).
type recorder struct {
	mu       sync.Mutex
	hits     []hit
	statuses []int
	location string
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.hits = append(r.hits, hit{req.Method, req.URL.RequestURI(), req.Header.Clone(), string(body)})
	status := http.StatusOK
	if len(r.statuses) > 0 {
		status = r.statuses[0]
		if len(r.statuses) > 1 {
			r.statuses = r.statuses[1:]
		}
	}
	r.mu.Unlock()
	if r.location != "" {
		w.Header().Set("Location", r.location)
	}
	w.WriteHeader(status)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.hits)
}

func (r *recorder) all() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hit{}, r.hits...)
}

const secretPath = "/hook/SECRETTOKEN?auth=SECRETQUERY"

// endpoint starts a recorder and returns a URL file pointing at it.
func endpoint(t *testing.T, statuses ...int) (*recorder, *httptest.Server, string) {
	t.Helper()
	rec := &recorder{statuses: statuses}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	return rec, srv, writeFile(t, "hook.url", srv.URL+secretPath+"\n", 0o600)
}

func testNotifier(cfg Config) *Notifier {
	n := New(cfg, "nas")
	n.now = func() time.Time { return t0 }
	n.backoff = []time.Duration{time.Millisecond, time.Millisecond}
	return n
}

func hookConfig(name, file, format string) Config {
	return Config{Webhooks: []Webhook{{Name: name, URLFile: file, Format: format}}}
}

var (
	evRaised   = Event{Kind: Raised, Key: "disk:WD-ABC123:failing", Text: "Disk WD-ABC123 is failing.", At: t0}
	evReminder = Event{Kind: Reminder, Key: "backup:offsite:stale", Text: "Backup offsite has not run for 3 days.", At: t0}
	evResolved = Event{Kind: Resolved, Key: "service:samba:stopped", Text: "The Samba service is stopped.", At: t0}
)

func sendOne(t *testing.T, cfg Config, events ...Event) Result {
	t.Helper()
	res := testNotifier(cfg).Send(context.Background(), events)
	if len(res) != 1 {
		t.Fatalf("%d results", len(res))
	}
	return res[0]
}

func TestNtfy(t *testing.T) {
	rec, _, file := endpoint(t)
	res := sendOne(t, hookConfig("phone", file, "ntfy"), evRaised, evReminder, evResolved)
	if !res.OK || res.Destination != "webhook:phone" {
		t.Fatalf("result %+v", res)
	}
	hits := rec.all()
	if len(hits) != 1 {
		t.Fatalf("%d requests", len(hits))
	}
	h := hits[0]
	if h.method != "POST" || h.path != secretPath {
		t.Fatalf("%s %s", h.method, h.path)
	}
	wantBody := "New:\n- Disk WD-ABC123 is failing.\n\nStill there:\n- Backup offsite has not run for 3 days.\n\nResolved:\n- The Samba service is stopped.\n"
	if h.body != wantBody {
		t.Fatalf("body %q", h.body)
	}
	for k, v := range map[string]string{
		"Title":        "diskyard on nas: 1 new problem, 1 problem still there, 1 problem resolved",
		"Priority":     "high",
		"Tags":         "warning",
		"Content-Type": "text/plain; charset=utf-8",
		"User-Agent":   "diskyard",
	} {
		if got := h.header.Get(k); got != v {
			t.Errorf("%s: %q, want %q", k, got, v)
		}
	}

	rec, _, file = endpoint(t)
	if res := sendOne(t, hookConfig("phone", file, "ntfy"), evResolved); !res.OK {
		t.Fatal(res.Error)
	}
	h = rec.all()[0]
	if h.header.Get("Priority") != "" || h.header.Get("Tags") != "white_check_mark" ||
		h.header.Get("Title") != "diskyard on nas: 1 problem resolved" || h.body != "Resolved:\n- The Samba service is stopped.\n" {
		t.Fatalf("resolved only: %v %q", h.header, h.body)
	}
}

func TestNtfyLongBodyIsCapped(t *testing.T) {
	rec, _, file := endpoint(t)
	var events []Event
	for i := range 40 {
		events = append(events, Event{Kind: Raised, Key: fmt.Sprint(i), Text: fmt.Sprintf("Problem %02d %s.", i, strings.Repeat("x", 200)), At: t0})
	}
	if res := sendOne(t, hookConfig("phone", file, "ntfy"), events...); !res.OK {
		t.Fatal(res.Error)
	}
	h := rec.all()[0]
	if len(h.body) > ntfyLimit || !strings.HasSuffix(h.body, "…more in diskyard.\n") || !strings.HasPrefix(h.body, "New:\n- Problem 00") {
		t.Fatalf("%d bytes: %q", len(h.body), h.body[len(h.body)-40:])
	}
	if h.header.Get("Title") != "diskyard on nas: 40 new problems" {
		t.Fatal(h.header.Get("Title"))
	}
}

func TestDiscord(t *testing.T) {
	rec, _, file := endpoint(t, http.StatusNoContent)
	if res := sendOne(t, hookConfig("chat", file, "discord"), Event{Kind: Raised, Key: "pool:tank:degraded", Text: "Pool <tank> is degraded @everyone.", At: t0}); !res.OK {
		t.Fatal(res.Error)
	}
	h := rec.all()[0]
	want := `{"content":"diskyard on nas: 1 new problem\n\nNew:\n- Pool <tank> is degraded @everyone.","allowed_mentions":{"parse":[]}}`
	if h.body != want || h.header.Get("Content-Type") != "application/json" {
		t.Fatalf("body %s", h.body)
	}
}

func TestDiscordSplitsAt2000(t *testing.T) {
	rec, _, file := endpoint(t)
	var events []Event
	for i := range 60 {
		// "é" and "😀" count 1 and 2 in Discord's (UTF-16) length.
		events = append(events, Event{Kind: Raised, Key: fmt.Sprint(i), Text: fmt.Sprintf("Problem %02d é😀 %s.", i, strings.Repeat("y", 90)), At: t0})
	}
	if res := sendOne(t, hookConfig("chat", file, "discord"), events...); !res.OK {
		t.Fatal(res.Error)
	}
	hits := rec.all()
	if len(hits) < 3 {
		t.Fatalf("%d requests, want the batch split", len(hits))
	}
	var all strings.Builder
	for i, h := range hits {
		var m struct{ Content string }
		if err := json.Unmarshal([]byte(h.body), &m); err != nil {
			t.Fatal(err)
		}
		if n := utf16Len(m.Content); n > discordLimit {
			t.Fatalf("message %d is %d long", i, n)
		}
		all.WriteString(m.Content + "\n")
	}
	for i := range 60 {
		if !strings.Contains(all.String(), fmt.Sprintf("- Problem %02d é😀", i)) {
			t.Fatalf("problem %d missing", i)
		}
	}
	if !strings.HasPrefix(all.String(), "diskyard on nas: 60 new problems\n\nNew:\n") {
		t.Fatal(all.String()[:60])
	}
}

func TestSlack(t *testing.T) {
	rec, _, file := endpoint(t)
	if res := sendOne(t, hookConfig("team", file, "slack"), Event{Kind: Resolved, Key: "k", Text: "Share <!channel> & co is back.", At: t0}); !res.OK {
		t.Fatal(res.Error)
	}
	h := rec.all()[0]
	want := `{"text":"diskyard on nas: 1 problem resolved\n\nResolved:\n- Share &lt;!channel&gt; &amp; co is back."}`
	if h.body != want || h.header.Get("Content-Type") != "application/json" {
		t.Fatalf("body %s", h.body)
	}
}

func TestJSONFormat(t *testing.T) {
	rec, _, file := endpoint(t)
	at := time.Date(2026, 1, 2, 4, 4, 5, 0, time.FixedZone("x", 3600))
	ev2 := evResolved
	ev2.At = at
	if res := sendOne(t, hookConfig("tool", file, "json"), evRaised, ev2); !res.OK {
		t.Fatal(res.Error)
	}
	hits := rec.all()
	want := []string{
		`{"event":"raised","key":"disk:WD-ABC123:failing","text":"Disk WD-ABC123 is failing.","host":"nas","time":"2026-01-02T03:04:05Z"}`,
		`{"event":"resolved","key":"service:samba:stopped","text":"The Samba service is stopped.","host":"nas","time":"2026-01-02T03:04:05Z"}`,
	}
	if len(hits) != 2 || hits[0].body != want[0] || hits[1].body != want[1] {
		t.Fatalf("%+v", hits)
	}
}

func TestRetries(t *testing.T) {
	tests := []struct {
		name     string
		statuses []int
		ok       bool
		hits     int
		errPart  string
	}{
		{"503 then success", []int{503, 200}, true, 2, ""},
		{"429 then success", []int{429, 204}, true, 2, ""},
		{"503 three times", []int{503}, false, 3, "the server answered HTTP 503 (tried 3 times)"},
		{"400 is not retried", []int{400}, false, 1, "the server refused the message (HTTP 400). Check the URL and the format."},
		{"404 is not retried", []int{404, 200}, false, 1, "HTTP 404"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec, srv, file := endpoint(t, tc.statuses...)
			res := sendOne(t, hookConfig("phone", file, "ntfy"), evRaised)
			if res.OK != tc.ok || rec.count() != tc.hits || !strings.Contains(res.Error, tc.errPart) {
				t.Fatalf("result %+v after %d requests", res, rec.count())
			}
			if !tc.ok && !strings.HasPrefix(res.Error, srv.URL+": ") {
				t.Fatalf("error should name scheme and host only: %q", res.Error)
			}
		})
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	target := &recorder{}
	tsrv := httptest.NewServer(target)
	defer tsrv.Close()
	rec := &recorder{statuses: []int{http.StatusFound}, location: tsrv.URL + "/elsewhere"}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	file := writeFile(t, "hook.url", srv.URL+secretPath, 0o600)
	res := sendOne(t, hookConfig("phone", file, "ntfy"), evRaised)
	if res.OK || !strings.Contains(res.Error, "redirect (HTTP 302). Put the final URL") {
		t.Fatalf("result %+v", res)
	}
	if rec.count() != 1 || target.count() != 0 {
		t.Fatalf("first server %d requests, redirect target %d", rec.count(), target.count())
	}
}

func TestWebhookURLNeverShown(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(io.Discard)

	_, _, refused := endpoint(t, 400)
	_, closed, closedFile := endpoint(t)
	closed.Close()
	cases := map[string]string{
		"refused":     refused,
		"unreachable": closedFile,
		"public http": writeFile(t, "a.url", "http://hooks.example.com"+secretPath, 0o600),
		"bad scheme":  writeFile(t, "b.url", "gopher://hooks.example.com"+secretPath, 0o600),
		"two lines":   writeFile(t, "c.url", "https://hooks.example.com"+secretPath+"\nhttps://x.example.com/SECRETTOKEN", 0o600),
		"credentials": writeFile(t, "d.url", "http://SECRETUSER:SECRETPASS@127.0.0.1:1/SECRETTOKEN", 0o600),
	}
	for name, file := range cases {
		res := sendOne(t, hookConfig("phone", file, "ntfy"), evRaised)
		if res.OK {
			t.Fatalf("%s: sent", name)
		}
		if strings.Contains(res.Error, "SECRET") {
			t.Errorf("%s: error shows the URL: %s", name, res.Error)
		}
		st := NewState()
		err := testNotifier(hookConfig("phone", file, "ntfy")).Flush(context.Background(), &st, []Event{evRaised})
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: flush error %v", name, err)
		}
	}
	if strings.Contains(logs.String(), "SECRET") {
		t.Fatalf("logged the URL: %s", logs.String())
	}
	if res := sendOne(t, hookConfig("phone", cases["public http"], "ntfy"), evRaised); !strings.Contains(res.Error, "http://hooks.example.com must use https") {
		t.Fatalf("public http: %s", res.Error)
	}
}

func TestWebhookSecretFilePermissions(t *testing.T) {
	rec, srv, _ := endpoint(t)
	file := writeFile(t, "hook.url", srv.URL+secretPath, 0o644)
	res := sendOne(t, hookConfig("phone", file, "ntfy"), evRaised)
	if res.OK || !strings.Contains(res.Error, "readable by group or others") || rec.count() != 0 {
		t.Fatalf("result %+v, %d requests", res, rec.count())
	}
}

func TestWebhookTLS(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewTLSServer(rec)
	defer srv.Close()
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	file := writeFile(t, "hook.url", srv.URL+secretPath, 0o600)

	// The test certificate is not in the system roots: refused, and not
	// retried (a retry would wait an hour and hit the context deadline).
	n := testNotifier(hookConfig("phone", file, "slack"))
	n.backoff = []time.Duration{time.Hour, time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := n.Send(ctx, []Event{evRaised})[0]
	if res.OK || !strings.Contains(res.Error, "couldn't verify the server's certificate") || strings.Contains(res.Error, "gave up") {
		t.Fatalf("untrusted certificate: %+v", res)
	}
	if strings.Contains(res.Error, "SECRET") {
		t.Fatal(res.Error)
	}

	n.rootCAs = x509.NewCertPool()
	n.rootCAs.AddCert(srv.Certificate())
	if res := n.Send(ctx, []Event{evRaised})[0]; !res.OK || rec.count() != 1 {
		t.Fatalf("trusted certificate: %+v", res)
	}
}

func TestTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	file := writeFile(t, "hook.url", srv.URL+secretPath, 0o600)
	n := testNotifier(hookConfig("phone", file, "ntfy"))
	n.timeout = 50 * time.Millisecond
	start := time.Now()
	res := n.Send(context.Background(), []Event{evRaised})[0]
	if res.OK || !strings.Contains(res.Error, "couldn't reach the server") || !strings.Contains(res.Error, "tried 3 times") {
		t.Fatalf("%+v", res)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout not applied")
	}
}

func TestSplitAndCap(t *testing.T) {
	long := strings.Repeat("z", 30)
	parts := split("a\n"+long+"\nb\n", 10, utf16Len)
	if len(parts) != 3 || parts[0] != "a" || parts[2] != "b" || utf16Len(parts[1]) > 10 || !strings.HasSuffix(parts[1], "…") {
		t.Fatalf("%q", parts)
	}
	if got := capText("one\ntwo\nthree\n", 100, byteLen); got != "one\ntwo\nthree\n" {
		t.Fatal(got)
	}
	got := capText(strings.Repeat("line\n", 100), 40, byteLen)
	if len(got) > 40 || !strings.HasSuffix(got, "…more in diskyard.\n") || !utf8.ValidString(got) {
		t.Fatalf("%q", got)
	}
}
