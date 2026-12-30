package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// notification is one message for one destination.
type notification struct {
	Kind  string // raised | reminder | resolved | test
	Level string // warning | critical
	Key   string
	Text  string
}

// line is the one-line text every destination gets, e.g.
// "[diskyard CRITICAL] Disk sda failed its SMART health check."
func (n notification) line() string {
	switch n.Kind {
	case eventResolved:
		return "[diskyard RESOLVED] " + n.Text
	case eventReminder:
		return fmt.Sprintf("[diskyard %s] Still not fixed: %s", strings.ToUpper(n.Level), n.Text)
	case eventTest:
		return n.Text
	default:
		return fmt.Sprintf("[diskyard %s] %s", strings.ToUpper(n.Level), n.Text)
	}
}

// title names the server, so several NAS boxes can share one channel.
func (n notification) title() string {
	host, _ := os.Hostname()
	host = cleanText(host, "")
	t := "diskyard"
	if host != "" {
		t += " on " + host
	}
	switch n.Kind {
	case eventResolved:
		return t + ": resolved"
	case eventTest:
		return t + ": test"
	case eventReminder:
		return t + ": still " + n.Level
	default:
		return t + ": " + n.Level
	}
}

func (e *Engine) deliver(ctx context.Context, r domain.AlertRoute, secret string, n notification) error {
	text := n.line()
	switch r.Kind {
	case "ntfy":
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Endpoint, strings.NewReader(text))
		if err != nil {
			return redactURLError(err)
		}
		req.Header.Set("Title", n.title())
		if n.Level == "critical" && n.Kind != eventResolved {
			req.Header.Set("Priority", "high")
		}
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		return e.doHTTP(req)

	case "discord":
		return e.postJSON(ctx, r.Endpoint, map[string]string{"content": text}, "")

	case "slack":
		return e.postJSON(ctx, r.Endpoint, map[string]string{"text": text}, "")

	case "gotify":
		prio := 5
		if n.Level == "critical" && n.Kind != eventResolved {
			prio = 8
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Endpoint, mustJSON(map[string]any{"title": n.title(), "message": text, "priority": prio}))
		if err != nil {
			return redactURLError(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if secret != "" {
			req.Header.Set("X-Gotify-Key", secret)
		}
		return e.doHTTP(req)

	case "telegram":
		return e.postJSON(ctx, r.Endpoint, map[string]string{"chat_id": r.Config["chatId"], "text": text}, "")

	case "webhook":
		return e.postJSON(ctx, r.Endpoint, map[string]any{
			"source": "diskyard", "message": text, "event": n.Kind, "level": n.Level, "key": n.Key,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
		}, secret)

	case "smtp":
		return e.sendMail(ctx, r, secret, n.title(), text)

	case "pushover":
		apiURL := pushoverAPIURL
		user := strings.TrimSpace(r.Config["user"])
		endpoint := strings.TrimSpace(r.Endpoint)
		if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
			apiURL = endpoint
		} else if endpoint != "" && user == "" {
			user = endpoint
		}
		if customURL := strings.TrimSpace(r.Config["apiUrl"]); customURL != "" {
			apiURL = customURL
		}
		// The app token only ever comes from the encrypted secret.
		token := strings.TrimSpace(secret)
		if token == "" || user == "" {
			return errors.New("pushover requires app token (secret) and user key")
		}
		form := url.Values{}
		form.Set("token", token)
		form.Set("user", user)
		form.Set("title", n.title())
		form.Set("message", text)
		if dev := strings.TrimSpace(r.Config["device"]); dev != "" {
			form.Set("device", dev)
		}
		if prio := strings.TrimSpace(r.Config["priority"]); prio != "" {
			form.Set("priority", prio)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, strings.NewReader(form.Encode()))
		if err != nil {
			return redactURLError(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return e.doHTTP(req)

	case "apprise":
		notifyType := "info"
		switch {
		case n.Kind == eventResolved:
			notifyType = "success"
		case n.Kind == eventTest:
			notifyType = "info"
		case n.Level == "critical":
			notifyType = "failure"
		default:
			notifyType = "warning"
		}
		payload := map[string]any{"title": n.title(), "body": text, "type": notifyType}
		if urls := strings.TrimSpace(r.Config["urls"]); urls != "" {
			payload["urls"] = urls
		}
		if tag := strings.TrimSpace(r.Config["tag"]); tag != "" {
			payload["tag"] = tag
		}
		return e.postJSON(ctx, r.Endpoint, payload, secret)

	case "heartbeat":
		return e.pingHeartbeat(ctx, r, secret, true, text)

	default:
		return fmt.Errorf("unsupported alert kind %q", r.Kind)
	}
}

// Retry setup failures too. Once a device has received the message,
// retrying the whole batch would send it a duplicate.
func (e *Engine) sendWebPush(ctx context.Context, n notification) error {
	payload, err := EncodeWebPushMessage(WebPushMessage{
		Title: n.title(), Body: n.line(), Level: n.Level, URL: "/", Tag: "diskyard-" + n.Key,
	})
	if err != nil {
		return err
	}
	rep, err := PushToSubscribers(ctx, e.store, e.pushClient, "", e.vapidSubject(ctx), payload)
	if rep.Sent == 0 {
		return err
	}
	return nil
}

func (e *Engine) pingHeartbeat(ctx context.Context, r domain.AlertRoute, secret string, ok bool, message string) error {
	endpoint := strings.TrimSpace(r.Endpoint)
	if endpoint == "" {
		return errors.New("heartbeat endpoint required")
	}
	gatus := isGatusHeartbeat(r)
	if !ok {
		failURL := strings.TrimSpace(r.Config["failEndpoint"])
		if failURL == "" && gatus && isGatusExternal(endpoint) {
			failURL = endpoint
		}
		if failURL == "" && supportsHealthchecksFail(r) {
			var err error
			failURL, err = appendFailPath(endpoint)
			if err != nil {
				return err
			}
		}
		if failURL == "" {
			return nil
		}
		if gatus {
			var err error
			failURL, err = gatusFailURL(failURL, message, failURL == endpoint)
			if err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, failURL, strings.NewReader(message))
		if err != nil {
			return redactURLError(err)
		}
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		return e.doHTTP(req)
	}

	if gatus && isGatusExternal(endpoint) {
		var err error
		endpoint, err = gatusHealthyURL(endpoint)
		if err != nil {
			return err
		}
	}
	method := strings.ToUpper(strings.TrimSpace(r.Config["method"]))
	if method == "" {
		if gatus || strings.Contains(endpoint, "/external") {
			method = http.MethodPost
		} else {
			method = http.MethodGet
		}
	}
	var (
		req *http.Request
		err error
	)
	if method == http.MethodPost {
		req, err = http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(message))
	} else {
		req, err = http.NewRequestWithContext(ctx, method, endpoint, nil)
	}
	if err != nil {
		return redactURLError(err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	return e.doHTTP(req)
}

// isGatusHeartbeat goes by the provider when one is set, otherwise by the
// address. A Healthchecks check may be named "external" too.
func isGatusHeartbeat(r domain.AlertRoute) bool {
	if p := strings.TrimSpace(r.Config["provider"]); p != "" {
		return strings.EqualFold(p, "gatus")
	}
	return strings.Contains(r.Endpoint, "/external") && !supportsHealthchecksFail(r)
}

// isGatusExternal says whether the address is that of a Gatus external
// endpoint: /api/v1/endpoints/{key}/external.
func isGatusExternal(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/external")
}

// gatusFailURL puts the reason where Gatus reads it, the query. Gatus refuses
// a report without success, so it is added where it is missing; in the
// address of the healthy ping (derived) it is replaced.
func gatusFailURL(endpoint, reason string, derived bool) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", errors.New("heartbeat failure address is not a valid URL")
	}
	q := u.Query()
	if derived || (q.Get("success") == "" && isGatusExternal(endpoint)) {
		q.Set("success", "false")
	}
	q.Set("error", domain.MonitorError(reason))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// gatusHealthyURL adds success=true to an address that does not say.
func gatusHealthyURL(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", errors.New("heartbeat endpoint is not a valid URL")
	}
	if u.Query().Get("success") != "" {
		return endpoint, nil
	}
	// Keep the other fields byte for byte, even ones ParseQuery skips.
	fields := strings.Split(u.RawQuery, "&")
	for i, field := range fields {
		key, value, _ := strings.Cut(field, "=")
		if name, err := url.QueryUnescape(key); err == nil && name == "success" && value == "" {
			fields[i] = "success=true"
			u.RawQuery = strings.Join(fields, "&")
			return u.String(), nil
		}
	}
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += "success=true"
	return u.String(), nil
}

func supportsHealthchecksFail(r domain.AlertRoute) bool {
	if strings.EqualFold(strings.TrimSpace(r.Config["provider"]), "healthchecks") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(r.Config["failPing"]), "true") {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(r.Endpoint))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "hc-ping.com" || strings.HasSuffix(host, ".hc-ping.com") || host == "hchk.io" || strings.HasSuffix(host, ".hchk.io") {
		return true
	}
	return strings.Contains(strings.ToLower(u.Path), "/ping/")
}

func appendFailPath(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", errors.New("heartbeat endpoint is not a valid URL")
	}
	domain.AddFailPath(u)
	return u.String(), nil
}

func (e *Engine) postJSON(ctx context.Context, url string, payload any, bearer string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, mustJSON(payload))
	if err != nil {
		return redactURLError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return e.doHTTP(req)
}

func (e *Engine) doHTTP(req *http.Request) error {
	resp, err := e.client.Do(req)
	if err != nil {
		return redactURLError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("alert endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// redactURLError strips the request URL from a client error. Alert and push
// URLs are often credentials themselves (Discord/Slack webhook tokens, the
// Telegram bot token, Healthchecks UUIDs, push capability URLs), and these
// errors reach API responses and logs.
func redactURLError(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	if ue.Op == "parse" { // the reason quotes a part of the address
		return errors.New("endpoint is not a valid URL")
	}
	host := "endpoint"
	if u, perr := url.Parse(ue.URL); perr == nil && u.Host != "" {
		host = u.Scheme + "://" + u.Host
	}
	return fmt.Errorf("%s %s: %w", ue.Op, host, ue.Err)
}

func mustJSON(v any) *bytes.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}
