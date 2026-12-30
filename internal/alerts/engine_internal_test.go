package alerts

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"diskyard/internal/domain"
)

func jobFinishedAt(schedule string, finished time.Time) domain.Job {
	return domain.Job{
		ID: "j", Name: "J", Kind: "backup.restic", Schedule: schedule, Enabled: true,
		LastRun: &domain.JobRun{Status: "ok", FinishedAt: finished.UTC().Format(time.RFC3339Nano)},
	}
}

// A weekday-only job that last succeeded on Friday is not overdue over the
// weekend; it becomes overdue only after Monday's run has been missed by a
// full interval.
func TestCheckJobOverdueWeekdaySchedule(t *testing.T) {
	fri := time.Date(2026, 12, 11, 3, 10, 0, 0, time.Local) // Friday
	j := jobFinishedAt("0 3 * * 1-5", fri)
	for _, tc := range []struct {
		now  time.Time
		want bool
	}{
		{fri.Add(47 * time.Hour), false},                          // Sunday 02:10
		{time.Date(2026, 12, 13, 23, 0, 0, 0, time.Local), false}, // Sunday night
		{time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local), false}, // Monday midday
		{time.Date(2026, 12, 15, 3, 30, 0, 0, time.Local), true},  // Tuesday after Monday's run missed
		{time.Date(2026, 12, 14, 3, 0, 0, 0, time.Local).Add(-time.Minute), false},
	} {
		if got, _ := checkJobOverdue(j, tc.now); got != tc.want {
			t.Errorf("now=%s overdue=%v want %v", tc.now.Format(time.RFC1123), got, tc.want)
		}
	}
}

func TestCheckJobOverdueDailyAndMinimum(t *testing.T) {
	fin := time.Date(2026, 12, 1, 2, 5, 0, 0, time.Local)
	daily := jobFinishedAt("0 2 * * *", fin)
	if got, _ := checkJobOverdue(daily, fin.Add(47*time.Hour)); got {
		t.Fatal("daily job overdue before the second missed run")
	}
	if got, _ := checkJobOverdue(daily, fin.Add(48*time.Hour)); !got {
		t.Fatal("daily job not overdue after two missed runs")
	}
	fin15 := time.Date(2026, 12, 1, 10, 1, 0, 0, time.Local)
	freq := jobFinishedAt("*/15 * * * *", fin15)
	if got, _ := checkJobOverdue(freq, fin15.Add(90*time.Minute)); got {
		t.Fatal("frequent job overdue inside the 2h minimum")
	}
	if got, _ := checkJobOverdue(freq, fin15.Add(2*time.Hour+time.Minute)); !got {
		t.Fatal("frequent job not overdue after 2h")
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("dial tcp: connection refused")
}

// Client errors must not echo the URL: for Telegram, Discord, Slack and
// Healthchecks the URL path is the credential.
func TestDeliveryErrorsRedactCredentialURLs(t *testing.T) {
	e := &Engine{client: &http.Client{Transport: failingTransport{}}}
	const secretPath = "/bot123456:AAH-SECRET-TOKEN/sendMessage"
	err := e.deliver(t.Context(), domain.AlertRoute{Kind: "telegram", Endpoint: "https://api.telegram.org" + secretPath}, "", notification{Text: "x"})
	if err == nil {
		t.Fatal("expected delivery error")
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error leaks credential URL: %v", err)
	}
	if !strings.Contains(err.Error(), "api.telegram.org") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("error lost useful context: %v", err)
	}
}

// The Pushover app token must come from the encrypted secret only; route
// Config is readable by any "read" principal.
func TestPushoverIgnoresPlaintextConfigToken(t *testing.T) {
	e := &Engine{client: &http.Client{Transport: failingTransport{}}}
	err := e.deliver(t.Context(), domain.AlertRoute{
		Kind: "pushover", Endpoint: "uUserKey", Config: map[string]string{"token": "plaintext"},
	}, "", notification{Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "requires app token") {
		t.Fatalf("expected missing-token error, got %v", err)
	}
}

func TestIsPublicAddrSpecialRanges(t *testing.T) {
	for _, s := range []string{
		"0.1.2.3", "192.0.0.8", "198.18.0.1", "240.0.0.1", "255.255.255.255",
		"64:ff9b::a9fe:a9fe", // NAT64 of 169.254.169.254
		"64:ff9b::7f00:1",    // NAT64 of 127.0.0.1
		"2002:c0a8:0101::1",  // 6to4 of 192.168.1.1
		"::ffff:10.0.0.1", "fd00::1", "100.64.1.1", "2001:db8::1",
	} {
		if isPublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s classified as public", s)
		}
	}
	for _, s := range []string{"142.250.1.1", "2a00:1450:4001::1", "64:ff9b::8efa:101", "2002:8efa:0101::1"} {
		if !isPublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s classified as non-public", s)
		}
	}
}

