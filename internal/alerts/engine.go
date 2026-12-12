package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/smtp"
	"net/url"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/robfig/cron/v3"
)

const pushoverAPIURL = "https://api.pushover.net/1/messages.json"

// Engine evaluates system health into SQLite active_alerts and dispatches
// notifications to ntfy, Discord, Slack, Gotify, Telegram, Webhook, SMTP,
// Pushover, Apprise, and outbound Heartbeat monitors.
type Engine struct {
	store   *store.Store
	host    driver.Host
	client  *http.Client
	onEvent func(topic string)
	now     func() time.Time
}

func NewEngine(st *store.Store, host driver.Host, onEvent func(topic string)) *Engine {
	return &Engine{
		store:   st,
		host:    host,
		client:  &http.Client{Timeout: 10 * time.Second},
		onEvent: onEvent,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// Evaluate checks storage, jobs, and services, updating SQLite active_alerts
// and notifying configured routes for newly fired or resolved alerts.
func (e *Engine) Evaluate(ctx context.Context) ([]domain.ActiveAlert, error) {
	found := make(map[string]domain.ActiveAlert)
	now := time.Now().UTC()
	if e.now != nil {
		now = e.now()
	}

	storageFailed := false
	// Disks that are present but whose SMART state could not be read this
	// time (spun down with --nocheck=standby, or smartctl failed) keep their
	// existing disk alerts: a failing disk going to sleep is not a recovery.
	healthUnknownDisks := map[string]bool{}
	if stor, err := e.host.InspectStorage(ctx); err == nil {
		for _, d := range stor.Disks {
			if d.Health != "ok" && d.Health != "warning" && d.Health != "failing" {
				healthUnknownDisks[d.Name] = true
			}
			switch d.Health {
			case "failing":
				k := "disk:" + d.Name + ":failing"
				found[k] = domain.ActiveAlert{Key: k, Source: "storage", Level: "critical", Message: diskAlertMessage(d, "is failing")}
			case "warning":
				// Reallocated or pending sectors, media errors, worn-out
				// flash: the drive still passes its own check, but these
				// come first.
				k := "disk:" + d.Name + ":warning"
				found[k] = domain.ActiveAlert{Key: k, Source: "storage", Level: "warning", Message: diskAlertMessage(d, "shows early signs of failure")}
			}
			if d.TempC != nil && *d.TempC >= 55 {
				k := "disk:" + d.Name + ":temp"
				found[k] = domain.ActiveAlert{Key: k, Source: "storage", Level: "warning", Message: fmt.Sprintf("Disk %s temperature is %d°C", d.Name, *d.TempC)}
			}
		}
		for _, p := range stor.Pools {
			if p.State != "online" && p.State != "scrubbing" {
				k := "pool:" + p.Kind + ":" + p.Name + ":state"
				found[k] = domain.ActiveAlert{Key: k, Source: "storage", Level: "critical", Message: fmt.Sprintf("Pool %s (%s) is %s", p.Name, p.Kind, p.State)}
			}
			if errs := poolMemberErrors(p); errs != "" {
				k := "pool:" + p.Kind + ":" + p.Name + ":errors"
				found[k] = domain.ActiveAlert{Key: k, Source: "storage", Level: "warning", Message: fmt.Sprintf("Pool %s (%s) has device errors: %s", p.Name, p.Kind, errs)}
			}
		}
	} else {
		storageFailed = true
		k := "storage:inspection-failed"
		found[k] = domain.ActiveAlert{
			Key:     k,
			Source:  "storage",
			Level:   "warning",
			Message: fmt.Sprintf("Storage health is currently unknown: inspection failed (%v)", err),
		}
	}

	jobsFailed := false
	if jobsList, err := e.store.ListJobs(ctx); err == nil {
		for _, j := range jobsList {
			if j.LastRun == nil {
				// Never treat an enabled scheduled backup/protection job that has never run as healthy.
				if j.Enabled && j.Schedule != "" {
					k := "job:" + j.ID + ":never-ran"
					found[k] = domain.ActiveAlert{
						Key: k, Source: "jobs", Level: "warning",
						Message: fmt.Sprintf("Job %q (%s) has never completed a run", j.Name, j.Kind),
					}
				}
				continue
			}
			if j.LastRun.Status == "failed" {
				k := "job:" + j.ID + ":failed"
				found[k] = domain.ActiveAlert{Key: k, Source: "jobs", Level: "warning", Message: fmt.Sprintf("Job %q failed: %s", j.Name, j.LastRun.Summary)}
			}
			if overdue, elapsed := checkJobOverdue(j, now); overdue {
				k := "job:" + j.ID + ":overdue"
				found[k] = domain.ActiveAlert{
					Key:     k,
					Source:  "jobs",
					Level:   "warning",
					Message: fmt.Sprintf("Job %q (%s) is overdue (last succeeded %s ago)", j.Name, j.Kind, elapsed.Round(time.Minute)),
				}
			}
		}
	} else {
		jobsFailed = true
	}

	activeKeys := make(map[string]bool, len(found))
	var newlyFired []domain.ActiveAlert
	for k, a := range found {
		activeKeys[k] = true
		isNew, err := e.store.UpsertActiveAlert(ctx, a)
		if err == nil && isNew {
			newlyFired = append(newlyFired, a)
		}
	}

	canResolve := true
	if storageFailed || jobsFailed || len(healthUnknownDisks) > 0 {
		existing, err := e.store.ListAlerts(ctx, false)
		if err != nil {
			canResolve = false
		} else {
			for _, a := range existing {
				if (storageFailed && a.Source == "storage") || (jobsFailed && a.Source == "jobs") {
					activeKeys[a.Key] = true
				}
				if a.Source == "storage" && healthUnknownDisks[diskNameFromAlertKey(a.Key)] {
					activeKeys[a.Key] = true
				}
			}
		}
	}

	var resolved []domain.ActiveAlert
	if canResolve {
		resolved, _ = e.store.ResolveMissingAlerts(ctx, activeKeys)
	}

	if len(newlyFired) > 0 || len(resolved) > 0 {
		routes, _ := e.store.ListAlertRoutes(ctx)
		for _, a := range newlyFired {
			msg := fmt.Sprintf("[diskyard %s] %s", strings.ToUpper(a.Level), a.Message)
			e.dispatchAll(ctx, routes, a.Level, msg)
			_, _ = e.SendWebPushAll(ctx, DefaultVAPIDSubject, a.Level, msg)
		}
		for _, a := range resolved {
			msg := fmt.Sprintf("[diskyard RESOLVED] %s", a.Message)
			e.dispatchAll(ctx, routes, "warning", msg)
			_, _ = e.SendWebPushAll(ctx, DefaultVAPIDSubject, "warning", msg)
		}
		if e.onEvent != nil {
			e.onEvent("alerts")
		}
	}

	active, err := e.store.ListAlerts(ctx, false)
	if err != nil {
		return nil, err
	}
	var critMsgs []string
	for _, a := range active {
		if a.Level == "critical" {
			critMsgs = append(critMsgs, a.Message)
		}
	}
	if len(critMsgs) == 0 {
		_ = e.PingHeartbeats(ctx, true, "ok")
	} else {
		_ = e.PingHeartbeats(ctx, false, strings.Join(critMsgs, "; "))
	}
	return active, nil
}

// diskAlertMessage names the disk (with its serial, to find it in the case)
// and says why.
func diskAlertMessage(d domain.Disk, what string) string {
	name := d.Name
	if d.Serial != "" {
		name += " (serial " + d.Serial + ")"
	}
	msg := fmt.Sprintf("Disk %s %s", name, what)
	if d.HealthNote != "" {
		msg += ": " + d.HealthNote
	}
	return msg
}

// poolMemberErrors lists the pool members with read, write or checksum
// errors, or "" when there are none.
func poolMemberErrors(p domain.Pool) string {
	var parts []string
	for _, m := range p.Members {
		if m.ReadErr+m.WriteErr+m.CksumErr > 0 {
			parts = append(parts, fmt.Sprintf("%s (read %d, write %d, checksum %d)", m.Name, m.ReadErr, m.WriteErr, m.CksumErr))
		}
	}
	return strings.Join(parts, "; ")
}

// diskNameFromAlertKey returns the disk name of a "disk:<name>:<kind>" key.
func diskNameFromAlertKey(key string) string {
	rest, ok := strings.CutPrefix(key, "disk:")
	if !ok {
		return ""
	}
	i := strings.LastIndex(rest, ":")
	if i <= 0 {
		return ""
	}
	return rest[:i]
}

// checkJobOverdue reports a scheduled job whose last successful run is older
// than its first missed scheduled run plus one more schedule interval (and at
// least two hours). Measuring from the next scheduled time rather than
// multiplying one interval keeps irregular schedules (weekdays only, first of
// the month) from firing over a weekend or a long month.
func checkJobOverdue(j domain.Job, now time.Time) (bool, time.Duration) {
	if !j.Enabled || j.Schedule == "" || j.LastRun == nil || j.LastRun.Status != "ok" {
		return false, 0
	}
	tsRaw := strings.TrimSpace(j.LastRun.FinishedAt)
	if tsRaw == "" {
		tsRaw = strings.TrimSpace(j.LastRun.StartedAt)
	}
	if tsRaw == "" {
		return false, 0
	}
	finishedAt, err := time.Parse(time.RFC3339Nano, tsRaw)
	if err != nil {
		return false, 0
	}
	sched, err := cron.ParseStandard(j.Schedule)
	if err != nil {
		return false, 0
	}
	// The job engine's cron runs in the host's local time zone; evaluate the
	// schedule in the same zone or "0 2 * * 1-5" lands on the wrong day.
	next1 := sched.Next(finishedAt.In(time.Local))
	if next1.IsZero() {
		return false, 0
	}
	next2 := sched.Next(next1)
	if next2.IsZero() {
		return false, 0
	}
	interval := next2.Sub(next1)
	if interval <= 0 {
		return false, 0
	}
	elapsed := now.Sub(finishedAt)
	if elapsed <= 2*time.Hour {
		return false, elapsed
	}
	return now.After(next1.Add(interval)), elapsed
}

// SendTest sends a test notification to a single route and returns any delivery error.
func (e *Engine) SendTest(ctx context.Context, route domain.AlertRoute) error {
	secret := ""
	if b, err := e.store.GetSecret(ctx, "alert_route:"+route.ID); err == nil {
		secret = string(b)
	}
	return e.deliver(ctx, route, secret, "Test alert from diskyard v2 — notifications are working.")
}

func (e *Engine) dispatchAll(ctx context.Context, routes []domain.AlertRoute, level, text string) {
	for _, r := range routes {
		if !r.Enabled || r.Kind == "heartbeat" {
			continue
		}
		if r.MinLevel == "critical" && level != "critical" {
			continue
		}
		secret := ""
		if b, err := e.store.GetSecret(ctx, "alert_route:"+r.ID); err == nil {
			secret = string(b)
		}
		_ = e.deliver(ctx, r, secret, text)
	}
}

// PingHeartbeats sends outbound heartbeat pings (Gatus, Uptime Kuma, Healthchecks.io)
// for every enabled heartbeat route. When ok is true it pings the healthy endpoint;
// when ok is false it pings the fail endpoint when supported (Healthchecks /fail or
// explicit failEndpoint) or skips the healthy ping so a dead-man's switch triggers.
func (e *Engine) PingHeartbeats(ctx context.Context, ok bool, message string) error {
	routes, err := e.store.ListAlertRoutes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range routes {
		if !r.Enabled || r.Kind != "heartbeat" {
			continue
		}
		secret := ""
		if b, err := e.store.GetSecret(ctx, "alert_route:"+r.ID); err == nil {
			secret = string(b)
		}
		if err := e.pingHeartbeat(ctx, r, secret, ok, message); err != nil {
			errs = append(errs, fmt.Errorf("heartbeat %q: %w", r.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) deliver(ctx context.Context, r domain.AlertRoute, secret, text string) error {
	switch r.Kind {
	case "ntfy":
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Endpoint, strings.NewReader(text))
		if err != nil {
			return err
		}
		req.Header.Set("Title", "diskyard")
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		return e.doHTTP(req)

	case "discord":
		return e.postJSON(ctx, r.Endpoint, map[string]string{"content": text}, "")

	case "slack":
		return e.postJSON(ctx, r.Endpoint, map[string]string{"text": text}, "")

	case "gotify":
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Endpoint, mustJSON(map[string]any{"title": "diskyard", "message": text, "priority": 7}))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if secret != "" {
			req.Header.Set("X-Gotify-Key", secret)
		}
		return e.doHTTP(req)

	case "telegram":
		chatID := r.Config["chatId"]
		return e.postJSON(ctx, r.Endpoint, map[string]string{"chat_id": chatID, "text": text}, "")

	case "webhook":
		return e.postJSON(ctx, r.Endpoint, map[string]any{
			"source": "diskyard", "message": text, "timestamp": time.Now().UTC().Format(time.RFC3339),
		}, secret)

	case "smtp":
		from := r.Config["from"]
		to := r.Config["to"]
		user := r.Config["username"]
		host, _, _ := strings.Cut(r.Endpoint, ":")
		var auth smtp.Auth
		if user != "" {
			auth = smtp.PlainAuth("", user, secret, host)
		}
		msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: diskyard alert\r\n\r\n%s\r\n", from, to, text)
		return smtp.SendMail(r.Endpoint, auth, from, []string{to}, []byte(msg))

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
		// The app token only ever comes from the encrypted secret: route
		// Config is returned in plain text by GET /api/v1/alerts.
		token := strings.TrimSpace(secret)
		if token == "" || user == "" {
			return errors.New("pushover requires app token (secret) and user key")
		}
		form := url.Values{}
		form.Set("token", token)
		form.Set("user", user)
		form.Set("title", "diskyard")
		form.Set("message", text)
		if dev := strings.TrimSpace(r.Config["device"]); dev != "" {
			form.Set("device", dev)
		}
		if prio := strings.TrimSpace(r.Config["priority"]); prio != "" {
			form.Set("priority", prio)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return e.doHTTP(req)

	case "apprise":
		notifyType := "info"
		switch {
		case strings.Contains(text, "[diskyard CRITICAL]"):
			notifyType = "failure"
		case strings.Contains(text, "[diskyard RESOLVED]"):
			notifyType = "success"
		case strings.Contains(text, "[diskyard WARNING]"):
			notifyType = "warning"
		}
		payload := map[string]any{
			"title": "diskyard",
			"body":  text,
			"type":  notifyType,
		}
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

func (e *Engine) pingHeartbeat(ctx context.Context, r domain.AlertRoute, secret string, ok bool, message string) error {
	endpoint := strings.TrimSpace(r.Endpoint)
	if endpoint == "" {
		return errors.New("heartbeat endpoint required")
	}
	if !ok {
		failURL := strings.TrimSpace(r.Config["failEndpoint"])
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
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, failURL, strings.NewReader(message))
		if err != nil {
			return err
		}
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		return e.doHTTP(req)
	}

	method := strings.ToUpper(strings.TrimSpace(r.Config["method"]))
	if method == "" {
		if strings.EqualFold(r.Config["provider"], "gatus") || strings.Contains(endpoint, "/external") {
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
		return err
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	return e.doHTTP(req)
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
		return "", err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/fail"
	return u.String(), nil
}

func (e *Engine) postJSON(ctx context.Context, url string, payload any, bearer string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, mustJSON(payload))
	if err != nil {
		return err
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
