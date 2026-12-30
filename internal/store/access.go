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

// Local console accounts, session revocation, and OAuth grants for connected
// assistants (007_access.sql).

var (
	// ErrLastAdmin refuses a change that would leave no local admin while
	// one is needed to administer the server.
	ErrBlocked   = errors.New("this person is blocked")
	ErrLastAdmin = errors.New("this is the last admin account")
	// ErrOAuthRefreshReused is a refresh token presented after it was
	// exchanged: the grant has been revoked.
	ErrOAuthRefreshReused = errors.New("refresh token already used; the connection was revoked")
	// ErrOAuthGrantExpired is a grant past its lifetime or idle refresh limit.
	ErrOAuthGrantExpired = errors.New("the connection has expired")
)

// legacyAdminHashSecret is where builds before 007_access kept the single
// admin password hash (auth.AdminHashSecret).
const legacyAdminHashSecret = "admin_password_hash"

// OAuthTimeLayout is the fixed-width layout of grant times.
const OAuthTimeLayout = oauthTimeLayout

// OAuthTime formats t the way grant times are stored.
func OAuthTime(t time.Time) string { return oauthTime(t) }

func (s *Store) migrateAccess(ctx context.Context) error {
	var applied int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 7`).Scan(&applied); err != nil {
		return err
	}
	if applied > 0 {
		return nil
	}
	sqlBytes, err := migrationsFS.ReadFile("migrations/007_access.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 007_access.sql: %w", err)
	}
	for _, col := range []string{"expires_at", "grant_id"} {
		has, err := s.hasColumn(ctx, "api_keys", col)
		if err != nil {
			return err
		}
		if !has {
			if _, err := s.db.ExecContext(ctx, `ALTER TABLE api_keys ADD COLUMN `+col+` TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
	}
	// The old single admin password becomes the account "admin".
	if s.box != nil {
		if hash, err := s.GetSecret(ctx, legacyAdminHashSecret); err == nil && len(hash) > 0 {
			now := nowUTC()
			if _, err := s.db.ExecContext(ctx,
				`INSERT OR IGNORE INTO accounts(name, role, password_hash, created_at, updated_at) VALUES('admin', 'admin', ?, ?, ?)`,
				string(hash), now, now); err != nil {
				return err
			}
			if err := s.DeleteSecret(ctx, legacyAdminHashSecret); err != nil {
				return err
			}
		}
	}
	// Single sign-on sessions issued before this version admitted anyone
	// at the provider, many as admin: none of them survive the upgrade.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE auth_method = 'oidc'`); err != nil {
		return err
	}
	// Assistant tokens issued before this version never expired and are
	// not tied to a grant: they are kept as plain keys, listed and revocable
	// in API keys, as before.
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(7, ?)`, nowUTC())
	return err
}

// --- Accounts ---

// AccountWithHash is an account and its password hash, for sign-in.
type AccountWithHash struct {
	domain.Account
	PasswordHash string
}

func (s *Store) ListAccounts(ctx context.Context) ([]domain.Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, role, created_at, updated_at FROM accounts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Account{}
	for rows.Next() {
		var a domain.Account
		if err := rows.Scan(&a.Name, &a.Role, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetAccount(ctx context.Context, name string) (AccountWithHash, error) {
	var a AccountWithHash
	err := s.db.QueryRowContext(ctx, `SELECT name, role, password_hash, created_at, updated_at FROM accounts WHERE name = ?`, name).
		Scan(&a.Name, &a.Role, &a.PasswordHash, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountWithHash{}, ErrNotFound
	}
	return a, err
}

// CountAdmins counts local admin accounts.
func (s *Store) CountAdmins(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE role = 'admin'`).Scan(&n)
	return n, err
}

// CreateAccount adds an account; ErrConflict if the name is taken.
func (s *Store) CreateAccount(ctx context.Context, name, role, hash string) error {
	now := nowUTC()
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO accounts(name, role, password_hash, created_at, updated_at) VALUES(?, ?, ?, ?, ?)`,
		name, role, hash, now, now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

// CreateFirstAdmin adds an admin account only while there is no admin at
// all, in one statement, so two first-run claims cannot both succeed.
func (s *Store) CreateFirstAdmin(ctx context.Context, name, hash string) error {
	now := nowUTC()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO accounts(name, role, password_hash, created_at, updated_at)
		 SELECT ?, 'admin', ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM accounts WHERE role = 'admin')`,
		name, hash, now, now)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return ErrConflict
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

