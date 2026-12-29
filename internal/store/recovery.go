package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"diskyard/internal/domain"
)

const ConfigBundleVersion = 1

// maxShareHistoryPerShare bounds share_history growth; older revisions are pruned.
const maxShareHistoryPerShare = 200

type actorCtxKey struct{}

// WithActor attaches the acting username/principal to ctx so automatic share
// history recording in SaveShare/DeleteShare/ImportShares attributes changes.
func WithActor(ctx context.Context, actor string) context.Context {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return ctx
	}
	return context.WithValue(ctx, actorCtxKey{}, actor)
}

func actorFromContext(ctx context.Context) string {
	if a, ok := ctx.Value(actorCtxKey{}).(string); ok && a != "" {
		return a
	}
	return "system"
}

// ShareHistoryEntry records one immutable version of a share configuration.
type ShareHistoryEntry struct {
	ID        int64        `json:"id"`
	ShareName string       `json:"shareName"`
	Revision  int64        `json:"revision"`
	Action    string       `json:"action"` // create | update | delete | rollback | import
	Actor     string       `json:"actor"`
	Snapshot  domain.Share `json:"snapshot"`
	CreatedAt string       `json:"createdAt"`
}

// ConfigBundle is a portable JSON backup of Diskyard configuration excluding
// secret ciphertexts/plaintexts. RedactedSecrets lists which secret keys exist
// so operators know which credentials must be re-entered on a fresh host.
type ConfigBundle struct {
	Version     int                 `json:"version"`
	ExportedAt  string              `json:"exportedAt"`
	Config      domain.SystemConfig `json:"config"`
	Shares      []domain.Share      `json:"shares"`
	Jobs        []domain.Job        `json:"jobs"`
	AlertRoutes []domain.AlertRoute `json:"alertRoutes"`
	// AlertSettings is absent from bundles made before it existed; the
	// current settings are then kept.
	AlertSettings *domain.AlertSettings `json:"alertSettings,omitempty"`
	RemoteMounts  []domain.RemoteMount  `json:"remoteMounts"`
	UserLinks     map[string]string     `json:"userLinks"`
	// Placement rules and budgets are absent from bundles made before they
	// existed; importing such a bundle simply leaves no placement config.
	// Imported rules always arrive in state draft ("Restored rules start
	// disabled"), whatever state the bundle recorded.
	PlacementRules   []PlacementRuleRecord `json:"placementRules,omitempty"`
	PlacementBudgets []PlacementBudget     `json:"placementBudgets,omitempty"`
	RedactedSecrets  []string              `json:"redactedSecrets"`
}

// ImportBundleSummary reports the counts restored by ImportConfigBundle.
type ImportBundleSummary struct {
	Shares           int      `json:"shares"`
	Jobs             int      `json:"jobs"`
	AlertRoutes      int      `json:"alertRoutes"`
	RemoteMounts     int      `json:"remoteMounts"`
	UserLinks        int      `json:"userLinks"`
	PlacementRules   int      `json:"placementRules"`
	PlacementBudgets int      `json:"placementBudgets"`
	RedactedSecrets  []string `json:"redactedSecrets,omitempty"`
	Warnings         []string `json:"-"`
}

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// migrateV4 idempotently applies 004_share_history.sql; called from migrate.
func (s *Store) migrateV4(ctx context.Context) error {
	var applied int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 4`).Scan(&applied); err == nil && applied > 0 {
		return nil
	}
	sqlBytes, err := migrationsFS.ReadFile("migrations/004_share_history.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 004_share_history.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(4, ?)`,
		nowUTC(),
	)
	return err
}

// RecordShareHistory persists a share revision snapshot to share_history.
func (s *Store) RecordShareHistory(ctx context.Context, share domain.Share, action, actor string) error {
	return s.recordShareHistoryTx(ctx, s.db, share, action, actor)
}

func (s *Store) recordShareHistoryTx(ctx context.Context, exec sqlExecer, share domain.Share, action, actor string) error {
	if strings.TrimSpace(share.Name) == "" {
		return errors.New("share history requires share name")
	}
	action = strings.TrimSpace(action)
	if action == "" {
		action = "update"
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "system"
	}
	snapBytes, err := json.Marshal(share)
	if err != nil {
		return fmt.Errorf("marshal share history snapshot: %w", err)
	}
	_, err = exec.ExecContext(ctx,
		`INSERT INTO share_history(share_name, revision, action, actor, snapshot_json, created_at)
		 VALUES(?, ?, ?, ?, ?, ?)`,
		share.Name, share.Revision, action, actor, string(snapBytes), nowUTC(),
	)
	if err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx,
		`DELETE FROM share_history WHERE share_name = ? AND id NOT IN (
		   SELECT id FROM share_history WHERE share_name = ? ORDER BY id DESC LIMIT ?)`,
		share.Name, share.Name, maxShareHistoryPerShare,
	)
	return err
}

