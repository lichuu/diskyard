package driver

// The watch answers, for each rule, a verdict per branch and the state of the
// view. These tests watch the wiring: every verdict CompareAssignment gives
// reaches the branch it belongs to with its tier and directory, a branch with
// no recorded storage or a failed reading is never silently "same", the view
// reason is passed through, and the demo machine reports what it records as
// the same storage and mounts no view it does not have.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

type fakeWatchEnv struct {
	obs        map[string]domain.ObservedAssignment
	errs       map[string]error
	space      map[string][2]int64 // per directory: free bytes, size bytes; absent means the reading failed
	gotWant    [][]string
	viewOK     bool
	viewReason string
}

func (f *fakeWatchEnv) observePlacementDir(_ context.Context, dir string) (domain.ObservedAssignment, error) {
	if err, ok := f.errs[dir]; ok {
		return domain.ObservedAssignment{}, err
	}
	return f.obs[dir], nil
}

func (f *fakeWatchEnv) observePlacementSpace(_ context.Context, dir string) (int64, int64, error) {
	v, ok := f.space[dir]
	if !ok {
		return 0, 0, fmt.Errorf("no filesystem under %s", dir)
	}
	return v[0], v[1], nil
}

func (f *fakeWatchEnv) placementView(_ string, _ string, want []string) (bool, string) {
	f.gotWant = append(f.gotWant, want)
	return f.viewOK, f.viewReason
}

// mountedObs is what a directory that is its own mount of a plain ext4
// filesystem looks like: the pair a CompareAssignment can call the same.
func mountedObs(dir, uuid string) domain.ObservedAssignment {
	return domain.ObservedAssignment{
		ApprovedAssignment: domain.ApprovedAssignment{
			DirPath: dir, MountPoint: dir, MountSource: "/dev/demo", FSType: "ext4", FSUUID: uuid, PoolKind: "single",
		},
		Found:    true,
		OwnMount: true,
	}
}

func TestWatchPlacementBranchVerdictsAndOrder(t *testing.T) {
	env := &fakeWatchEnv{obs: map[string]domain.ObservedAssignment{}}
	// The approved pair is the observed one, so this branch is the same.
	same := mountedObs("/mnt/fast/a", "uuid-a")
	env.obs["/mnt/fast/a"] = same
	// A different filesystem uuid at the same path is wrong: approved says
	// uuid-a, the machine now sees uuid-other.
	env.obs["/mnt/slow/b"] = mountedObs("/mnt/slow/b", "uuid-other")
	rules := []PlacementWatchRule{{
		ID:   "r1",
		Rule: domain.PlacementRule{ClientPath: "/srv/imports", Primary: domain.PlacementTier{Directories: []string{"/mnt/fast/a", "/mnt/slow/b"}}, Direction: "off"},
		Approved: []domain.ApprovedAssignment{
			same.ApprovedAssignment,
			{DirPath: "/mnt/slow/b", MountPoint: "/mnt/slow/b", FSType: "ext4", FSUUID: "uuid-a", PoolKind: "single"},
		},
	}}

	// A secondary tier too, to watch the order and the tier names.
	rules[0].Rule.Secondary = &domain.PlacementTier{Directories: []string{"/mnt/slow/c"}}
	env.obs["/mnt/slow/c"] = domain.ObservedAssignment{} // not found at all
	rules[0].Approved = append(rules[0].Approved, domain.ApprovedAssignment{DirPath: "/mnt/slow/c", FSType: "ext4", FSUUID: "uuid-c"})

	out, err := watchPlacementRules(context.Background(), rules, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("want 1 rule watch, got %d", len(out))
	}
	w := out[0]
	if w.ClientPath != "/srv/imports" || w.ID != "r1" {
		t.Fatalf("rule identity lost: %+v", w)
	}
	if len(w.Branches) != 3 {
		t.Fatalf("want 3 branches, got %d", len(w.Branches))
	}
	wantKinds := []domain.VerdictKind{domain.VerdictSame, domain.VerdictWrong, domain.VerdictMissing}
	wantTiers := []string{"primary", "primary", "secondary"}
	wantDirs := []string{"/mnt/fast/a", "/mnt/slow/b", "/mnt/slow/c"}
	for i, b := range w.Branches {
		if b.Verdict.Kind != wantKinds[i] || b.Tier != wantTiers[i] || b.Dir != wantDirs[i] {
			t.Errorf("branch %d: got %s/%s/%s, want %s/%s/%s", i, b.Dir, b.Tier, b.Verdict.Kind, wantDirs[i], wantTiers[i], wantKinds[i])
		}
	}
	// The view is asked for the recorded branches, in rule order.
	if len(env.gotWant) != 1 || strings.Join(env.gotWant[0], ",") != "/mnt/fast/a,/mnt/slow/b,/mnt/slow/c" {
		t.Errorf("view asked for %v", env.gotWant)
	}
}

