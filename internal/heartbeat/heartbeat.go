// Package heartbeat tells an outside monitor (Gatus, Healthchecks.io, Uptime
// Kuma) that something is alive and how it is doing: a backup job after each
// run (internal/job), and diskyard itself every few minutes (the top-level
// "heartbeat" config, sent by internal/app). Each kind is one case of
// request; adding a kind is adding a case there and in Config.Validate.
//
// It imports nothing of diskyard but internal/fileutil, so internal/system
// can hold its Config.
package heartbeat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The kinds of monitor.
const (
	KindGatus        = "gatus"
	KindHealthchecks = "healthchecks"
	KindUptimeKuma   = "uptime-kuma"
)

// MaxText bounds the error or message sent, in characters.
const MaxText = 300

// Beat is what one heartbeat reports.
type Beat struct {
	OK       bool
	Duration time.Duration
	// Error says what went wrong; sent only when OK is false.
	Error string
	// Message is a note sent with a success, where the monitor keeps one
	// (Uptime Kuma's msg, the Healthchecks.io ping body); empty means "OK".
	// Gatus keeps no text for a success, so it is not sent there.
	Message string
}

// Target is where heartbeats go. URL and Token are secrets: they are never
// in an error or a log line (Where names the target without them).
type Target struct {
	Kind string
	// URL is the Gatus base URL, the Healthchecks.io ping URL, or the
	// Uptime Kuma push URL.
	URL string
	// Token and Endpoint are for Gatus only: its external-endpoint token
	// and the endpoint's key.
	Token    string
	Endpoint string
}

// timeout bounds one attempt; delays are the pauses before the second and
// third attempts. Variables so tests can shorten them.
var (
	timeout = 15 * time.Second
	delays  = []time.Duration{2 * time.Second, 5 * time.Second}
)

// CheckURL accepts https, and plain http only to an IP address on this
// machine or a private network, as alert webhooks do: the URL (and a Gatus
// token) are secrets that plain http shows to every network it crosses, and
// a host name may resolve anywhere. Errors name the scheme and host only.
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || strings.ContainsAny(raw, " \t\r\n") {
		return errors.New("must be an absolute http or https URL without spaces, a user name or a fragment")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
			return nil
		}
		why := fmt.Sprintf("%s names the host %q, and a host name can resolve to any address", u.Scheme+"://"+u.Host, host)
		if ip != nil {
			why = fmt.Sprintf("%s is a public address", host)
		}
		return fmt.Errorf("must use https. Plain http is allowed only to an IP address on this machine or a private network "+
			"(127.0.0.0/8, ::1, 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7 or link-local), written as the IP itself: "+
			"%s, so the URL and any token would cross the network unencrypted. Use the monitor's IP address, or https", why)
	}
	return errors.New("must be an http or https URL")
}

// Where names the target without its secrets: scheme and host only.
func (t *Target) Where() string {
	u, err := url.Parse(t.URL)
	if err != nil || u.Host == "" {
		return "the heartbeat URL"
	}
	return u.Scheme + "://" + u.Host
}

// cut keeps at most n characters of s, on one line, marking a cut with "...".
func cut(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-3]) + "..."
}

// request builds the HTTP request for one beat.
func (t *Target) request(ctx context.Context, b Beat) (*http.Request, error) {
	errText := cut(b.Error, MaxText)
	msg := cut(b.Message, MaxText)
	switch t.Kind {
	case KindGatus:
		q := url.Values{}
		q.Set("success", strconv.FormatBool(b.OK))
		q.Set("duration", strconv.FormatInt(int64(b.Duration/time.Second), 10)+"s")
		if !b.OK {
			q.Set("error", errText)
		}
		u := strings.TrimSuffix(t.URL, "/") + "/api/v1/endpoints/" + url.PathEscape(t.Endpoint) + "/external?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+t.Token)
		return req, nil
	case KindHealthchecks:
		u := strings.TrimSuffix(t.URL, "/")
		body := "ok"
		if msg != "" {
			body = msg
		}
		if !b.OK {
			u += "/fail"
			body = errText
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		return req, nil
	case KindUptimeKuma:
		u, err := url.Parse(t.URL)
		if err != nil {
			return nil, err
		}
		q := url.Values{}
		q.Set("status", "up")
		q.Set("msg", "OK")
		if msg != "" {
			q.Set("msg", msg)
		}
		if !b.OK {
			q.Set("status", "down")
			q.Set("msg", errText)
		}
		q.Set("ping", strconv.FormatInt(b.Duration.Milliseconds(), 10))
		u.RawQuery = q.Encode()
		return http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	}
	return nil, fmt.Errorf("heartbeat kind %q is not supported", t.Kind)
}

// Send delivers one beat: three attempts, 2 then 5 seconds apart, on a
// network error, 5xx or 429; redirects are not followed. Errors never hold
// the URL's path or query, or the token. client nil means a default client.
func (t *Target) Send(ctx context.Context, client *http.Client, b Beat) error {
	if client == nil {
		client = &http.Client{}
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var last error
	for attempt := 0; attempt <= len(delays); attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("heartbeat to %s: %v", t.Where(), last)
			case <-time.After(delays[attempt-1]):
			}
		}
		retry, err := t.once(ctx, &c, b)
		if err == nil {
			return nil
		}
		last = err
		if !retry {
			break
		}
	}
	return fmt.Errorf("heartbeat to %s: %v", t.Where(), last)
}

func (t *Target) once(ctx context.Context, c *http.Client, b Beat) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := t.request(ctx, b)
	if err != nil {
		return false, errors.New("could not build the request")
	}
	resp, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // url.Error quotes the whole URL, secrets and all
		}
		return true, fmt.Errorf("could not reach it: %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		// Healthchecks.io answers 200 to a ping it did not take, and says
		// so in the body: "OK (not found)", "OK (rate limited)".
		if t.Kind == KindHealthchecks {
			if s := strings.TrimSpace(string(body)); strings.HasPrefix(s, "OK (") {
				return false, fmt.Errorf("it answered %q: the check was not updated; check the ping URL", cut(s, 60))
			}
		}
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return true, fmt.Errorf("it answered %s", resp.Status)
	}
	return false, fmt.Errorf("it answered %s", resp.Status)
}
