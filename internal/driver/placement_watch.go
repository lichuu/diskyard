package driver

// Watching a placement rule means comparing the storage under each of its
// branches with the assignment an activation recorded, and checking the
// mergerfs view at the client path is up with exactly those branches. This is
// reading only: nothing here mounts, unmounts, moves or changes anything, and
// no directory is walked and no sleeping disk woken beyond what
// observeAssignment already does (a stat, the mount table, lsblk, the
// superblock, and the pool's own tool).

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"diskyard/internal/domain"
)

// PlacementWatchRule is one saved rule as the watch is asked about it: its id,
// the rule with its branch directories, and the approved assignment recorded
// at activation for every branch, in branch order (primary directories first,
// then secondary).
type PlacementWatchRule struct {
	ID       string                      `json:"id"`
	Rule     domain.PlacementRule        `json:"rule"`
	Approved []domain.ApprovedAssignment `json:"approved"`
}

// PlacementBranchWatch is the verdict for one branch directory: whether the
// storage under it is still what was approved, with the reason and the
// expected and observed identity summaries.
type PlacementBranchWatch struct {
	Dir     string         `json:"dir"`
	Tier    string         `json:"tier"`
	Verdict domain.Verdict `json:"verdict"`
	// FreeBytes and SizeBytes are one statfs of the filesystem under the
	// branch directory: the space available to ordinary users and the
	// filesystem's total size, in bytes. Only a branch whose verdict confirms
	// the approved storage is mounted there gets them; every other branch
	// leaves both zero (and so omitted), so a view shows no meter rather than
	// a wrong one.
	FreeBytes int64 `json:"freeBytes,omitempty"`
	SizeBytes int64 `json:"sizeBytes,omitempty"`
}

// PlacementRuleWatch is what the machine says about one rule now.
type PlacementRuleWatch struct {
	ID         string `json:"id"`
	ClientPath string `json:"clientPath"`
	// ViewOK is true only when the mergerfs view at ClientPath is mounted,
	// carries this rule's fsname, and serves exactly the recorded branches.
	ViewOK     bool                   `json:"viewOK"`
	ViewReason string                 `json:"viewReason,omitempty"`
	Branches   []PlacementBranchWatch `json:"branches"`
	// Handoffs names each interrupted move the agent could not finish or
	// undo by itself, and why: every copy of those files is kept.
	Handoffs []string `json:"handoffs,omitempty"`
}

// placementWatchEnv is the reading the watch needs from a machine: what sits
// under a branch directory, and whether the view at the client path is up as
// recorded. Both are seams, so a test replays them and the demo machine
// answers from its own state.
type placementWatchEnv interface {
	// observePlacementDir reads the storage under a directory now.
	observePlacementDir(ctx context.Context, dirPath string) (domain.ObservedAssignment, error)
	// observePlacementSpace reads the filesystem under one branch directory:
	// its free and total size, in bytes, in one statfs. Only asked for a
	// branch whose verdict confirms the approved storage is mounted there.
	observePlacementSpace(ctx context.Context, dirPath string) (freeBytes, sizeBytes int64, err error)
	// placementView reports whether the mergerfs view for a rule is mounted
	// at its client path serving exactly want, in order, and why not when it
	// is not.
	placementView(clientPath, ruleID string, want []string) (ok bool, reason string)
}

