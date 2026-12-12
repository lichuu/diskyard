package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/smtp"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// Engine evaluates system health into SQLite active_alerts and dispatches
// notifications to ntfy, Discord, Slack, Gotify, Telegram, Webhook, or SMTP.
type Engine struct {
	store   *store.Store
	host    driver.Host
	client  *http.Client
	onEvent func(topic string)
}

func NewEngine(st *store.Store, host driver.Host, onEvent func(topic string)) *Engine {
	return &Engine{
		store:   st,
		host:    host,
		client:  &http.Client{Timeout: 10 * time.Second},
		onEvent: onEvent,
	}
}

// Evaluate checks storage, jobs, and services, updating SQLite active_alerts
// and notifying configured routes for newly fired or resolved alerts.
func (e *Engine) Evaluate(ctx context.Context) ([]domain.ActiveAlert, error) {
	found := make(map[string]domain.ActiveAlert)

	if stor, err := e.host.InspectStorage(ctx); err == nil {
		for _, d := range stor.Disks {
			if d.Health == "failing" {
				k := "disk:" + d.Name + ":failing"
				found[k] = domain.ActiveAlert{Key: k, Source: "storage", Level: "critical", Message: fmt.Sprintf("Disk %s failed SMART health check", d.Name)}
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
		}
	}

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
		}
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
	resolved, _ := e.store.ResolveMissingAlerts(ctx, activeKeys)

	if len(newlyFired) > 0 || len(resolved) > 0 {
		routes, _ := e.store.ListAlertRoutes(ctx)
		for _, a := range newlyFired {
			e.dispatchAll(ctx, routes, a.Level, fmt.Sprintf("[diskyard %s] %s", strings.ToUpper(a.Level), a.Message))
		}
		for _, a := range resolved {
			e.dispatchAll(ctx, routes, "warning", fmt.Sprintf("[diskyard RESOLVED] %s", a.Message))
		}
		if e.onEvent != nil {
			e.onEvent("alerts")
		}
	}
	return e.store.ListAlerts(ctx, false)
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
		if !r.Enabled {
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

	default:
		return fmt.Errorf("unsupported alert kind %q", r.Kind)
	}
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
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("alert endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func mustJSON(v any) *bytes.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}
