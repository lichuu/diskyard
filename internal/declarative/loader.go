package declarative

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"reflect"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// SupportedVersion is the declarative JSON schema version understood by this loader.
const SupportedVersion = 1

// DeclarativeFile is the root GitOps/declarative configuration schema for Diskyard v2.
type DeclarativeFile struct {
	Version      int                  `json:"version"`
	Prune        bool                 `json:"prune,omitempty"`
	Config       *domain.SystemConfig `json:"config,omitempty"`
	Shares       []domain.Share       `json:"shares,omitempty"`
	Jobs         []domain.Job         `json:"jobs,omitempty"`
	AlertRoutes  []domain.AlertRoute  `json:"alertRoutes,omitempty"`
	RemoteMounts []domain.RemoteMount `json:"remoteMounts,omitempty"`
}

// Summary reports what Apply changed when reconciling SQLite and host state.
type Summary struct {
	ConfigUpdated        bool     `json:"configUpdated"`
	SharesCreated        int      `json:"sharesCreated"`
	SharesUpdated        int      `json:"sharesUpdated"`
	SharesUnchanged      int      `json:"sharesUnchanged"`
	SharesPruned         int      `json:"sharesPruned"`
	JobsUpserted         int      `json:"jobsUpserted"`
	JobsPruned           int      `json:"jobsPruned"`
	AlertRoutesUpserted  int      `json:"alertRoutesUpserted"`
	AlertRoutesPruned    int      `json:"alertRoutesPruned"`
	RemoteMountsUpserted int      `json:"remoteMountsUpserted"`
	RemoteMountsPruned   int      `json:"remoteMountsPruned"`
	Warnings             []string `json:"warnings,omitempty"`
}

// LoadFile reads, parses, and strictly validates a declarative JSON file
// before any database or host state is touched.
func LoadFile(path string) (DeclarativeFile, error) {
	if strings.TrimSpace(path) == "" {
		return DeclarativeFile{}, errors.New("declarative config path is required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return DeclarativeFile{}, fmt.Errorf("read declarative config %q: %w", path, err)
	}
	decl, err := Parse(raw)
	if err != nil {
		return DeclarativeFile{}, fmt.Errorf("declarative config %q: %w", path, err)
	}
	return decl, nil
}

// Parse decodes and strictly validates declarative JSON bytes.
func Parse(raw []byte) (DeclarativeFile, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var decl DeclarativeFile
	if err := dec.Decode(&decl); err != nil {
		return DeclarativeFile{}, fmt.Errorf("parse JSON: %w", err)
	}
	// Ensure no trailing non-whitespace tokens follow the root object.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return DeclarativeFile{}, errors.New("unexpected trailing data after JSON object")
	}
	if err := decl.Validate(); err != nil {
		return DeclarativeFile{}, err
	}
	return decl, nil
}