// UpsertAccountPassword sets an account's password, creating it with role
// when it does not exist (the CLI's passwd for the first admin). What it held
// is revoked, except the session keep.
func (s *Store) UpsertAccountPassword(ctx context.Context, name, role, hash string, keep []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := nowUTC()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO accounts(name, role, password_hash, created_at, updated_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET password_hash = excluded.password_hash, updated_at = excluded.updated_at`,
		name, role, hash, now, now); err != nil {
		return err
	}
	if err := revokeActor(ctx, tx, name, "password", keep); err != nil {
		return err
	}
	return tx.Commit()
}

// SetAccountPassword replaces an existing account's password hash and revokes
// what it held, except the session keep.
func (s *Store) SetAccountPassword(ctx context.Context, name, hash string, keep []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE accounts SET password_hash = ?, updated_at = ? WHERE name = ?`, hash, nowUTC(), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := revokeActor(ctx, tx, name, "password", keep); err != nil {
		return err
	}
	return tx.Commit()
}

// SetAccountRole changes a role and drops assistant codes approved under the
// old one. keepAdmin refuses demoting the last admin.
func (s *Store) SetAccountRole(ctx context.Context, name, role string, keepAdmin bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := `UPDATE accounts SET role = ?, updated_at = ? WHERE name = ?`
	if keepAdmin && role != domain.RoleAdmin {
		q += ` AND (role != 'admin' OR (SELECT COUNT(*) FROM accounts WHERE role = 'admin') > 1)`
	}
	res, err := tx.ExecContext(ctx, q, role, nowUTC(), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return missingOrLastAdmin(ctx, tx, name)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_codes WHERE actor = ?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

// missingOrLastAdmin tells why a change that keeps the last admin did not
// apply to name.
func missingOrLastAdmin(ctx context.Context, tx *sql.Tx, name string) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE name = ?`, name).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return ErrLastAdmin
}

// DeleteAccount removes an account with its sessions, its assistants and the
// browsers that get alerts for it. keepAdmin refuses removing the last admin.
func (s *Store) DeleteAccount(ctx context.Context, name string, keepAdmin bool) error {
	if err := s.ensurePushSchema(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := `DELETE FROM accounts WHERE name = ?`
	if keepAdmin {
		q += ` AND (role != 'admin' OR (SELECT COUNT(*) FROM accounts WHERE role = 'admin') > 1)`
	}
	res, err := tx.ExecContext(ctx, q, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return missingOrLastAdmin(ctx, tx, name)
	}
	if err := revokeActor(ctx, tx, name, "password", nil); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE actor = ?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Session revocation ---

// revokeActor ends what actor holds: the sessions signed in with method,
// except keep, and connected assistants with their tokens and unredeemed
// codes.
func revokeActor(ctx context.Context, tx *sql.Tx, actor, method string, keep []byte) error {
	if keep == nil {
		keep = []byte{}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE actor = ? AND auth_method = ? AND token_hash != ?`, actor, method, keep); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM api_keys WHERE grant_id IN (SELECT id FROM oauth_grants WHERE actor = ?)`,
		`DELETE FROM oauth_retired_refresh WHERE grant_id IN (SELECT id FROM oauth_grants WHERE actor = ?)`,
		`DELETE FROM oauth_grants WHERE actor = ?`,
		`DELETE FROM oauth_codes WHERE actor = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, actor); err != nil {
			return err
		}
	}
	return nil
}

