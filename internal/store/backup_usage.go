package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"diskyard/internal/domain"
)

// Sizes of a repository over time, as metrics: the prefix, then
// domain.RepoID, never the address.
const (
	repoStoredSeries = "backup_stored_bytes:"
	repoOldSeries    = "backup_old_bytes:"
)

// migrateBackupUsage is the startup hook for migration 015.
func (s *Store) migrateBackupUsage(ctx context.Context) error {
	sqlBytes, err := migrationsFS.ReadFile("migrations/015_backup_usage.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 015_backup_usage.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(15, ?)`, nowUTC())
	return err
}

// SaveRepoSize records a measurement of repo, also in its history.
//
// The history goes to the daily tier alone, which is kept for two years:
// raw readings go after a day and hourly means after a month, and a nightly
// backup gives one a day. The last measurement of a day stands for it, not
// the mean: a day on which old backups were pruned ends at the new size.
func (s *Store) SaveRepoSize(ctx context.Context, repo string, size domain.RepoSize, at time.Time) error {
	id := domain.RepoID(repo)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO backup_repo_sizes(repo_id, repo, current_bytes, old_bytes, method, measured_at) VALUES(?, ?, ?, ?, ?, ?)
		 ON CONFLICT(repo_id) DO UPDATE SET repo = excluded.repo, current_bytes = excluded.current_bytes,
		   old_bytes = excluded.old_bytes, method = excluded.method, measured_at = excluded.measured_at`,
		id, domain.RepoWithoutLogin(repo), size.CurrentBytes, size.OldBytes, size.Method, at.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	day := at.Truncate(24 * time.Hour).Unix()
	if _, err := tx.ExecContext(ctx, `DELETE FROM metrics WHERE tier = 'daily' AND ts = ? AND series IN (?, ?)`,
		day, repoStoredSeries+id, repoOldSeries+id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, insertMetricSQL, day, "daily", repoStoredSeries+id, float64(size.CurrentBytes), float64(size.CurrentBytes)); err != nil {
		return err
	}
	if size.OldBytes != nil {
		if _, err := tx.ExecContext(ctx, insertMetricSQL, day, "daily", repoOldSeries+id, float64(*size.OldBytes), float64(*size.OldBytes)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RepoSize is the last measurement of repo and when it was made; false when
// there is none.
func (s *Store) RepoSize(ctx context.Context, repo string) (domain.RepoSize, string, bool, error) {
	var size domain.RepoSize
	var at string
	err := s.reader(ctx).QueryRowContext(ctx, `SELECT current_bytes, old_bytes, method, measured_at FROM backup_repo_sizes WHERE repo_id = ?`, domain.RepoID(repo)).
		Scan(&size.CurrentBytes, &size.OldBytes, &size.Method, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RepoSize{}, "", false, nil
	}
	return size, at, err == nil, err
}

// RepoSizeHistory is the last measurement of each day since then, oldest
// first.
func (s *Store) RepoSizeHistory(ctx context.Context, repo string, since time.Time) ([]domain.RepoUsageHistory, error) {
	id := domain.RepoID(repo)
	rows, err := s.reader(ctx).QueryContext(ctx,
		`SELECT c.ts, c.mean, o.mean FROM metrics c
		 LEFT JOIN metrics o ON o.tier = c.tier AND o.ts = c.ts AND o.series = ?
		 WHERE c.tier = 'daily' AND c.series = ? AND c.ts >= ? ORDER BY c.ts`,
		repoOldSeries+id, repoStoredSeries+id, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.RepoUsageHistory
	for rows.Next() {
		var h domain.RepoUsageHistory
		var cur float64
		var old sql.NullFloat64
		if err := rows.Scan(&h.TS, &cur, &old); err != nil {
			return nil, err
		}
		h.CurrentBytes = int64(cur)
		if old.Valid {
			v := int64(old.Float64)
			h.OldBytes = &v
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// RepoPrice is what somebody set as the price of repo's storage, else the
// provider's default (domain.DefaultRepoPrice).
func (s *Store) RepoPrice(ctx context.Context, repo string) (domain.RepoPrice, error) {
	var p domain.RepoPrice
	err := s.reader(ctx).QueryRowContext(ctx, `SELECT price_per_tb, free_gb FROM backup_repo_prices WHERE repo_id = ?`, domain.RepoID(repo)).Scan(&p.PerTB, &p.FreeGB)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.DefaultRepoPrice(repo), nil
	}
	return p, err
}

// SetRepoPrice sets the price of repo's storage. One without a price per TB
// stays without, whatever the provider's default is.
func (s *Store) SetRepoPrice(ctx context.Context, repo string, p domain.RepoPrice) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO backup_repo_prices(repo_id, repo, price_per_tb, free_gb) VALUES(?, ?, ?, ?)
		 ON CONFLICT(repo_id) DO UPDATE SET repo = excluded.repo, price_per_tb = excluded.price_per_tb, free_gb = excluded.free_gb`,
		domain.RepoID(repo), domain.RepoWithoutLogin(repo), p.PerTB, p.FreeGB)
	return err
}

// SaveBackupAdded records what a job's run just added to repo. A job that
// was deleted meanwhile leaves nothing.
func (s *Store) SaveBackupAdded(ctx context.Context, jobID, repo string, added int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO backup_added(job_id, repo_id, added_bytes, added_at) SELECT id, ?, ?, ? FROM jobs WHERE id = ?
		 ON CONFLICT(job_id) DO UPDATE SET repo_id = excluded.repo_id, added_bytes = excluded.added_bytes, added_at = excluded.added_at`,
		domain.RepoID(repo), added, at.UTC().Format(time.RFC3339), jobID)
	return err
}

// ForgetBackupAdded removes it: the job's last run did not say.
func (s *Store) ForgetBackupAdded(ctx context.Context, jobID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM backup_added WHERE job_id = ?`, jobID)
	return err
}

// BackupAdded is what a job's last successful run added to repo, nil when
// that is not known.
func (s *Store) BackupAdded(ctx context.Context, jobID, repo string) (*int64, string, error) {
	var added int64
	var at string
	err := s.reader(ctx).QueryRowContext(ctx, `SELECT added_bytes, added_at FROM backup_added WHERE job_id = ? AND repo_id = ?`, jobID, domain.RepoID(repo)).Scan(&added, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return &added, at, nil
}
