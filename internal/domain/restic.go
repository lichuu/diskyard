package domain

import (
	"fmt"
	"strings"
)

// ResticBackupRequest is one restic backup with its retention.
type ResticBackupRequest struct {
	JobID string          `json:"jobId,omitempty"`
	Repo  string          `json:"repo"`
	Creds RepoCredentials `json:"creds"`
	Paths []string        `json:"paths"`
	// Exclude are restic exclude patterns: an absolute path, or a name such
	// as *.tmp, with *, ? and ** as wildcards.
	Exclude     []string `json:"exclude,omitempty"`
	KeepDaily   int      `json:"keepDaily"`
	KeepWeekly  int      `json:"keepWeekly"`
	KeepMonthly int      `json:"keepMonthly,omitempty"`
	// SkipPrune forgets old snapshots without removing their data, which
	// reads and rewrites much of a remote repository.
	SkipPrune bool `json:"skipPrune,omitempty"`
}

const (
	maxExcludes   = 256
	maxExcludeLen = 4096
)

// ValidateBackupExcludes checks a job's exclude patterns.
func ValidateBackupExcludes(patterns []string) error {
	if len(patterns) > maxExcludes {
		return fmt.Errorf("at most %d exclude patterns", maxExcludes)
	}
	for _, p := range patterns {
		switch {
		case strings.TrimSpace(p) == "":
			return fmt.Errorf("an exclude pattern must not be empty")
		case len(p) > maxExcludeLen || hasControl(p):
			return fmt.Errorf("an exclude pattern is over %d bytes or holds a control character", maxExcludeLen)
		case strings.HasPrefix(p, "!"):
			return fmt.Errorf("exclude pattern %q: a pattern that includes again (!) is not supported", p)
		case strings.Trim(p, "/*") == "":
			return fmt.Errorf("exclude pattern %q would leave out everything", p)
		}
	}
	return nil
}