// ListShareHistory returns recent share history entries for shareName, newest first.
func (s *Store) ListShareHistory(ctx context.Context, shareName string, limit int) ([]ShareHistoryEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > maxShareHistoryPerShare {
		limit = maxShareHistoryPerShare
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, share_name, revision, action, actor, snapshot_json, created_at
		 FROM share_history WHERE share_name = ? ORDER BY id DESC LIMIT ?`,
		shareName, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ShareHistoryEntry, 0)
	for rows.Next() {
		var e ShareHistoryEntry
		var snapRaw string
		if err := rows.Scan(&e.ID, &e.ShareName, &e.Revision, &e.Action, &e.Actor, &snapRaw, &e.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(snapRaw), &e.Snapshot); err != nil {
			return nil, fmt.Errorf("decode share history %d: %w", e.ID, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetShareHistoryEntry fetches a single share history record by ID.
func (s *Store) GetShareHistoryEntry(ctx context.Context, id int64) (ShareHistoryEntry, error) {
	var e ShareHistoryEntry
	var snapRaw string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, share_name, revision, action, actor, snapshot_json, created_at
		 FROM share_history WHERE id = ?`, id,
	).Scan(&e.ID, &e.ShareName, &e.Revision, &e.Action, &e.Actor, &snapRaw, &e.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ShareHistoryEntry{}, ErrNotFound
	}
	if err != nil {
		return ShareHistoryEntry{}, err
	}
	if err := json.Unmarshal([]byte(snapRaw), &e.Snapshot); err != nil {
		return ShareHistoryEntry{}, fmt.Errorf("decode share history %d: %w", e.ID, err)
	}
	return e, nil
}

// RollbackShare restores a share to the definition stored in historyID, applies
// the updated share set to host, and records a "rollback" entry in share_history.
func (s *Store) RollbackShare(ctx context.Context, host ShareHost, shareName string, historyID int64, actor string) (domain.Share, domain.ApplyResult, error) {
	entry, err := s.GetShareHistoryEntry(ctx, historyID)
	if err != nil {
		return domain.Share{}, domain.ApplyResult{}, err
	}
	if !strings.EqualFold(entry.ShareName, shareName) {
		return domain.Share{}, domain.ApplyResult{}, ErrNotFound
	}
	var restored domain.Share
	res, err := s.changeShares(ctx, host, func(ctx context.Context, tx *sql.Tx, _ domain.SystemConfig, shares []domain.Share) error {
		target := entry.Snapshot
		create := true
		for _, cur := range shares {
			if strings.EqualFold(cur.Name, entry.ShareName) {
				target.Name = cur.Name
				target.ID = cur.ID
				create = false
				break
			}
		}
		if create {
			target.Name = entry.ShareName
		}
		if err := s.declarativeAllowsTx(ctx, tx, target.Name); err != nil {
			return err
		}
		if err := s.writeShare(ctx, tx, &target, create); err != nil {
			return err
		}
		if err := s.recordShareHistoryTx(ctx, tx, target, "rollback", actor); err != nil {
			return err
		}
		restored = target
		return nil
	})
	if err != nil {
		return domain.Share{}, res, err
	}
	return restored, res, nil
}

