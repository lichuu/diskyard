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

// TryMountOperation prevents a startup retry from remounting a folder
// during removal. Other folders and database operations remain independent.
func (s *Store) TryMountOperation(id string) (release func(), ok bool) {
	if _, busy := s.mountOps.LoadOrStore(id, true); busy {
		return nil, false
	}
	return func() { s.mountOps.Delete(id) }, true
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
	var path string
	err := s.db.QueryRowContext(ctx, "SELECT mountpoint FROM remote_mounts WHERE id=?", id).Scan(&path)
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
	ctx = context.WithoutCancel(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "DELETE FROM remote_mounts WHERE id=? AND mountpoint=?", id, path)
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
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, kind, enabled, endpoint, min_level, config_json, updated_at FROM alert_routes ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AlertRoute, 0)
	for rows.Next() {
		var r domain.AlertRoute
		var enabled int
		var cfgRaw string
		if err := rows.Scan(&r.ID, &r.Name, &r.Kind, &enabled, &r.Endpoint, &r.MinLevel, &cfgRaw, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Enabled = enabled != 0
		_ = json.Unmarshal([]byte(cfgRaw), &r.Config)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if s.box != nil {
		for i := range out {
			out[i].HasSecret, _ = s.HasSecret(ctx, "alert_route:"+out[i].ID)
		}
	}
	if err := s.loadAlertRouteStatus(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) UpsertAlertRoute(ctx context.Context, r domain.AlertRoute, secret string) error {
	if err := s.CheckDeclarative(ctx, DeclAlertRoute, r.ID); err != nil {
		return err
	}
	cfgRaw, _ := json.Marshal(r.Config)
	enabled := 0
	if r.Enabled {
		enabled = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO alert_routes(id, name, kind, enabled, endpoint, min_level, config_json, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET name=excluded.name, kind=excluded.kind, enabled=excluded.enabled,
		 endpoint=excluded.endpoint, min_level=excluded.min_level, config_json=excluded.config_json, updated_at=excluded.updated_at`,
		r.ID, r.Name, r.Kind, enabled, r.Endpoint, r.MinLevel, string(cfgRaw), nowUTC(),
	)
	if err != nil {
		return err
	}
	if secret != "" && s.box != nil {
		return s.PutSecret(ctx, "alert_route:"+r.ID, []byte(secret))
	}
	return nil
}

func (s *Store) DeleteAlertRoute(ctx context.Context, id string) error {
	if err := s.CheckDeclarative(ctx, DeclAlertRoute, id); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM alert_routes WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	_ = s.DeleteSecret(ctx, "alert_route:"+id)
	_ = s.DropAlertDeliveries(ctx, id)
	return nil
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
	rows, err := s.db.QueryContext(ctx,
		`SELECT series, ts, mean, max FROM metrics WHERE tier = ? AND ts >= ? ORDER BY series, ts ASC`,
		tier, sinceUnix,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]domain.MetricPoint)
	for rows.Next() {
		var name string
		var pt domain.MetricPoint
		if err := rows.Scan(&name, &pt.TS, &pt.Mean, &pt.Max); err != nil {
			return nil, err
		}
		out[name] = append(out[name], pt)
	}
	return out, rows.Err()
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
