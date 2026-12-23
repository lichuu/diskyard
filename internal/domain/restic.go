package domain

import (
	"fmt"
	"strings"
)

// BackupRequest is one backup to a restic repository with its
// retention.
type BackupRequest struct {
	JobID string `json:"jobId,omitempty"`
	// Engine is the program that makes it (BackupEngine*, "" for restic).
	Engine string          `json:"engine,omitempty"`
	Repo   string          `json:"repo"`
	Creds  RepoCredentials `json:"creds"`
	Paths  []string        `json:"paths"`
	// Exclude are restic exclude patterns: an absolute path, or a name such
	// as *.tmp, with *, ? and ** as wildcards.
	Exclude     []string `json:"exclude,omitempty"`
	KeepDaily   int      `json:"keepDaily"`
	KeepWeekly  int      `json:"keepWeekly"`
	KeepMonthly int      `json:"keepMonthly,omitempty"`
	// SkipPrune forgets old snapshots without removing their data, which
	// reads and rewrites much of a remote repository.
	SkipPrune bool `json:"skipPrune,omitempty"`
	// PruneChecked says that the repository has been checked before a
	// prune of this job since the job began to use Rustic. Without it a
	// Rustic run has restic check the repository before it prunes. (The
	// JSON name is that of 2.1.0, so either side can be older.)
	PruneChecked bool `json:"rusticPruneOK,omitempty"`
}

// BackupResult is what a backup run that succeeded did.
type BackupResult struct {
	Summary string `json:"summary"`
	// Engine is the program that made the backup.
	Engine string `json:"engine,omitempty"`
	// Pruned is set when the data of forgotten snapshots was removed.
	Pruned bool `json:"pruned,omitempty"`
	// PruneChecked says whether the repository is now checked: see
	// BackupRequest. A job keeps what its last run says; restic
	// always says no.
	PruneChecked bool `json:"rusticPruneOK,omitempty"`
	// AddedBytes is what the backup added to the repository, as stored;
	// nil when the program did not say.
	AddedBytes *int64 `json:"addedBytes,omitempty"`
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
