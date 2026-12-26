package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"diskyard/internal/domain"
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

// migrateDiskAcknowledgements is the startup hook for migration 014.
func (s *Store) migrateDiskAcknowledgements(ctx context.Context) error {
	sqlBytes, err := migrationsFS.ReadFile("migrations/014_disk_acknowledgements.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 014_disk_acknowledgements.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(14, ?)`, nowUTC())
	return err
}

// CounterUncorrectableErrors names the uncorrectable errors (ATA 187) among a
// disk's counters, as TrackDiskCounter and the acknowledgements know them.
const CounterUncorrectableErrors = "uncorrectable-errors"

// AcknowledgeDiskCounter records that actor acknowledged value as the count
// of a disk's lifetime counter, replacing what was acknowledged before.
func (s *Store) AcknowledgeDiskCounter(ctx context.Context, disk, counter string, value int64, actor string) error {
	if disk == "" {
		return errors.New("disk serial is required")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO disk_acknowledgements(disk, counter, value, actor, acknowledged_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(disk, counter) DO UPDATE SET value = excluded.value, actor = excluded.actor, acknowledged_at = excluded.acknowledged_at`,
		disk, counter, value, actor, nowUTC())
	return err
}

// DiskAcknowledgements returns the acknowledged count of counter for each
// disk serial that has one.
func (s *Store) DiskAcknowledgements(ctx context.Context, counter string) (map[string]int64, error) {
	rows, err := s.reader(ctx).QueryContext(ctx, `SELECT disk, value FROM disk_acknowledgements WHERE counter = ?`, counter)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var disk string
		var v int64
		if err := rows.Scan(&disk, &v); err != nil {
			return nil, err
		}
		out[disk] = v
	}
	return out, rows.Err()
}

// JudgeAcknowledgedErrors judges each disk's uncorrectable errors against the
// count acknowledged for its serial (domain.JudgeUncorrectableErrors). The
// disks are copied first: rep may share them with a remembered report. When
// the acknowledgements cannot be read every count is judged as
// unacknowledged, and the error is returned.
func (s *Store) JudgeAcknowledgedErrors(ctx context.Context, rep *domain.StorageReport) error {
	acks, err := s.DiskAcknowledgements(ctx, CounterUncorrectableErrors)
	rep.Disks = slices.Clone(rep.Disks)
	for i := range rep.Disks {
		d := &rep.Disks[i]
		var acked *int64
		if v, ok := acks[d.Serial]; ok && d.Serial != "" {
			acked = &v
		}
		domain.JudgeUncorrectableErrors(d, acked)
	}
	return err
}
