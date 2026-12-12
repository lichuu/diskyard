package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"diskyard/internal/domain"
)

type ShareHost interface {
	ApplyShares(context.Context, domain.SystemConfig, []domain.Share) (domain.ApplyResult, error)
	InspectImportableShares(context.Context, domain.SystemConfig, []domain.Share) ([]domain.ImportableShare, error)
}

// BEGIN IMMEDIATE takes the SQLite writer lock across web, CLI and MCP
// processes before reading any shares. Stage the entire change before touching
// the host. A disconnected client must not unlock the DB during an apply.
func (s *Store) changeShares(ctx context.Context, host ShareHost, change func(*sql.Tx, domain.SystemConfig, []domain.Share) error) (domain.ApplyResult, error) {
	var empty domain.ApplyResult
	tx, err := s.db.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	cfg, err := s.getConfig(ctx, tx)
	if err != nil {
		return empty, err
	}
	mark, err := s.ensureSharesMigrationSafe(ctx, tx, cfg, host)
	if err != nil {
		return empty, err
	}
	if mark {
		if err := markSharesInitialized(ctx, tx); err != nil {
			return empty, fmt.Errorf("mark shares initialized: %w", err)
		}
	}
	before, err := listShares(ctx, tx)
	if err != nil {
		return empty, err
	}
	next := before
	if change != nil {
		if err := change(tx, cfg, before); err != nil {
			return empty, err
		}
		next, err = listShares(ctx, tx)
		if err != nil {
			return empty, err
		}
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	applyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	result, err := host.ApplyShares(applyCtx, cfg, next)
	if err != nil {
		if change != nil {
			restoreCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer stop()
			if _, restoreErr := host.ApplyShares(restoreCtx, cfg, before); restoreErr != nil {
				return empty, fmt.Errorf("%w (restoring prior shares failed: %v)", err, restoreErr)
			}
		}
		return empty, err
	}
	if err := tx.Commit(); err != nil {
		// Reacquire the writer lock and use the latest committed state.
		if change != nil {
			_, repairErr := s.ApplyShares(WithAllowUnmigratedOverwrite(context.WithoutCancel(ctx)), host)
			err = errors.Join(err, repairErr)
		}
		return empty, err
	}
	return result, nil
}

func (s *Store) ApplyShares(ctx context.Context, host ShareHost) (domain.ApplyResult, error) {
	return s.changeShares(ctx, host, nil)
}

func currentShare(shares []domain.Share, sh domain.Share) (domain.Share, error) {
	for _, cur := range shares {
		if strings.EqualFold(cur.Name, sh.Name) {
			if sh.ID == "" || sh.ID != cur.ID || sh.Revision != cur.Revision {
				return domain.Share{}, ErrStale
			}
			return cur, nil
		}
	}
	return domain.Share{}, ErrNotFound
}

func (s *Store) SaveShare(ctx context.Context, host ShareHost, sh domain.Share, create bool) (domain.Share, domain.ApplyResult, error) {
	warn := sh.SMB.Enabled && sh.SMB.TimeMachine
	res, err := s.changeShares(ctx, host, func(tx *sql.Tx, _ domain.SystemConfig, shares []domain.Share) error {
		if !create {
			cur, err := currentShare(shares, sh)
			if err != nil {
				return err
			}
			sh.Name = cur.Name
			warn = warn && !cur.SMB.TimeMachine
		}
		if err := s.writeShare(ctx, tx, &sh, create); err != nil {
			return err
		}
		action := "update"
		if create {
			action = "create"
		}
		return s.recordShareHistoryTx(ctx, tx, sh, action, actorFromContext(ctx))
	})
	if err != nil {
		return domain.Share{}, res, err
	}
	if warn {
		res.Warnings = append(res.Warnings, "Time Machine enabled: restart smbd/avahi-daemon so Macs discover this share.")
	}
	return sh, res, nil
}

func (s *Store) writeShare(ctx context.Context, tx *sql.Tx, sh *domain.Share, create bool) error {
	if err := sh.Validate(); err != nil {
		return err
	}
	smb, err := json.Marshal(sh.SMB)
	if err != nil {
		return err
	}
	nfs, err := json.Marshal(sh.NFS)
	if err != nil {
		return err
	}
	sh.Revision, err = s.nextShareRevTx(ctx, tx)
	if err != nil {
		return err
	}
	sh.UpdatedAt = nowUTC()
	if create {
		var id [8]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		sh.ID = "sh_" + hex.EncodeToString(id[:])
		result, err := tx.ExecContext(ctx, `INSERT INTO shares(id,name,path,comment,smb_json,nfs_json,revision,updated_at)
    VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(name) DO NOTHING`, sh.ID, sh.Name, sh.Path, sh.Comment, string(smb), string(nfs), sh.Revision, sh.UpdatedAt)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrConflict
		}
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE shares SET path=?,comment=?,smb_json=?,nfs_json=?,revision=?,updated_at=? WHERE name=?`,
		sh.Path, sh.Comment, string(smb), string(nfs), sh.Revision, sh.UpdatedAt, sh.Name)
	return err
}

func (s *Store) DeleteShare(ctx context.Context, host ShareHost, sh domain.Share) (domain.ApplyResult, error) {
	return s.changeShares(ctx, host, func(tx *sql.Tx, _ domain.SystemConfig, shares []domain.Share) error {
		cur, err := currentShare(shares, sh)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM shares WHERE name=?`, sh.Name); err != nil {
			return err
		}
		// Keep backup history and repository credentials available for restores.
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET enabled=0,updated_at=? WHERE kind='backup.restic' AND json_extract(spec_json,'$.shareId')=?`, nowUTC(), sh.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE kind!='backup.restic' AND lower(json_extract(spec_json, '$.shareName'))=lower(?)`, sh.Name); err != nil {
			return err
		}
		return s.recordShareHistoryTx(ctx, tx, cur, "delete", actorFromContext(ctx))
	})
}

func (s *Store) ImportShares(ctx context.Context, host ShareHost, names []string) ([]string, error) {
	var imported []string
	_, err := s.changeShares(ctx, host, func(tx *sql.Tx, cfg domain.SystemConfig, shares []domain.Share) error {
		avail, err := host.InspectImportableShares(ctx, cfg, shares)
		if err != nil {
			return err
		}
		for _, imp := range avail {
			if len(names) > 0 && !slices.Contains(names, imp.Share.Name) {
				continue
			}
			if err := s.writeShare(ctx, tx, &imp.Share, true); err != nil {
				return err
			}
			if err := s.recordShareHistoryTx(ctx, tx, imp.Share, "import", actorFromContext(ctx)); err != nil {
				return err
			}
			imported = append(imported, imp.Share.Name)
		}
		if len(imported) == 0 {
			return errors.New("no valid shares matched for import")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return imported, nil
}