// ExportConfigBundle builds a portable JSON backup of system config, shares,
// jobs, alert routes, remote mounts, and user links without exposing raw secrets.
func (s *Store) ExportConfigBundle(ctx context.Context) (ConfigBundle, error) {
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}
	shares, err := s.ListShares(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}
	jobs, err := s.ListJobs(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}
	for i := range jobs {
		jobs[i].LastRun, jobs[i].LastSuccess = nil, nil
	}
	routes, err := s.ListAlertRoutes(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}
	secretNames := make([]string, 0)
	for i := range routes {
		routes[i] = routes[i].ForBackup()
		for _, field := range routes[i].SecretFields {
			secretNames = append(secretNames, "alert_route:"+routes[i].ID+":"+field)
		}
		// Delivery status belongs to this host, not to the configuration.
		routes[i].LastOKAt, routes[i].LastError, routes[i].LastErrorAt, routes[i].Queued = "", "", "", 0
	}
	alertSettings, err := s.GetAlertSettings(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}
	mounts, err := s.ListRemoteMounts(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}
	for i := range mounts {
		mounts[i].Mounted = false
		mounts[i].Status = ""
	}
	links, err := s.ListUserLinks(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}
	if links == nil {
		links = map[string]string{}
	}

	placementRules, err := s.ListPlacementRules(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}
	placementBudgets, err := s.ListPlacementBudgets(ctx)
	if err != nil {
		return ConfigBundle{}, err
	}

	rows, err := s.db.QueryContext(ctx, `SELECT name FROM secrets ORDER BY name`)
	if err != nil {
		return ConfigBundle{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return ConfigBundle{}, err
		}
		secretNames = append(secretNames, name)
	}
	if err := rows.Err(); err != nil {
		return ConfigBundle{}, err
	}
	sort.Strings(secretNames)

	return ConfigBundle{
		Version:          ConfigBundleVersion,
		ExportedAt:       nowUTC(),
		Config:           cfg,
		Shares:           shares,
		Jobs:             jobs,
		AlertRoutes:      routes,
		AlertSettings:    &alertSettings,
		RemoteMounts:     mounts,
		UserLinks:        links,
		PlacementRules:   placementRules,
		PlacementBudgets: placementBudgets,
		RedactedSecrets:  secretNames,
	}, nil
}

