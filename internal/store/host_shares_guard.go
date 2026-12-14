package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"diskyard/internal/domain"
)

// ErrHostHasShares is returned when a share write or apply from a database
// that has never held shares would overwrite shares the host already serves.
var ErrHostHasShares = errors.New("the host already serves shares this database does not know")

type allowHostOverwriteCtxKey struct{}

// WithAllowHostOverwrite returns a context whose share writes skip the
// guard: for a caller that has already decided to replace the
// host's shares (declarative prune: true) or already ran the guard itself.
func WithAllowHostOverwrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, allowHostOverwriteCtxKey{}, true)
}

func allowHostOverwrite(ctx context.Context) bool {
	v, _ := ctx.Value(allowHostOverwriteCtxKey{}).(bool)
	return v
}

// shareStatusHost is the part of the host agent that reports whether the
// host's generated share files match a share list.
type shareStatusHost interface {
	Status(context.Context, domain.SystemConfig, []domain.Share) (domain.HostStatus, error)
}

// EnsureHostSharesSafe returns an ErrHostHasShares error when writing this
// database's shares to the host would replace shares the database never held. An inspection failure is returned as an
// error, never read as safe.
func (s *Store) EnsureHostSharesSafe(ctx context.Context, host ShareHost) error {
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	_, err = s.ensureHostSharesSafe(ctx, s.db, cfg, host)
	return err
}

// ensureHostSharesSafe runs the guard against q (the share transaction
// for a write) and reports whether the database still has to be marked as
// holding shares once the write succeeds.
func (s *Store) ensureHostSharesSafe(ctx context.Context, q sqlQueryRower, cfg domain.SystemConfig, host ShareHost) (mark bool, err error) {
	initialized, err := isSharesInitialized(ctx, q)
	if err != nil {
		return false, fmt.Errorf("read shares_initialized: %w", err)
	}
	if initialized || allowHostOverwrite(ctx) {
		return !initialized, nil
	}
	reason, err := existingHostShares(ctx, cfg, host)
	if err != nil {
		return false, fmt.Errorf("cannot verify whether the host's shares are safe to replace: %w", err)
	}
	if reason != "" {
		return false, fmt.Errorf("%w: the database has never held shares, but %s. Restore a Diskyard configuration export, or move those files away to start with no shares", ErrHostHasShares, reason)
	}
	return true, nil
}

// existingHostShares describes the host's existing shares, or returns "" when there is nothing an empty database would overwrite.
func existingHostShares(ctx context.Context, cfg domain.SystemConfig, host ShareHost) (string, error) {
	if found, what := HasExistingHostShares(cfg.SambaInclude, cfg.NFSExports); found {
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

// HasExistingHostShares reports whether the managed Samba and NFS files
// already hold shares that an empty database must not overwrite. A file it
// cannot read counts as holding shares.
func HasExistingHostShares(sambaInclude, nfsExports string) (bool, []string) {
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
