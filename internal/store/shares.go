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
	InspectShareFolder(ctx context.Context, roots []string, path string) (domain.ShareFolder, error)
	DisconnectShareClients(ctx context.Context, shareName string) error
	ListUsers(context.Context) ([]domain.ShareUser, error)
	// InspectUnraidShares reads an Unraid config folder and maps its shares
	// and users; shares whose folder does not exist yet are unsupported.
	InspectUnraidShares(ctx context.Context, dir, root string) (domain.UnraidImport, error)
	// ImportUserHash gives a share user the password hash from an
	// smbpasswd-format file, creating the Unix account when missing. found
	// is false when the file holds no password for the user.
	ImportUserHash(ctx context.Context, file, name string, uid int) (found bool, err error)
	// CreateUnraidOwner creates the account for user 99 when no account has
	// that ID, and returns the resolved ownership.
	CreateUnraidOwner(ctx context.Context) (domain.UnraidOwnership, error)
}

// BEGIN IMMEDIATE takes the SQLite writer lock across web, CLI and MCP
// processes before reading any shares. Stage the entire change before touching
// the host. A disconnected client must not unlock the DB during an apply, and
// a host that does not answer the questions before it must not keep it locked:
// change gets a context with a time limit.
func (s *Store) changeShares(caller context.Context, host ShareHost, change func(context.Context, *sql.Tx, domain.SystemConfig, []domain.Share) error) (domain.ApplyResult, error) {
	var empty domain.ApplyResult
	tx, err := s.db.BeginTx(context.WithoutCancel(caller), nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	ctx, stop := context.WithTimeout(caller, 2*time.Minute)
	defer stop()
	cfg, err := s.getConfig(ctx, tx)
	if err != nil {
		return empty, err
	}
	mark, err := s.ensureHostSharesSafe(ctx, tx, cfg, host)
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
		if err := change(ctx, tx, cfg, before); err != nil {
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
			_, repairErr := s.ApplyShares(WithAllowHostOverwrite(context.WithoutCancel(ctx)), host)
			err = errors.Join(err, repairErr)
		}
		return empty, err
	}
	result.Warnings = append(result.Warnings, disconnectNarrowed(ctx, host, before, next)...)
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

// currentShareByID finds the share an update is for by its ID, so a share
// can be renamed; a stale revision, or an ID that is gone while the name is
// back with another ID, is ErrStale.
func currentShareByID(shares []domain.Share, sh domain.Share) (domain.Share, error) {
	if sh.ID == "" {
		if _, err := currentShare(shares, sh); err != nil {
			return domain.Share{}, err
		}
		return domain.Share{}, ErrStale
	}
	for _, cur := range shares {
		if cur.ID == sh.ID {
			if cur.Revision != sh.Revision {
				return domain.Share{}, ErrStale
			}
			return cur, nil
		}
	}
	for _, cur := range shares {
		if strings.EqualFold(cur.Name, sh.Name) {
			return domain.Share{}, ErrStale
		}
	}
	return domain.Share{}, ErrNotFound
}

// setPreviousVersionsBackend sets where Windows Previous Versions reads the
// share's snapshots from its folder, whatever a client sent: ZFS keeps them
// in .zfs/snapshot at a dataset's root, Btrfs in the subvolume's .snapshots.
// A folder that is not a dataset or subvolume of its own has none there.
func setPreviousVersionsBackend(ctx context.Context, host ShareHost, roots []string, sh *domain.Share) error {
	if !sh.SMB.PreviousVersions {
		sh.SMB.PreviousVersionsBackend = ""
		return nil
	}
	if !sh.SMB.Enabled {
		return nil
	}
	info, err := host.InspectShareFolder(ctx, roots, sh.Path)
	if err != nil {
		return err
	}
	if (info.FSType != "zfs" && info.FSType != "btrfs") || !info.OwnDataset {
		return fmt.Errorf("Windows Previous Versions needs a folder that is its own ZFS dataset or Btrfs subvolume; %s is on %s and is not one", sh.Path, info.FSType)
	}
	sh.SMB.PreviousVersionsBackend = info.FSType
	return nil
}

func (s *Store) SaveShare(ctx context.Context, host ShareHost, sh domain.Share, create bool) (domain.Share, domain.ApplyResult, error) {
	warn := sh.SMB.Enabled && sh.SMB.TimeMachine
	res, err := s.changeShares(ctx, host, func(ctx context.Context, tx *sql.Tx, cfg domain.SystemConfig, shares []domain.Share) error {
		if err := setPreviousVersionsBackend(ctx, host, cfg.ShareRoots, &sh); err != nil {
			return err
		}
		if !create {
			cur, err := currentShareByID(shares, sh)
			if err != nil {
				return err
			}
			if sh.Name == "" {
				sh.Name = cur.Name
			}
			if sh.Name != cur.Name {
				if err := s.declarativeAllowsTx(ctx, tx, cur.Name); err != nil {
					return err
				}
				if err := s.renameShareTx(ctx, tx, shares, cur, sh.Name); err != nil {
					return err
				}
			}
			warn = warn && !cur.SMB.TimeMachine
		}
		if err := s.declarativeAllowsTx(ctx, tx, sh.Name); err != nil {
			return err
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

// disconnectNarrowed closes the SMB connections to every share whose access
// was narrowed or that is gone: Samba applies share settings only when a
// client connects, so someone taken off a share would otherwise keep their
// old access until they disconnect. People who still have access reconnect
// on their own. Clients are connected to a name, so shares are matched by it.
func disconnectNarrowed(ctx context.Context, host ShareHost, before, after []domain.Share) []string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var done []string
	for _, old := range before {
		i := slices.IndexFunc(after, func(sh domain.Share) bool { return strings.EqualFold(sh.Name, old.Name) })
		if !old.SMB.Enabled || i >= 0 && !domain.SMBAccessNarrowed(old, after[i]) {
			continue
		}
		if err := host.DisconnectShareClients(ctx, old.Name); err != nil {
			done = append(done, fmt.Sprintf("Clients connected to %q keep their old access until they reconnect: disconnecting them failed: %v", old.Name, err))
			continue
		}
		done = append(done, fmt.Sprintf("Disconnected SMB clients of %q so the narrower access applies now; people who still have access reconnect on their own.", old.Name))
	}
	return done
}

// renameShareTx gives a share a new name and moves what refers to it by
// name: its jobs and its change history.
func (s *Store) renameShareTx(ctx context.Context, tx *sql.Tx, shares []domain.Share, cur domain.Share, name string) error {
	for _, other := range shares {
		if other.ID != cur.ID && strings.EqualFold(other.Name, name) {
			return ErrConflict
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE shares SET name=? WHERE id=?`, name, cur.ID); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ErrConflict
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET spec_json=json_set(spec_json,'$.shareName',?),updated_at=? WHERE json_valid(spec_json) AND lower(json_extract(spec_json,'$.shareName'))=lower(?)`, name, nowUTC(), cur.Name); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE share_history SET share_name=? WHERE share_name=?`, name, cur.Name)
	return err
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
		result, err := tx.ExecContext(ctx, `INSERT INTO shares(id,name,path,comment,smb_json,nfs_json,revision,updated_at,no_backup)
    VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(name) DO NOTHING`, sh.ID, sh.Name, sh.Path, sh.Comment, string(smb), string(nfs), sh.Revision, sh.UpdatedAt, sh.NoBackup)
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
	_, err = tx.ExecContext(ctx, `UPDATE shares SET name=?,path=?,comment=?,smb_json=?,nfs_json=?,revision=?,updated_at=?,no_backup=? WHERE id=?`,
		sh.Name, sh.Path, sh.Comment, string(smb), string(nfs), sh.Revision, sh.UpdatedAt, sh.NoBackup, sh.ID)
	return err
}

func (s *Store) DeleteShare(ctx context.Context, host ShareHost, sh domain.Share) (domain.ApplyResult, error) {
	return s.changeShares(ctx, host, func(ctx context.Context, tx *sql.Tx, _ domain.SystemConfig, shares []domain.Share) error {
		cur, err := currentShare(shares, sh)
		if err != nil {
			return err
		}
		if err := s.declarativeAllowsTx(ctx, tx, cur.Name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM shares WHERE id=?`, cur.ID); err != nil {
			return err
		}
		// Keep backup history and repository credentials available for restores.
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET enabled=0,updated_at=? WHERE kind='backup.restic' AND json_extract(spec_json,'$.shareId')=?`, nowUTC(), cur.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE kind!='backup.restic' AND lower(json_extract(spec_json, '$.shareName'))=lower(?)`, cur.Name); err != nil {
			return err
		}
		return s.recordShareHistoryTx(ctx, tx, cur, "delete", actorFromContext(ctx))
	})
}

// DeletedShare is a share that is gone but whose history is kept, so it can
// be rolled back.
type DeletedShare struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	DeletedAt string `json:"deletedAt"`
	DeletedBy string `json:"deletedBy"`
}

// ListDeletedShares returns the shares with history but no current share,
// newest deletion first.
func (s *Store) ListDeletedShares(ctx context.Context) ([]DeletedShare, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT h.share_name, h.snapshot_json, h.created_at, h.actor FROM share_history h
WHERE h.id = (SELECT max(id) FROM share_history WHERE share_name = h.share_name)
  AND NOT EXISTS (SELECT 1 FROM shares WHERE lower(shares.name) = lower(h.share_name))
ORDER BY h.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeletedShare{}
	for rows.Next() {
		var d DeletedShare
		var snap string
		if err := rows.Scan(&d.Name, &snap, &d.DeletedAt, &d.DeletedBy); err != nil {
			return nil, err
		}
		var sh domain.Share
		if json.Unmarshal([]byte(snap), &sh) == nil {
			d.Path = sh.Path
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
