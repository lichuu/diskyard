package heartbeat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func shortDelays(t *testing.T) {
	old := delays
	delays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { delays = old })
}

type got struct {
	method, path, query, auth, body string
}

func TestSend(t *testing.T) {
	shortDelays(t)
	const token = "tok-very-secret"
	long := strings.Repeat("e", 500)
	for _, tc := range []struct {
		name   string
		target Target
		status int
		reply  string
		beat   Beat
		check  func(t *testing.T, reqs []got)
		errSub string
	}{
		{name: "gatus ok", target: Target{Kind: KindGatus, Token: token, Endpoint: "backups_nightly"}, status: 200, beat: Beat{OK: true, Message: "ignored"},
			check: func(t *testing.T, reqs []got) {
				r := reqs[0]
				if r.method != "POST" || r.path != "/api/v1/endpoints/backups_nightly/external" || r.query != "duration=0s&success=true" || r.auth != "Bearer "+token {
					t.Errorf("%+v", r)
				}
			}},
		{name: "gatus failure truncated", target: Target{Kind: KindGatus, Token: token, Endpoint: "e"}, status: 200, beat: Beat{Error: long, Duration: 90 * time.Second},
			check: func(t *testing.T, reqs []got) {
				if !strings.Contains(reqs[0].query, "success=false") || !strings.Contains(reqs[0].query, "duration=90s") ||
					!strings.Contains(reqs[0].query, "error="+strings.Repeat("e", 297)+"...") {
					t.Errorf("%+v", reqs[0])
				}
			}},
		{name: "healthchecks ok", target: Target{Kind: KindHealthchecks}, status: 200, reply: "OK", beat: Beat{OK: true},
			check: func(t *testing.T, reqs []got) {
				if reqs[0].method != "POST" || reqs[0].path != "/ping/abc" || reqs[0].body != "ok" {
					t.Errorf("%+v", reqs[0])
				}
			}},
		{name: "healthchecks ok with a message", target: Target{Kind: KindHealthchecks}, status: 200, beat: Beat{OK: true, Message: "degraded: backup x is stale"},
			check: func(t *testing.T, reqs []got) {
				if reqs[0].path != "/ping/abc" || reqs[0].body != "degraded: backup x is stale" {
					t.Errorf("%+v", reqs[0])
				}
			}},
		{name: "healthchecks failure", target: Target{Kind: KindHealthchecks}, status: 200, beat: Beat{Error: long},
			check: func(t *testing.T, reqs []got) {
				if reqs[0].path != "/ping/abc/fail" || len(reqs[0].body) != 300 {
					t.Errorf("%+v", reqs[0])
				}
			}},
		{name: "healthchecks unknown check", target: Target{Kind: KindHealthchecks}, status: 200, reply: "OK (not found)", beat: Beat{OK: true},
			check: func(t *testing.T, reqs []got) {
				if len(reqs) != 1 {
					t.Errorf("%d attempts", len(reqs))
				}
			}, errSub: "not found"},
		{name: "uptime kuma ok with a message", target: Target{Kind: KindUptimeKuma}, status: 200, beat: Beat{OK: true, Message: "all well"},
			check: func(t *testing.T, reqs []got) {
				if reqs[0].method != "GET" || !strings.Contains(reqs[0].query, "status=up") || !strings.Contains(reqs[0].query, "msg=all+well") {
					t.Errorf("%+v", reqs[0])
				}
			}},
		{name: "uptime kuma failure", target: Target{Kind: KindUptimeKuma}, status: 200, beat: Beat{Error: "broken"},
			check: func(t *testing.T, reqs []got) {
				if reqs[0].method != "GET" || !strings.Contains(reqs[0].query, "status=down") || !strings.Contains(reqs[0].query, "msg=broken") || !strings.Contains(reqs[0].query, "ping=") {
					t.Errorf("%+v", reqs[0])
				}
			}},
		{name: "server error retried", target: Target{Kind: KindHealthchecks}, status: 503, beat: Beat{OK: true},
			check: func(t *testing.T, reqs []got) {
				if len(reqs) != 3 {
					t.Errorf("%d attempts", len(reqs))
				}
			}, errSub: "503"},
		{name: "client error not retried", target: Target{Kind: KindGatus, Token: token, Endpoint: "e"}, status: 401, beat: Beat{OK: true},
			check: func(t *testing.T, reqs []got) {
				if len(reqs) != 1 {
					t.Errorf("%d attempts", len(reqs))
				}
			}, errSub: "401"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var reqs []got
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				reqs = append(reqs, got{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), string(body)})
				mu.Unlock()
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer srv.Close()
			tg := tc.target
			tg.URL = srv.URL + "/ping/abc"
			if tg.Kind == KindGatus {
				tg.URL = srv.URL
			}
			err := tg.Send(context.Background(), srv.Client(), tc.beat)
			if tc.errSub == "" && err != nil {
				t.Fatalf("send: %v", err)
			}
			if tc.errSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errSub) {
					t.Fatalf("err %v", err)
				}
				if strings.Contains(err.Error(), "/ping/abc") || strings.Contains(err.Error(), token) {
					t.Errorf("secret in error: %v", err)
				}
			}
			tc.check(t, reqs)
		})
	}
}

func TestCheckURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://status.example.com":   true,
		"http://192.0.2.1:8080/ping":   false, // documentation range: not private
		"http://10.0.0.5/ping":         true,
		"http://127.0.0.1:3001/api":    true,
		"http://[fd00::5]:8080/":       true,
		"http://status.example.com":    false,
		"http://localhost:8080":        false,
		"https://user:pw@example.com/": false,
		"ftp://example.com/":           false,
		"https://example.com/a b":      false,
	} {
		if err := CheckURL(raw); (err == nil) != ok {
			t.Errorf("%s: %v", raw, err)
		}
	}
	// The refusal of a host name over http says what is allowed and why.
	err := CheckURL("http://gatus.lan:8080/secret-path?token=x")
	if err == nil || !strings.Contains(err.Error(), `uses the host name "gatus.lan"`) || !strings.Contains(err.Error(), "192.168.0.0/16") ||
		!strings.Contains(err.Error(), "For plain http, use the monitor's private IP address") || strings.Contains(err.Error(), "secret-path") {
		t.Errorf("%v", err)
	}
	if err := CheckURL("http://192.0.2.1/x"); err == nil || !strings.Contains(err.Error(), "192.0.2.1 is a public address") {
		t.Errorf("%v", err)
	}
}

func writeSecret(t *testing.T, name, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfig(t *testing.T) {
	good := []Config{
		{Kind: KindGatus, URLFile: "/etc/diskyard/hb.url", TokenFile: "/etc/diskyard/hb.token", Endpoint: "nas_diskyard"},
		{Kind: KindHealthchecks, URLFile: "/etc/diskyard/hb.url", IntervalMinutes: 1},
		{Kind: KindUptimeKuma, URLFile: "/etc/diskyard/hb.url", IntervalMinutes: 1440, FailOnDegraded: true},
	}
	for _, c := range good {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	for want, c := range map[string]Config{
		"kind must be":                     {Kind: "pagerduty", URLFile: "/x"},
		"url_file is required":             {Kind: KindHealthchecks},
		"clean absolute path":              {Kind: KindHealthchecks, URLFile: "hb.url"},
		"token_file is required for gatus": {Kind: KindGatus, URLFile: "/x", Endpoint: "e"},
		"endpoint must be":                 {Kind: KindGatus, URLFile: "/x", TokenFile: "/y", Endpoint: "a b"},
		"for gatus only":                   {Kind: KindUptimeKuma, URLFile: "/x", Endpoint: "e"},
		"interval_minutes":                 {Kind: KindHealthchecks, URLFile: "/x", IntervalMinutes: 1441},
	} {
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", c, err, want)
		}
	}
	if (Config{}).Interval() != 5*time.Minute || (Config{IntervalMinutes: 2}).Interval() != 2*time.Minute {
		t.Error("interval")
	}

	c := Config{Kind: KindGatus, URLFile: writeSecret(t, "u", "https://status.example.com\n", 0o600),
		TokenFile: writeSecret(t, "t", "tok\n", 0o600), Endpoint: "nas_diskyard"}
	tg, err := c.Target()
	if err != nil || tg.URL != "https://status.example.com" || tg.Token != "tok" || tg.Endpoint != "nas_diskyard" {
		t.Errorf("%+v %v", tg, err)
	}
	c.TokenFile = writeSecret(t, "t2", "tok", 0o644)
	if _, err := c.Target(); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("%v", err)
	}
	c = Config{Kind: KindHealthchecks, URLFile: writeSecret(t, "u2", "http://hc.example.com/ping/secret-uuid", 0o600)}
	if _, err := c.Target(); err == nil || strings.Contains(err.Error(), "secret-uuid") || !strings.Contains(err.Error(), "must use https") {
		t.Errorf("%v", err)
	}
}
