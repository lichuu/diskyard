package alert

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// ntfy turns a longer body into an attachment.
	ntfyLimit = 4000
	// Discord refuses content over 2000 characters.
	discordLimit = 2000
	// Slack truncates longer text; stay well under it.
	slackLimit = 35000
)

// request is one HTTP POST to a webhook.
type request struct {
	body   []byte
	header http.Header
}

// JSONEvent is the body of the "json" webhook format: one POST per event.
//
//	{"event": "raised", "key": "pool:tank:degraded",
//	 "text": "Pool tank is degraded.", "host": "nas",
//	 "time": "2026-01-02T03:04:05Z"}
//
// event is "raised", "reminder", "resolved", "note" (from diskyard about
// delivery, e.g. dropped alerts) or "test"; time is when the change was
// seen, in UTC, RFC 3339.
type JSONEvent struct {
	Event string `json:"event"`
	Key   string `json:"key"`
	Text  string `json:"text"`
	Host  string `json:"host"`
	Time  string `json:"time"`
}

func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // only plain structs of strings; cannot fail
	return bytes.TrimRight(b.Bytes(), "\n")
}

func jsonHeader() http.Header {
	return http.Header{"Content-Type": {"application/json"}}
}

// slackEscape escapes the three characters Slack treats as markup, so a
// sentence cannot ping a channel or forge a link.
func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// buildRequests turns a batch into the requests for one format: one for
// ntfy and slack, one per 2000 characters for discord, one per event for
// json.
func buildRequests(format, host string, events []Event) []request {
	msg := compose(host, events)
	switch format {
	case FormatNtfy:
		h := http.Header{
			"Content-Type": {"text/plain; charset=utf-8"},
			"Title":        {mime.BEncoding.Encode("utf-8", msg.Subject)},
		}
		tag := "information_source"
		if hasKind(events, Raised) {
			h.Set("Priority", "high")
		}
		switch {
		case hasKind(events, Raised) || hasKind(events, Reminder):
			tag = "warning"
		case hasKind(events, Resolved):
			tag = "white_check_mark"
		}
		h.Set("Tags", tag)
		return []request{{body: []byte(capText(msg.Body, ntfyLimit, byteLen)), header: h}}
	case FormatDiscord:
		var out []request
		for _, part := range split(msg.Subject+"\n\n"+msg.Body, discordLimit, utf16Len) {
			out = append(out, request{body: marshal(struct {
				Content         string `json:"content"`
				AllowedMentions struct {
					Parse []string `json:"parse"`
				} `json:"allowed_mentions"`
			}{Content: part, AllowedMentions: struct {
				Parse []string `json:"parse"`
			}{Parse: []string{}}}), header: jsonHeader()})
		}
		return out
	case FormatSlack:
		text := capText(slackEscape(msg.Subject+"\n\n"+msg.Body), slackLimit, utf16Len)
		return []request{{body: marshal(struct {
			Text string `json:"text"`
		}{strings.TrimRight(text, "\n")}), header: jsonHeader()}}
	case FormatJSON:
		var out []request
		h := CleanText(host, "this server")
		for _, e := range events {
			out = append(out, request{body: marshal(JSONEvent{
				Event: string(e.Kind), Key: e.Key, Text: CleanText(e.Text, e.Key),
				Host: h, Time: e.At.UTC().Format(time.RFC3339),
			}), header: jsonHeader()})
		}
		return out
	}
	return nil
}

func hasKind(events []Event, k Kind) bool {
	for _, e := range events {
		if e.Kind == k {
			return true
		}
	}
	return false
}

func (n *Notifier) httpClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: n.rootCAs}
	return &http.Client{
		Transport: tr,
		Timeout:   n.timeout,
		// Never follow: the request carries the token in its URL and body,
		// and a redirect could take them elsewhere. A 3xx is a failure.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// sendWebhook reads the URL file and posts the batch. Every error is
// scrubbed of the URL before it is returned.
func (n *Notifier) sendWebhook(ctx context.Context, w Webhook, events []Event) error {
	raw, err := readSecret("url_file", w.URLFile)
	if err != nil {
		return err
	}
	u, err := parseWebhookURL(raw)
	if err != nil {
		return fmt.Errorf("url_file %s: %s", w.URLFile, scrub(err.Error(), raw, nil))
	}
	client := n.httpClient()
	defer client.CloseIdleConnections()
	for _, r := range buildRequests(w.Format, n.host, events) {
		err := n.retry(ctx, func(ctx context.Context) error { return post(ctx, client, u, r) })
		if err != nil {
			return errors.New(scrub(redact(u)+": "+err.Error(), raw, u))
		}
	}
	return nil
}

// post makes one attempt. Errors name no URL; the caller adds the redacted
// one.
func post(ctx context.Context, client *http.Client, u *url.URL, r request) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(r.body))
	if err != nil {
		return errors.New("the request could not be built")
	}
	for k, v := range r.header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "diskyard")
	resp, err := client.Do(req)
	if err != nil {
		// *url.Error carries the full URL; keep only what went wrong.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		var cv *tls.CertificateVerificationError
		if errors.As(err, &cv) {
			return fmt.Errorf("the server's certificate could not be verified: %v", cv.Err)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("sending was cancelled: %v", ctx.Err())
		}
		return &transient{fmt.Errorf("the server could not be reached: %v", err)}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // drained only to reuse the connection
	_ = resp.Body.Close()                                         // nothing in the body is used
	switch c := resp.StatusCode; {
	case c >= 200 && c < 300:
		return nil
	case c >= 300 && c < 400:
		return fmt.Errorf("the server answered with a redirect (HTTP %d), which diskyard does not follow; put the final URL in the URL file", c)
	case c == http.StatusTooManyRequests || c >= 500:
		return &transient{fmt.Errorf("the server answered HTTP %d", c)}
	default:
		return fmt.Errorf("the server refused the message (HTTP %d); check the URL and the format", c)
	}
}

// scrub removes every recognisable piece of a secret URL from s: the whole
// URL, its path, query and credentials.
func scrub(s, raw string, u *url.URL) string {
	secrets := []string{raw}
	if u != nil {
		secrets = append(secrets, u.String(), u.RequestURI(), u.EscapedPath(), u.Path, u.RawQuery)
		if u.User != nil {
			secrets = append(secrets, u.User.String())
		}
	} else if p, err := url.Parse(raw); err == nil {
		secrets = append(secrets, p.RequestURI(), p.EscapedPath(), p.Path, p.RawQuery)
		if p.User != nil {
			secrets = append(secrets, p.User.String())
		}
	}
	for _, x := range secrets {
		if len(x) > 1 { // "/" alone gives nothing away
			s = strings.ReplaceAll(s, x, "[redacted]")
		}
	}
	return s
}
