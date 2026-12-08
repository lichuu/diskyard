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
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// ntfy turns a longer body into an attachment.
	ntfyLimit = 4000
	// Discord refuses content over 2000 characters.
	discordLimit = 2000
	// Slack truncates longer text; stay well under it.
	slackLimit = 35000
	// Telegram refuses a message over 4096 characters.
	telegramLimit = 4096
	// Pushover refuses a message over 1024 characters or a title over 250.
	pushoverLimit      = 1024
	pushoverTitleLimit = 250
	// Gotify and Apprise state no limit; these keep a message readable.
	gotifyLimit  = 16000
	appriseLimit = 16000

	// PushoverURL and TelegramURL are the fixed endpoints of those services.
	PushoverURL = "https://api.pushover.net/1/messages.json"
	TelegramURL = "https://api.telegram.org"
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

// creds is what a destination needs besides its URL: the tokens read from
// their files.
type creds struct {
	token, user string
}

// buildRequests turns a batch into the requests for one destination: one
// for ntfy, slack, gotify, pushover and apprise, one per 2000 characters
// for discord, one per 4096 for telegram, one per event for json.
func buildRequests(w Webhook, c creds, host string, events []Event) []request {
	msg := compose(host, events)
	switch w.Format {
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
	case FormatGotify:
		h := jsonHeader()
		if c.token != "" {
			h.Set("X-Gotify-Key", c.token)
		}
		return []request{{body: marshal(struct {
			Title    string `json:"title"`
			Message  string `json:"message"`
			Priority int    `json:"priority"`
		}{msg.Subject, strings.TrimRight(capText(msg.Body, gotifyLimit, byteLen), "\n"), level(events, 8, 5, 2)}), header: h}}
	case FormatPushover:
		form := url.Values{
			"token":    {c.token},
			"user":     {c.user},
			"title":    {shorten(msg.Subject, pushoverTitleLimit)},
			"message":  {strings.TrimRight(capText(msg.Body, pushoverLimit, runeLen), "\n")},
			"priority": {strconv.Itoa(level(events, 1, 0, -1))},
		}
		return []request{{body: []byte(form.Encode()), header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}}}
	case FormatTelegram:
		chat := json.RawMessage(strconv.Quote(w.ChatID))
		if !strings.HasPrefix(w.ChatID, "@") {
			chat = json.RawMessage(w.ChatID) // digits, checked by Validate
		}
		var out []request
		for _, part := range split(msg.Subject+"\n\n"+msg.Body, telegramLimit, utf16Len) {
			out = append(out, request{body: marshal(struct {
				ChatID      json.RawMessage `json:"chat_id"`
				Text        string          `json:"text"`
				LinkPreview struct {
					IsDisabled bool `json:"is_disabled"`
				} `json:"link_preview_options"`
			}{ChatID: chat, Text: part, LinkPreview: struct {
				IsDisabled bool `json:"is_disabled"`
			}{true}}), header: jsonHeader()})
		}
		return out
	case FormatApprise:
		typ := "info"
		switch {
		case hasKind(events, Raised) || hasKind(events, Reminder):
			typ = "warning"
		case hasKind(events, Resolved):
			typ = "success"
		}
		return []request{{body: marshal(struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Type  string `json:"type"`
			Tag   string `json:"tag,omitempty"`
		}{msg.Subject, strings.TrimRight(capText(msg.Body, appriseLimit, byteLen), "\n"), typ, w.Tag}), header: jsonHeader()}}
	}
	return nil
}

