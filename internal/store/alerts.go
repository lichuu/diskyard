package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"diskyard/internal/domain"
)

// ensureAlertSchema adds what alert debouncing, reminders and the delivery
// outbox need. It is idempotent: every column is added only when missing.
//
// active_alerts rows with resolved_at NULL are the problems being tracked.
// raised=0 marks one seen but not yet confirmed (debounce); seen and missed
// count consecutive evaluations present and absent. Rows that existed before
// this schema default to raised=1, so an upgrade keeps them as they were.
func (s *Store) ensureAlertSchema(ctx context.Context) error {
	cols := []struct{ table, name, def string }{
		{"active_alerts", "raised", "INTEGER NOT NULL DEFAULT 1"},
		{"active_alerts", "seen", "INTEGER NOT NULL DEFAULT 0"},
		{"active_alerts", "missed", "INTEGER NOT NULL DEFAULT 0"},
		{"active_alerts", "last_announced", "TEXT"},
		{"alert_routes", "last_ok_at", "TEXT"},
		{"alert_routes", "last_error", "TEXT"},
		{"alert_routes", "last_error_at", "TEXT"},
	}
	for _, c := range cols {
		has, err := s.hasColumn(ctx, c.table, c.name)
		if err != nil {
			return err
		}
		if !has {
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, c.table, c.name, c.def)); err != nil {
				return fmt.Errorf("add %s.%s: %w", c.table, c.name, err)
			}
		}
	}
	_, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS alert_outbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    route_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    level TEXT NOT NULL,
    alert_key TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL,
    created_at TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_at TEXT NOT NULL,
    last_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS alert_outbox_route ON alert_outbox(route_id, next_at);`)
	return err
}

func (s *Store) hasColumn(ctx context.Context, table, col string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

// AlertState is one tracked problem: raised (an alert) or seen but not yet
// confirmed.
type AlertState struct {
	domain.ActiveAlert
	Raised        bool
	Seen          int
	Missed        int
	LastAnnounced string
}

// ListAlertStates returns every tracked (unresolved) problem, raised or not.
func (s *Store) ListAlertStates(ctx context.Context) ([]AlertState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT key, source, level, message, first_seen, last_seen, raised, seen, missed, COALESCE(last_announced,'')
		 FROM active_alerts WHERE resolved_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertState
	for rows.Next() {
		var a AlertState
		var raised int
		if err := rows.Scan(&a.Key, &a.Source, &a.Level, &a.Message, &a.FirstSeen, &a.LastSeen, &raised, &a.Seen, &a.Missed, &a.LastAnnounced); err != nil {
			return nil, err
		}
		a.Raised = raised != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// AlertDelivery is one notification waiting in the outbox for one route.
type AlertDelivery struct {
	ID        int64
	RouteID   string
	Kind      string // raised | reminder | resolved
	Level     string // warning | critical
	AlertKey  string
	Message   string
	CreatedAt string
	Attempts  int
	LastError string
}

// AlertChanges is what one evaluation writes, in one transaction.
type AlertChanges struct {
	Upsert   []AlertState // tracked problems to insert or update
	Forget   []string     // never-raised keys that went away
	Resolve  []string     // raised keys that are fixed
	Outbox   []AlertDelivery
	MaxQueue int // per-route cap; the oldest queued deliveries beyond it are dropped
}

// SaveAlertChanges applies one evaluation's result atomically, so a crash
// never records a raised alert without its notifications or the reverse.
func (s *Store) SaveAlertChanges(ctx context.Context, ch AlertChanges) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := nowUTC()
	for _, a := range ch.Upsert {
		raised := 0
		if a.Raised {
			raised = 1
		}
		var announced any
		if a.LastAnnounced != "" {
			announced = a.LastAnnounced
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO active_alerts(key, source, level, message, first_seen, last_seen, resolved_at, raised, seen, missed, last_announced)
			 VALUES(?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET source=excluded.source, level=excluded.level, message=excluded.message,
			   first_seen=CASE WHEN active_alerts.resolved_at IS NULL THEN active_alerts.first_seen ELSE excluded.first_seen END,
			   last_seen=excluded.last_seen, resolved_at=NULL, raised=excluded.raised, seen=excluded.seen,
			   missed=excluded.missed, last_announced=excluded.last_announced`,
			a.Key, a.Source, a.Level, a.Message, a.FirstSeen, a.LastSeen, raised, a.Seen, a.Missed, announced,
		); err != nil {
			return err
		}
	}
	for _, k := range ch.Forget {
		if _, err := tx.ExecContext(ctx, `DELETE FROM active_alerts WHERE key = ? AND raised = 0 AND resolved_at IS NULL`, k); err != nil {
			return err
		}
	}
	for _, k := range ch.Resolve {
		if _, err := tx.ExecContext(ctx, `UPDATE active_alerts SET resolved_at = ?, missed = 0 WHERE key = ? AND resolved_at IS NULL`, now, k); err != nil {
			return err
		}
	}
	routes := map[string]bool{}
	for _, d := range ch.Outbox {
		created := time.Now()
		if t, err := time.Parse(time.RFC3339Nano, d.CreatedAt); err == nil {
			created = t
		}
		next := outboxTime(created)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO alert_outbox(route_id, kind, level, alert_key, message, created_at, attempts, next_at) VALUES(?, ?, ?, ?, ?, ?, 0, ?)`,
			d.RouteID, d.Kind, d.Level, d.AlertKey, d.Message, next, next,
		); err != nil {
			return err
		}
		routes[d.RouteID] = true
	}
	if ch.MaxQueue > 0 {
		for id := range routes {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM alert_outbox WHERE route_id = ? AND id NOT IN
				   (SELECT id FROM alert_outbox WHERE route_id = ? ORDER BY id DESC LIMIT ?)`,
				id, id, ch.MaxQueue); err != nil {
				return err
			}
		}
	}
	// History of resolved alerts is kept for a while, not forever.
	cutoff := time.Now().UTC().Add(-90 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `DELETE FROM active_alerts WHERE resolved_at IS NOT NULL AND resolved_at < ?`, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}

