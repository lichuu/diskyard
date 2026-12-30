package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"diskyard/internal/domain"
)

const (
	metaKeyPrefix         = "meta:"
	FlagSharesInitialized = "shares_initialized"
)

type sqlQueryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// GetMetaFlag reads a string metadata flag from the SQLite config table.
// Returns "", nil if the flag has not been set.
func (s *Store) GetMetaFlag(ctx context.Context, key string) (string, error) {
	return getMetaFlag(ctx, s.db, key)
}

func getMetaFlag(ctx context.Context, q sqlQueryRower, key string) (string, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value_json FROM config WHERE key = ?`, metaKeyPrefix+key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var decoded string
	if json.Unmarshal([]byte(raw), &decoded) == nil {
		return decoded, nil
	}
	return raw, nil
}

// SetMetaFlag stores a string metadata flag in the SQLite config table.
func (s *Store) SetMetaFlag(ctx context.Context, key, value string) error {
	return setMetaFlag(ctx, s.db, key, value)
}

func setMetaFlag(ctx context.Context, exec sqlExecer, key, value string) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx,
		`INSERT INTO config(key, value_json, revision, updated_at) VALUES(?, ?, 1, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, revision=revision+1, updated_at=excluded.updated_at`,
		metaKeyPrefix+key, string(encoded), nowUTC(),
	)
	return err
}

// IsSharesInitialized reports whether this database has already been
// initialized with shares (share creation or import, a restored configuration, or a
// verified clean startup).
func (s *Store) IsSharesInitialized(ctx context.Context) (bool, error) {
	return isSharesInitialized(ctx, s.db)
}

func isSharesInitialized(ctx context.Context, q sqlQueryRower) (bool, error) {
	val, err := getMetaFlag(ctx, q, FlagSharesInitialized)
	if err != nil {
		return false, err
	}
	if val == "1" {
		return true, nil
	}
	var shareCount int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM shares`).Scan(&shareCount); err != nil {
		return false, err
	}
	if shareCount > 0 {
		return true, nil
	}
	var seq int64
	err = q.QueryRowContext(ctx, `SELECT revision FROM config WHERE key = 'share_seq'`).Scan(&seq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return seq > 0, nil
}

// MarkSharesInitialized records that share state in this database is
// initialized and safe to reconcile against the host.
func (s *Store) MarkSharesInitialized(ctx context.Context) error {
	return markSharesInitialized(ctx, s.db)
}

func markSharesInitialized(ctx context.Context, exec sqlExecer) error {
	return setMetaFlag(ctx, exec, FlagSharesInitialized, "1")
}

// UpsertShareDirect validates and upserts a share directly into SQLite without
// requiring the privileged host agent to be running. It also marks shares_initialized = "1" in the same transaction.
func (s *Store) UpsertShareDirect(ctx context.Context, sh domain.Share) (domain.Share, error) {
	if err := sh.Validate(); err != nil {
		return domain.Share{}, err
	}
	smbRaw, err := json.Marshal(sh.SMB)
	if err != nil {
		return domain.Share{}, err
	}
	nfsRaw, err := json.Marshal(sh.NFS)
	if err != nil {
		return domain.Share{}, err
	}

	tx, err := s.db.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return domain.Share{}, err
	}
	defer tx.Rollback()

	rev, err := s.nextShareRevTx(ctx, tx)
	if err != nil {
		return domain.Share{}, err
	}
	now := nowUTC()
	sh.Revision = rev
	sh.UpdatedAt = now

	var existingID, existingName string
	err = tx.QueryRowContext(ctx, `SELECT id, name FROM shares WHERE name = ?`, sh.Name).Scan(&existingID, &existingName)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if sh.ID == "" {
			var id [8]byte
			if _, err := rand.Read(id[:]); err != nil {
				return domain.Share{}, err
			}
			sh.ID = "sh_" + hex.EncodeToString(id[:])
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO shares(id, name, path, comment, smb_json, nfs_json, revision, updated_at, no_backup)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sh.ID, sh.Name, sh.Path, sh.Comment, string(smbRaw), string(nfsRaw), sh.Revision, sh.UpdatedAt, sh.NoBackup,
		); err != nil {
			return domain.Share{}, err
		}
	case err != nil:
		return domain.Share{}, err
	default:
		sh.ID = existingID
		sh.Name = existingName
		if _, err := tx.ExecContext(ctx,
			`UPDATE shares SET path=?, comment=?, smb_json=?, nfs_json=?, revision=?, updated_at=?, no_backup=? WHERE name=?`,
			sh.Path, sh.Comment, string(smbRaw), string(nfsRaw), sh.Revision, sh.UpdatedAt, sh.NoBackup, sh.Name,
		); err != nil {
			return domain.Share{}, err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO config(key, value_json, revision, updated_at) VALUES(?, '"1"', 1, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json='"1"', revision=revision+1, updated_at=excluded.updated_at`,
		metaKeyPrefix+FlagSharesInitialized, now,
	); err != nil {
		return domain.Share{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Share{}, err
	}
	return sh, nil
}

// BackupTo writes a consistent standalone SQLite copy of the database to
// dstPath using VACUUM INTO (safe while WAL mode is active).
func (s *Store) BackupTo(ctx context.Context, dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return fmt.Errorf("create backup dir: %w", err)
	}
	_ = os.Remove(dstPath)
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, dstPath); err != nil {
		// Half a copy, as on a full disk, must not pass for a whole one.
		_ = os.Remove(dstPath)
		_ = os.Remove(dstPath + "-journal")
		return fmt.Errorf("sqlite backup: %w", err)
	}
	return os.Chmod(dstPath, 0o600)
}
