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
	"path/filepath"
	"reflect"
	"strings"
	"unicode"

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
	// Source is the file the configuration was read from (DecodeFile sets
	// it). Refusals to edit a managed object name it.
	Source string `json:"-"`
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
	decl, err := DecodeFile(path)
	if err != nil {
		return DeclarativeFile{}, err
	}
	if err := decl.Validate(); err != nil {
		return DeclarativeFile{}, fmt.Errorf("declarative config %q: %w", path, err)
	}
	return decl, nil
}

// DecodeFile reads and strictly decodes a declarative JSON file without
// running the cross-checks that depend on the live configuration. Apply runs
// those against the configuration it is about to produce (for example, the
// share roots a database already holds when the file declares none), before
// it touches the database or the host.
func DecodeFile(path string) (DeclarativeFile, error) {
	if strings.TrimSpace(path) == "" {
		return DeclarativeFile{}, errors.New("declarative config path is required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return DeclarativeFile{}, fmt.Errorf("read declarative config %q: %w", path, err)
	}
	decl, err := decode(raw)
	if err != nil {
		return DeclarativeFile{}, fmt.Errorf("declarative config %q: %w", path, err)
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	decl.Source = path
	return decl, nil
}

// Parse decodes and strictly validates declarative JSON bytes.
func Parse(raw []byte) (DeclarativeFile, error) {
	decl, err := decode(raw)
	if err != nil {
		return DeclarativeFile{}, err
	}
	if err := decl.Validate(); err != nil {
		return DeclarativeFile{}, err
	}
	return decl, nil
}

func decode(raw []byte) (DeclarativeFile, error) {
	var decl DeclarativeFile
	if err := decodeStrict(raw, &decl, ""); err != nil {
		return DeclarativeFile{}, err
	}
	return decl, nil
}

// DecodeShareJSON strictly decodes one share into a *domain.Share or a
// pointer to a struct embedding it. Callers validate the resulting share.
func DecodeShareJSON(raw []byte, dst any) error {
	return decodeStrict(raw, dst, ".shares")
}

func decodeStrict(raw []byte, dst any, path string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("parse JSON: %w", err)
	}
	// Ensure no trailing non-whitespace tokens follow the root object.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing data after JSON object")
	}
	keys := json.NewDecoder(bytes.NewReader(raw))
	keys.UseNumber()
	if err := checkJSONFields(keys, path); err != nil {
		return fmt.Errorf("parse JSON: %w", err)
	}
	return nil
}

// SMBConfig's custom unmarshaler lifts legacy options but does not inherit
// DisallowUnknownFields. A typo in hostsAllow must not erase a restriction.
var smbFields = func() map[string]bool {
	fields := make(map[string]bool)
	for _, f := range reflect.VisibleFields(reflect.TypeOf(domain.SMBConfig{})) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		fields[foldJSONKey(name)] = true
	}
	return fields
}()

// Match encoding/json's case folding. Plain lowercasing misses long s (ſ)
// as an alias for s and accepts dotted İ as an alias for i.
func foldJSONKey(key string) string {
	return strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			// SimpleFold cycles in increasing order. Pick the smallest rune.
			for {
				next := unicode.SimpleFold(r)
				if next <= r {
					r = next
					break
				}
				r = next
			}
		}
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, key)
}

