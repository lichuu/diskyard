package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"diskyard/internal/domain"
)

// A run in progress belongs to the process running it: the web service, or
// a command line that ran a job itself. The owner columns say which, so
// that a run left "running" by a process that is gone (stopped, crashed,
// the machine lost power) can be told apart from one still under way in
// another process, and closed as interrupted.

// ErrRunInProgress is returned by ClaimJobRun when the job already has a
// run in progress.
var ErrRunInProgress = errors.New("a run of the job is in progress")

// RunOwner identifies the process running a run: a token unique to the
// process and its pid.
type RunOwner struct {
	Token string
	PID   int
}

// RunningRun is a run recorded as in progress, with who runs it.
type RunningRun struct {
	ID          string
	JobID       string
	Kind        string
	StartedAt   string
	Owner       RunOwner
	HeartbeatAt string
}

func (s *Store) ensureJobRunOwner(ctx context.Context) error {
	cols := []struct{ name, def string }{
		{"owner", "TEXT NOT NULL DEFAULT ''"},
		{"owner_pid", "INTEGER NOT NULL DEFAULT 0"},
		{"heartbeat_at", "TEXT"},
	}
	for _, c := range cols {
		has, err := s.hasColumn(ctx, "job_runs", c.name)
		if err != nil {
			return err
		}
		if !has {
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE job_runs ADD COLUMN %s %s`, c.name, c.def)); err != nil {
				return fmt.Errorf("add job_runs.%s: %w", c.name, err)
			}
		}
	}
	_, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_job_runs_running ON job_runs(status) WHERE status = 'running'`)
	return err
}

// ClaimJobRun records r as the job's run in progress, owned by owner, unless
// the job changed since preparation or already has a run in progress.
// Checking both in the insert closes the race with a CLI edit or pause.
func (s *Store) ClaimJobRun(ctx context.Context, r domain.JobRun, owner RunOwner, updatedAt string) error {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO job_runs(id, job_id, kind, trigger, status, summary, log_text, started_at, finished_at, duration_ms, owner, owner_pid, heartbeat_at)
		 SELECT ?, ?, ?, ?, 'running', '', '', ?, NULL, 0, ?, ?, ?
		 FROM jobs WHERE id = ? AND updated_at = ?
		 AND NOT EXISTS (SELECT 1 FROM job_runs WHERE job_id = ? AND status = 'running')`,
		r.ID, r.JobID, r.Kind, r.Trigger, r.StartedAt, owner.Token, owner.PID, nowUTC(), r.JobID, updatedAt, r.JobID,
	)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		var current string
		err := s.db.QueryRowContext(ctx, "SELECT updated_at FROM jobs WHERE id = ?", r.JobID).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil || current != updatedAt {
			return ErrStale
		}
		return ErrRunInProgress
	}
	return nil
}

// RunningJobRuns lists the runs recorded as in progress, of one job or, with
// jobID empty, of every job.
func (s *Store) RunningJobRuns(ctx context.Context, jobID string) ([]RunningRun, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, job_id, kind, started_at, owner, owner_pid, COALESCE(heartbeat_at, '')
		 FROM job_runs WHERE status = 'running' AND (? = '' OR job_id = ?) ORDER BY rtrim(started_at, 'Z'), rowid`, jobID, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunningRun
	for rows.Next() {
		var r RunningRun
		if err := rows.Scan(&r.ID, &r.JobID, &r.Kind, &r.StartedAt, &r.Owner.Token, &r.Owner.PID, &r.HeartbeatAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveRunProgress stores a run's output so far and notes that its process
// is still at it. A run that has ended is left as it is.
func (s *Store) SaveRunProgress(ctx context.Context, id, logText string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE job_runs SET log_text = ?, heartbeat_at = ? WHERE id = ? AND status = 'running'`,
		logText, nowUTC(), id)
	return err
}

// InterruptJobRun ends a run that its process can no longer finish as
// failed, with summary, and adds note to its log. It reports false when the
// run had already ended.
func (s *Store) InterruptJobRun(ctx context.Context, id, summary, note string, durationMs int64) (bool, error) {
	return s.interruptJobRun(ctx, id, summary, note, durationMs, nil)
}

// InterruptAbandonedJobRun closes a run only if its heartbeat is still the
// one the watchdog inspected. A worker may have resumed in the meantime.
func (s *Store) InterruptAbandonedJobRun(ctx context.Context, r RunningRun, summary, note string, durationMs int64) (bool, error) {
	return s.interruptJobRun(ctx, r.ID, summary, note, durationMs, &r.HeartbeatAt)
}

func (s *Store) interruptJobRun(ctx context.Context, id, summary, note string, durationMs int64, heartbeat *string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE job_runs SET status = 'failed', summary = ?, log_text = log_text || ?, finished_at = ?, duration_ms = ?
		 WHERE id = ? AND status = 'running' AND (? IS NULL OR COALESCE(heartbeat_at, '') = ?)`,
		summary, note, nowUTC(), durationMs, id, heartbeat, heartbeat)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// JobRunStatus is a run's status, or ErrNotFound.
func (s *Store) JobRunStatus(ctx context.Context, id string) (string, error) {
	var status string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM job_runs WHERE id = ?`, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return status, err
}