func TestWatchPlacementVerdictsCarryThrough(t *testing.T) {
	// One approved assignment and one observation per verdict kind, each
	// built so CompareAssignment answers exactly that kind.
	approvedSame := mountedObs("/mnt/x", "uuid").ApprovedAssignment
	cases := []struct {
		name string
		obs  domain.ObservedAssignment
		want domain.VerdictKind
	}{
		{"same", mountedObs("/mnt/x", "uuid"), domain.VerdictSame},
		{"wrong", mountedObs("/mnt/x", "other"), domain.VerdictWrong},
		{"missing", domain.ObservedAssignment{ApprovedAssignment: domain.ApprovedAssignment{DirPath: "/mnt/x"}}, domain.VerdictMissing},
		{"not-mounted", func() domain.ObservedAssignment {
			o := mountedObs("/mnt/x", "other")
			o.OwnMount = false
			o.MountPoint = "/"
			return o
		}(), domain.VerdictNotMounted},
		{"ambiguous", func() domain.ObservedAssignment {
			o := mountedObs("/mnt/x", "uuid")
			o.Problem = "the machine could not say"
			return o
		}(), domain.VerdictAmbiguous},
		{"degraded", func() domain.ObservedAssignment {
			o := mountedObs("/mnt/x", "uuid")
			o.PoolKind = "btrfs"
			return o
		}(), domain.VerdictDegraded},
		{"read-only", func() domain.ObservedAssignment {
			o := mountedObs("/mnt/x", "uuid")
			o.ReadOnly = true
			return o
		}(), domain.VerdictReadOnly},
	}
	// The degraded case needs an approved pool with a member the machine no
	// longer holds; build that pair apart from the table.
	degradedApproved := approvedSame
	degradedApproved.PoolKind = "btrfs"
	degradedApproved.Members = []domain.AssignmentMember{{DevicePath: "/dev/demo1", ByID: "by-id-one", SizeBytes: 100}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			approved := approvedSame
			obs := tc.obs
			if tc.name == "degraded" {
				approved = degradedApproved
				obs.PoolKind = "btrfs"
				obs.PoolDegraded = true
			}
			env := &fakeWatchEnv{obs: map[string]domain.ObservedAssignment{"/mnt/x": obs}}
			out, _ := watchPlacementRules(context.Background(), []PlacementWatchRule{{
				ID:       "r",
				Rule:     domain.PlacementRule{ClientPath: "/srv/x", Primary: domain.PlacementTier{Directories: []string{"/mnt/x"}}, Direction: "off"},
				Approved: []domain.ApprovedAssignment{approved},
			}}, env)
			if len(out) != 1 || len(out[0].Branches) != 1 {
				t.Fatalf("want one branch, got %+v", out)
			}
			got := out[0].Branches[0].Verdict
			if got.Kind != tc.want {
				t.Fatalf("verdict %s, want %s (%s)", got.Kind, tc.want, got.Reason)
			}
			if tc.want != domain.VerdictSame && got.Reason == "" {
				t.Fatal("a verdict that is not same must carry a reason")
			}
		})
	}
}

