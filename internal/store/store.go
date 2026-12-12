package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/domain"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrStale    = errors.New("stale revision")
)

// Store wraps the single WAL-mode SQLite database for diskyard v2.
type Store struct {
	db  *sql.DB
	box *SecretBox
}

// Open opens (or creates) the SQLite DB at dbPath in WAL mode and runs migrations.
func Open(dbPath, masterKeyPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)", dbPath)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single writer pool avoids SQLITE_BUSY contention while allowing WAL reads.
	db.SetMaxOpenConns(1)
	if dbPath == ":memory:" {
		if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
			_ = db.Close()
			return nil, err
		}
	} else {
		// Fail closed on incomplete or corrupted database files instead of risking silent data loss.
		var check string
		if err := db.QueryRow(`PRAGMA quick_check(1)`).Scan(&check); err != nil || check != "ok" {
			_ = db.Close()
			return nil, fmt.Errorf("database integrity check failed (%s): %v", check, err)
		}
	}

	var box *SecretBox
	if masterKeyPath != "" {
		box, err = OpenSecretBox(masterKeyPath)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	s := &Store{db: db, box: box}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// OpenRawForTest exposes a raw *sql.DB handle for migration upgrade tests.
func OpenRawForTest(dbPath string) (*sql.DB, error) { return sql.Open("sqlite", dbPath) }

func (s *Store) migrate(ctx context.Context) error {
	sqlBytes, err := migrationsFS.ReadFile("migrations/001_init.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 001_init.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(1, ?)`,
		nowUTC(),
	)
	if err != nil {
		return err
	}
	if err := s.migrateV2(ctx); err != nil {
		return err
	}
	return s.migrateV3(ctx)
}

func (s *Store) migrateV3(ctx context.Context) error {
	var applied int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 3`).Scan(&applied); err != nil || applied == 0 {
		sqlBytes, err := migrationsFS.ReadFile("migrations/003_share_ids.sql")
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
			return fmt.Errorf("apply 003_share_ids.sql: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(3, ?)`, nowUTC()); err != nil {
			return err
		}
	}
	// Backfill immutable IDs for any existing shares from pre-v3 databases,
	// and ensure share_seq >= MAX(shares.revision) so upgrades never reset revisions.
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM shares WHERE id = ''`)
	if err == nil {
		var missing []string
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				missing = append(missing, n)
			}
		}
		rows.Close()
		for _, n := range missing {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			_, _ = s.db.ExecContext(ctx, `UPDATE shares SET id = ? WHERE name = ? AND id = ''`, "sh_"+hex.EncodeToString(b), n)
		}
	}
	var maxRev int64
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision), 0) FROM shares`).Scan(&maxRev)
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO config(key, value_json, revision, updated_at) VALUES('share_seq', '0', ?, ?)
		 ON CONFLICT(key) DO UPDATE SET revision = MAX(revision, excluded.revision)`,
		maxRev, nowUTC(),
	)
	return err
}

func (s *Store) nextShareRevTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO config(key, value_json, revision, updated_at) VALUES('share_seq', '0', 1, ?)
		 ON CONFLICT(key) DO UPDATE SET revision = revision + 1, updated_at = excluded.updated_at`, nowUTC()); err != nil {
		return 0, err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM config WHERE key = 'share_seq'`).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

// --- Unified Config ---

func (s *Store) GetConfig(ctx context.Context) (domain.SystemConfig, error) {
	cfg := domain.DefaultConfig()
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM config WHERE key = 'system'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return cfg, fmt.Errorf("decode system config: %w", err)
	}
	if len(cfg.ShareRoots) == 0 {
		cfg.ShareRoots = domain.DefaultConfig().ShareRoots
	}
	if cfg.OIDC != nil && s.box != nil {
		has, _ := s.HasSecret(ctx, "oidc_client_secret")
		cfg.OIDC.HasSecret = has
	}
	return cfg, nil
}

func (s *Store) SaveConfig(ctx context.Context, cfg domain.SystemConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO config(key, value_json, revision, updated_at) VALUES('system', ?, 1, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, revision=revision+1, updated_at=excluded.updated_at`,
		string(raw), nowUTC(),
	)
	return err
}

// --- Shares ---