// DeleteSessionsByMethod removes every session signed in with method.
func (s *Store) DeleteSessionsByMethod(ctx context.Context, method string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE auth_method = ?`, method)
	return err
}

// --- OAuth grants ---

// OAuthGrant is one connected assistant: who approved it, with which
// scopes, and until when. Times use oauthTime, so they compare as text.
type OAuthGrant struct {
	ID               string   `json:"id"`
	ClientID         string   `json:"clientId"`
	ClientName       string   `json:"clientName"`
	Actor            string   `json:"approvedBy"`
	Scopes           []string `json:"scopes"`
	CreatedAt        string   `json:"createdAt"`
	ExpiresAt        string   `json:"expiresAt"`
	RefreshExpiresAt string   `json:"refreshExpiresAt"`
	LastUsedAt       string   `json:"lastUsedAt,omitempty"`
}

// CreateOAuthGrant stores a grant with the hash of its first refresh token.
func (s *Store) CreateOAuthGrant(ctx context.Context, g OAuthGrant, refreshHash string) error {
	scopes, err := json.Marshal(g.Scopes)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO oauth_grants(id, client_id, client_name, actor, scopes_json, refresh_hash, refresh_expires_at, expires_at, created_at, last_used_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.ClientID, g.ClientName, g.Actor, string(scopes), refreshHash, g.RefreshExpiresAt, g.ExpiresAt, g.CreatedAt, g.LastUsedAt)
	return err
}

const grantColumns = `id, client_id, client_name, actor, scopes_json, created_at, expires_at, refresh_expires_at, last_used_at`

func scanGrant(sc interface{ Scan(...any) error }) (OAuthGrant, error) {
	var g OAuthGrant
	var scopes string
	if err := sc.Scan(&g.ID, &g.ClientID, &g.ClientName, &g.Actor, &scopes, &g.CreatedAt, &g.ExpiresAt, &g.RefreshExpiresAt, &g.LastUsedAt); err != nil {
		return OAuthGrant{}, err
	}
	if err := json.Unmarshal([]byte(scopes), &g.Scopes); err != nil {
		return OAuthGrant{}, fmt.Errorf("oauth grant %s: damaged scopes: %w", g.ID, err)
	}
	return g, nil
}

// ListOAuthGrants lists connected assistants, newest first, dropping the
// ones that have expired.
func (s *Store) ListOAuthGrants(ctx context.Context) ([]OAuthGrant, error) {
	s.pruneExpiredGrants(ctx, oauthTime(time.Now()))
	rows, err := s.db.QueryContext(ctx, `SELECT `+grantColumns+` FROM oauth_grants ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OAuthGrant{}
	for rows.Next() {
		g, err := scanGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) pruneExpiredGrants(ctx context.Context, now string) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM oauth_grants WHERE expires_at < ? OR refresh_expires_at < ?`, now, now)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		_ = s.DeleteOAuthGrant(ctx, id)
	}
}

// DeleteOAuthGrant revokes a connected assistant: the grant, its access
// tokens and its spent refresh tokens.
func (s *Store) DeleteOAuthGrant(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM oauth_grants WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE grant_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_retired_refresh WHERE grant_id = ?`, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// EndOAuthGrant revokes a connected assistant for the reason why, and returns
// it, or what kept the connection from being revoked.
func (s *Store) EndOAuthGrant(ctx context.Context, id string, why error) error {
	if err := s.DeleteOAuthGrant(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return why
}

// RotateOAuthRefresh exchanges a refresh token (by hash) for a new one. A
// token that was already exchanged revokes the grant and returns
// ErrOAuthRefreshReused; an expired grant is removed and returns
// ErrOAuthGrantExpired; an unknown token returns ErrNotFound. On success the
// grant's existing access tokens are revoked, since a new one follows.
func (s *Store) RotateOAuthRefresh(ctx context.Context, oldHash, newHash string, refreshExpires time.Time) (OAuthGrant, error) {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return OAuthGrant{}, err
	}
	defer func() { _ = tx.Rollback() }()
	g, err := scanGrant(tx.QueryRowContext(ctx, `SELECT `+grantColumns+` FROM oauth_grants WHERE refresh_hash = ?`, oldHash))
	if errors.Is(err, sql.ErrNoRows) {
		var grantID string
		if tx.QueryRowContext(ctx, `SELECT grant_id FROM oauth_retired_refresh WHERE hash = ?`, oldHash).Scan(&grantID) == nil {
			_ = tx.Rollback()
			return OAuthGrant{}, s.EndOAuthGrant(ctx, grantID, ErrOAuthRefreshReused)
		}
		return OAuthGrant{}, ErrNotFound
	}
	if err != nil {
		return OAuthGrant{}, err
	}
	expires, _ := time.Parse(oauthTimeLayout, g.ExpiresAt)
	refreshExp, _ := time.Parse(oauthTimeLayout, g.RefreshExpiresAt)
	if !now.Before(expires) || !now.Before(refreshExp) {
		_ = tx.Rollback()
		return OAuthGrant{}, s.EndOAuthGrant(ctx, g.ID, ErrOAuthGrantExpired)
	}
	if refreshExpires.After(expires) {
		refreshExpires = expires
	}
	g.RefreshExpiresAt = oauthTime(refreshExpires)
	g.LastUsedAt = oauthTime(now)
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET refresh_hash = ?, refresh_expires_at = ?, last_used_at = ? WHERE id = ?`,
		newHash, g.RefreshExpiresAt, g.LastUsedAt, g.ID); err != nil {
		return OAuthGrant{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO oauth_retired_refresh(hash, grant_id) VALUES(?, ?)`, oldHash, g.ID); err != nil {
		return OAuthGrant{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM api_keys WHERE grant_id = ?`, g.ID); err != nil {
		return OAuthGrant{}, err
	}
	return g, tx.Commit()
}

// TouchOAuthGrant records that a grant's access token was used.
func (s *Store) TouchOAuthGrant(ctx context.Context, id string) {
	_, _ = s.db.ExecContext(ctx, `UPDATE oauth_grants SET last_used_at = ? WHERE id = ?`, oauthTime(time.Now()), id)
}