func TestWatchPlacementUnrecordedBranchAndFailedReading(t *testing.T) {
	env := &fakeWatchEnv{
		obs:  map[string]domain.ObservedAssignment{},
		errs: map[string]error{"/mnt/broken": context.DeadlineExceeded},
	}
	rule := PlacementWatchRule{
		ID:   "r",
		Rule: domain.PlacementRule{ClientPath: "/srv/x", Primary: domain.PlacementTier{Directories: []string{"/mnt/unrecorded", "/mnt/broken"}}, Direction: "off"},
		// Only the broken branch has recorded storage, so the reading that
		// fails is the one compared, not the unrecorded one.
		Approved: []domain.ApprovedAssignment{{DirPath: "/mnt/broken", MountPoint: "/mnt/broken", FSType: "ext4", FSUUID: "uuid"}},
	}
	out, err := watchPlacementRules(context.Background(), []PlacementWatchRule{rule}, env)
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range out[0].Branches {
		if b.Verdict.Kind != domain.VerdictAmbiguous {
			t.Errorf("branch %d (%s): got %s, want ambiguous — nothing unconfirmed may read as approved", i, b.Dir, b.Verdict.Kind)
		}
	}
	if !strings.Contains(out[0].Branches[0].Verdict.Reason, "no recorded approved storage") {
		t.Errorf("unrecorded branch reason: %q", out[0].Branches[0].Verdict.Reason)
	}
	if !strings.Contains(out[0].Branches[1].Verdict.Reason, "deadline exceeded") {
		t.Errorf("failed reading reason: %q", out[0].Branches[1].Verdict.Reason)
	}
}

func TestWatchPlacementViewReasonPassesThrough(t *testing.T) {
	env := &fakeWatchEnv{obs: map[string]domain.ObservedAssignment{}, viewReason: "the view did not come up"}
	out, _ := watchPlacementRules(context.Background(), []PlacementWatchRule{{
		ID:   "r",
		Rule: domain.PlacementRule{ClientPath: "/srv/x", Primary: domain.PlacementTier{Directories: []string{"/mnt/x"}}, Direction: "off"},
	}}, env)
	if out[0].ViewOK {
		t.Fatal("view reported OK against the fake's refusal")
	}
	if out[0].ViewReason != "the view did not come up" {
		t.Fatalf("view reason lost: %q", out[0].ViewReason)
	}
}