// Inspect the original keys before trusting the decoded values. The JSON
// decoder silently accepts repeated fields, so a second shares array could
// replace the first and prune every share it named.
func checkJSONFields(dec *json.Decoder, path string) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return nil
	}
	seen := make(map[string]bool)
	for dec.More() {
		child := path
		if token == json.Delim('{') {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name := foldJSONKey(key.(string))
			if seen[name] {
				return fmt.Errorf("duplicate field %q", key)
			}
			seen[name] = true
			if path == ".shares.smb" && !smbFields[name] {
				return fmt.Errorf("unknown field %q in share SMB settings", key)
			}
			child += "." + name
		}
		if err := checkJSONFields(dec, child); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

// Validate strictly verifies every section of a DeclarativeFile before touching SQLite.
// Jobs whose specs depend on share roots are checked against the roots the
// file declares, or the default roots when it declares none.
func (d *DeclarativeFile) Validate() error {
	roots := domain.DefaultConfig().ShareRoots
	if d.Config != nil && len(d.Config.ShareRoots) > 0 {
		roots = d.Config.ShareRoots
	}
	return d.validate(roots, nil, nil)
}

// newJobValidator returns a job engine whose drivers see roots as the share
// roots, backed by a throwaway in-memory store.
func newJobValidator(roots []string) (*jobs.Engine, func(), error) {
	st, err := store.Open(":memory:", "")
	if err != nil {
		return nil, nil, fmt.Errorf("open validation store: %w", err)
	}
	cfg := domain.DefaultConfig()
	if len(roots) > 0 {
		cfg.ShareRoots = append([]string(nil), roots...)
	}
	if err := st.SaveConfig(context.Background(), cfg); err != nil {
		_ = st.Close()
		return nil, nil, fmt.Errorf("seed validation store: %w", err)
	}
	return jobs.NewEngine(st, nil, nil), func() { _ = st.Close() }, nil
}

func (d *DeclarativeFile) validate(shareRoots []string, existing []domain.Share, live *store.Store) error {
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
	// Apply saves one share at a time and prunes last. A valid final set
	// can still fail halfway if a later edit frees an NFS path or fsid.
	exports := append([]domain.Share(nil), existing...)
	positions := make(map[string]int, len(existing))
	for i, sh := range existing {
		positions[strings.ToLower(sh.Name)] = i
	}
	for i, sh := range d.Shares {
		if at, ok := positions[strings.ToLower(sh.Name)]; ok {
			exports[at] = sh
		} else {
			exports = append(exports, sh)
		}
		if len(existing) > 0 || i == len(d.Shares)-1 {
			if err := domain.ValidateShares(exports); err != nil {
				return err
			}
		}
	}

	jobEng, closeJobEng, err := newJobValidator(shareRoots)
	if err != nil {
		return err
	}
	defer closeJobEng()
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
		validator := jobEng
		if j.Kind == jobs.PlacementMoveKind {
			if jobs.MoveConsent(j.Spec) != "" {
				return fmt.Errorf("jobs[%d] (%q): placement.move closeFolder needs personal consent in the console", i, j.ID)
			}
			// The scratch store has no folder rules. Check the saved rule
			// on apply, and only the spec when validating a file offline.
			validator = jobs.NewEngine(live, nil, nil)
		}
		if err := validator.ValidateJob(j); err != nil {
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
	var summary Summary
	// Apply is the one writer allowed to change the objects it manages.
	ctx = store.WithDeclarativeApply(ctx)

	// Validate everything against the configuration this apply produces
	// before the database or the host is touched.
	curCfg, err := st.GetConfig(ctx)
	if err != nil {
		return summary, fmt.Errorf("read current config: %w", err)
	}
	nextCfg := mergeSystemConfig(curCfg, decl.Config)
	nextCfg.Declarative = true
	existingShares, err := st.ListShares(ctx)
	if err != nil {
		return summary, fmt.Errorf("list shares: %w", err)
	}
	if err := decl.validate(nextCfg.ShareRoots, existingShares, st); err != nil {
		return summary, err
	}

	// Refuse to replace shares the host already serves before mutating config or shares,
	// unless prune: true explicitly declares this file as the whole truth.
	shareCtx := ctx
	if decl.Prune {
		shareCtx = store.WithAllowHostOverwrite(ctx)
	} else if err := st.EnsureHostSharesSafe(ctx, host); err != nil {
		if errors.Is(err, store.ErrHostHasShares) {
			return summary, fmt.Errorf("refusing to replace the host's shares: %w; or set \"prune\": true to make this file replace them", err)
		}
		return summary, err
	}

	// Record what the file manages, so the web API, MCP and the CLI refuse to
	// change those objects (the next start would undo the change).
	if err := st.SetDeclarativeLock(ctx, decl.lock()); err != nil {
		return summary, fmt.Errorf("record declarative lock: %w", err)
	}

	// 1. Reconcile unified system config and enforce Declarative = true lock.
	if !reflect.DeepEqual(curCfg, nextCfg) {
		if err := st.SaveConfig(ctx, nextCfg); err != nil {
			return summary, fmt.Errorf("save declarative config: %w", err)
		}
		summary.ConfigUpdated = true
	}

	// 2. Reconcile shares idempotently (create, update only when changed, optionally prune).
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
			_, res, err := st.SaveShare(shareCtx, host, want, true)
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
		_, res, err := st.SaveShare(shareCtx, host, want, false)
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
			res, err := st.DeleteShare(shareCtx, host, cur)
			if err != nil {
				return summary, fmt.Errorf("prune share %q: %w", cur.Name, err)
			}
			summary.SharesPruned++
			summary.Warnings = append(summary.Warnings, res.Warnings...)
			shareMutated = true
		}
	}

	if !shareMutated {
		res, err := st.ApplyShares(shareCtx, host)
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

	// 5. Reconcile remote mounts. The startup reconciler only mounts what is
	// not mounted at its mountpoint, so a mount whose source, options or
	// mountpoint changed is unmounted here first; otherwise the old mount
	// would keep serving (or stay mounted at a path nothing tracks).
	unmounter, canUnmount := host.(interface {
		UnmountRemote(context.Context, string) error
	})
	declaredMountIDs := make(map[string]bool, len(decl.RemoteMounts))
	for _, m := range decl.RemoteMounts {
		declaredMountIDs[m.ID] = true
	}
	existingMounts, err := st.ListRemoteMounts(ctx)
	if err != nil {
		return summary, fmt.Errorf("list remote mounts: %w", err)
	}
	existingMountByID := make(map[string]domain.RemoteMount, len(existingMounts))
	for _, em := range existingMounts {
		existingMountByID[em.ID] = em
	}
	if decl.Prune && !canUnmount {
		for _, em := range existingMounts {
			if !declaredMountIDs[em.ID] {
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("remote mount %q was not pruned: this host cannot unmount", em.Name))
			}
		}
	}
	if decl.Prune && canUnmount {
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
	for _, m := range decl.RemoteMounts {
		if cur, ok := existingMountByID[m.ID]; ok && remoteMountChanged(cur, m) {
			if !canUnmount {
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("remote mount %q changed but this host cannot unmount the old one at %s", m.Name, cur.Mountpoint))
			} else if left, err := remountPrep(ctx, st, host, unmounter.UnmountRemote, cur); err != nil {
				return summary, fmt.Errorf("unmount changed remote mount %q at %s: %w", m.Name, cur.Mountpoint, err)
			} else if left != nil {
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("remote mount %q changed and the old one at %s may still be mounted: %v", m.Name, cur.Mountpoint, left))
			}
		}
		if err := st.UpsertRemoteMount(ctx, m); err != nil {
			return summary, fmt.Errorf("upsert remote mount %q: %w", m.ID, err)
		}
		summary.RemoteMountsUpserted++
	}

	return summary, nil
}