// Validate strictly verifies every section of a DeclarativeFile before touching SQLite.
func (d *DeclarativeFile) Validate() error {
	if d.Version != SupportedVersion {
		return fmt.Errorf("unsupported declarative version %d (expected %d)", d.Version, SupportedVersion)
	}

	if d.Config != nil {
		if err := validateSystemConfig(d.Config); err != nil {
			return fmt.Errorf("config: %w", err)
		}
	}

	seenShares := make(map[string]bool, len(d.Shares))
	for i := range d.Shares {
		sh := &d.Shares[i]
		if err := sh.Validate(); err != nil {
			return fmt.Errorf("shares[%d] (%q): %w", i, sh.Name, err)
		}
		key := strings.ToLower(sh.Name)
		if seenShares[key] {
			return fmt.Errorf("shares[%d]: duplicate share name %q", i, sh.Name)
		}
		seenShares[key] = true
	}

	jobEng := jobs.NewEngine(nil, nil, nil)
	seenJobIDs := make(map[string]bool, len(d.Jobs))
	seenJobNames := make(map[string]bool, len(d.Jobs))
	for i := range d.Jobs {
		j := d.Jobs[i]
		j.ID = strings.TrimSpace(j.ID)
		j.Name = strings.TrimSpace(j.Name)
		j.Schedule = strings.TrimSpace(j.Schedule)
		if j.ID == "" {
			return fmt.Errorf("jobs[%d]: id is required", i)
		}
		if j.Name == "" {
			return fmt.Errorf("jobs[%d] (%q): name is required", i, j.ID)
		}
		if seenJobIDs[j.ID] {
			return fmt.Errorf("jobs[%d]: duplicate job id %q", i, j.ID)
		}
		seenJobIDs[j.ID] = true
		nameKey := strings.ToLower(j.Name)
		if seenJobNames[nameKey] {
			return fmt.Errorf("jobs[%d]: duplicate job name %q", i, j.Name)
		}
		seenJobNames[nameKey] = true
		if len(bytes.TrimSpace(j.Spec)) == 0 {
			j.Spec = json.RawMessage("{}")
		}
		if err := jobEng.ValidateJob(j); err != nil {
			return fmt.Errorf("jobs[%d] (%q): %w", i, j.ID, err)
		}
		d.Jobs[i] = j
	}

	seenRouteIDs := make(map[string]bool, len(d.AlertRoutes))
	seenRouteNames := make(map[string]bool, len(d.AlertRoutes))
	for i := range d.AlertRoutes {
		r := &d.AlertRoutes[i]
		r.ID = strings.TrimSpace(r.ID)
		r.Name = strings.TrimSpace(r.Name)
		if r.ID == "" {
			return fmt.Errorf("alertRoutes[%d]: id is required", i)
		}
		if err := r.Validate(); err != nil {
			return fmt.Errorf("alertRoutes[%d] (%q): %w", i, r.ID, err)
		}
		if seenRouteIDs[r.ID] {
			return fmt.Errorf("alertRoutes[%d]: duplicate alert route id %q", i, r.ID)
		}
		seenRouteIDs[r.ID] = true
		nameKey := strings.ToLower(r.Name)
		if seenRouteNames[nameKey] {
			return fmt.Errorf("alertRoutes[%d]: duplicate alert route name %q", i, r.Name)
		}
		seenRouteNames[nameKey] = true
	}

	seenMountIDs := make(map[string]bool, len(d.RemoteMounts))
	seenMountNames := make(map[string]bool, len(d.RemoteMounts))
	seenMountpoints := make(map[string]bool, len(d.RemoteMounts))
	for i := range d.RemoteMounts {
		m := &d.RemoteMounts[i]
		m.ID = strings.TrimSpace(m.ID)
		m.Name = strings.TrimSpace(m.Name)
		if m.ID == "" {
			return fmt.Errorf("remoteMounts[%d]: id is required", i)
		}
		if err := m.Validate(); err != nil {
			return fmt.Errorf("remoteMounts[%d] (%q): %w", i, m.ID, err)
		}
		if seenMountIDs[m.ID] {
			return fmt.Errorf("remoteMounts[%d]: duplicate remote mount id %q", i, m.ID)
		}
		seenMountIDs[m.ID] = true
		nameKey := strings.ToLower(m.Name)
		if seenMountNames[nameKey] {
			return fmt.Errorf("remoteMounts[%d]: duplicate remote mount name %q", i, m.Name)
		}
		seenMountNames[nameKey] = true
		if seenMountpoints[m.Mountpoint] {
			return fmt.Errorf("remoteMounts[%d]: duplicate mountpoint %q", i, m.Mountpoint)
		}
		seenMountpoints[m.Mountpoint] = true
	}

	return nil
}

func validateSystemConfig(cfg *domain.SystemConfig) error {
	if cfg.ShareRoots != nil {
		if len(cfg.ShareRoots) == 0 {
			return errors.New("shareRoots cannot be empty")
		}
		for i, r := range cfg.ShareRoots {
			if err := domain.ValidateAbsPath(r); err != nil {
				return fmt.Errorf("shareRoots[%d]: %w", i, err)
			}
		}
	}
	if cfg.SambaMain != "" {
		if err := domain.ValidateAbsPath(cfg.SambaMain); err != nil {
			return fmt.Errorf("sambaMain: %w", err)
		}
	}
	if cfg.SambaInclude != "" {
		if err := domain.ValidateAbsPath(cfg.SambaInclude); err != nil {
			return fmt.Errorf("sambaInclude: %w", err)
		}
	}
	if cfg.NFSExports != "" {
		if err := domain.ValidateAbsPath(cfg.NFSExports); err != nil {
			return fmt.Errorf("nfsExports: %w", err)
		}
	}
	if strings.TrimSpace(cfg.PublicURL) != "" {
		u, err := url.Parse(cfg.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("publicUrl %q must be a valid http(s) URL", cfg.PublicURL)
		}
	}
	if cfg.OIDC != nil && cfg.OIDC.Enabled {
		if strings.TrimSpace(cfg.OIDC.Issuer) == "" || strings.TrimSpace(cfg.OIDC.ClientID) == "" || strings.TrimSpace(cfg.OIDC.RedirectURL) == "" {
			return errors.New("oidc: enabled OIDC config requires issuer, clientId, and redirectUrl")
		}
	}
	return nil
}