// ValidateConfigBundle checks structural and domain validity before importing.
func ValidateConfigBundle(bundle ConfigBundle) error {
	if bundle.Version != ConfigBundleVersion {
		return fmt.Errorf("unsupported config bundle version %d (want %d)", bundle.Version, ConfigBundleVersion)
	}
	if len(bundle.Config.ShareRoots) == 0 {
		return errors.New("config bundle shareRoots cannot be empty")
	}
	for _, r := range bundle.Config.ShareRoots {
		if err := domain.ValidateAbsPath(r); err != nil {
			return fmt.Errorf("invalid shareRoot %q: %w", r, err)
		}
	}
	shares := slices.Clone(bundle.Shares)
	if err := domain.ValidateShares(shares); err != nil {
		return err
	}
	shareIDs := make(map[string]bool, len(shares))
	for _, sh := range shares {
		if !pathInsideRoots(bundle.Config.ShareRoots, sh.Path) {
			return fmt.Errorf("share %q path %q is outside the bundle's shareRoots", sh.Name, sh.Path)
		}
		if strings.TrimSpace(sh.ID) != "" {
			if shareIDs[sh.ID] {
				return fmt.Errorf("duplicate share id %q in bundle", sh.ID)
			}
			shareIDs[sh.ID] = true
		}
	}
	jobIDs := make(map[string]bool, len(bundle.Jobs))
	jobNames := make(map[string]bool, len(bundle.Jobs))
	for _, j := range bundle.Jobs {
		if strings.TrimSpace(j.Name) == "" {
			return errors.New("job name required in bundle")
		}
		if strings.TrimSpace(j.Kind) == "" {
			return fmt.Errorf("job %q missing kind", j.Name)
		}
		if !domain.ShareNameRe.MatchString(j.ID) && strings.TrimSpace(j.ID) != "" {
			return fmt.Errorf("job %q has invalid id %q", j.Name, j.ID)
		}
		if len(j.Spec) > 0 && !json.Valid(j.Spec) {
			return fmt.Errorf("job %q has invalid JSON spec", j.Name)
		}
		if strings.TrimSpace(j.ID) != "" {
			if jobIDs[j.ID] {
				return fmt.Errorf("duplicate job id %q in bundle", j.ID)
			}
			jobIDs[j.ID] = true
		}
		// Deleting a share intentionally keeps its paused backups for restores.
		if j.Enabled && j.Kind == "backup.restic" && len(j.Spec) > 0 {
			var source struct {
				ShareID string `json:"shareId"`
			}
			if err := json.Unmarshal(j.Spec, &source); err != nil {
				return fmt.Errorf("job %q: %w", j.Name, err)
			}
			if source.ShareID != "" && !shareIDs[source.ShareID] {
				return fmt.Errorf("job %q references missing share %q", j.Name, source.ShareID)
			}
		}
		key := strings.ToLower(strings.TrimSpace(j.Name))
		if jobNames[key] {
			return fmt.Errorf("duplicate job %q in bundle", j.Name)
		}
		jobNames[key] = true
	}
	routeNames := make(map[string]bool, len(bundle.AlertRoutes))
	for i := range bundle.AlertRoutes {
		r := bundle.AlertRoutes[i]
		if err := r.ValidateForRestore(); err != nil {
			return fmt.Errorf("alert route %q: %w", r.Name, err)
		}
		key := strings.ToLower(strings.TrimSpace(r.Name))
		if routeNames[key] {
			return fmt.Errorf("duplicate alert route %q in bundle", r.Name)
		}
		routeNames[key] = true
	}
	if bundle.AlertSettings != nil {
		if err := bundle.AlertSettings.Validate(); err != nil {
			return fmt.Errorf("alert settings: %w", err)
		}
	}
	mountNames := make(map[string]bool, len(bundle.RemoteMounts))
	mountPaths := make(map[string]bool, len(bundle.RemoteMounts))
	for i := range bundle.RemoteMounts {
		m := bundle.RemoteMounts[i]
		if err := m.Validate(); err != nil {
			return fmt.Errorf("remote mount %q: %w", m.Name, err)
		}
		nameKey := strings.ToLower(strings.TrimSpace(m.Name))
		if mountNames[nameKey] {
			return fmt.Errorf("duplicate remote mount %q in bundle", m.Name)
		}
		mountNames[nameKey] = true
		if mountPaths[m.Mountpoint] {
			return fmt.Errorf("duplicate remote mountpoint %q in bundle", m.Mountpoint)
		}
		mountPaths[m.Mountpoint] = true
	}
	seenEmails := make(map[string]bool, len(bundle.UserLinks))
	for user, email := range bundle.UserLinks {
		if !domain.UserNameRe.MatchString(user) {
			return fmt.Errorf("invalid linked share user %q", user)
		}
		trimmedEmail := strings.TrimSpace(email)
		if trimmedEmail == "" {
			return fmt.Errorf("empty email for linked user %q", user)
		}
		emailKey := strings.ToLower(trimmedEmail)
		if seenEmails[emailKey] {
			return fmt.Errorf("duplicate linked email %q in bundle", trimmedEmail)
		}
		seenEmails[emailKey] = true
	}
	var bundleRulePaths []string
	seenRuleIDs := make(map[string]bool, len(bundle.PlacementRules))
	for _, r := range bundle.PlacementRules {
		if err := r.Rule.Validate(); err != nil {
			return fmt.Errorf("placement rule %q: %w", r.Rule.ClientPath, err)
		}
		if r.ID != "" {
			if seenRuleIDs[r.ID] {
				return fmt.Errorf("duplicate placement rule id %q in bundle", r.ID)
			}
			seenRuleIDs[r.ID] = true
		}
		for _, prev := range bundleRulePaths {
			if placementPathClash(prev, r.Rule.ClientPath) {
				return fmt.Errorf("placement rule paths %s and %s overlap", prev, r.Rule.ClientPath)
			}
		}
		bundleRulePaths = append(bundleRulePaths, r.Rule.ClientPath)
	}
	seenPools := make(map[string]bool, len(bundle.PlacementBudgets))
	for _, b := range bundle.PlacementBudgets {
		if err := validatePlacementBudget(b); err != nil {
			return fmt.Errorf("placement budget %q: %w", b.PoolID, err)
		}
		if seenPools[b.PoolID] {
			return fmt.Errorf("duplicate placement budget %q in bundle", b.PoolID)
		}
		seenPools[b.PoolID] = true
	}
	return nil
}

func restoreRouteSecrets(r *domain.AlertRoute, stored domain.AlertRoute) error {
	if len(r.SecretFields) > 0 && r.Endpoint == "" {
		// Never write credentials back into the caller's portable bundle.
		r.Config = maps.Clone(r.Config)
		r.KeepSecrets(stored)
	}
	// A secondary or custom URL can receive the same token as the main endpoint.
	if stored.HasSecret && (r.Kind != stored.Kind || r.Endpoint != stored.Endpoint ||
		r.Config["apiUrl"] != stored.Config["apiUrl"] || r.Config["failEndpoint"] != stored.Config["failEndpoint"]) {
		return errors.New("cannot reuse a stored alert token for a different destination")
	}
	if r.HasSecret && !stored.HasSecret {
		r.Enabled = false
	}
	for _, field := range r.SecretFields {
		if field == "endpoint" && r.Endpoint == "" || field != "endpoint" && strings.TrimSpace(r.Config[field]) == "" {
			r.Enabled = false
		}
	}
	return r.ValidateForRestore()
}

