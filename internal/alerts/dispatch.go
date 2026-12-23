package alerts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

const (
	retryFirst  = 30 * time.Second
	retryMax    = 30 * time.Minute
	giveUpAfter = 24 * time.Hour
	// healthStale is how old the latest evaluation may be before heartbeats
	// report diskyard itself as down: a wedged evaluator must not look healthy.
	healthStale = 5 * time.Minute
)

// retryDelay is the wait after the given number of failed attempts: 30s,
// 1m, 2m, ... up to 30m.
func retryDelay(attempts int) time.Duration {
	d := retryFirst
	for i := 1; i < attempts && d < retryMax; i++ {
		d *= 2
	}
	return min(d, retryMax)
}

// kick wakes the dispatcher without waiting.
func (e *Engine) kick() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) dispatchLoop(ctx context.Context) {
	t := time.NewTicker(e.tick())
	defer t.Stop()
	for {
		e.startDueWorkers(ctx)
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-t.C:
		}
	}
}

// startDueWorkers starts a worker for every destination with a delivery due
// and no worker running. Each destination has at most one worker, so its
// notifications keep their order, and workers never wait for each other.
func (e *Engine) startDueWorkers(ctx context.Context) {
	ids, err := e.store.AlertOutboxRoutes(ctx, e.clock())
	if err != nil {
		return
	}
	for _, id := range ids {
		mu := e.routeLock(id)
		if !mu.TryLock() {
			continue
		}
		go func() {
			defer mu.Unlock()
			e.drainRoute(ctx, id)
		}()
	}
}

func (e *Engine) routeLock(id string) *sync.Mutex {
	e.workMu.Lock()
	defer e.workMu.Unlock()
	mu, ok := e.workers[id]
	if !ok {
		mu = &sync.Mutex{}
		e.workers[id] = mu
	}
	return mu
}

// Flush delivers every notification that is due now, each destination on
// its own goroutine, and returns when all have been tried once. The
// background dispatcher does the same on its own; Flush is for the CLI and
// tests.
func (e *Engine) Flush(ctx context.Context) {
	ids, err := e.store.AlertOutboxRoutes(ctx, e.clock())
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu := e.routeLock(id)
			mu.Lock()
			defer mu.Unlock()
			e.drainRoute(ctx, id)
		}()
	}
	wg.Wait()
}

// drainRoute sends the destination's due notifications in order. The first
// failure stops the round: the rest wait for the retry, in order.
func (e *Engine) drainRoute(ctx context.Context, routeID string) {
	var (
		route  domain.AlertRoute
		secret string
	)
	if routeID != webPushRoute {
		r, err := e.store.GetAlertRoute(ctx, routeID)
		if err != nil || !r.Enabled || r.Kind == "heartbeat" {
			// Deleted, disabled or turned into a heartbeat: nothing to send.
			if err == nil || errors.Is(err, store.ErrNotFound) {
				_ = e.store.DropAlertDeliveries(ctx, routeID)
			}
			return
		}
		route = r
		secret = e.routeSecret(ctx, routeID)
	}
	for ctx.Err() == nil {
		due, err := e.store.DueAlertDeliveries(ctx, routeID, e.clock(), 20)
		if err != nil || len(due) == 0 {
			return
		}
		for _, d := range due {
			n := notification{Kind: d.Kind, Level: d.Level, Key: d.AlertKey, Text: d.Message}
			attemptCtx, cancel := context.WithTimeout(ctx, e.sendTimeout())
			var sendErr error
			if routeID == webPushRoute {
				sendErr = e.sendWebPush(attemptCtx, n)
			} else {
				sendErr = e.deliver(attemptCtx, route, secret, n)
			}
			cancel()
			if ctx.Err() != nil {
				return // shutting down: try again after restart
			}
			attempts := d.Attempts + 1
			created, _ := time.Parse(time.RFC3339Nano, d.CreatedAt)
			if sendErr == nil || (!created.IsZero() && e.clock().Sub(created) >= giveUpAfter) {
				finishErr := e.store.FinishAlertDelivery(ctx, d.ID)
				if finishErr == nil {
					if sendErr != nil {
						sendErr = fmt.Errorf("gave up after %d attempts: %w", attempts, sendErr)
					}
					e.recordResult(ctx, routeID, sendErr)
					continue
				}
				// The row is still due. Back off instead of sending it again in this drain.
				sendErr = fmt.Errorf("finish alert delivery: %w", finishErr)
			}
			_ = e.store.RetryAlertDelivery(ctx, d.ID, sendErr.Error(), e.clock().Add(retryDelay(attempts)))
			e.recordResult(ctx, routeID, sendErr)
			return
		}
	}
}

func (e *Engine) recordResult(ctx context.Context, routeID string, err error) {
	if routeID == webPushRoute {
		return
	}
	msg := ""
	if err != nil {
		msg = cleanText(err.Error(), "delivery failed")
	}
	_ = e.store.SetAlertRouteResult(context.WithoutCancel(ctx), routeID, msg)
}

func (e *Engine) routeSecret(ctx context.Context, routeID string) string {
	if b, err := e.store.GetSecret(ctx, "alert_route:"+routeID); err == nil {
		return string(b)
	}
	return ""
}