// Apply reconciles SQLite state idempotently to match decl, sets cfg.Declarative = true,
// and applies rendered Samba/NFS share configuration to host.
func Apply(ctx context.Context, st *store.Store, host store.ShareHost, decl DeclarativeFile) (Summary, error) {
	if st == nil {
		return Summary{}, errors.New("store cannot be nil")
	}
	if host == nil {
		return Summary{}, errors.New("share host cannot be nil")
	}
	if err := decl.Validate(); err != nil {
		return Summary{}, err
	}

	var summary Summary

	// 1. Reconcile unified system config and enforce Declarative = true lock.
	curCfg, err := st.GetConfig(ctx)
	if err != nil {
		return summary, fmt.Errorf("read current config: %w", err)
	}
	nextCfg := mergeSystemConfig(curCfg, decl.Config)
	nextCfg.Declarative = true
	if !reflect.DeepEqual(curCfg, nextCfg) {
		if err := st.SaveConfig(ctx, nextCfg); err != nil {
			return summary, fmt.Errorf("save declarative config: %w", err)
		}
		summary.ConfigUpdated = true
	}

	// 2. Reconcile shares idempotently (create, update only when changed, optionally prune).
	existingShares, err := st.ListShares(ctx)
	if err != nil {
		return summary, fmt.Errorf("list shares: %w", err)
	}
	existingByName := make(map[string]domain.Share, len(existingShares))
	for _, sh := range existingShares {
		existingByName[strings.ToLower(sh.Name)] = sh
	}
	declaredShares := make(map[string]bool, len(decl.Shares))
	shareMutated := false

	for _, want := range decl.Shares {
		key := strings.ToLower(want.Name)
		declaredShares[key] = true
		cur, exists := existingByName[key]
		if !exists {
			_, res, err := st.SaveShare(ctx, host, want, true)
			if err != nil {
				return summary, fmt.Errorf("create share %q: %w", want.Name, err)
			}
			summary.SharesCreated++
			summary.Warnings = append(summary.Warnings, res.Warnings...)
			shareMutated = true
			continue
		}
		if sharesEqual(cur, want) {
			summary.SharesUnchanged++
			continue
		}
		want.ID = cur.ID
		want.Name = cur.Name
		want.Revision = cur.Revision
		_, res, err := st.SaveShare(ctx, host, want, false)
		if err != nil {
			return summary, fmt.Errorf("update share %q: %w", want.Name, err)
		}
		summary.SharesUpdated++
		summary.Warnings = append(summary.Warnings, res.Warnings...)
		shareMutated = true
	}

	if decl.Prune {
		for _, cur := range existingShares {
			if declaredShares[strings.ToLower(cur.Name)] {
				continue
			}
			res, err := st.DeleteShare(ctx, host, cur)
			if err != nil {
				return summary, fmt.Errorf("prune share %q: %w", cur.Name, err)
			}
			summary.SharesPruned++
			summary.Warnings = append(summary.Warnings, res.Warnings...)
			shareMutated = true
		}
	}

	if !shareMutated {
		res, err := st.ApplyShares(ctx, host)
		if err != nil {
			return summary, fmt.Errorf("apply shares to host: %w", err)
		}
		summary.Warnings = append(summary.Warnings, res.Warnings...)
	}

	// 3. Reconcile jobs (prune undeclared first when enabled to avoid name collisions).
	declaredJobIDs := make(map[string]bool, len(decl.Jobs))
	for _, j := range decl.Jobs {
		declaredJobIDs[j.ID] = true
	}
	if decl.Prune {
		existingJobs, err := st.ListJobs(ctx)
		if err != nil {
			return summary, fmt.Errorf("list jobs: %w", err)
		}
		for _, ej := range existingJobs {
			if declaredJobIDs[ej.ID] {
				continue
			}
			if err := st.DeleteJob(ctx, ej.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return summary, fmt.Errorf("prune job %q: %w", ej.ID, err)
			}
			summary.JobsPruned++
		}
	}
	for _, j := range decl.Jobs {
		if err := st.UpsertJob(ctx, j); err != nil {
			return summary, fmt.Errorf("upsert job %q: %w", j.ID, err)
		}
		summary.JobsUpserted++
	}

	// 4. Reconcile alert routes.
	declaredRouteIDs := make(map[string]bool, len(decl.AlertRoutes))
	for _, r := range decl.AlertRoutes {
		declaredRouteIDs[r.ID] = true
	}
	if decl.Prune {
		existingRoutes, err := st.ListAlertRoutes(ctx)
		if err != nil {
			return summary, fmt.Errorf("list alert routes: %w", err)
		}
		for _, er := range existingRoutes {
			if declaredRouteIDs[er.ID] {
				continue
			}
			if err := st.DeleteAlertRoute(ctx, er.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return summary, fmt.Errorf("prune alert route %q: %w", er.ID, err)
			}
			summary.AlertRoutesPruned++
		}
	}
	for _, r := range decl.AlertRoutes {
		if err := st.UpsertAlertRoute(ctx, r, ""); err != nil {
			return summary, fmt.Errorf("upsert alert route %q: %w", r.ID, err)
		}
		summary.AlertRoutesUpserted++
	}

	// 5. Reconcile remote mounts.
	declaredMountIDs := make(map[string]bool, len(decl.RemoteMounts))
	for _, m := range decl.RemoteMounts {
		declaredMountIDs[m.ID] = true
	}
	if decl.Prune {
		if unmounter, ok := host.(interface {
			UnmountRemote(context.Context, string) error
		}); ok {
			existingMounts, err := st.ListRemoteMounts(ctx)
			if err != nil {
				return summary, fmt.Errorf("list remote mounts: %w", err)
			}
			for _, em := range existingMounts {
				if declaredMountIDs[em.ID] {
					continue
				}
				if err := st.DeleteRemoteMount(ctx, em.ID, unmounter.UnmountRemote); err != nil && !errors.Is(err, store.ErrNotFound) {
					return summary, fmt.Errorf("prune remote mount %q: %w", em.ID, err)
				}
				summary.RemoteMountsPruned++
			}
		}
	}
	for _, m := range decl.RemoteMounts {
		if err := st.UpsertRemoteMount(ctx, m); err != nil {
			return summary, fmt.Errorf("upsert remote mount %q: %w", m.ID, err)
		}
		summary.RemoteMountsUpserted++
	}

	return summary, nil
}

