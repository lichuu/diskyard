package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// migrateDiskCounters is the startup hook for migration 012.
func (s *Store) migrateDiskCounters(ctx context.Context) error {
	sqlBytes, err := migrationsFS.ReadFile("migrations/012_disk_counters.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 012_disk_counters.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(12, ?)`, nowUTC())
	return err
}

// DiskCounter is a disk's lifetime error count and what it was before it last
// grew.
type DiskCounter struct {
	Value, Previous int64
	// Grew is true while the last increase is recent.
	Grew bool
}

// TrackDiskCounter records the count read now and reports whether it grew
// within the last recent. The first reading of a disk is its baseline, not
// growth. Increases close together are reported as one, from the count before
// the first of them.
func (s *Store) TrackDiskCounter(ctx context.Context, disk, counter string, value int64, now time.Time, recent time.Duration) (DiskCounter, error) {
	var old DiskCounter
	var increased string
	err := s.db.QueryRowContext(ctx, `SELECT value, previous, increased_at FROM disk_counters WHERE disk = ? AND counter = ?`, disk, counter).
		Scan(&old.Value, &old.Previous, &increased)
	isNew := errors.Is(err, sql.ErrNoRows)
	if err != nil && !isNew {
		return DiskCounter{}, err
	}
	if at, err := time.Parse(time.RFC3339Nano, increased); err == nil {
		old.Grew = now.Sub(at) < recent
	}
	if !isNew && value == old.Value {
		return old, nil
	}
	next := DiskCounter{Value: value, Previous: value}
	increased = ""
	if !isNew && value > old.Value {
		next.Grew = true
		next.Previous = old.Value
		if old.Grew {
			next.Previous = old.Previous
		}
		increased = now.UTC().Format(time.RFC3339Nano)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO disk_counters(disk, counter, value, previous, increased_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(disk, counter) DO UPDATE SET value = excluded.value, previous = excluded.previous, increased_at = excluded.increased_at`,
		disk, counter, next.Value, next.Previous, increased)
	return next, err
}
