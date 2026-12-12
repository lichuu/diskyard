package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"diskyard/internal/domain"
)

const (
	// DefaultV1Dir is the default Diskyard v1 state/config directory.
	DefaultV1Dir = "/var/lib/diskyard"
	// DefaultV1ConfigPath is the default Diskyard v1 config.json location.
	DefaultV1ConfigPath = "/etc/diskyard/config.json"
)

// ErrMigrationRequired is returned when a share write or apply from a database
// that has never held shares would overwrite the host's existing shares or
// unmigrated V1 state.
var ErrMigrationRequired = errors.New("migration required before modifying host shares")

// v1GuardPaths are the V1 files whose presence means V1 has not been migrated.
var v1GuardPaths = []string{
	filepath.Join(DefaultV1Dir, "state.json"),
	filepath.Join(DefaultV1Dir, "settings.json"),
	filepath.Join(DefaultV1Dir, "config.json"),
	DefaultV1ConfigPath,
}

type allowUnmigratedOverwriteCtxKey struct{}

// WithAllowUnmigratedOverwrite returns a context whose share writes skip the
// migration guard: for a caller that has already decided to replace the
// host's shares (declarative prune: true) or already ran the guard itself.
func WithAllowUnmigratedOverwrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, allowUnmigratedOverwriteCtxKey{}, true)
}

func allowUnmigratedOverwrite(ctx context.Context) bool {
	v, _ := ctx.Value(allowUnmigratedOverwriteCtxKey{}).(bool)
	return v
}

// shareStatusHost is the part of the host agent that reports whether the
// host's generated share files match a share list.
type shareStatusHost interface {
	Status(context.Context, domain.SystemConfig, []domain.Share) (domain.HostStatus, error)
}

// EnsureSharesMigrationSafe returns an ErrMigrationRequired error when
// writing this database's shares to the host would replace shares or V1
// state the database never held. An inspection failure is returned as an
// error, never read as safe.
func (s *Store) EnsureSharesMigrationSafe(ctx context.Context, host ShareHost) error {
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	_, err = s.ensureSharesMigrationSafe(ctx, s.db, cfg, host)
	return err
}

// ensureSharesMigrationSafe runs the guard against q (the share transaction
// for a write) and reports whether the database still has to be marked as
// holding shares once the write succeeds.
func (s *Store) ensureSharesMigrationSafe(ctx context.Context, q sqlQueryRower, cfg domain.SystemConfig, host ShareHost) (mark bool, err error) {
	initialized, err := isSharesInitialized(ctx, q)
	if err != nil {
		return false, fmt.Errorf("read shares_initialized: %w", err)
	}
	if initialized || allowUnmigratedOverwrite(ctx) {
		return !initialized, nil
	}
	reason, err := unmigratedHostShares(ctx, cfg, host)
	if err != nil {
		return false, fmt.Errorf("cannot verify whether the host's shares are safe to replace: %w", err)
	}
	if reason != "" {
		return false, fmt.Errorf("%w: the database has never held shares, but %s. Run 'diskyard migrate --dry-run' then 'diskyard migrate --apply' before modifying shares", ErrMigrationRequired, reason)
	}
	return true, nil
}

// unmigratedHostShares describes the host's existing shares or V1 state, or
// returns "" when there is nothing an empty database would overwrite.
func unmigratedHostShares(ctx context.Context, cfg domain.SystemConfig, host ShareHost) (string, error) {
	if found, what := HasExistingHostShares(cfg.SambaInclude, cfg.NFSExports, v1GuardPaths...); found {
		return "the host already has " + strings.Join(what, "; "), nil
	}
	// This process may not be able to read every file; the root agent can.
	if sh, ok := host.(shareStatusHost); ok {
		hs, err := sh.Status(ctx, cfg, nil)
		if err != nil {
			return "", fmt.Errorf("host status: %w", err)
		}
		if !hs.InSync {
			return fmt.Sprintf("the host agent reports shares in %s or %s", cfg.SambaInclude, cfg.NFSExports), nil
		}
	}
	return "", nil
}

// HasExistingHostShares inspects managed Samba/NFS config files and optional
// V1 state/config paths to determine whether a host already has pre-existing
// share or V1 state that must not be overwritten by an uninitialized V2 DB.
// On permission errors it fails safe (returns true).
func HasExistingHostShares(sambaInclude, nfsExports string, v1Paths ...string) (bool, []string) {
	var found []string
	if sambaInclude != "" {
		if reason := inspectSambaFile(sambaInclude); reason != "" {
			found = append(found, sambaInclude+" ("+reason+")")
		}
	}
	if nfsExports != "" {
		if reason := inspectNFSFile(nfsExports); reason != "" {
			found = append(found, nfsExports+" ("+reason+")")
		}
	}
	for _, p := range v1Paths {
		if p == "" {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				found = append(found, p+" (permission denied)")
			}
			continue
		}
		if fi.IsDir() {
			continue
		}
		if filepath.Base(p) != "state.json" {
			found = append(found, p+" (V1 config/state)")
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			found = append(found, p+" (unreadable V1 state file)")
			continue
		}
		var st struct {
			Shares []json.RawMessage `json:"shares"`
		}
		if json.Unmarshal(raw, &st) != nil {
			found = append(found, p+" (V1 state file)")
		} else if len(st.Shares) > 0 {
			found = append(found, fmt.Sprintf("%s (%d V1 share(s))", p, len(st.Shares)))
		}
	}
	return len(found) > 0, found
}

func inspectSambaFile(path string) string {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		return "unreadable: " + err.Error()
	}
	if names := ParseSambaShareNames(string(raw)); len(names) > 0 {
		return fmt.Sprintf("%d share(s): %s", len(names), strings.Join(names, ", "))
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, ";") {
			return "non-empty Samba config"
		}
	}
	return ""
}

func inspectNFSFile(path string) string {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		return "unreadable: " + err.Error()
	}
	if n := CountNFSExportLines(string(raw)); n > 0 {
		return fmt.Sprintf("%d NFS export(s)", n)
	}
	return ""
}

// ParseSambaShareNames returns the share section names in a Samba config,
// skipping [global], [homes] and [printers].
func ParseSambaShareNames(raw string) []string {
	var names []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "[") || !strings.HasSuffix(trimmed, "]") {
			continue
		}
		name := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
		if name == "" {
			continue
		}
		lower := strings.ToLower(name)
		if lower == "global" || lower == "homes" || lower == "printers" {
			continue
		}
		if !seen[lower] {
			seen[lower] = true
			names = append(names, name)
		}
	}
	return names
}

// CountNFSExportLines counts the non-blank, non-comment lines of an exports file.
func CountNFSExportLines(raw string) int {
	n := 0
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			n++
		}
	}
	return n
}