// watchPlacementRules answers, for every rule given, the verdict for each
// branch and the state of the view. A branch whose reading fails, or that has
// no recorded approved storage, comes back ambiguous: what cannot be confirmed
// is not the approved storage.
func watchPlacementRules(ctx context.Context, rules []PlacementWatchRule, env placementWatchEnv) ([]PlacementRuleWatch, error) {
	var out []PlacementRuleWatch
	for _, r := range rules {
		w := PlacementRuleWatch{ID: r.ID, ClientPath: filepath.Clean(r.Rule.ClientPath)}
		approved := make(map[string]domain.ApprovedAssignment, len(r.Approved))
		for _, a := range r.Approved {
			approved[filepath.Clean(a.DirPath)] = a
		}
		var want []string
		addTier := func(tier string, dirs []string) {
			for _, dir := range dirs {
				dir = filepath.Clean(dir)
				want = append(want, dir)
				a, ok := approved[dir]
				if !ok {
					w.Branches = append(w.Branches, PlacementBranchWatch{Dir: dir, Tier: tier,
						Verdict: domain.Verdict{Kind: domain.VerdictAmbiguous,
							Reason: fmt.Sprintf("The %s branch %s has no recorded approved storage, so nothing can be confirmed about it.", tier, dir)}})
					continue
				}
				obs, err := env.observePlacementDir(ctx, dir)
				if err != nil {
					// A reading that failed is not a confirmation: the
					// comparison turns a problem into "cannot be told".
					obs.Problem = err.Error()
				}
				verdict := domain.CompareAssignment(a, obs)
				b := PlacementBranchWatch{Dir: dir, Tier: tier, Verdict: verdict}
				if confirmedVerdict(verdict.Kind) {
					if free, size, serr := env.observePlacementSpace(ctx, dir); serr == nil {
						b.FreeBytes, b.SizeBytes = free, size
					}
				}
				w.Branches = append(w.Branches, b)
			}
		}
		addTier("primary", r.Rule.Primary.Directories)
		if r.Rule.Secondary != nil {
			addTier("secondary", r.Rule.Secondary.Directories)
		}
		w.ViewOK, w.ViewReason = env.placementView(w.ClientPath, r.ID, want)
		out = append(out, w)
	}
	return out, nil
}

// WatchPlacementRules reports, for each active rule given with its approved
// assignments, whether the storage under every branch is still the approved
// storage and whether the view at the client path is mounted with exactly the
// recorded branches. It changes nothing.
//
// The demo machine mounts no placement view, so it says so; a rule whose
// branches stand on the demo machine's own pools reads back as the storage
// recorded for them, because the demo machine's observation is the one that
// recorded it.
func (m *MockHost) WatchPlacementRules(ctx context.Context, rules []PlacementWatchRule) ([]PlacementRuleWatch, error) {
	return watchPlacementRules(ctx, rules, mockPlacementWatchEnv{e: m.storageEnv()})
}

// mockPlacementWatchEnv answers a watch from the demo machine's state: the
// same observation activation would have recorded, and a mount table that
// never carries a placement view.
type mockPlacementWatchEnv struct{ e mockStorageEnv }

func (m mockPlacementWatchEnv) observePlacementDir(_ context.Context, dir string) (domain.ObservedAssignment, error) {
	return m.e.observePlacementDir(dir)
}

// The demo machine's filesystems report these: plausible numbers, so a
// watched demo branch shows a fullness meter like a real machine's would.
const (
	demoFreeBytes = 480 << 30
	demoSizeBytes = 960 << 30
)

func (m mockPlacementWatchEnv) observePlacementSpace(_ context.Context, _ string) (int64, int64, error) {
	return demoFreeBytes, demoSizeBytes, nil
}

// confirmedVerdict reports whether the verdict confirms the approved
// filesystem is the one mounted under the directory: it is, possibly with a
// member gone or the mount read-only. Only then is a free-space reading of
// the directory a reading of the approved filesystem.
func confirmedVerdict(kind domain.VerdictKind) bool {
	return kind == domain.VerdictSame || kind == domain.VerdictDegraded || kind == domain.VerdictReadOnly
}

func (m mockPlacementWatchEnv) placementView(clientPath, ruleID string, _ []string) (bool, string) {
	for _, line := range strings.Split(m.e.placementMountTable(), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != clientPath {
			continue
		}
		if f[2] != "fuse.mergerfs" && f[2] != "mergerfs" {
			return false, fmt.Sprintf("%s is mounted as %s, not as the mergerfs view the rule's activation would make", clientPath, f[2])
		}
		return false, fmt.Sprintf("the demo machine cannot tell what the view at %s serves", clientPath)
	}
	return false, fmt.Sprintf("%s is not mounted: the demo machine mounts no placement view", clientPath)
}