// level picks a priority for a batch: high when it raises a problem, low
// when it only resolves problems or carries a note, normal otherwise
// (reminders and the test message).
func level(events []Event, high, normal, low int) int {
	switch {
	case hasKind(events, Raised):
		return high
	case hasKind(events, Reminder) || hasKind(events, TestKind):
		return normal
	}
	return low
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// shorten cuts a one-line s to at most limit characters, ending in "…".
func shorten(s string, limit int) string {
	if runeLen(s) <= limit {
		return s
	}
	r := []rune(s)
	return string(r[:limit-1]) + "…"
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

// target is where one destination's requests go.
type target struct {
	u *url.URL
	// shown is how the target may appear in an error: scheme and host.
	shown string
	// secrets are scrubbed from every error: the URL file's content, the
	// tokens and the URL built from them.
	secrets []string
	raw     string
}

func (t *target) scrub(s string) string {
	s = scrub(s, t.raw, t.u)
	for _, x := range t.secrets {
		if len(x) > 1 {
			s = strings.ReplaceAll(s, x, "[redacted]")
		}
	}
	return s
}

// telegramTokenRe is the shape of a bot token, "123456:ABC-def_...". It is
// checked because the token becomes part of the URL path.
var telegramTokenRe = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{1,200}$`)

// tokenRe is what any other token may hold: printable ASCII, no spaces.
var tokenRe = regexp.MustCompile(`^[\x21-\x7e]+$`)

func readToken(label, path string) (string, error) {
	tok, err := readSecret(label, path)
	if err != nil {
		return "", err
	}
	if !tokenRe.MatchString(tok) {
		return "", fmt.Errorf("%s %s must hold the token alone: printable characters, no spaces or line breaks", label, path)
	}
	return tok, nil
}

// destination reads w's secret files and works out where its requests go.
// Errors name the files, never their content.
func (n *Notifier) destination(w Webhook) (*target, creds, error) {
	var c creds
	var err error
	if w.TokenFile != "" {
		if c.token, err = readToken("token_file", w.TokenFile); err != nil {
			return nil, c, err
		}
	}
	if w.UserFile != "" {
		if c.user, err = readToken("user_file", w.UserFile); err != nil {
			return nil, c, err
		}
	}
	secrets := []string{c.token, c.user}
	switch w.Format {
	case FormatPushover:
		u, err := url.Parse(n.pushoverURL)
		if err != nil {
			return nil, c, errors.New("the Pushover URL is not valid")
		}
		return &target{u: u, shown: redact(u), secrets: secrets}, c, nil
	case FormatTelegram:
		if !telegramTokenRe.MatchString(c.token) {
			return nil, c, fmt.Errorf("token_file %s does not hold a Telegram bot token (digits, a colon, then letters, digits, dash or underscore); copy it from @BotFather", w.TokenFile)
		}
		u, err := url.Parse(strings.TrimRight(n.telegramBase, "/") + "/bot" + c.token + "/sendMessage")
		if err != nil {
			return nil, c, errors.New("the Telegram URL is not valid")
		}
		return &target{u: u, shown: redact(u), secrets: append(secrets, "bot"+c.token, u.String())}, c, nil
	}
	raw, err := readSecret("url_file", w.URLFile)
	if err != nil {
		return nil, c, err
	}
	u, err := parseWebhookURL(raw)
	if err != nil {
		return nil, c, fmt.Errorf("url_file %s: %s", w.URLFile, scrub(err.Error(), raw, nil))
	}
	t := &target{u: u, shown: redact(u), secrets: secrets, raw: raw}
	switch w.Format {
	case FormatGotify:
		if c.token == "" && u.Query().Get("token") == "" {
			return nil, c, fmt.Errorf("webhook %s needs the Gotify application token: put it in a file named by token_file, or end the URL in url_file with ?token=...", w.Name)
		}
		t.u = withPath(u, "message")
	case FormatApprise:
		if w.Key != "" {
			t.u = withPath(u, "notify", w.Key)
		} else {
			t.u = withPath(u, "notify")
		}
	}
	if t.u != u {
		t.secrets = append(t.secrets, t.u.String(), t.u.RequestURI(), t.u.Path)
	}
	return t, c, nil
}

// withPath returns a copy of u with elems added to its path, keeping its
// query.
func withPath(u *url.URL, elems ...string) *url.URL {
	v := *u
	v.Path = strings.TrimRight(u.Path, "/") + "/" + strings.Join(elems, "/")
	v.RawPath = ""
	return &v
}

// sendWebhook reads the destination's secret files and posts the batch.
// Every error is scrubbed of the URL and the tokens before it is returned.
func (n *Notifier) sendWebhook(ctx context.Context, w Webhook, events []Event) error {
	t, c, err := n.destination(w)
	if err != nil {
		return err
	}
	client := n.httpClient()
	defer client.CloseIdleConnections()
	for _, r := range buildRequests(w, c, n.host, events) {
		err := n.retry(ctx, func(ctx context.Context) error { return post(ctx, client, t.u, r) })
		if err != nil {
			return errors.New(t.scrub(t.shown + ": " + err.Error()))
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