// SendTest sends a test notification to one route, bounded by the send
// timeout, and records the outcome on the route.
func (e *Engine) SendTest(ctx context.Context, route domain.AlertRoute) error {
	ctx, cancel := context.WithTimeout(ctx, e.sendTimeout())
	defer cancel()
	secret := ""
	if route.ID != "" {
		secret = e.routeSecret(ctx, route.ID)
	}
	err := e.deliver(ctx, route, secret, notification{Kind: eventTest, Level: "warning", Text: "Test alert from diskyard: notifications are working."})
	if route.ID != "" {
		e.recordResult(ctx, route.ID, err)
	}
	return err
}

// TestResult is the outcome of a test of one destination.
type TestResult struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// TestAll sends a test to every enabled destination at once and waits for
// all of them (each bounded by the send timeout).
func (e *Engine) TestAll(ctx context.Context) ([]TestResult, error) {
	routes, err := e.store.ListAlertRoutes(ctx)
	if err != nil {
		return nil, err
	}
	var enabled []domain.AlertRoute
	for _, r := range routes {
		if r.Enabled {
			enabled = append(enabled, r)
		}
	}
	out := make([]TestResult, len(enabled))
	var wg sync.WaitGroup
	for i, r := range enabled {
		out[i] = TestResult{ID: r.ID, Name: r.Name, Kind: r.Kind}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.SendTest(ctx, r); err != nil {
				out[i].Error = err.Error()
			} else {
				out[i].OK = true
			}
		}()
	}
	wg.Wait()
	return out, nil
}

// --- Heartbeats ---

func (e *Engine) heartbeatLoop(ctx context.Context) {
	t := time.NewTicker(e.tick())
	defer t.Stop()
	for {
		e.startDueHeartbeats(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// heartbeatState says whether diskyard is healthy for a heartbeat route and
// what to report.
func (e *Engine) heartbeatState(r domain.AlertRoute, now time.Time) (ok bool, msg string, ready bool) {
	h := e.currentHealth()
	if h.at.IsZero() {
		return false, "", false
	}
	if now.Sub(h.at) > healthStale {
		return false, fmt.Sprintf("diskyard has not finished a health check since %s", h.at.Format(time.RFC3339)), true
	}
	reasons := h.critical
	if r.Config["failOnWarning"] == "true" {
		reasons = slices.Concat(h.critical, h.warning)
	}
	if len(reasons) > 0 {
		return false, strings.Join(reasons, "; "), true
	}
	if len(h.warning) > 0 {
		return true, strings.Join(h.warning, "; "), true
	}
	return true, "ok", true
}

// startDueHeartbeats pings every enabled heartbeat route whose interval has
// passed (or all of them with force), each on its own goroutine with the
// send timeout; a ping still running is not started again. With force it
// returns once the pings are done, joining their errors.
func (e *Engine) startDueHeartbeats(ctx context.Context, force bool) error {
	routes, err := e.store.ListAlertRoutes(ctx)
	if err != nil {
		return err
	}
	now := e.clock()
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, r := range routes {
		if !r.Enabled || r.Kind != "heartbeat" {
			continue
		}
		ok, msg, ready := e.heartbeatState(r, now)
		if !ready && !force {
			continue
		}
		if !ready {
			ok, msg = true, "ok"
		}
		every := time.Duration(domain.HeartbeatInterval(r.Config)) * time.Minute
		e.hbMu.Lock()
		due := force || now.Sub(e.hbLast[r.ID]) >= every-time.Second
		if !due || e.hbBusy[r.ID] {
			e.hbMu.Unlock()
			continue
		}
		e.hbBusy[r.ID] = true
		e.hbLast[r.ID] = now
		e.hbMu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				e.hbMu.Lock()
				e.hbBusy[r.ID] = false
				e.hbMu.Unlock()
			}()
			pctx, cancel := context.WithTimeout(ctx, e.sendTimeout())
			defer cancel()
			err := e.pingHeartbeat(pctx, r, e.routeSecret(pctx, r.ID), ok, msg)
			e.recordResult(ctx, r.ID, err)
			if force && err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("heartbeat %q: %w", r.Name, err))
				mu.Unlock()
			}
		}()
	}
	if !force {
		return nil
	}
	wg.Wait()
	return errors.Join(errs...)
}

// HeartbeatNow reports the current health to every heartbeat route at once,
// whatever their interval, and waits for the pings.
func (e *Engine) HeartbeatNow(ctx context.Context) error {
	return e.startDueHeartbeats(ctx, true)
}

// PingHeartbeats sends outbound heartbeat pings (Gatus, Uptime Kuma,
// Healthchecks.io) for every enabled heartbeat route with the given state,
// concurrently, each bounded by the send timeout. When ok is false it pings
// the fail endpoint when supported (an explicit failEndpoint, Healthchecks
// /fail or a Gatus external endpoint) or skips the ping so a dead-man's
// switch triggers.
func (e *Engine) PingHeartbeats(ctx context.Context, ok bool, message string) error {
	routes, err := e.store.ListAlertRoutes(ctx)
	if err != nil {
		return err
	}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, r := range routes {
		if !r.Enabled || r.Kind != "heartbeat" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, e.sendTimeout())
			defer cancel()
			if err := e.pingHeartbeat(pctx, r, e.routeSecret(pctx, r.ID), ok, message); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("heartbeat %q: %w", r.Name, err))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}
