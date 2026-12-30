package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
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
	db *database
	secretStore
	mountOps sync.Map // mount IDs being reconciled or removed
	dbPath   string
	keyPath  string
}

// Standalone queries can read the last committed state while a share
// change holds the writer across a call to the host.
type database struct {
	*sql.DB
	reader *sql.DB
}

func (db *database) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return db.reader.QueryContext(ctx, query, args...)
}

func (db *database) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return db.reader.QueryRowContext(ctx, query, args...)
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
		dsn = fmt.Sprintf("file:%s?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)", dbPath)
	}
	db := sql.OpenDB(uncancelled{dsn})
	// Single writer pool avoids SQLITE_BUSY contention while allowing WAL reads.
	db.SetMaxOpenConns(1)
	if dbPath == ":memory:" {
		if _, err := db.Exec(`PRAGMA foreign_keys = ON`); err != nil {
			_ = db.Close()
			return nil, err
		}
	} else {
		// Two first opens can both try to switch to WAL. SQLite can return
		// SQLITE_BUSY immediately when neither can upgrade its read lock.
		deadline := time.Now().Add(5 * time.Second)
		for {
			_, err := db.Exec("PRAGMA journal_mode=WAL")
			if err == nil {
				break
			}
			var e *sqlite.Error
			if !errors.As(err, &e) || e.Code()&0xff != sqlite3.SQLITE_BUSY || time.Now().After(deadline) {
				_ = db.Close()
				return nil, fmt.Errorf("enable WAL: %w", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		// Fail closed on incomplete or corrupted database files instead of risking silent data loss.
		var check string
		err := db.QueryRow(`PRAGMA quick_check(1)`).Scan(&check)
		if err == nil && check != "ok" {
			err = errors.New(check)
		}
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("database integrity check failed: %w", err)
		}
	}

	var box *SecretBox
	if masterKeyPath != "" {
		var err error
		box, err = openDatabaseKey(db, masterKeyPath)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	pool := &database{DB: db, reader: db}
	s := &Store{db: pool, secretStore: secretStore{q: pool, box: box}, dbPath: dbPath, keyPath: masterKeyPath}
	// Open still owns the only connection. Hold the writer from the first
	// schema check through the last upgrade, including the version records.
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrate(context.Background()); err != nil {
		_, _ = db.Exec("ROLLBACK")
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec("COMMIT"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if dbPath != ":memory:" {
		pool.reader = sql.OpenDB(uncancelled{dsn + "&_pragma=query_only(ON)"})
		pool.reader.SetMaxOpenConns(1)
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.db.reader != s.db.DB {
		return errors.Join(s.db.reader.Close(), s.db.Close())
	}
	return s.db.Close()
}

// uncancelled opens SQLite connections that never see a request being
// cancelled; database/sql still stops waiting and closes the rows itself.
// modernc.org/sqlite v1.37 keeps the statement open when a query is cancelled
// after its first row. That pins the connection to an old snapshot: once
// another process commits, this one reads stale shares and refuses every write.
type uncancelled struct{ dsn string }

func (u uncancelled) Driver() driver.Driver { return &sqlite.Driver{} }

func (u uncancelled) Connect(context.Context) (driver.Conn, error) {
	c, err := u.Driver().Open(u.dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	return uncancelledConn{c}, nil
}

type uncancelledConn struct{ driver.Conn }

func (c uncancelledConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(context.WithoutCancel(ctx), opts)
}

func (c uncancelledConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(context.WithoutCancel(ctx), query, args)
}

func (c uncancelledConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(context.WithoutCancel(ctx), query, args)
}

func (c uncancelledConn) Prepare(query string) (driver.Stmt, error) {
	st, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return uncancelledStmt{st}, nil
}

type uncancelledStmt struct{ driver.Stmt }

func (s uncancelledStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.Stmt.(driver.StmtExecContext).ExecContext(context.WithoutCancel(ctx), args)
}

func (s uncancelledStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.Stmt.(driver.StmtQueryContext).QueryContext(context.WithoutCancel(ctx), args)
}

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
	if err := s.migrateV3(ctx); err != nil {
		return err
	}
	if err := s.migrateV4(ctx); err != nil {
		return err
	}
	if err := s.migrateOAuthMCP(ctx); err != nil {
		return err
	}
	if err := s.migrateAccess(ctx); err != nil {
		return err
	}
	if err := s.migratePlacement(ctx); err != nil {
		return err
	}
	if err := s.migratePlacementAssignments(ctx); err != nil {
		return err
	}
	if err := s.migratePlacementKeepTier(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS placement_plans (
		plan_id TEXT PRIMARY KEY, rule_id TEXT NOT NULL, revision INTEGER NOT NULL, created_at INTEGER NOT NULL
	)`); err != nil {
		return err
	}
	if err := s.migrateSSOUsers(ctx); err != nil {
		return err
	}
	if err := s.migrateDiskCounters(ctx); err != nil {
		return err
	}
	if err := s.migrateShareNoBackup(ctx); err != nil {
		return err
	}
	if err := s.migrateDiskAcknowledgements(ctx); err != nil {
		return err
	}
	if err := s.migrateBackupUsage(ctx); err != nil {
		return err
	}
	if err := s.ensureAlertSchema(ctx); err != nil {
		return err
	}
	if err := s.ensureJobRunOwner(ctx); err != nil {
		return err
	}
	return s.ensureMetricSamples(ctx)
}

// ensureMetricSamples adds metrics.samples so hourly and daily rollups keep a
// true running mean; folding each sample in as (mean+new)/2 weighted the last
// few samples of a bucket and ignored the rest. Existing rows count as one
// sample.
func (s *Store) ensureMetricSamples(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM pragma_table_info('metrics')`)
	if err != nil {
		return err
	}
	has := false
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil && name == "samples" {
			has = true
		}
	}
	rows.Close()
	if has {
		return nil
	}
	_, err = s.db.ExecContext(ctx, `ALTER TABLE metrics ADD COLUMN samples INTEGER NOT NULL DEFAULT 1`)
	return err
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
	return s.getConfig(ctx, s.db)
}

func (s *Store) getConfig(ctx context.Context, q sqlQueryRower) (domain.SystemConfig, error) {
	cfg := domain.DefaultConfig()
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value_json FROM config WHERE key = 'system'`).Scan(&raw)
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
		var exists int
		err := q.QueryRowContext(ctx, `SELECT 1 FROM secrets WHERE name = ?`, "oidc_client_secret").Scan(&exists)
		cfg.OIDC.HasSecret = err == nil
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
	return listShares(ctx, s.db)
}

type sqlQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func listShares(ctx context.Context, db sqlQueryer) ([]domain.Share, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, name, path, comment, smb_json, nfs_json, revision, updated_at, no_backup FROM shares ORDER BY lower(name)`)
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
		`SELECT id, name, path, comment, smb_json, nfs_json, revision, updated_at, no_backup FROM shares WHERE name = ?`, name)
	sh, err := scanShare(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Share{}, ErrNotFound
	}
	return sh, err
}

func (s *Store) SharePathByID(ctx context.Context, id string) (string, error) {
	var path string
	err := s.db.QueryRowContext(ctx, "SELECT path FROM shares WHERE id=?", id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return path, err
}

type scanner interface{ Scan(dest ...any) error }

func scanShare(sc scanner) (domain.Share, error) {
	var sh domain.Share
	var smbRaw, nfsRaw string
	if err := sc.Scan(&sh.ID, &sh.Name, &sh.Path, &sh.Comment, &smbRaw, &nfsRaw, &sh.Revision, &sh.UpdatedAt, &sh.NoBackup); err != nil {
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

// DeleteShareUser removes a share user that no share names, and its sign-on
// link. The link goes first: one left behind would give the next user of that
// name to whoever signs in with the old address.
func (s *Store) DeleteShareUser(ctx context.Context, name string, deleteOnHost func(context.Context, string) error) error {
	if err := shareUserUnused(ctx, s.db, name); err != nil {
		return err
	}
	links, err := s.ListUserLinks(ctx)
	if err != nil {
		return err
	}
	if err := s.DeleteUserLink(ctx, name); err != nil {
		return err
	}
	// Once begun, finish even if the caller disconnects: an interrupted deletion
	// can have removed the user already.
	ctx = context.WithoutCancel(ctx)
	if err := s.deleteUnusedOnHost(ctx, name, deleteOnHost); err != nil {
		if email := links[name]; email != "" {
			if linkErr := s.SetUserLink(ctx, name, email); linkErr != nil {
				return fmt.Errorf("%w; its link to %s could not be put back: %v", err, email, linkErr)
			}
		}
		return err
	}
	return nil
}

// deleteUnusedOnHost holds the writer lock while the host deletes the user, so
// that no share saved meanwhile names it: the host refuses every change of the
// shares as long as one names a user that is gone.
func (s *Store) deleteUnusedOnHost(ctx context.Context, name string, deleteOnHost func(context.Context, string) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // nothing is written
	if err := shareUserUnused(ctx, tx, name); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return deleteOnHost(ctx, name)
}

func shareUserUnused(ctx context.Context, db sqlQueryer, name string) error {
	shares, err := listShares(ctx, db)
	if err != nil {
		return err
	}
	for _, sh := range shares {
		if _, used := sh.SMB.Users[name]; used || sh.SMB.ForceUser == name {
			return fmt.Errorf("%w: user is still referenced by share %s", ErrConflict, sh.Name)
		}
	}
	return nil
}

// --- Sessions ---

type Session struct {
	TokenHash  []byte
	Actor      string
	Role       string
	AuthMethod string
	ExpiresAt  time.Time
}

// pruneSessions removes the sessions that have ended. Only a browser that
// still shows its cookie would have its own removed otherwise.
func (s *Store) pruneSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, nowUTC())
	return err
}

func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	if err := s.pruneSessions(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions(token_hash, actor, role, auth_method, expires_at, created_at) VALUES(?, ?, ?, ?, ?, ?)`,
		sess.TokenHash, sess.Actor, sess.Role, sess.AuthMethod, sess.ExpiresAt.UTC().Format(time.RFC3339Nano), nowUTC(),
	)
	return err
}

// CreatePasswordSession stores a session only while its account still has
// passwordHash. Checking a password takes a while; one that is replaced
// meanwhile gets ErrNotFound, not a session that outlives the change.
func (s *Store) CreatePasswordSession(ctx context.Context, sess Session, passwordHash string) error {
	if err := s.pruneSessions(ctx); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions(token_hash, actor, role, auth_method, expires_at, created_at)
		 SELECT ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM accounts WHERE name = ? AND password_hash = ?)`,
		sess.TokenHash, sess.Actor, sess.Role, sess.AuthMethod, sess.ExpiresAt.UTC().Format(time.RFC3339Nano), nowUTC(),
		sess.Actor, passwordHash,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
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

// --- API Keys ---

// CreateAPIKey stores a key by its token's hash; ErrConflict if the name is taken.
// CreateAPIKey stores a key. One that belongs to a connected assistant is
// stored only while the connection is there (ErrNotFound otherwise): it may
// have been revoked since the key was made, and would not end the key.
func (s *Store) CreateAPIKey(ctx context.Context, key domain.APIKey, keyHash []byte) error {
	scopesRaw, err := json.Marshal(key.Scopes)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO api_keys(id, name, prefix, key_hash, scopes_json, created_at, expires_at, grant_id)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE ? = '' OR EXISTS (SELECT 1 FROM oauth_grants WHERE id = ?)`,
		key.ID, key.Name, key.Prefix, keyHash, string(scopesRaw), nowUTC(), key.ExpiresAt, key.GrantID, key.GrantID, key.GrantID,
	)
	if err != nil {
		if strings.Contains(err.Error(), "api_keys.name") {
			return fmt.Errorf("%w: an API key named %q already exists", ErrConflict, key.Name)
		}
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrNotFound)
	}
	return nil
}

func (s *Store) ListAPIKeys(ctx context.Context) ([]domain.APIKey, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, prefix, scopes_json, created_at, COALESCE(last_used_at, ''), expires_at FROM api_keys WHERE grant_id = '' ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.APIKey, 0)
	for rows.Next() {
		var k domain.APIKey
		var scopesRaw string
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &scopesRaw, &k.CreatedAt, &k.LastUsedAt, &k.ExpiresAt); err != nil {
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
		`SELECT id, name, prefix, scopes_json, created_at, COALESCE(last_used_at, ''), expires_at, grant_id FROM api_keys WHERE key_hash = ?`, keyHash,
	).Scan(&k.ID, &k.Name, &k.Prefix, &scopesRaw, &k.CreatedAt, &k.LastUsedAt, &k.ExpiresAt, &k.GrantID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.APIKey{}, ErrNotFound
	}
	if err != nil {
		return domain.APIKey{}, err
	}
	if k.ExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339Nano, k.ExpiresAt); err != nil || !time.Now().Before(exp) {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ?`, k.ID)
			return domain.APIKey{}, ErrNotFound
		}
	}
	_ = json.Unmarshal([]byte(scopesRaw), &k.Scopes)
	_, _ = s.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = ? WHERE id = ?`, nowUTC(), k.ID)
	return k, nil
}

// DeleteAPIKey revokes a key and the browser alerts set up with it.
func (s *Store) DeleteAPIKey(ctx context.Context, id string) error {
	if err := s.ensurePushSchema(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE actor = (SELECT 'key:' || name FROM api_keys WHERE id = ?)`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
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
		if run, err := s.LatestSuccessfulJobRun(ctx, out[i].ID); err == nil {
			out[i].LastSuccess = &run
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
	if run, err := s.LatestSuccessfulJobRun(ctx, j.ID); err == nil {
		j.LastSuccess = &run
	}
	return j, nil
}

// JobsFingerprint changes whenever a job is added, changed or removed.
func (s *Store) JobsFingerprint(ctx context.Context) (string, error) {
	// A single future timestamp (for example after a clock correction)
	// must not hide schedule changes to every other job.
	var fingerprint string
	err := s.db.QueryRowContext(ctx, `SELECT json_group_array(json_array(id, updated_at, enabled, schedule))
		FROM (SELECT id, updated_at, enabled, schedule FROM jobs ORDER BY id)`).Scan(&fingerprint)
	return fingerprint, err
}

// UTC run times use RFC3339Nano, whose fractions vary in length. Strip
// the final Z before sorting so .1Z precedes .100000001Z. Row IDs break
// ties when two runs start on the same clock tick.
const newestRunFirst = "rtrim(r.started_at, 'Z') DESC, r.rowid DESC"

// PruneJobRuns keeps the newest keep runs and never removes an active run.
func (s *Store) PruneJobRuns(ctx context.Context, jobID string, keep int) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM job_runs WHERE job_id = ? AND status != 'running' AND id NOT IN (
		   SELECT id FROM job_runs r WHERE job_id = ? ORDER BY `+newestRunFirst+` LIMIT ?)`,
		jobID, jobID, keep)
	return err
}

// LatestSuccessfulJobRun returns the most recent retained success of the
// job itself. Restoring a file says nothing about its backup source.
func (s *Store) LatestSuccessfulJobRun(ctx context.Context, jobID string) (domain.JobRun, error) {
	var r domain.JobRun
	var fin sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT id, job_id, kind, trigger, status, summary, started_at, finished_at, duration_ms
		 FROM job_runs r WHERE job_id = ? AND status = 'ok' AND kind != ? ORDER BY `+newestRunFirst+` LIMIT 1`, jobID, domain.RunKindBackupRestore,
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

func (s *Store) UpsertJob(ctx context.Context, j domain.Job) error {
	if err := s.CheckDeclarative(ctx, DeclJob, j.ID); err != nil {
		return err
	}
	return upsertJob(ctx, s.db, j, nowUTC())
}

func upsertJob(ctx context.Context, exec sqlExecer, j domain.Job, now string) error {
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
	// Check the reference in the same statement as the insert so a concurrent
	// share deletion cannot leave an enabled backup with no source.
	res, err := exec.ExecContext(ctx,
		`INSERT INTO jobs(id, name, kind, schedule, enabled, spec_json, created_at, updated_at)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE ?3 != 'backup.restic' OR json_extract(?6, '$.shareId') IS NULL
		    OR EXISTS(SELECT 1 FROM shares WHERE id=json_extract(?6, '$.shareId'))
		 ON CONFLICT(id) DO UPDATE SET name=excluded.name, kind=excluded.kind, schedule=excluded.schedule,
		 enabled=excluded.enabled, spec_json=excluded.spec_json, updated_at=excluded.updated_at`,
		j.ID, j.Name, j.Kind, j.Schedule, enabled, spec, j.CreatedAt, now,
	)
	if err != nil {
		if strings.Contains(err.Error(), "jobs.name") {
			return fmt.Errorf("%w: a job named %q already exists", ErrConflict, j.Name)
		}
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("backup source share no longer exists")
	}
	return err
}

func (s *Store) DeleteJob(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkDeclarative(ctx, tx, DeclJob, id); err != nil {
		return err
	}
	if err := forgetJobSecrets(ctx, tx, s.box, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	for _, prefix := range jobFlags {
		if _, err := tx.ExecContext(ctx, `DELETE FROM config WHERE key = ?`, metaKeyPrefix+prefix+id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM backup_added WHERE job_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// What runs remember about their job, each a metadata flag named after the
// job's id. DeleteJob removes them all.
const (
	jobContentPrefix    = "job_content:"
	JobFlagSourceGuard  = "source-guard:"
	JobFlagPruned       = "restic-pruned:"
	JobFlagPruneChecked = "rustic-prune-ok:"
	JobFlagWatchResult  = "backup-watch:"
)

var jobFlags = []string{jobContentPrefix, JobFlagSourceGuard, JobFlagPruned, JobFlagPruneChecked, JobFlagWatchResult}

func jobContentFlag(id string) string { return jobContentPrefix + id }

// forgetJobSecrets removes the passwords and keys kept for the job id, but
// not one that another job names, nor a repository's password that is not
// also kept for the repository: its backups are still there without the job.
func forgetJobSecrets(ctx context.Context, tx *sql.Tx, box *SecretBox, id string) error {
	own := []string{"job:" + id, "job:" + id + ":secret"}
	forget := map[string]bool{own[0]: true, own[1]: true, "job:" + id + ":report": true}
	rows, err := tx.QueryContext(ctx, `SELECT id, kind, spec_json FROM jobs`)
	if err != nil {
		return err
	}
	defer rows.Close()
	repo := ""
	for rows.Next() {
		var other, kind, spec string
		if err := rows.Scan(&other, &kind, &spec); err != nil {
			return err
		}
		var names struct {
			SecretName string `json:"secretName"`
			Repo       string `json:"repo"`
		}
		// A spec that cannot be read names nothing: its job cannot run.
		_ = json.Unmarshal([]byte(spec), &names)
		if other != id {
			delete(forget, names.SecretName)
		} else if kind == "backup.restic" {
			repo = strings.TrimSpace(names.Repo)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if repo != "" {
		// The repository's copy may be another password, typed wrong for
		// another job.
		secrets := secretStore{q: tx, box: box}
		kept, keptErr := secrets.GetSecret(ctx, "restic:"+repo)
		for _, name := range own {
			if pw, err := secrets.GetSecret(ctx, name); keptErr != nil || err != nil || !bytes.Equal(pw, kept) {
				delete(forget, name)
			}
		}
	}
	for name := range forget {
		if _, err := tx.ExecContext(ctx, `DELETE FROM secrets WHERE name = ?`, name); err != nil {
			return err
		}
	}
	return nil
}

// JobWrite keeps a job, its credentials and its content timestamp atomic.
// Use the transaction's secret methods inside the callback, never the store's.
type JobWrite struct {
	secretStore
	tx *sql.Tx
}

func (s *Store) WithJobWrite(ctx context.Context, fn func(*JobWrite) error) error {
	tx, err := s.db.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&JobWrite{secretStore: secretStore{q: tx, box: s.box}, tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveJob requires the version read before preparing the edit. An empty
// UpdatedAt means create only. A change to the work itself also requires
// that no process has claimed a run since the editor checked.
func (w *JobWrite) SaveJob(ctx context.Context, j domain.Job, sameContent, requireIdle bool) error {
	tx := w.tx
	if err := checkDeclarative(ctx, tx, DeclJob, j.ID); err != nil {
		return err
	}
	var updated string
	err := tx.QueryRowContext(ctx, "SELECT updated_at FROM jobs WHERE id = ?", j.ID).Scan(&updated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if j.UpdatedAt != updated || (err == nil && j.UpdatedAt == "") {
		return fmt.Errorf("job changed or was removed, reload before retrying: %w", ErrStale)
	}
	if requireIdle {
		var busy bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM job_runs WHERE job_id = ? AND status = 'running')", j.ID).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return ErrRunInProgress
		}
	}
	since := ""
	if sameContent && updated != "" {
		since, err = jobContentSince(ctx, tx, j.ID, updated)
		if err != nil {
			return err
		}
	}
	now := nowUTC()
	if err := upsertJob(ctx, tx, j, now); err != nil {
		return err
	}
	if since != "" {
		return setMetaFlag(ctx, tx, jobContentFlag(j.ID), now+" "+since)
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM config WHERE key = ?`, metaKeyPrefix+jobContentFlag(j.ID))
	return err
}

// JobContentSince is when what job j does, and where, last changed: its
// UpdatedAt, unless the change that set UpdatedAt was saved by
// SaveJob with sameContent. Any other write of the job moves UpdatedAt past the
// recorded one, so the answer falls back to UpdatedAt: it errs towards
// treating earlier runs as out of date.
func (s *Store) JobContentSince(ctx context.Context, j domain.Job) string {
	since, err := jobContentSince(ctx, s.db, j.ID, j.UpdatedAt)
	if err != nil {
		return j.UpdatedAt
	}
	return since
}

func jobContentSince(ctx context.Context, q sqlQueryRower, id, updatedAt string) (string, error) {
	v, err := getMetaFlag(ctx, q, jobContentFlag(id))
	if err != nil {
		return "", err
	}
	at, since, ok := strings.Cut(v, " ")
	if !ok || at != updatedAt || since == "" {
		return updatedAt, nil
	}
	return since, nil
}

func (s *Store) InsertJobRun(ctx context.Context, r domain.JobRun) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO job_runs(id, job_id, kind, trigger, status, summary, log_text, started_at, finished_at, duration_ms)
		 VALUES(?, ?, ?, ?, ?, ?, '', ?, ?, ?)`,
		r.ID, r.JobID, r.Kind, r.Trigger, r.Status, r.Summary, r.StartedAt, nullableString(r.FinishedAt), r.DurationMs,
	)
	return err
}

// FinishJobRun leaves a terminal result alone if shutdown or another
// process has already marked the run interrupted.
func (s *Store) FinishJobRun(ctx context.Context, id, status, summary, logText string, durationMs int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE job_runs SET status=?, summary=?, log_text=?, finished_at=?, duration_ms=? WHERE id=? AND status='running'`,
		status, summary, logText, nowUTC(), durationMs, id,
	)
	return err
}

// LatestJobRun is the job's own latest run. A restore from a backup job is
// in its run history but is not a run of the job: it neither fails nor
// refreshes the backup.
func (s *Store) LatestJobRun(ctx context.Context, jobID string) (domain.JobRun, error) {
	var r domain.JobRun
	var fin sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT id, job_id, kind, trigger, status, summary, started_at, finished_at, duration_ms
		 FROM job_runs r WHERE job_id = ? AND kind != ? ORDER BY `+newestRunFirst+` LIMIT 1`, jobID, domain.RunKindBackupRestore,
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
			 WHERE r.job_id = ? ORDER BY `+newestRunFirst+` LIMIT ?`, jobID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT r.id, r.job_id, COALESCE(j.name,''), r.kind, r.trigger, r.status, r.summary, r.started_at, COALESCE(r.finished_at,''), r.duration_ms
			 FROM job_runs r LEFT JOIN jobs j ON j.id = r.job_id
			 ORDER BY `+newestRunFirst+` LIMIT ?`, limit)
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

// AppendAudit records what was done. The entry is kept when the request it
// belongs to is cancelled: a client that hangs up must not go unrecorded. It
// waits as long as another transaction holds the database. Callers drop the
// error, so a lost entry is logged, without its detail: that may be sensitive.
func (s *Store) AppendAudit(ctx context.Context, e domain.AuditEntry) error {
	ts := e.Timestamp
	if ts == "" {
		ts = nowUTC()
	}
	_, err := s.db.ExecContext(context.WithoutCancel(ctx),
		`INSERT INTO audit_log(timestamp, actor, role, action, target, outcome, detail) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		ts, e.Actor, e.Role, e.Action, e.Target, e.Outcome, e.Detail,
	)
	if err != nil {
		log.Printf("audit entry lost: action %q, actor %q: %q", e.Action, e.Actor, err)
	}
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