// ImportConfigBundle validates and restores config, shares, jobs, alert routes,
// remote mounts, and user links inside a single SQLite transaction, applying the
// restored shares to host before committing. If the host rejects the shares the
// prior host state is restored and nothing is committed.
//
// Host-local settings (generated Samba/NFS file paths and declarative mode) are
// kept from the running system: a bundle must never redirect where root writes
// configuration files.
func (s *Store) ImportConfigBundle(ctx context.Context, host ShareHost, bundle ConfigBundle, actor string) (ImportBundleSummary, error) {
	if host == nil {
		return ImportBundleSummary{}, errors.New("config import requires a share host")
	}
	if err := ValidateConfigBundle(bundle); err != nil {
		return ImportBundleSummary{}, err
	}
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}

	tx, err := s.db.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return ImportBundleSummary{}, err
	}
	defer tx.Rollback()

	curCfg, err := s.getConfig(ctx, tx)
	if err != nil {
		return ImportBundleSummary{}, err
	}
	mark, err := s.ensureHostSharesSafe(ctx, tx, curCfg, host)
	if err != nil {
		return ImportBundleSummary{}, err
	}
	if mark {
		if err := markSharesInitialized(ctx, tx); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("mark shares initialized: %w", err)
		}
	}
	cfg := bundle.Config
	cfg.SambaMain = curCfg.SambaMain
	cfg.SambaInclude = curCfg.SambaInclude
	cfg.NFSExports = curCfg.NFSExports
	cfg.Declarative = curCfg.Declarative
	if cfg.OIDC != nil {
		oidc := *cfg.OIDC
		oidc.HasSecret = false
		cfg.OIDC = &oidc
	}
	cfgRaw, err := json.Marshal(cfg)
	if err != nil {
		return ImportBundleSummary{}, err
	}

	before, err := listShares(ctx, tx)
	if err != nil {
		return ImportBundleSummary{}, err
	}

	now := nowUTC()

	// 1. System config
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO config(key, value_json, revision, updated_at) VALUES('system', ?, 1, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, revision=revision+1, updated_at=excluded.updated_at`,
		string(cfgRaw), now,
	); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("import config: %w", err)
	}

	// 2. Shares (atomic replace + monotonic revisions + history entries)
	if _, err := tx.ExecContext(ctx, `DELETE FROM shares`); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("clear shares: %w", err)
	}
	for _, sh := range bundle.Shares {
		smbRaw, err := json.Marshal(sh.SMB)
		if err != nil {
			return ImportBundleSummary{}, err
		}
		nfsRaw, err := json.Marshal(sh.NFS)
		if err != nil {
			return ImportBundleSummary{}, err
		}
		if strings.TrimSpace(sh.ID) == "" {
			sh.ID = "sh_" + randHex8()
		}
		rev, err := s.nextShareRevTx(ctx, tx)
		if err != nil {
			return ImportBundleSummary{}, err
		}
		sh.Revision = rev
		sh.UpdatedAt = now
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO shares(id, name, path, comment, smb_json, nfs_json, revision, updated_at, no_backup)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sh.ID, sh.Name, sh.Path, sh.Comment, string(smbRaw), string(nfsRaw), sh.Revision, sh.UpdatedAt, sh.NoBackup,
		); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("import share %q: %w", sh.Name, err)
		}
		if err := s.recordShareHistoryTx(ctx, tx, sh, "import", actor); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("record history for share %q: %w", sh.Name, err)
		}
	}

	// 3. Jobs (preserve job_runs for surviving IDs; remove jobs absent from bundle)
	keepJobIDs := make(map[string]bool, len(bundle.Jobs))
	existingRows, err := tx.QueryContext(ctx, `SELECT id FROM jobs`)
	if err != nil {
		return ImportBundleSummary{}, fmt.Errorf("list existing jobs: %w", err)
	}
	var existingJobIDs []string
	for existingRows.Next() {
		var id string
		if err := existingRows.Scan(&id); err != nil {
			existingRows.Close()
			return ImportBundleSummary{}, err
		}
		existingJobIDs = append(existingJobIDs, id)
	}
	existingRows.Close()
	if err := existingRows.Err(); err != nil {
		return ImportBundleSummary{}, err
	}

	// Pre-assign IDs, remove obsolete jobs, and park surviving names so renames
	// that swap names between jobs cannot trip UNIQUE(name).
	preparedJobs := make([]domain.Job, len(bundle.Jobs))
	for i, j := range bundle.Jobs {
		if strings.TrimSpace(j.ID) == "" {
			j.ID = randHex8()
		}
		if j.CreatedAt == "" {
			j.CreatedAt = now
		}
		if len(j.Spec) == 0 {
			j.Spec = json.RawMessage("{}")
		}
		keepJobIDs[j.ID] = true
		preparedJobs[i] = j
	}
	for _, oldID := range existingJobIDs {
		if !keepJobIDs[oldID] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, oldID); err != nil {
				return ImportBundleSummary{}, fmt.Errorf("prune job %q: %w", oldID, err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET name = '__diskyard_import__:' || id`); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("stage job names: %w", err)
	}
	for _, j := range preparedJobs {
		enabled := 0
		if j.Enabled {
			enabled = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO jobs(id, name, kind, schedule, enabled, spec_json, created_at, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET name=excluded.name, kind=excluded.kind, schedule=excluded.schedule,
			 enabled=excluded.enabled, spec_json=excluded.spec_json, updated_at=excluded.updated_at`,
			j.ID, j.Name, j.Kind, j.Schedule, enabled, string(j.Spec), j.CreatedAt, now,
		); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("import job %q: %w", j.Name, err)
		}
	}

	// 4. Resolve any redactions against the current routes before replacing them.
	previous, err := listAlertRoutes(ctx, tx)
	if err != nil {
		return ImportBundleSummary{}, err
	}
	oldRoutes := make(map[string]domain.AlertRoute, len(previous))
	for _, r := range previous {
		oldRoutes[r.ID] = r
	}
	routes := slices.Clone(bundle.AlertRoutes)
	for i := range routes {
		r := &routes[i]
		old, found := oldRoutes[r.ID]
		if !found {
			// An orphaned token has no known recipient. Do not attach it to a new route.
			secrets := secretStore{q: tx}
			if old.HasSecret, err = secrets.HasSecret(ctx, "alert_route:"+r.ID); err != nil {
				return ImportBundleSummary{}, err
			}
		}
		if err := restoreRouteSecrets(r, old); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("restore alert route %q: %w", r.Name, err)
		}
		if r.Enabled && old.Enabled && r.Kind != "heartbeat" && sameAlertDestination(old, *r) {
			delete(oldRoutes, r.ID)
		}
	}
	// Drop pending messages only for old destinations that are no longer
	// active at the same address. Browser push has its own independent queue.
	for id := range oldRoutes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM alert_outbox WHERE route_id = ?`, id); err != nil {
			return ImportBundleSummary{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM alert_routes`); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("clear alert routes: %w", err)
	}
	for _, r := range routes {
		if strings.TrimSpace(r.ID) == "" {
			r.ID = randHex8()
		}
		if r.MinLevel == "" {
			r.MinLevel = "warning"
		}
		enabled := 0
		if r.Enabled {
			enabled = 1
		}
		routeCfgRaw, _ := json.Marshal(r.Config)
		if string(routeCfgRaw) == "null" || len(routeCfgRaw) == 0 {
			routeCfgRaw = []byte("{}")
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO alert_routes(id, name, kind, enabled, endpoint, min_level, config_json, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Name, r.Kind, enabled, r.Endpoint, r.MinLevel, string(routeCfgRaw), now,
		); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("import alert route %q: %w", r.Name, err)
		}
	}

	if bundle.AlertSettings != nil {
		if err := saveAlertSettings(ctx, tx, *bundle.AlertSettings); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("import alert settings: %w", err)
		}
	}

	// 5. Remote mounts
	if _, err := tx.ExecContext(ctx, `DELETE FROM remote_mounts`); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("clear remote mounts: %w", err)
	}
	for _, m := range bundle.RemoteMounts {
		if strings.TrimSpace(m.ID) == "" {
			m.ID = randHex8()
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO remote_mounts(id, name, protocol, source, mountpoint, username, options, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			m.ID, m.Name, m.Protocol, m.Source, m.Mountpoint, m.Username, m.Options, now,
		); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("import remote mount %q: %w", m.Name, err)
		}
	}

	// 6. User links
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_links`); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("clear user links: %w", err)
	}
	for user, email := range bundle.UserLinks {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO user_links(share_user, email, created_at) VALUES(?, ?, ?)`,
			user, strings.TrimSpace(email), now,
		); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("import user link %q: %w", user, err)
		}
	}

	// 7. Placement rules and budgets. Restored rules start disabled: every
	// imported rule lands in state draft whatever the bundle recorded, and
	// activation stays a separate explicit step.
	// A rule that is not a draft has a live view over its folder: replacing
	// its record would leave that view with nothing describing it.
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM placement_rules WHERE state != ?`, PlacementStateDraft).Scan(&live); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("read placement rules: %w", err)
	}
	if live > 0 {
		return ImportBundleSummary{}, fmt.Errorf("%d folder placement rule(s) are in use here: detach them before importing a configuration", live)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM placement_rules`); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("clear placement rules: %w", err)
	}
	for _, r := range bundle.PlacementRules {
		if strings.TrimSpace(r.ID) == "" {
			r.ID = "pl_" + randHex8()
		}
		if r.Revision < 1 {
			r.Revision = 1
		}
		policyRaw, err := json.Marshal(r.Rule)
		if err != nil {
			return ImportBundleSummary{}, fmt.Errorf("marshal placement rule %q: %w", r.Rule.ClientPath, err)
		}
		createdAt := r.CreatedAt
		if createdAt == "" {
			createdAt = now
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO placement_rules(id, client_path, revision, policy_json, state, created_at, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Rule.ClientPath, r.Revision, string(policyRaw), PlacementStateDraft, createdAt, now,
		); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("import placement rule %q: %w", r.Rule.ClientPath, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM placement_budgets`); err != nil {
		return ImportBundleSummary{}, fmt.Errorf("clear placement budgets: %w", err)
	}
	for _, b := range bundle.PlacementBudgets {
		if b.Revision < 1 {
			b.Revision = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO placement_budgets(pool_id, revision, reserve_bytes, recovery_target_bytes, created_at, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			b.PoolID, b.Revision, b.ReserveBytes, b.RecoveryTargetBytes, now, now,
		); err != nil {
			return ImportBundleSummary{}, fmt.Errorf("import placement budget %q: %w", b.PoolID, err)
		}
	}

	if err := ctx.Err(); err != nil {
		return ImportBundleSummary{}, err
	}
	next, err := listShares(ctx, tx)
	if err != nil {
		return ImportBundleSummary{}, err
	}
	applyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if _, err := host.ApplyShares(applyCtx, cfg, next); err != nil {
		restoreCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer stop()
		if _, restoreErr := host.ApplyShares(restoreCtx, curCfg, before); restoreErr != nil {
			return ImportBundleSummary{}, fmt.Errorf("apply imported shares: %w (restoring prior shares failed: %v)", err, restoreErr)
		}
		return ImportBundleSummary{}, fmt.Errorf("apply imported shares: %w", err)
	}

	if err := tx.Commit(); err != nil {
		_, repairErr := s.ApplyShares(WithAllowHostOverwrite(context.WithoutCancel(ctx)), host)
		return ImportBundleSummary{}, errors.Join(err, repairErr)
	}

	return ImportBundleSummary{
		Shares:           len(bundle.Shares),
		Jobs:             len(bundle.Jobs),
		AlertRoutes:      len(bundle.AlertRoutes),
		RemoteMounts:     len(bundle.RemoteMounts),
		UserLinks:        len(bundle.UserLinks),
		PlacementRules:   len(bundle.PlacementRules),
		PlacementBudgets: len(bundle.PlacementBudgets),
		RedactedSecrets:  bundle.RedactedSecrets,
		Warnings:         disconnectNarrowed(ctx, host, before, next),
	}, nil
}

// HasConfigBackup reports whether a Diskyard config export has been performed.
func (s *Store) HasConfigBackup(ctx context.Context) bool {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_log WHERE action = 'config.export' AND outcome = 'ok'`,
	).Scan(&count)
	return err == nil && count > 0
}

func pathInsideRoots(roots []string, p string) bool {
	clean := filepath.Clean(p)
	for _, r := range roots {
		root := filepath.Clean(r)
		if root == "/" || clean == root || strings.HasPrefix(clean, root+"/") {
			return true
		}
	}
	return false
}

func randHex8() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