// recordingTransport answers every request with status and keeps them.
type recordingTransport struct {
	status int
	reqs   []*http.Request
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.reqs = append(r.reqs, req)
	return &http.Response{StatusCode: r.status, Header: http.Header{"Location": {"https://elsewhere.example/"}}, Body: http.NoBody, Request: req}, nil
}

func TestHeartbeatPingAddresses(t *testing.T) {
	const (
		gatus  = "https://status.example/api/v1/endpoints/nas_diskyard/external"
		reason = "Pool tank & co is 95% full; see a=b #1 + ü"
		inURL  = "Pool+tank+%26+co+is+95%25+full%3B+see+a%3Db+%231+%2B+%C3%BC"
	)
	for _, c := range []struct {
		name, endpoint string
		config         map[string]string
		ok             bool
		reason, want   string // want "" means no ping
	}{
		{name: "derived", endpoint: gatus, reason: reason, want: "POST " + gatus + "?error=" + inURL + "&success=false"},
		{name: "derived keeps parameters", endpoint: gatus + "?success=true&duration=1s", reason: "x", want: "POST " + gatus + "?duration=1s&error=x&success=false"},
		{name: "long reason", endpoint: gatus, reason: strings.Repeat("x", 400), want: "POST " + gatus + "?error=" + strings.Repeat("x", 300) + "&success=false"},
		{name: "credentials", endpoint: gatus, reason: "https://alice:hunter2@backup.example", want: "POST " + gatus + "?error=https%3A%2F%2F%2A%2A%2A%40backup.example&success=false"},
		{name: "explicit wins", endpoint: gatus, config: map[string]string{"failEndpoint": "https://other.example/x/external?success=false&a=b"}, reason: "x", want: "POST https://other.example/x/external?a=b&error=x&success=false"},
		{name: "explicit without success", endpoint: gatus, config: map[string]string{"failEndpoint": gatus}, reason: "x", want: "POST " + gatus + "?error=x&success=false"},
		{name: "explicit elsewhere", endpoint: "https://status.example/nas", config: map[string]string{"provider": "gatus", "failEndpoint": "https://status.example/nas-down"}, reason: "x", want: "POST https://status.example/nas-down?error=x"},
		{name: "provider without an external address", endpoint: "https://status.example/nas", config: map[string]string{"provider": "gatus"}, reason: "x"},
		{name: "healthy", endpoint: gatus, ok: true, reason: "ok", want: "POST " + gatus + "?success=true"},
		{name: "healthy keeps address", endpoint: gatus + "?success=true&duration=1s", ok: true, reason: "ok", want: "POST " + gatus + "?success=true&duration=1s"},
		{name: "healthy keeps raw query", endpoint: gatus + "?a=%ff&c;d&%zz=1", ok: true, want: "POST " + gatus + "?a=%ff&c;d&%zz=1&success=true"},
		{name: "healthy fills empty success", endpoint: gatus + "?success=&c;d", ok: true, want: "POST " + gatus + "?success=true&c;d"},

		{name: "kuma", endpoint: "https://kuma.example/api/push/tok?status=up", reason: "x"},
		{name: "kuma healthy", endpoint: "https://kuma.example/api/push/tok?status=up", ok: true, reason: "ok", want: "GET https://kuma.example/api/push/tok?status=up"},
		{name: "kuma explicit", endpoint: "https://kuma.example/api/push/tok?status=up", config: map[string]string{"failEndpoint": "https://kuma.example/api/push/tok?status=down"}, reason: "x", want: "POST https://kuma.example/api/push/tok?status=down"},
		{name: "healthchecks", endpoint: "https://hc-ping.com/uuid", reason: "x", want: "POST https://hc-ping.com/uuid/fail"},
		{name: "healthchecks with an escaped slash", endpoint: "https://hc-ping.com/key/a%2Fb/?x=1", reason: "x", want: "POST https://hc-ping.com/key/a%2Fb/fail?x=1"},
		{name: "healthchecks healthy", endpoint: "https://hc-ping.com/uuid", ok: true, reason: "ok", want: "GET https://hc-ping.com/uuid"},
		{name: "healthchecks named external", endpoint: "https://hc-ping.com/key/external", reason: "x", want: "POST https://hc-ping.com/key/external/fail"},
		{name: "healthchecks named external, healthy", endpoint: "https://hc-ping.com/key/external", ok: true, reason: "ok", want: "POST https://hc-ping.com/key/external"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt := &recordingTransport{status: 200}
			e := &Engine{client: &http.Client{Transport: rt}}
			r := domain.AlertRoute{Kind: "heartbeat", Endpoint: c.endpoint, Config: c.config}
			if err := e.pingHeartbeat(t.Context(), r, "tok", c.ok, c.reason); err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, req := range rt.reqs {
				got += req.Method + " " + req.URL.String()
				if req.Header.Get("Authorization") != "Bearer tok" {
					t.Errorf("token not sent: %v", req.Header)
				}
			}
			if got != c.want {
				t.Fatalf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

// An address is often a key. The reason why it cannot be read quotes parts of
// it, and the error reaches the log and the API.
func TestUnreadableAddressStaysOutOfErrors(t *testing.T) {
	e := &Engine{client: &http.Client{Transport: &recordingTransport{status: 200}}}
	for _, endpoint := range []string{"https://ntfy.example:s3cret", "https://ntfy.example/%s3cret"} {
		for name, err := range map[string]error{
			"json":      e.postJSON(t.Context(), endpoint, "x", ""),
			"heartbeat": e.pingHeartbeat(t.Context(), domain.AlertRoute{Kind: "heartbeat", Endpoint: endpoint}, "", true, "ok"),
		} {
			if err == nil || strings.Contains(err.Error(), "s3") {
				t.Errorf("%s to %s: %v", name, endpoint, err)
			}
		}
	}
}

// A test must not make Gatus report the server as down.
func TestGatusTestIsHealthyPing(t *testing.T) {
	rt := &recordingTransport{status: 200}
	e := &Engine{client: &http.Client{Transport: rt}}
	r := domain.AlertRoute{Kind: "heartbeat", Endpoint: "https://status.example/api/v1/endpoints/x/external"}
	if err := e.SendTest(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if len(rt.reqs) != 1 || rt.reqs[0].URL.RawQuery != "success=true" {
		t.Fatalf("test ping: %+v", rt.reqs)
	}
}

// The failure address holds the reason: errors must not repeat it, and a
// redirect must not carry it or the token elsewhere.
func TestGatusFailureStaysPrivate(t *testing.T) {
	r := domain.AlertRoute{Kind: "heartbeat", Endpoint: "https://status.example/api/v1/endpoints/x/external"}
	e := NewEngine(nil, nil, nil)
	e.client.Transport = failingTransport{}
	err := e.pingHeartbeat(t.Context(), r, "tok", false, "private-reason")
	if err == nil || strings.Contains(err.Error(), "private-reason") || strings.Contains(err.Error(), "endpoints") {
		t.Fatalf("connection error: %v", err)
	}
	rt := &recordingTransport{status: http.StatusTemporaryRedirect}
	e.client.Transport = rt
	err = e.pingHeartbeat(t.Context(), r, "tok", false, "private-reason")
	if err == nil || strings.Contains(err.Error(), "private-reason") || len(rt.reqs) != 1 {
		t.Fatalf("redirect: %v, %d requests", err, len(rt.reqs))
	}
}

func TestHeartbeatStateReasons(t *testing.T) {
	now := time.Now()
	e := NewEngine(nil, nil, nil)
	strict := map[string]string{"failOnWarning": "true"}
	for _, c := range []struct {
		critical, warning []string
		config            map[string]string
		ok                bool
		msg               string
	}{
		{[]string{"c1", "c2"}, []string{"w"}, strict, false, "c1; c2; w"},
		{[]string{"c1", "c2"}, []string{"w"}, nil, false, "c1; c2"},
		{nil, []string{"w"}, strict, false, "w"},
		{nil, []string{"w"}, nil, true, "w"},
		{nil, nil, strict, true, "ok"},
	} {
		e.health = healthSnapshot{at: now, critical: c.critical, warning: c.warning}
		if ok, msg, ready := e.heartbeatState(domain.AlertRoute{Config: c.config}, now); ok != c.ok || msg != c.msg || !ready {
			t.Errorf("%+v: got %v %q %v", c, ok, msg, ready)
		}
	}
}

func TestAlertAfterIdleConnectionClosed(t *testing.T) {
	var seen sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, reused := seen.LoadOrStore(r.RemoteAddr, true); reused {
			// The idle connection closes just as the next POST arrives.
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	e := NewEngine(nil, nil, nil)
	for range 2 {
		if err := e.SendTest(t.Context(), domain.AlertRoute{Kind: "webhook", Endpoint: srv.URL}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHTTPAlertDeliveryTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := NewEngine(nil, nil, nil)
		route := domain.AlertRoute{Kind: "webhook", Endpoint: "https://alerts.example"}
		for _, delay := range []time.Duration{18 * time.Second, 21 * time.Second} {
			e.client.Transport = pushTransport(func(r *http.Request) (*http.Response, error) {
				select {
				case <-time.After(delay):
					return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			})
			err := e.SendTest(t.Context(), route)
			if (err == nil) != (delay < 20*time.Second) {
				t.Errorf("destination answered after %s: %v", delay, err)
			}
		}
	})
}
