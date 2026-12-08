package push

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// SendTimeout bounds one attempt to hand a message to a push service.
	SendTimeout = 15 * time.Second
	// MaxPayload caps the JSON a notification carries, well under what one
	// message can hold, so the encrypted body stays under 2.2 kB.
	MaxPayload = 2048
	// maxResponse is how much of a push service's answer is read.
	maxResponse = 4 << 10
)

// Urgency values (RFC 8030 section 5.3).
const (
	UrgencyNormal = "normal"
	UrgencyHigh   = "high"
)

// Message is one notification. Title, Body, Tag and URL are what the
// service worker shows; the rest steer the push service.
type Message struct {
	Title string
	Body  string
	// Tag lets the device replace an earlier notification with the same
	// tag rather than stack another.
	Tag string
	// URL is where a tap on the notification leads, such as "#/alerts".
	URL string
	// Urgency is UrgencyHigh or UrgencyNormal (empty means normal).
	Urgency string
	// Topic, when set, makes the push service replace a message with the
	// same topic that it has not delivered yet: at most 32 characters of
	// the base64url alphabet.
	Topic string
	// TTL is how long the push service keeps the message for a device that
	// is offline; zero means a day.
	TTL time.Duration
}

var topicRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// Payload is the JSON the service worker receives:
//
//	{"title": "...", "body": "...", "tag": "...", "url": "#/alerts"}
//
// at most MaxPayload bytes: a body too long is cut, ending in "…".
func (m Message) Payload() []byte {
	body := cut(m.Body, MaxPayload)
	for {
		b, err := json.Marshal(struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Tag   string `json:"tag"`
			URL   string `json:"url"`
		}{cut(m.Title, 200), body, cut(m.Tag, 64), cut(m.URL, 200)})
		if err == nil && (len(b) <= MaxPayload || body == "") {
			return b
		}
		// Every character is at least one byte of JSON, so cutting as many
		// characters as there are bytes too many, and a few for the
		// ellipsis, makes it fit within a pass or two.
		r := []rune(strings.TrimSuffix(body, "…"))
		n := len(r) - (len(b) - MaxPayload) - 3
		if n <= 0 {
			body = ""
			continue
		}
		body = string(r[:n]) + "…"
	}
}

// cut shortens s to at most n characters, ending in "…".
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// Target is one subscription to send to.
type Target struct {
	Endpoint string
	// P256DH is the browser's public key, Auth its 16-byte secret.
	P256DH, Auth []byte
}

// Result is how one send went.
type Result struct {
	OK bool
	// Gone is true when the push service says the subscription no longer
	// exists (HTTP 404 or 410): the caller should forget it.
	Gone bool
	// Status is the push service's HTTP status, 0 when it was not reached.
	Status int
	// Error says why it failed, safe to show and to log: it never holds the
	// endpoint beyond its host, or any key.
	Error string
}

// Sender hands messages to push services.
type Sender struct {
	Key *Key
	// Subject is the VAPID contact (Config.Subject).
	Subject string
	// Client, when set, replaces the default client (tests). The default
	// verifies TLS 1.2 or later against the system roots, never follows a
	// redirect and gives up after SendTimeout.
	Client *http.Client
	// Now and Wait are replaceable by tests.
	Now  func() time.Time
	Wait func(time.Duration) <-chan time.Time
}