func (s *Store) ListShares(ctx context.Context) ([]domain.Share, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, path, comment, smb_json, nfs_json, revision, updated_at FROM shares ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Share, 0)
	for rows.Next() {
		sh, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

func (s *Store) GetShare(ctx context.Context, name string) (domain.Share, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, path, comment, smb_json, nfs_json, revision, updated_at FROM shares WHERE name = ?`, name)
	sh, err := scanShare(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Share{}, ErrNotFound
	}
	return sh, err
}

func (s *Store) UpsertShare(ctx context.Context, sh domain.Share, expectedRev *int64) (domain.Share, error) {
	smbRaw, err := json.Marshal(sh.SMB)
	if err != nil {
		return domain.Share{}, err
	}
	nfsRaw, err := json.Marshal(sh.NFS)
	if err != nil {
		return domain.Share{}, err
	}
	now := nowUTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Share{}, err
	}
	defer func() { _ = tx.Rollback() }()

	nextRev, err := s.nextShareRevTx(ctx, tx)
	if err != nil {
		return domain.Share{}, err
	}

	if expectedRev == nil {
		idBytes := make([]byte, 8)
		_, _ = rand.Read(idBytes)
		sh.ID = "sh_" + hex.EncodeToString(idBytes)
		_, err := tx.ExecContext(ctx,
			`INSERT INTO shares(id, name, path, comment, smb_json, nfs_json, revision, updated_at) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			sh.ID, sh.Name, sh.Path, sh.Comment, string(smbRaw), string(nfsRaw), nextRev, now,
		)
		if err != nil {
			return domain.Share{}, ErrConflict
		}
		if err := tx.Commit(); err != nil {
			return domain.Share{}, err
		}
		sh.Revision = nextRev
		sh.UpdatedAt = now
		return sh, nil
	}

	// Verify both expectedRev AND (if supplied) immutable share ID match.
	var curID string
	var curRev int64
	if err := tx.QueryRowContext(ctx, `SELECT id, revision FROM shares WHERE name = ?`, sh.Name).Scan(&curID, &curRev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Share{}, ErrNotFound
		}
		return domain.Share{}, err
	}
	if curRev != *expectedRev || (sh.ID != "" && curID != "" && sh.ID != curID) {
		return domain.Share{}, ErrStale
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE shares SET path=?, comment=?, smb_json=?, nfs_json=?, revision=?, updated_at=?
		 WHERE name=? AND revision=?`,
		sh.Path, sh.Comment, string(smbRaw), string(nfsRaw), nextRev, now, sh.Name, *expectedRev,
	)
	if err != nil {
		return domain.Share{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.Share{}, ErrStale
	}
	if err := tx.Commit(); err != nil {
		return domain.Share{}, err
	}
	sh.ID = curID
	sh.Revision = nextRev
	sh.UpdatedAt = now
	return sh, nil
}

// DeleteShare atomically removes the share, bumps the global revision sequence,
// AND removes any jobs bound to that shareName in one SQLite transaction.
func (s *Store) DeleteShare(ctx context.Context, name string) error {
	return s.DeleteShareChecked(ctx, name, nil, "")
}

// DeleteShareChecked enforces optimistic concurrency (expectedRev and/or expectedID)
// so an outdated delete request can NEVER delete a recreated replacement share.
func (s *Store) DeleteShareChecked(ctx context.Context, name string, expectedRev *int64, expectedID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var curID string
	var curRev int64
	if err := tx.QueryRowContext(ctx, `SELECT id, revision FROM shares WHERE name = ?`, name).Scan(&curID, &curRev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if expectedRev != nil && curRev != *expectedRev {
		return ErrStale
	}
	if expectedID != "" && curID != expectedID {
		return ErrStale
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM shares WHERE name = ?`, name); err != nil {
		return err
	}
	if _, err := s.nextShareRevTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM jobs WHERE lower(json_extract(spec_json, '$.shareName')) = lower(?)`, name); err != nil {
		return fmt.Errorf("cleanup share jobs: %w", err)
	}
	return tx.Commit()
}

type scanner interface{ Scan(dest ...any) error }

func scanShare(sc scanner) (domain.Share, error) {
	var sh domain.Share
	var smbRaw, nfsRaw string
	if err := sc.Scan(&sh.ID, &sh.Name, &sh.Path, &sh.Comment, &smbRaw, &nfsRaw, &sh.Revision, &sh.UpdatedAt); err != nil {
		return domain.Share{}, err
	}
	if err := json.Unmarshal([]byte(smbRaw), &sh.SMB); err != nil {
		return domain.Share{}, err
	}
	if err := json.Unmarshal([]byte(nfsRaw), &sh.NFS); err != nil {
		return domain.Share{}, err
	}
	return sh, nil
}

// --- User Identity Links ---

func (s *Store) ListUserLinks(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT share_user, email FROM user_links`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var u, e string
		if err := rows.Scan(&u, &e); err != nil {
			return nil, err
		}
		out[u] = e
	}
	return out, rows.Err()
}

