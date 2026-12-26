package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"diskyard/internal/domain"
)

// migrateSSOUsers is the startup hook for migration 011.
func (s *Store) migrateSSOUsers(ctx context.Context) error {
	var applied int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 11`).Scan(&applied); err != nil {
		return err
	}
	if applied > 0 {
		return nil
	}
	sqlBytes, err := migrationsFS.ReadFile("migrations/011_sso_users.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 011_sso_users.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(11, ?)`, nowUTC())
	return err
}

// RecordSSOSignIn notes that a person the rules let in is signing in, and
// returns ErrBlocked when an administrator blocked them. A block holds for the
// provider's subject and for the actor name, so neither a changed email nor a
// second provider account with the same email gets around it. When the actor
// name changed, what the old name still holds is revoked: nobody could find it
// under the new one.
func (s *Store) RecordSSOSignIn(ctx context.Context, issuer, subject, actor, role string) error {
	if err := s.ensurePushSchema(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var blocked int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sso_users WHERE blocked_at != '' AND (actor = ? OR (issuer = ? AND subject = ? AND subject != ''))`,
		actor, issuer, subject).Scan(&blocked); err != nil {
		return err
	}
	if blocked > 0 {
		return ErrBlocked
	}

	now := nowUTC()
	var id int64
	var oldActor string
	err = tx.QueryRowContext(ctx,
		`SELECT id, actor FROM sso_users WHERE (issuer = ? AND subject = ? AND subject != '') OR (subject = '' AND actor = ?) ORDER BY subject = '' LIMIT 1`,
		issuer, subject, actor).Scan(&id, &oldActor)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx,
			`INSERT INTO sso_users(issuer, subject, actor, role, first_sign_in, last_sign_in) VALUES(?, ?, ?, ?, ?, ?)`,
			issuer, subject, actor, role, now, now)
	case err == nil:
		_, err = tx.ExecContext(ctx,
			`UPDATE sso_users SET issuer = ?, subject = ?, actor = ?, role = ?, last_sign_in = ? WHERE id = ?`,
			issuer, subject, actor, role, now, id)
		if err == nil && oldActor != actor {
			var others int
			if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sso_users WHERE actor = ?`, oldActor).Scan(&others); err == nil && others == 0 {
				err = revokeSSOActor(ctx, tx, oldActor, nil)
			}
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// revokeSSOActor ends everything actor holds through single sign-on: sessions
// except keep, connected assistants with their tokens and unredeemed codes,
// and browsers that get alerts.
func revokeSSOActor(ctx context.Context, tx *sql.Tx, actor string, keep []byte) error {
	if keep == nil {
		keep = []byte{}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE actor = ? AND auth_method = 'oidc' AND token_hash != ?`, actor, keep); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM api_keys WHERE grant_id IN (SELECT id FROM oauth_grants WHERE actor = ?)`,
		`DELETE FROM oauth_retired_refresh WHERE grant_id IN (SELECT id FROM oauth_grants WHERE actor = ?)`,
		`DELETE FROM oauth_grants WHERE actor = ?`,
		`DELETE FROM oauth_codes WHERE actor = ?`,
		`DELETE FROM push_subscriptions WHERE actor = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, actor); err != nil {
			return err
		}
	}
	return nil
}

const ssoUserSelect = `SELECT u.id, u.actor, u.role, u.first_sign_in, u.last_sign_in, u.blocked_at,
	(SELECT COUNT(*) FROM sessions s WHERE s.actor = u.actor AND s.auth_method = 'oidc' AND s.expires_at > ?),
	(SELECT COUNT(*) FROM oauth_grants g WHERE g.actor = u.actor)
	FROM sso_users u`

func scanSSOUser(sc scanner) (domain.SSOUser, error) {
	var u domain.SSOUser
	err := sc.Scan(&u.ID, &u.Name, &u.Role, &u.FirstSignIn, &u.LastSignIn, &u.BlockedAt, &u.Sessions, &u.Apps)
	u.Blocked = u.BlockedAt != ""
	return u, err
}

// ListSSOUsers lists everyone who signed in through single sign-on, the most
// recent first.
func (s *Store) ListSSOUsers(ctx context.Context) ([]domain.SSOUser, error) {
	rows, err := s.reader(ctx).QueryContext(ctx, ssoUserSelect+` ORDER BY u.last_sign_in DESC, u.id`, nowUTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.SSOUser{}
	for rows.Next() {
		u, err := scanSSOUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetSSOUser reads one person.
func (s *Store) GetSSOUser(ctx context.Context, id int64) (domain.SSOUser, error) {
	u, err := scanSSOUser(s.db.QueryRowContext(ctx, ssoUserSelect+` WHERE u.id = ?`, nowUTC(), id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.SSOUser{}, ErrNotFound
	}
	return u, err
}

// RevokeSSOUser signs a person out everywhere except the session keep and
// disconnects their assistants and alert browsers. With block they cannot sign
// in again until UnblockSSOUser.
func (s *Store) RevokeSSOUser(ctx context.Context, id int64, block bool, keep []byte) error {
	if err := s.ensurePushSchema(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var actor string
	if err := tx.QueryRowContext(ctx, `SELECT actor FROM sso_users WHERE id = ?`, id).Scan(&actor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if block {
		if _, err := tx.ExecContext(ctx, `UPDATE sso_users SET blocked_at = ? WHERE id = ? AND blocked_at = ''`, nowUTC(), id); err != nil {
			return err
		}
	}
	if err := revokeSSOActor(ctx, tx, actor, keep); err != nil {
		return err
	}
	return tx.Commit()
}

// UnblockSSOUser lets a person sign in again, as far as the rules allow.
func (s *Store) UnblockSSOUser(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sso_users SET blocked_at = '' WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SSOActorBlocked reports whether the person behind actor is blocked.
func (s *Store) SSOActorBlocked(ctx context.Context, actor string) (bool, error) {
	var n int
	err := s.reader(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM sso_users WHERE actor = ? AND blocked_at != ''`, actor).Scan(&n)
	return n > 0, err
}