// The demo machine records its own storage through the same observation the
// watch reads back, so a rule whose branches were approved there reads as the
// same storage; and because the demo mounts no placement view, it says the
// view is not up instead of pretending it verified one.
func TestMockWatchPlacementReportsDemoRulesAsSame(t *testing.T) {
	m := NewMock()
	env := m.storageEnv()
	primary, err := env.observePlacementDir("/mnt/disk1")
	if err != nil {
		t.Fatal(err)
	}
	secondary, err := env.observePlacementDir("/mnt/disk2")
	if err != nil {
		t.Fatal(err)
	}
	if !primary.Found || !secondary.Found {
		t.Fatalf("the demo machine should have /mnt/disk1 and /mnt/disk2 mounted: %+v %+v", primary, secondary)
	}
	out, err := m.WatchPlacementRules(context.Background(), []PlacementWatchRule{{
		ID:       "demo1",
		Rule:     domain.PlacementRule{ClientPath: "/srv/imports", Primary: domain.PlacementTier{Directories: []string{"/mnt/disk1"}}, Secondary: &domain.PlacementTier{Directories: []string{"/mnt/disk2"}}, Direction: "off"},
		Approved: []domain.ApprovedAssignment{primary.ApprovedAssignment, secondary.ApprovedAssignment},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || len(out[0].Branches) != 2 {
		t.Fatalf("want one rule with two branches, got %+v", out)
	}
	for _, b := range out[0].Branches {
		if b.Verdict.Kind != domain.VerdictSame {
			t.Errorf("branch %s: %s (%s), want same", b.Dir, b.Verdict.Kind, b.Verdict.Reason)
		}
	}
	if out[0].ViewOK {
		t.Error("the demo machine claims a placement view it does not mount")
	}
	if !strings.Contains(out[0].ViewReason, "not mounted") {
		t.Errorf("view reason: %q", out[0].ViewReason)
	}
}

func TestMockWatchPlacementNoRules(t *testing.T) {
	out, err := NewMock().WatchPlacementRules(context.Background(), nil)
	if err != nil || len(out) != 0 {
		t.Fatalf("no rules must watch to nothing: %v %+v", err, out)
	}
}

// A demo rule whose client path holds another filesystem is told what is
// really there, and a path that is a mergerfs mount of the demo is not
// mistaken for a placement view.
func TestMockWatchPlacementHonestAboutItsOwnMounts(t *testing.T) {
	m := NewMock()
	out, err := m.WatchPlacementRules(context.Background(), []PlacementWatchRule{{
		ID:       "demo2",
		Rule:     domain.PlacementRule{ClientPath: "/srv/storage", Primary: domain.PlacementTier{Directories: []string{"/mnt/disk9"}}, Direction: "off"},
		Approved: []domain.ApprovedAssignment{{DirPath: "/mnt/disk9", MountPoint: "/mnt/disk9", FSType: "ext4", FSUUID: "uuid-gone"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	w := out[0]
	if w.Branches[0].Verdict.Kind != domain.VerdictMissing {
		t.Errorf("a directory the demo never had: %s (%s)", w.Branches[0].Verdict.Kind, w.Branches[0].Verdict.Reason)
	}
	if w.ViewOK || !strings.Contains(w.ViewReason, "cannot tell") {
		t.Errorf("the demo's own mergerfs mount is not a placement view: ok=%v reason=%q", w.ViewOK, w.ViewReason)
	}
}

// The watch carries one statfs of the filesystem under a branch — its free
// and total size — but only for a branch the verdict confirms: a wrong or a
// missing mount leaves both zero, so a view shows no meter rather than a
// number for the wrong filesystem.
func TestWatchPlacementBranchSpace(t *testing.T) {
	const gib = int64(1024 * 1024 * 1024)
	ro := mountedObs("/mnt/fast/ro", "uuid-ro")
	ro.ReadOnly = true
	env := &fakeWatchEnv{
		obs: map[string]domain.ObservedAssignment{
			"/mnt/fast/a":  mountedObs("/mnt/fast/a", "uuid-a"),
			"/mnt/slow/b":  mountedObs("/mnt/slow/b", "uuid-other"),
			"/mnt/slow/c":  {},
			"/mnt/fast/ro": ro,
		},
		space: map[string][2]int64{
			"/mnt/fast/a":  {400 * gib, 900 * gib},
			"/mnt/slow/b":  {1 * gib, 2 * gib},
			"/mnt/slow/c":  {3 * gib, 4 * gib},
			"/mnt/fast/ro": {5 * gib, 6 * gib},
		},
	}
	rules := []PlacementWatchRule{{
		ID: "r1",
		Rule: domain.PlacementRule{
			ClientPath: "/srv/imports",
			Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/a", "/mnt/fast/ro"}},
			Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/slow/b", "/mnt/slow/c"}},
			Direction:  "off",
		},
		Approved: []domain.ApprovedAssignment{
			mountedObs("/mnt/fast/a", "uuid-a").ApprovedAssignment,
			ro.ApprovedAssignment,
			{DirPath: "/mnt/slow/b", MountPoint: "/mnt/slow/b", FSType: "ext4", FSUUID: "uuid-a", PoolKind: "single"},
			{DirPath: "/mnt/slow/c", FSType: "ext4", FSUUID: "uuid-c"},
		},
	}}

	out, err := watchPlacementRules(context.Background(), rules, env)
	if err != nil {
		t.Fatal(err)
	}
	branches := out[0].Branches
	if len(branches) != 4 {
		t.Fatalf("want 4 branches, got %d", len(branches))
	}
	fast := branches[0]
	if fast.Verdict.Kind != domain.VerdictSame {
		t.Fatalf("fast verdict = %s, want same", fast.Verdict.Kind)
	}
	if fast.FreeBytes != 400*gib || fast.SizeBytes != 900*gib {
		t.Errorf("fast carries %d free of %d, want %d free of %d", fast.FreeBytes, fast.SizeBytes, 400*gib, 900*gib)
	}
	// A read-only mount is still the approved filesystem, so its reading
	// stands.
	roB := branches[1]
	if roB.Verdict.Kind != domain.VerdictReadOnly {
		t.Fatalf("ro verdict = %s, want read-only", roB.Verdict.Kind)
	}
	if roB.FreeBytes != 5*gib || roB.SizeBytes != 6*gib {
		t.Errorf("ro carries %d free of %d, want %d free of %d", roB.FreeBytes, roB.SizeBytes, 5*gib, 6*gib)
	}
	for _, b := range branches[2:] {
		if b.FreeBytes != 0 || b.SizeBytes != 0 {
			t.Errorf("%s is %s but carries %d free of %d, want nothing", b.Dir, b.Verdict.Kind, b.FreeBytes, b.SizeBytes)
		}
	}
}