// outboxTime is a fixed-width UTC time, so that times compare correctly as
// text in SQL (RFC 3339 with trimmed fractions does not).
func outboxTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

// DueAlertDeliveries returns the route's queued deliveries, oldest first,
// once the oldest is due: a delivery waiting for its retry holds back the
// ones queued after it, so a destination gets its notifications in order.
func (s *Store) DueAlertDeliveries(ctx context.Context, routeID string, now time.Time, limit int) ([]AlertDelivery, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, route_id, kind, level, alert_key, message, created_at, attempts, last_error
		 FROM alert_outbox WHERE route_id = ?
		   AND (SELECT next_at FROM alert_outbox WHERE route_id = ? ORDER BY id LIMIT 1) <= ?
		 ORDER BY id LIMIT ?`,
		routeID, routeID, outboxTime(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertDelivery
	for rows.Next() {
		var d AlertDelivery
		if err := rows.Scan(&d.ID, &d.RouteID, &d.Kind, &d.Level, &d.AlertKey, &d.Message, &d.CreatedAt, &d.Attempts, &d.LastError); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AlertOutboxRoutes returns the route IDs whose oldest delivery is due.
func (s *Store) AlertOutboxRoutes(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT route_id FROM alert_outbox o
		 WHERE id = (SELECT MIN(id) FROM alert_outbox WHERE route_id = o.route_id) AND next_at <= ?`, outboxTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// FinishAlertDelivery removes a delivery that was sent or given up.
func (s *Store) FinishAlertDelivery(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM alert_outbox WHERE id = ?`, id)
	return err
}

// RetryAlertDelivery records a failed attempt and when to try again.
func (s *Store) RetryAlertDelivery(ctx context.Context, id int64, errText string, next time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE alert_outbox SET attempts = attempts + 1, last_error = ?, next_at = ? WHERE id = ?`,
		errText, outboxTime(next), id)
	return err
}

