//go:build linux

package driver

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// WatchPlacementRules watches the storage under each given rule's branches on
// the real machine: the same reading activation recorded with
// ObserveAssignment, compared with domain.CompareAssignment, plus the state of
// the mergerfs view at the client path — mounted, carrying this rule's fsname,
// and serving exactly the recorded branches through its control file — and
// the interrupted moves the agent left for review (placement_recover.go).
// Nothing is changed and no directory is walked.
func (h *LinuxHost) WatchPlacementRules(ctx context.Context, rules []PlacementWatchRule) ([]PlacementRuleWatch, error) {
	env := linuxIdentityEnv()
	out, err := watchPlacementRules(ctx, rules, linuxPlacementWatchEnv{
		env:    env,
		mounts: env.text(filepath.Join(env.procRoot, "self", "mountinfo")),
	})
	for i := range out {
		out[i].Handoffs = placementUnresolvedLines(h.placement.stateDir, out[i].ID)
	}
	return out, err
}

// linuxPlacementWatchEnv reads one machine once for a whole watch: the mount
// table is read per branch anyway inside observeAssignment, and the view check
// happens after the branches, so a single snapshot serves every rule.
type linuxPlacementWatchEnv struct {
	env    identityEnv
	mounts string // the text of /proc/self/mountinfo
}

func (e linuxPlacementWatchEnv) observePlacementDir(ctx context.Context, dir string) (domain.ObservedAssignment, error) {
	return observeAssignment(ctx, dir, e.env)
}

// observePlacementSpace is one statfs of the filesystem under a branch
// directory: its total size and the space available to ordinary users, not
// the root reserve. The watch asks only for a branch whose storage is
// confirmed, so the numbers always describe the approved filesystem.
func (e linuxPlacementWatchEnv) observePlacementSpace(_ context.Context, dir string) (int64, int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(placementDirPath(dir), &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize), nil
}

// placementView checks the client path against the mount table the same way
// activation's verifyview step does, then asks the view itself which branches
// it serves: with fsname= set, as every view carries, the mount table names
// the view rather than its branches, and only the control file answers.
func (e linuxPlacementWatchEnv) placementView(clientPath, ruleID string, want []string) (bool, string) {
	if err := placementViewMountProblem(e.mounts, clientPath, placementFSNamePrefix+ruleID); err != nil {
		return false, err.Error()
	}
	got, err := mergerfsBranches(clientPath)
	if err != nil {
		return false, fmt.Sprintf("the view at %s does not answer through its control file, so it cannot be confirmed to serve exactly its recorded branches: %s", clientPath, err)
	}
	if !slices.Equal(got, want) {
		return false, fmt.Sprintf("the view at %s serves %s, but the rule recorded %s",
			clientPath, strings.Join(got, ", "), strings.Join(want, ", "))
	}
	return true, ""
}