// remoteMountChanged reports whether a stored mount must be unmounted before
// the declared one can take effect.
func remoteMountChanged(cur, want domain.RemoteMount) bool {
	return cur.Mountpoint != want.Mountpoint || cur.Source != want.Source || cur.Protocol != want.Protocol ||
		cur.Options != want.Options || cur.Username != want.Username
}

// remountPrep unmounts the stored mount, holding its mount-operation lock so a
// concurrent reconciler cannot remount it in between. left is why it could not
// be unmounted when nothing answers there: that must not keep the server down.
func remountPrep(ctx context.Context, st *store.Store, host store.ShareHost, unmount func(context.Context, string) error, cur domain.RemoteMount) (left, err error) {
	release, ok := st.TryMountOperation(cur.ID)
	if !ok {
		return nil, errors.New("mount operation in progress; retry shortly")
	}
	defer release()
	err = unmount(ctx, cur.Mountpoint)
	if m, ok := host.(interface {
		IsMounted(context.Context, string) bool
	}); err != nil && ok && !m.IsMounted(ctx, cur.Mountpoint) {
		return err, nil
	}
	return nil, err
}

// ApplyDeclarativeFlag loads and applies the declarative config file at path when non-empty.
// Intended to be wired into `diskyard serve --declarative <path>` in one line.
func ApplyDeclarativeFlag(ctx context.Context, path string, st *store.Store, host store.ShareHost) (Summary, error) {
	if strings.TrimSpace(path) == "" {
		return Summary{}, nil
	}
	decl, err := DecodeFile(path)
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
		// Empty rule lists are omitted when the settings are saved.
		oidcCopy.AdminGroups = append([]string(nil), decl.OIDC.AdminGroups...)
		oidcCopy.AdminEmails = append([]string(nil), decl.OIDC.AdminEmails...)
		oidcCopy.AdminSubjects = append([]string(nil), decl.OIDC.AdminSubjects...)
		oidcCopy.ViewerGroups = append([]string(nil), decl.OIDC.ViewerGroups...)
		oidcCopy.ViewerEmails = append([]string(nil), decl.OIDC.ViewerEmails...)
		oidcCopy.ViewerSubjects = append([]string(nil), decl.OIDC.ViewerSubjects...)
		oidcCopy.MemberGroups = append([]string(nil), decl.OIDC.MemberGroups...)
		oidcCopy.MemberEmails = append([]string(nil), decl.OIDC.MemberEmails...)
		oidcCopy.MemberSubjects = append([]string(nil), decl.OIDC.MemberSubjects...)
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
	// Set from the folder when the share is saved, not by the file.
	out.SMB.PreviousVersionsBackend = ""
	for _, l := range []*[]string{&out.SMB.InvalidUsers, &out.SMB.HostsAllow, &out.SMB.HostsDeny, &out.SMB.VetoFiles} {
		if len(*l) == 0 {
			*l = nil
		}
	}
	if len(out.NFS.Clients) == 0 {
		out.NFS.Clients = nil
	}
	return out
}

// lock lists what the file manages.
func (d *DeclarativeFile) lock() *store.DeclarativeLock {
	src := d.Source
	if src == "" {
		src = "(declarative config)"
	}
	l := &store.DeclarativeLock{Source: src, Prune: d.Prune}
	for _, sh := range d.Shares {
		l.Shares = append(l.Shares, sh.Name)
	}
	for _, j := range d.Jobs {
		l.Jobs = append(l.Jobs, j.ID)
	}
	for _, r := range d.AlertRoutes {
		l.AlertRoutes = append(l.AlertRoutes, r.ID)
	}
	for _, m := range d.RemoteMounts {
		l.RemoteMounts = append(l.RemoteMounts, m.ID)
	}
	return l
}