// DropAlertDeliveries removes everything queued for a route (deleted or
// disabled destinations).
func (s *Store) DropAlertDeliveries(ctx context.Context, routeID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM alert_outbox WHERE route_id = ?`, routeID)
	return err
}

// SetAlertRouteResult records the outcome of the latest delivery attempt.
// An empty errText is a success.
func (s *Store) SetAlertRouteResult(ctx context.Context, routeID, errText string) error {
	now := nowUTC()
	var err error
	if errText == "" {
		_, err = s.db.ExecContext(ctx, `UPDATE alert_routes SET last_ok_at = ?, last_error = NULL, last_error_at = NULL WHERE id = ?`, now, routeID)
	} else {
		_, err = s.db.ExecContext(ctx, `UPDATE alert_routes SET last_error = ?, last_error_at = ? WHERE id = ?`, errText, now, routeID)
	}
	return err
}

// GetAlertRoute returns one route with its stored (unmasked) fields.
func (s *Store) GetAlertRoute(ctx context.Context, id string) (domain.AlertRoute, error) {
	routes, err := s.ListAlertRoutes(ctx)
	if err != nil {
		return domain.AlertRoute{}, err
	}
	for _, r := range routes {
		if r.ID == id {
			return r, nil
		}
	}
	return domain.AlertRoute{}, ErrNotFound
}

// loadAlertRouteStatus fills the delivery status of listed routes.
func (s *Store) loadAlertRouteStatus(ctx context.Context, routes []domain.AlertRoute) error {
	byID := map[string]int{}
	for i := range routes {
		byID[routes[i].ID] = i
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(last_ok_at,''), COALESCE(last_error,''), COALESCE(last_error_at,'') FROM alert_routes`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, ok, e, at string
		if err := rows.Scan(&id, &ok, &e, &at); err != nil {
			rows.Close()
			return err
		}
		if i, found := byID[id]; found {
			routes[i].LastOKAt, routes[i].LastError, routes[i].LastErrorAt = ok, e, at
		}
	}
	rows.Close()
	rows, err = s.db.QueryContext(ctx, `SELECT route_id, COUNT(*) FROM alert_outbox GROUP BY route_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return err
		}
		if i, found := byID[id]; found {
			routes[i].Queued = n
		}
	}
	return rows.Err()
}

const alertSettingsKey = "alert_settings"

// GetAlertSettings returns the stored alert settings, or the defaults.
func (s *Store) GetAlertSettings(ctx context.Context) (domain.AlertSettings, error) {
	return getAlertSettings(ctx, s.db)
}

func getAlertSettings(ctx context.Context, q sqlQueryRower) (domain.AlertSettings, error) {
	out := domain.DefaultAlertSettings()
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value_json FROM config WHERE key = ?`, alertSettingsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return domain.DefaultAlertSettings(), fmt.Errorf("decode alert settings: %w", err)
	}
	return out, nil
}

// SaveAlertSettings validates and stores the alert settings.
func (s *Store) SaveAlertSettings(ctx context.Context, a domain.AlertSettings) error {
	return saveAlertSettings(ctx, s.db, a)
}

func saveAlertSettings(ctx context.Context, ex sqlExecer, a domain.AlertSettings) error {
	if err := a.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = ex.ExecContext(ctx,
		`INSERT INTO config(key, value_json, revision, updated_at) VALUES(?, ?, 1, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, revision = config.revision + 1, updated_at = excluded.updated_at`,
		alertSettingsKey, string(raw), nowUTC())
	return err
}

// ImportVAPIDKey installs a push key carried over from V1 (PKCS #8 DER).
// Browser subscriptions are bound to the key they were made with, so a
// different key already in use by subscriptions here is never replaced.
func (s *Store) ImportVAPIDKey(ctx context.Context, der []byte) error {
	if s.box == nil {
		return errors.New("secret box not configured")
	}
	if _, err := parseVAPIDKey(der); err != nil {
		return err
	}
	vapidMu.Lock()
	defer vapidMu.Unlock()
	cur, err := s.GetSecret(ctx, vapidSecretName)
	switch {
	case err == nil && string(cur) == string(der):
		return nil
	case err == nil:
		subs, lerr := s.ListPushSubscriptions(ctx, "")
		if lerr != nil {
			return lerr
		}
		if len(subs) > 0 {
			return errors.New("this server already has browser push subscriptions made with its own key")
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	return s.PutSecret(ctx, vapidSecretName, der)
}
