package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"diskyard/internal/domain"
)

func (s *Store) migrateV2(ctx context.Context) error {
	sqlBytes, err := migrationsFS.ReadFile("migrations/002_v2_features.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(2, ?)`,
		nowUTC(),
	)
	return err
}

// --- Remote Mounts ---

func (s *Store) ListRemoteMounts(ctx context.Context) ([]domain.RemoteMount, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, protocol, source, mountpoint, username, options, updated_at FROM remote_mounts ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.RemoteMount, 0)
	for rows.Next() {
		var m domain.RemoteMount
		if err := rows.Scan(&m.ID, &m.Name, &m.Protocol, &m.Source, &m.Mountpoint, &m.Username, &m.Options, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) UpsertRemoteMount(ctx context.Context, m domain.RemoteMount) error {
	if err := s.CheckDeclarative(ctx, DeclRemoteMount, m.ID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO remote_mounts(id, name, protocol, source, mountpoint, username, options, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET name=excluded.name, protocol=excluded.protocol, source=excluded.source,
		 mountpoint=excluded.mountpoint, username=excluded.username, options=excluded.options, updated_at=excluded.updated_at`,
		m.ID, m.Name, m.Protocol, m.Source, m.Mountpoint, m.Username, m.Options, nowUTC(),
	)
	return err
}

// TryMountOperation keeps startup retries, creation and removal from acting
// on the same mount. Other folders and database operations remain independent.
func (s *Store) TryMountOperation(id string) (release func(), ok bool) {
	if _, busy := s.mountOps.LoadOrStore(id, true); busy {
		return nil, false
	}
	return func() { s.mountOps.Delete(id) }, true
}

type RemoteMountHost interface {
	IsMounted(context.Context, string) bool
	MountRemote(context.Context, domain.RemoteMount, string) error
}

// CreateRemoteMount reserves the ID, name, folder and credentials together.
// A network mount can be slow, so release the database before calling the host.
func (s *Store) CreateRemoteMount(ctx context.Context, host RemoteMountHost, m domain.RemoteMount, password string) (domain.RemoteMount, error) {
	if m.ID == "" {
		m.ID = randHex8()
	}
	if err := m.Validate(); err != nil {
		return domain.RemoteMount{}, err
	}
	release, ok := s.TryMountOperation(m.ID)
	if !ok {
		return domain.RemoteMount{}, fmt.Errorf("%w: mount operation in progress", ErrConflict)
	}
	defer release()
	if host.IsMounted(ctx, m.Mountpoint) {
		return domain.RemoteMount{}, fmt.Errorf("%w: %s is already mounted", ErrConflict, m.Mountpoint)
	}
	m.UpdatedAt = nowUTC()
	if err := s.reserveRemoteMount(ctx, m, password); err != nil {
		return domain.RemoteMount{}, err
	}
	// Once reserved, finish the host operation even if the caller disconnects.
	mountCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := host.MountRemote(mountCtx, m, password); err != nil {
		if cleanup := s.removeRemoteMount(context.WithoutCancel(ctx), m.ID, m.Mountpoint, m.UpdatedAt); cleanup != nil {
			return domain.RemoteMount{}, errors.Join(err, fmt.Errorf("remove failed mount configuration: %w", cleanup))
		}
		return domain.RemoteMount{}, err
	}
	m.Mounted, m.Status = true, "mounted"
	return m, nil
}

func (s *Store) reserveRemoteMount(ctx context.Context, m domain.RemoteMount, password string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkDeclarative(ctx, tx, DeclRemoteMount, m.ID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO remote_mounts(id, name, protocol, source, mountpoint, username, options, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		m.ID, m.Name, m.Protocol, m.Source, m.Mountpoint, m.Username, m.Options, m.UpdatedAt)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: remote mount ID, name or mountpoint already exists", ErrConflict)
	}
	secrets := secretStore{q: tx, box: s.box}
	key := "remote_mount:" + m.ID
	if password != "" {
		err = secrets.PutSecret(ctx, key, []byte(password))
	} else {
		err = secrets.DeleteSecret(ctx, key)
	}
	if err != nil {
		return fmt.Errorf("save mount credentials: %w", err)
	}
	return tx.Commit()
}

func (s *Store) DeleteRemoteMount(ctx context.Context, id string, unmount func(context.Context, string) error) error {
	if err := s.CheckDeclarative(ctx, DeclRemoteMount, id); err != nil {
		return err
	}
	release, ok := s.TryMountOperation(id)
	if !ok {
		return errors.New("mount operation in progress; retry shortly")
	}
	defer release()
	var path, updatedAt string
	err := s.db.QueryRowContext(ctx, "SELECT mountpoint, updated_at FROM remote_mounts WHERE id=?", id).Scan(&path, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := unmount(ctx, path); err != nil {
		return fmt.Errorf("could not unmount %s; configuration kept: %w", path, err)
	}

	// Finish bookkeeping even if the browser disconnects after unmount.
	return s.removeRemoteMount(context.WithoutCancel(ctx), id, path, updatedAt)
}

func (s *Store) removeRemoteMount(ctx context.Context, id, path, updatedAt string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "DELETE FROM remote_mounts WHERE id=? AND mountpoint=? AND updated_at=?", id, path, updatedAt)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrStale
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM secrets WHERE name=?", "remote_mount:"+id); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Alert Routes & Active Alerts ---

func (s *Store) ListAlertRoutes(ctx context.Context) ([]domain.AlertRoute, error) {
	out, err := listAlertRoutes(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if err := s.loadAlertRouteStatus(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func listAlertRoutes(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]domain.AlertRoute, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, name, kind, enabled, endpoint, min_level, config_json, updated_at,
		    EXISTS(SELECT 1 FROM secrets WHERE name = 'alert_route:' || alert_routes.id)
		 FROM alert_routes ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AlertRoute, 0)
	for rows.Next() {
		var r domain.AlertRoute
		var enabled int
		var cfgRaw string
		if err := rows.Scan(&r.ID, &r.Name, &r.Kind, &enabled, &r.Endpoint, &r.MinLevel, &cfgRaw, &r.UpdatedAt, &r.HasSecret); err != nil {
			return nil, err
		}
		r.Enabled = enabled != 0
		if err := json.Unmarshal([]byte(cfgRaw), &r.Config); err != nil {
			return nil, fmt.Errorf("decode alert route %q: %w", r.ID, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// A change of recipient must not redirect messages already in the outbox.
func sameAlertDestination(a, b domain.AlertRoute) bool {
	if a.Kind != b.Kind || a.Endpoint != b.Endpoint {
		return false
	}
	for _, key := range []string{"to", "chatId", "urls", "tag", "apiUrl", "user", "device", "failEndpoint"} {
		if a.Config[key] != b.Config[key] {
			return false
		}
	}
	return true
}

func (s *Store) UpsertAlertRoute(ctx context.Context, r domain.AlertRoute, secret string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkDeclarative(ctx, tx, DeclAlertRoute, r.ID); err != nil {
		return err
	}
	var previous domain.AlertRoute
	var previousConfig string
	err = tx.QueryRowContext(ctx, `SELECT kind, endpoint, config_json FROM alert_routes WHERE id = ?`, r.ID).
		Scan(&previous.Kind, &previous.Endpoint, &previousConfig)
	if err == nil {
		if err := json.Unmarshal([]byte(previousConfig), &previous.Config); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	cfgRaw, _ := json.Marshal(r.Config)
	enabled := 0
	if r.Enabled {
		enabled = 1
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO alert_routes(id, name, kind, enabled, endpoint, min_level, config_json, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET name=excluded.name, kind=excluded.kind, enabled=excluded.enabled,
		 endpoint=excluded.endpoint, min_level=excluded.min_level, config_json=excluded.config_json, updated_at=excluded.updated_at`,
		r.ID, r.Name, r.Kind, enabled, r.Endpoint, r.MinLevel, string(cfgRaw), nowUTC(),
	)
	if err != nil {
		if strings.Contains(err.Error(), "alert_routes.name") {
			return fmt.Errorf("%w: an alert destination named %q already exists", ErrConflict, r.Name)
		}
		return err
	}
	// Keep the route and its credentials together. A new kind must never
	// inherit the old service's token or its pending messages.
	secrets := secretStore{q: tx, box: s.box}
	if secret != "" {
		if err := secrets.PutSecret(ctx, "alert_route:"+r.ID, []byte(secret)); err != nil {
			return err
		}
	} else if previous.Kind != r.Kind {
		if err := secrets.DeleteSecret(ctx, "alert_route:"+r.ID); err != nil {
			return err
		}
	}
	if !sameAlertDestination(previous, r) || !r.Enabled || r.Kind == "heartbeat" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM alert_outbox WHERE route_id = ?`, r.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteAlertRoute(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkDeclarative(ctx, tx, DeclAlertRoute, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM alert_routes WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	secrets := secretStore{q: tx, box: s.box}
	if err := secrets.DeleteSecret(ctx, "alert_route:"+id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM alert_outbox WHERE route_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) UpsertActiveAlert(ctx context.Context, a domain.ActiveAlert) (isNew bool, err error) {
	var existing string
	var resolved sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT first_seen, resolved_at FROM active_alerts WHERE key = ?`, a.Key).Scan(&existing, &resolved)
	now := nowUTC()
	if errors.Is(err, sql.ErrNoRows) || resolved.Valid {
		_, err = s.db.ExecContext(ctx,
			`INSERT INTO active_alerts(key, source, level, message, first_seen, last_seen, resolved_at)
			 VALUES(?, ?, ?, ?, ?, ?, NULL)
			 ON CONFLICT(key) DO UPDATE SET source=excluded.source, level=excluded.level, message=excluded.message,
			 first_seen=excluded.first_seen, last_seen=excluded.last_seen, resolved_at=NULL`,
			a.Key, a.Source, a.Level, a.Message, now, now,
		)
		return true, err
	}
	if err != nil {
		return false, err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE active_alerts SET level=?, message=?, last_seen=? WHERE key=?`,
		a.Level, a.Message, now, a.Key,
	)
	return false, err
}

func (s *Store) ListAlerts(ctx context.Context, includeResolved bool) ([]domain.ActiveAlert, error) {
	q := `SELECT key, source, level, message, first_seen, last_seen, COALESCE(resolved_at,'') FROM active_alerts`
	if includeResolved {
		q += ` WHERE raised = 1`
	} else {
		q += ` WHERE raised = 1 AND resolved_at IS NULL`
	}
	q += ` ORDER BY last_seen DESC LIMIT 100`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.ActiveAlert, 0)
	for rows.Next() {
		var a domain.ActiveAlert
		if err := rows.Scan(&a.Key, &a.Source, &a.Level, &a.Message, &a.FirstSeen, &a.LastSeen, &a.ResolvedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- SQLite Time-Series Metrics (replaces v1's 10MB gzipped-JSON RRD) ---

const insertMetricSQL = `INSERT INTO metrics(ts, tier, series, mean, max, samples) VALUES(?, ?, ?, ?, ?, 1)
 ON CONFLICT(tier, series, ts) DO UPDATE SET
   mean=(mean*samples + excluded.mean)/(samples + 1),
   samples=samples + 1,
   max=MAX(max, excluded.max)`

func (s *Store) InsertMetric(ctx context.Context, ts int64, tier, series string, mean, maxVal float64) error {
	_, err := s.db.ExecContext(ctx, insertMetricSQL, ts, tier, series, mean, maxVal)
	return err
}

type MetricSample struct {
	At     time.Time
	Series string
	Value  float64
}

// InsertMetricSamples commits a batch and its rollups together. A failed
// write leaves all tiers at the previous sample.
func (s *Store) InsertMetricSamples(ctx context.Context, samples []MetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, insertMetricSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	tiers := [...]struct {
		name  string
		width time.Duration
	}{{"raw", 15 * time.Second}, {"hourly", time.Hour}, {"daily", 24 * time.Hour}}
	for _, sample := range samples {
		for _, tier := range tiers {
			ts := sample.At.Truncate(tier.width).Unix()
			if _, err := stmt.ExecContext(ctx, ts, tier.name, sample.Series, sample.Value, sample.Value); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) QueryMetrics(ctx context.Context, tier string, sinceUnix int64) (map[string][]domain.MetricPoint, error) {
	return s.QueryMetricSeries(ctx, tier, sinceUnix, "", nil)
}

// QueryMetricSeries returns the points of the series whose name starts with
// prefix, and of those only the ones in only unless it is empty. It seeks to
// each series in the primary key instead of reading the whole tier.
func (s *Store) QueryMetricSeries(ctx context.Context, tier string, sinceUnix int64, prefix string, only []string) (map[string][]domain.MetricPoint, error) {
	names := only
	if len(names) == 0 {
		var err error
		if names, err = s.metricSeriesNames(ctx, tier, prefix); err != nil {
			return nil, err
		}
	}
	stmt, err := s.db.PrepareContext(ctx, `SELECT ts, mean, max FROM metrics WHERE tier = ? AND series = ? AND ts >= ? ORDER BY ts`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	out := make(map[string][]domain.MetricPoint)
	for _, name := range names {
		if _, seen := out[name]; seen || !strings.HasPrefix(name, prefix) {
			continue
		}
		pts, err := metricPoints(ctx, stmt, tier, name, sinceUnix)
		if err != nil {
			return nil, err
		}
		if len(pts) > 0 {
			out[name] = pts
		}
	}
	return out, nil
}

func metricPoints(ctx context.Context, stmt *sql.Stmt, tier, series string, sinceUnix int64) ([]domain.MetricPoint, error) {
	rows, err := stmt.QueryContext(ctx, tier, series, sinceUnix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pts []domain.MetricPoint
	for rows.Next() {
		var pt domain.MetricPoint
		if err := rows.Scan(&pt.TS, &pt.Mean, &pt.Max); err != nil {
			return nil, err
		}
		pts = append(pts, pt)
	}
	return pts, rows.Err()
}

// metricSeriesNames lists a tier's series that start with prefix, one seek
// each. The names come in order, so the first one without it ends the list.
func (s *Store) metricSeriesNames(ctx context.Context, tier, prefix string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `WITH RECURSIVE s(name) AS (
		  SELECT min(series) FROM metrics WHERE tier = ?1 AND series >= ?2
		  UNION ALL
		  SELECT (SELECT min(series) FROM metrics WHERE tier = ?1 AND series > s.name) FROM s WHERE s.name IS NOT NULL
		) SELECT name FROM s WHERE name IS NOT NULL`, tier, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(name, prefix) {
			break
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (s *Store) PruneOldMetrics(ctx context.Context, now time.Time) error {
	rawCut := now.Add(-24 * time.Hour).Unix()
	hourCut := now.Add(-30 * 24 * time.Hour).Unix()
	dayCut := now.Add(-730 * 24 * time.Hour).Unix()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM metrics WHERE tier = 'raw' AND ts < ?`, rawCut); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM metrics WHERE tier = 'hourly' AND ts < ?`, hourCut); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM metrics WHERE tier = 'daily' AND ts < ?`, dayCut)
	return err
}