func (s *Store) SetUserLink(ctx context.Context, shareUser, email string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_links(share_user, email, created_at) VALUES(?, ?, ?)
		 ON CONFLICT(share_user) DO UPDATE SET email=excluded.email`,
		shareUser, email, nowUTC(),
	)
	return err
}

func (s *Store) DeleteUserLink(ctx context.Context, shareUser string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM user_links WHERE share_user = ?`, shareUser)
	return err
}

// --- Sessions ---

type Session struct {
	TokenHash  []byte
	Actor      string
	Role       string
	AuthMethod string
	ExpiresAt  time.Time
}

func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions(token_hash, actor, role, auth_method, expires_at, created_at) VALUES(?, ?, ?, ?, ?, ?)`,
		sess.TokenHash, sess.Actor, sess.Role, sess.AuthMethod, sess.ExpiresAt.UTC().Format(time.RFC3339Nano), nowUTC(),
	)
	return err
}

func (s *Store) GetSession(ctx context.Context, tokenHash []byte) (Session, error) {
	var sess Session
	var expStr string
	err := s.db.QueryRowContext(ctx,
		`SELECT token_hash, actor, role, auth_method, expires_at FROM sessions WHERE token_hash = ?`, tokenHash,
	).Scan(&sess.TokenHash, &sess.Actor, &sess.Role, &sess.AuthMethod, &expStr)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, expStr)
	if err != nil || time.Now().UTC().After(t) {
		_ = s.DeleteSession(ctx, tokenHash)
		return Session{}, ErrNotFound
	}
	sess.ExpiresAt = t
	return sess, nil
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

func (s *Store) PruneExpiredSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, nowUTC())
	return err
}

// --- API Keys ---

func (s *Store) CreateAPIKey(ctx context.Context, key domain.APIKey, keyHash []byte) error {
	scopesRaw, err := json.Marshal(key.Scopes)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO api_keys(id, name, prefix, key_hash, scopes_json, created_at) VALUES(?, ?, ?, ?, ?, ?)`,
		key.ID, key.Name, key.Prefix, keyHash, string(scopesRaw), nowUTC(),
	)
	return err
}

func (s *Store) ListAPIKeys(ctx context.Context) ([]domain.APIKey, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, prefix, scopes_json, created_at, COALESCE(last_used_at, '') FROM api_keys ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.APIKey, 0)
	for rows.Next() {
		var k domain.APIKey
		var scopesRaw string
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &scopesRaw, &k.CreatedAt, &k.LastUsedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(scopesRaw), &k.Scopes)
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) LookupAPIKey(ctx context.Context, keyHash []byte) (domain.APIKey, error) {
	var k domain.APIKey
	var scopesRaw string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, prefix, scopes_json, created_at, COALESCE(last_used_at, '') FROM api_keys WHERE key_hash = ?`, keyHash,
	).Scan(&k.ID, &k.Name, &k.Prefix, &scopesRaw, &k.CreatedAt, &k.LastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.APIKey{}, ErrNotFound
	}
	if err != nil {
		return domain.APIKey{}, err
	}
	_ = json.Unmarshal([]byte(scopesRaw), &k.Scopes)
	_, _ = s.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = ? WHERE id = ?`, nowUTC(), k.ID)
	return k, nil
}

func (s *Store) DeleteAPIKey(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Unified Jobs & Runs ---

func (s *Store) ListJobs(ctx context.Context) ([]domain.Job, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, kind, schedule, enabled, spec_json, created_at, updated_at FROM jobs ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.Job, 0)
	for rows.Next() {
		var j domain.Job
		var enabled int
		var spec string
		if err := rows.Scan(&j.ID, &j.Name, &j.Kind, &j.Schedule, &enabled, &spec, &j.CreatedAt, &j.UpdatedAt); err != nil {
			return nil, err
		}
		j.Enabled = enabled != 0
		j.Spec = json.RawMessage(spec)
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if run, err := s.LatestJobRun(ctx, out[i].ID); err == nil {
			out[i].LastRun = &run
		}
	}
	return out, nil
}

