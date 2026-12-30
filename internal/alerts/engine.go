// Package alerts turns the state of the server into alerts and delivers them.
//
// Evaluate gathers the problems every source reports now, confirms them over
// consecutive evaluations (a brief blip neither raises nor resolves an
// alert), and writes what changed together with the notifications to send
// into SQLite: active_alerts and the alert_outbox. It does no network I/O.
//
// Delivery runs on its own: one worker per destination drains that
// destination's outbox with a hard timeout per attempt and retries failures
// with backoff, so a destination that hangs or refuses never delays another
// destination, the heartbeat, the next evaluation or an API request.
package alerts

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

const pushoverAPIURL = "https://api.pushover.net/1/messages.json"

// webPushRoute is the outbox route ID of browser and phone push.
const webPushRoute = "@webpush"

// Engine evaluates system health into SQLite active_alerts and dispatches
// notifications to ntfy, Discord, Slack, Gotify, Telegram, Webhook, SMTP,
// Pushover, Apprise, browser push, and outbound Heartbeat monitors.
type Engine struct {
	store   *store.Store
	host    driver.Host
	client  *http.Client
	onEvent func(topic string)
	now     func() time.Time

	// Confirm is how many consecutive evaluations a problem must be present
	// before it is raised, and absent before it is resolved. 0 means 2.
	Confirm int
	// SendTimeout bounds one delivery attempt to one destination. 0 means 20s.
	SendTimeout time.Duration
	// Tick is how often the dispatcher and heartbeat loop look for work. 0
	// means 5s.
	Tick time.Duration
	// EvalInterval is the time between evaluations in Start. 0 means 1m.
	EvalInterval time.Duration
	// smtpTLS overrides the TLS settings for mail (tests: a private CA).
	smtpTLS *tls.Config
	// pushClient overrides the Web Push HTTP client (tests).
	pushClient *http.Client

	evalMu sync.Mutex

	workMu  sync.Mutex
	workers map[string]*sync.Mutex
	wake    chan struct{}

	healthMu sync.Mutex
	health   healthSnapshot
	hbMu     sync.Mutex
	hbLast   map[string]time.Time
	hbBusy   map[string]bool
}

// healthSnapshot is what the latest evaluation found, for heartbeats.
type healthSnapshot struct {
	at       time.Time
	critical []string
	warning  []string
}

func NewEngine(st *store.Store, host driver.Host, onEvent func(topic string)) *Engine {
	// A POST lost when the peer closes an idle connection cannot safely be repeated.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	return &Engine{
		store: st,
		host:  host,
		// Alert addresses and headers hold tokens: they go nowhere else.
		client:  &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		onEvent: onEvent,
		now:     func() time.Time { return time.Now().UTC() },
		workers: map[string]*sync.Mutex{},
		wake:    make(chan struct{}, 1),
		hbLast:  map[string]time.Time{},
		hbBusy:  map[string]bool{},
	}
}

func (e *Engine) confirm() int {
	if e.Confirm <= 0 {
		return 2
	}
	return e.Confirm
}

func (e *Engine) sendTimeout() time.Duration {
	if e.SendTimeout <= 0 {
		return 20 * time.Second
	}
	return e.SendTimeout
}

func (e *Engine) tick() time.Duration {
	if e.Tick <= 0 {
		return 5 * time.Second
	}
	return e.Tick
}

func (e *Engine) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now().UTC()
}

// Start runs evaluation, delivery and heartbeats in the background until ctx
// is done. The three loops are independent: none waits for another.
func (e *Engine) Start(ctx context.Context) {
	interval := e.EvalInterval
	if interval <= 0 {
		interval = time.Minute
	}
	go func() {
		_, _ = e.Evaluate(ctx)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_, _ = e.Evaluate(ctx)
			}
		}
	}()
	go e.dispatchLoop(ctx)
	go e.heartbeatLoop(ctx)
}

// List returns the raised, unresolved alerts. It only reads the database.
func (e *Engine) List(ctx context.Context) ([]domain.ActiveAlert, error) {
	return e.store.ListAlerts(ctx, false)
}

// Evaluate checks storage, jobs, file services and remote folders, records
// what changed and queues the notifications. Delivery happens in the
// background (Start) or on Flush; Evaluate itself never waits on a
// destination.
func (e *Engine) Evaluate(ctx context.Context) ([]domain.ActiveAlert, error) {
	e.evalMu.Lock()
	defer e.evalMu.Unlock()
	at := e.clock()

	g := e.gather(ctx, at)
	prev, err := e.store.ListAlertStates(ctx)
	if err != nil {
		return nil, err
	}
	settings, _ := e.store.GetAlertSettings(ctx)
	opt := debounceOptions{Confirm: e.confirm(), Remind: time.Duration(settings.RemindHours) * time.Hour}
	changes, events := advance(prev, g, at, opt)

	if len(events) > 0 {
		changes.Outbox, err = e.routeEvents(ctx, events, at)
		if err != nil {
			// Keep the previous state so the next evaluation retries the event.
			return nil, err
		}
	}
	changes.MaxQueue = maxQueuedPerRoute
	if err := e.store.SaveAlertChanges(ctx, changes); err != nil {
		return nil, err
	}

	active, err := e.store.ListAlerts(ctx, false)
	if err != nil {
		return nil, err
	}
	e.setHealth(at, active)
	if len(changes.Outbox) > 0 {
		e.kick()
	}
	if len(events) > 0 && e.onEvent != nil {
		e.onEvent("alerts")
	}
	return active, nil
}

// routeEvents turns events into one outbox entry per destination that wants
// them: enabled, not a heartbeat, and at or above the destination's level.
func (e *Engine) routeEvents(ctx context.Context, events []event, at time.Time) ([]store.AlertDelivery, error) {
	routes, err := e.store.ListAlertRoutes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list alert routes: %w", err)
	}
	subs, err := e.store.ListPushSubscriptions(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("list push subscriptions: %w", err)
	}
	created := at.UTC().Format(time.RFC3339Nano)
	var out []store.AlertDelivery
	for _, ev := range events {
		d := store.AlertDelivery{Kind: ev.Kind, Level: ev.Alert.Level, AlertKey: ev.Alert.Key, Message: ev.Alert.Message, CreatedAt: created}
		for _, r := range routes {
			if !r.Enabled || r.Kind == "heartbeat" || !levelReaches(ev.Alert.Level, r.MinLevel) {
				continue
			}
			d.RouteID = r.ID
			out = append(out, d)
		}
		if len(subs) > 0 {
			d.RouteID = webPushRoute
			out = append(out, d)
		}
	}
	return out, nil
}

func levelReaches(level, minLevel string) bool {
	return minLevel != "critical" || level == "critical"
}

func (e *Engine) setHealth(at time.Time, active []domain.ActiveAlert) {
	h := healthSnapshot{at: at}
	for _, a := range active {
		if a.Level == "critical" {
			h.critical = append(h.critical, a.Message)
		} else {
			h.warning = append(h.warning, a.Message)
		}
	}
	e.healthMu.Lock()
	e.health = h
	e.healthMu.Unlock()
}

func (e *Engine) currentHealth() healthSnapshot {
	e.healthMu.Lock()
	defer e.healthMu.Unlock()
	return e.health
}

// vapidSubject is the configured push contact, or the placeholder.
func (e *Engine) vapidSubject(ctx context.Context) string {
	if s, err := e.store.GetAlertSettings(ctx); err == nil && s.PushContact != "" {
		return s.PushContact
	}
	return DefaultVAPIDSubject
}