// ApplyDeclarativeFlag loads and applies the declarative config file at path when non-empty.
// Intended to be wired into `diskyard serve --declarative <path>` in one line.
func ApplyDeclarativeFlag(ctx context.Context, path string, st *store.Store, host store.ShareHost) (Summary, error) {
	if strings.TrimSpace(path) == "" {
		return Summary{}, nil
	}
	decl, err := LoadFile(path)
	if err != nil {
		return Summary{}, err
	}
	return Apply(ctx, st, host, decl)
}

func mergeSystemConfig(cur domain.SystemConfig, decl *domain.SystemConfig) domain.SystemConfig {
	if decl == nil {
		return cur
	}
	next := domain.DefaultConfig()
	if len(decl.ShareRoots) > 0 {
		next.ShareRoots = append([]string(nil), decl.ShareRoots...)
	} else if len(cur.ShareRoots) > 0 {
		next.ShareRoots = append([]string(nil), cur.ShareRoots...)
	}
	next.ShareHost = decl.ShareHost
	next.PublicURL = decl.PublicURL
	if decl.SambaMain != "" {
		next.SambaMain = decl.SambaMain
	}
	if decl.SambaInclude != "" {
		next.SambaInclude = decl.SambaInclude
	}
	if decl.NFSExports != "" {
		next.NFSExports = decl.NFSExports
	}
	if decl.OIDC != nil {
		oidcCopy := *decl.OIDC
		if decl.OIDC.AdminGroups != nil {
			oidcCopy.AdminGroups = append([]string(nil), decl.OIDC.AdminGroups...)
		}
		// Preserve HasSecret status computed from encrypted SQLite secrets.
		if cur.OIDC != nil {
			oidcCopy.HasSecret = cur.OIDC.HasSecret
		}
		next.OIDC = &oidcCopy
	}
	return next
}

// sharesEqual compares two shares semantically (ignoring DB-assigned ID, Revision, UpdatedAt,
// and treating nil vs empty maps/slices equivalently) so repeated Apply calls are idempotent.
func sharesEqual(a, b domain.Share) bool {
	na := normalizeShareForCompare(a)
	nb := normalizeShareForCompare(b)
	return reflect.DeepEqual(na, nb)
}

func normalizeShareForCompare(s domain.Share) domain.Share {
	out := s
	out.ID = ""
	out.Revision = 0
	out.UpdatedAt = ""
	out.Name = strings.ToLower(out.Name)
	if len(out.SMB.Users) == 0 {
		out.SMB.Users = nil
	}
	if len(out.SMB.Extra) == 0 {
		out.SMB.Extra = nil
	}
	if len(out.NFS.Clients) == 0 {
		out.NFS.Clients = nil
	}
	return out
}