func (s *Store) GetJob(ctx context.Context, id string) (domain.Job, error) {
	var j domain.Job
	var enabled int
	var spec string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, kind, schedule, enabled, spec_json, created_at, updated_at FROM jobs WHERE id = ?`, id,
	).Scan(&j.ID, &j.Name, &j.Kind, &j.Schedule, &enabled, &spec, &j.CreatedAt, &j.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Job{}, ErrNotFound
	}
	if err != nil {
		return domain.Job{}, err
	}
	j.Enabled = enabled != 0
	j.Spec = json.RawMessage(spec)
	if run, err := s.LatestJobRun(ctx, j.ID); err == nil {
		j.LastRun = &run
	}
	return j, nil
}

func (s *Store) UpsertJob(ctx context.Context, j domain.Job) error {
	now := nowUTC()
	if j.CreatedAt == "" {
		j.CreatedAt = now
	}
	enabled := 0
	if j.Enabled {
		enabled = 1
	}
	spec := string(j.Spec)
	if spec == "" {
		spec = "{}"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO jobs(id, name, kind, schedule, enabled, spec_json, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET name=excluded.name, kind=excluded.kind, schedule=excluded.schedule,
		 enabled=excluded.enabled, spec_json=excluded.spec_json, updated_at=excluded.updated_at`,
		j.ID, j.Name, j.Kind, j.Schedule, enabled, spec, j.CreatedAt, now,
	)
	return err
}

func (s *Store) DeleteJob(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) InsertJobRun(ctx context.Context, r domain.JobRun) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO job_runs(id, job_id, kind, trigger, status, summary, log_text, started_at, finished_at, duration_ms)
		 VALUES(?, ?, ?, ?, ?, ?, '', ?, ?, ?)`,
		r.ID, r.JobID, r.Kind, r.Trigger, r.Status, r.Summary, r.StartedAt, nullableString(r.FinishedAt), r.DurationMs,
	)
	return err
}

func (s *Store) FinishJobRun(ctx context.Context, id, status, summary, logText string, durationMs int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE job_runs SET status=?, summary=?, log_text=?, finished_at=?, duration_ms=? WHERE id=?`,
		status, summary, logText, nowUTC(), durationMs, id,
	)
	return err
}

func (s *Store) LatestJobRun(ctx context.Context, jobID string) (domain.JobRun, error) {
	var r domain.JobRun
	var fin sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT id, job_id, kind, trigger, status, summary, started_at, finished_at, duration_ms
		 FROM job_runs WHERE job_id = ? ORDER BY started_at DESC LIMIT 1`, jobID,
	).Scan(&r.ID, &r.JobID, &r.Kind, &r.Trigger, &r.Status, &r.Summary, &r.StartedAt, &fin, &r.DurationMs)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.JobRun{}, ErrNotFound
	}
	if err != nil {
		return domain.JobRun{}, err
	}
	r.FinishedAt = fin.String
	return r, nil
}

func (s *Store) ListJobRuns(ctx context.Context, jobID string, limit int) ([]domain.JobRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if jobID != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT r.id, r.job_id, j.name, r.kind, r.trigger, r.status, r.summary, r.started_at, COALESCE(r.finished_at,''), r.duration_ms
			 FROM job_runs r LEFT JOIN jobs j ON j.id = r.job_id
			 WHERE r.job_id = ? ORDER BY r.started_at DESC LIMIT ?`, jobID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT r.id, r.job_id, COALESCE(j.name,''), r.kind, r.trigger, r.status, r.summary, r.started_at, COALESCE(r.finished_at,''), r.duration_ms
			 FROM job_runs r LEFT JOIN jobs j ON j.id = r.job_id
			 ORDER BY r.started_at DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.JobRun, 0)
	for rows.Next() {
		var r domain.JobRun
		if err := rows.Scan(&r.ID, &r.JobID, &r.JobName, &r.Kind, &r.Trigger, &r.Status, &r.Summary, &r.StartedAt, &r.FinishedAt, &r.DurationMs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetJobRunLog(ctx context.Context, runID string) (string, error) {
	var logText string
	err := s.db.QueryRowContext(ctx, `SELECT log_text FROM job_runs WHERE id = ?`, runID).Scan(&logText)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return logText, err
}

// --- Audit Log ---

func (s *Store) AppendAudit(ctx context.Context, e domain.AuditEntry) error {
	ts := e.Timestamp
	if ts == "" {
		ts = nowUTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log(timestamp, actor, role, action, target, outcome, detail) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		ts, e.Actor, e.Role, e.Action, e.Target, e.Outcome, e.Detail,
	)
	return err
}

func (s *Store) ListAudit(ctx context.Context, limit int) ([]domain.AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, timestamp, actor, role, action, target, outcome, detail FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AuditEntry, 0)
	for rows.Next() {
		var e domain.AuditEntry
		if err := rows.Scan(&e.ID, &e.Timestamp, &e.Actor, &e.Role, &e.Action, &e.Target, &e.Outcome, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullableString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}