func (s *Sender) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{
		Transport: tr,
		Timeout:   SendTimeout,
		// The endpoint carries the subscription; a redirect could take the
		// message anywhere. A 3xx is a failure.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Send encrypts m for t and posts it. A network error, HTTP 429 or a 5xx is
// tried once more after two seconds; anything else is final.
func (s *Sender) Send(ctx context.Context, t Target, m Message) Result {
	u, err := CheckEndpoint(t.Endpoint)
	if err != nil {
		return Result{Error: err.Error()}
	}
	body, err := Encrypt(m.Payload(), t.P256DH, t.Auth)
	if err != nil {
		return Result{Error: "the message could not be encrypted: " + err.Error()}
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	auth, err := s.Key.Authorization(Origin(u), s.Subject, now().Add(TokenLifetime))
	if err != nil {
		return Result{Error: err.Error()}
	}
	ttl := m.TTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	urgency := m.Urgency
	if urgency == "" {
		urgency = UrgencyNormal
	}
	h := http.Header{
		"Authorization":    {auth},
		"Content-Encoding": {"aes128gcm"},
		"Content-Type":     {"application/octet-stream"},
		"Ttl":              {strconv.Itoa(int(ttl / time.Second))},
		"Urgency":          {urgency},
		"User-Agent":       {"diskyard"},
	}
	if topicRe.MatchString(m.Topic) {
		h.Set("Topic", m.Topic)
	}
	client := s.client()
	wait := time.After
	if s.Wait != nil {
		wait = s.Wait
	}
	var res Result
	for attempt := 0; attempt < 2; attempt++ {
		var retry bool
		res, retry = post(ctx, client, u, h, body)
		if !retry || attempt == 1 {
			break
		}
		select {
		case <-ctx.Done():
			return res
		case <-wait(2 * time.Second):
		}
	}
	if res.Error != "" {
		res.Error = scrubEndpoint(res.Error, u)
	}
	return res
}

// post makes one attempt; retry says whether another is worth it.
func post(ctx context.Context, client *http.Client, u *url.URL, h http.Header, body []byte) (Result, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return Result{Error: "the request could not be built"}, false
	}
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := client.Do(req)
	if err != nil {
		// *url.Error carries the whole endpoint; keep only what went wrong.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		var cv *tls.CertificateVerificationError
		if errors.As(err, &cv) {
			return Result{Error: fmt.Sprintf("%s: the push service's certificate could not be verified: %v", u.Hostname(), cv.Err)}, false
		}
		if ctx.Err() != nil {
			return Result{Error: fmt.Sprintf("%s: sending was cancelled", u.Hostname())}, false
		}
		return Result{Error: fmt.Sprintf("%s: the push service could not be reached: %v", u.Hostname(), err)}, true
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse)) // only for the reason in an error
	_ = resp.Body.Close()                                         // read-only; nothing to lose
	code := resp.StatusCode
	res := Result{Status: code}
	switch {
	case code >= 200 && code < 300:
		res.OK = true
		return res, false
	case code == http.StatusNotFound || code == http.StatusGone:
		res.Gone = true
		res.Error = fmt.Sprintf("%s: the subscription has expired or was cancelled (HTTP %d)", u.Hostname(), code)
		return res, false
	case code >= 300 && code < 400:
		res.Error = fmt.Sprintf("%s: the push service answered with a redirect (HTTP %d), which diskyard does not follow", u.Hostname(), code)
		return res, false
	}
	res.Error = fmt.Sprintf("%s: the push service refused the message (HTTP %d%s)", u.Hostname(), code, reason(data))
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		res.Error += "; it did not accept diskyard's VAPID signature or contact (push.contact)"
	case code == http.StatusRequestEntityTooLarge:
		res.Error += "; the message is too large"
	}
	return res, code == http.StatusTooManyRequests || code >= 500
}

// reason is a short, printable excerpt of a push service's answer, such as
// Apple's {"reason":"BadJwtToken"}, or "" when there is nothing to show.
func reason(data []byte) string {
	var apple struct {
		Reason string `json:"reason"`
	}
	s := string(data)
	if json.Unmarshal(data, &apple) == nil && apple.Reason != "" {
		s = apple.Reason
	}
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return ' '
		}
		return r
	}, s)), " ")
	if s == "" {
		return ""
	}
	return ": " + cut(s, 160)
}

// scrubEndpoint removes the endpoint's path and query from s: the path is
// the subscription, which only the browser and diskyard should hold.
func scrubEndpoint(s string, u *url.URL) string {
	for _, x := range []string{u.String(), u.RequestURI(), u.EscapedPath(), u.Path, u.RawQuery} {
		if len(x) > 1 {
			s = strings.ReplaceAll(s, x, "[redacted]")
		}
	}
	return s
}
