//go:build linux

package driver

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// moveEnv is the activation fixture machine with a saved, active rule over
// its two branches, approved as they are observed now.
type moveEnv struct {
	*fakeEnv
	saved   SavedPlacementRule
	conf    string
	confErr error
	blocked []string
}

func newMoveEnv() *moveEnv {
	env := activationEnv()
	var approved []domain.ApprovedAssignment
	for _, dir := range []string{"/mnt/fast/imports", "/mnt/array/imports"} {
		approved = append(approved, env.observed[dir].ApprovedAssignment)
	}
	return &moveEnv{fakeEnv: env, saved: SavedPlacementRule{ID: "01RULE", Revision: 3, State: "active", Rule: placementTestRule(), Approved: approved}}
}

func (e *moveEnv) savedPlacementRule(id string) (SavedPlacementRule, error) {
	if id != e.saved.ID {
		return SavedPlacementRule{}, errors.New("no such rule")
	}
	return e.saved, nil
}

func (e *moveEnv) placementJournalDir(ruleID string) (string, error) {
	return "/var/lib/diskyardd/placement-handoffs/" + ruleID, nil
}

func (e *moveEnv) placementSnapRAIDConf() (string, error) { return e.conf, e.confErr }

func (e *moveEnv) placementBlockedHandoffs(placementMoveJob) ([]string, int, error) {
	return e.blocked, 0, nil
}

func moveReq(rev int64) domain.StorageOpRequest {
	return domain.StorageOpRequest{Kind: "placement", Action: "move", Placement: &domain.PlacementRequest{RuleID: "01RULE", Revision: rev}}
}

func moveSpecOf(t *testing.T, p domain.StoragePlan) placementMoveSpec {
	t.Helper()
	if len(p.Steps) != 1 || p.Steps[0].Op != placementMoveOp {
		t.Fatalf("steps %+v", p.Steps)
	}
	var spec placementMoveSpec
	if err := json.Unmarshal([]byte(p.Steps[0].Text), &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

func TestPlacementMovePlan(t *testing.T) {
	env := newMoveEnv()
	p, err := plan(t, env, moveReq(3))
	if err != nil {
		t.Fatal(err)
	}
	spec := moveSpecOf(t, p)
	if p.ConfirmPhrase != "move /srv/imports" || spec.RuleID != "01RULE" || spec.Revision != 3 || spec.Parity ||
		!slices.Equal(spec.Devices, []string{"/dev/nvme0n1", "/dev/sda1"}) || len(spec.Branches) != 2 || spec.Branches[0].DirInode != 107 {
		t.Fatalf("plan %+v spec %+v", p, spec)
	}

	// SnapRAID covering the secondary keeps recovery copies and reserves the array.
	env.conf = "parity /mnt/parity/snapraid.parity\ndata d1 /mnt/array\n"
	p, err = plan(t, env, moveReq(3))
	if spec = moveSpecOf(t, p); err != nil || !spec.Parity || !slices.Contains(spec.Pools, "array") || !strings.Contains(strings.Join(p.Warnings, " "), "SnapRAID") {
		t.Fatalf("parity %+v %v", spec, err)
	}
	env.conf, env.confErr = "", errors.New("permission denied")
	if p, err = plan(t, env, moveReq(3)); err != nil || !moveSpecOf(t, p).Parity {
		t.Fatalf("unreadable SnapRAID settings must count as parity: %v", err)
	}
}

func TestPlacementMovePlanWarnsOfOtherPools(t *testing.T) {
	env := newMoveEnv()
	env.pools = []placementPool{{Mount: "/mnt/pool", Dirs: []string{"/mnt/array/imports"}, Shown: []string{"/mnt/pool/imports"}}}
	p, err := plan(t, env, moveReq(3))
	if err != nil {
		t.Fatal(err)
	}
	if want := "The pool at /mnt/pool also shows /mnt/array/imports. While files move, that folder is empty and read-only in the pool too."; !slices.Contains(p.Warnings, want) {
		t.Errorf("warnings %q", p.Warnings)
	}
	// A scheduled run that may not close the folder never gets past the pool.
	req := moveReq(3)
	req.Placement.Unattended = true
	if p, err = plan(t, env, req); err != nil || !slices.Contains(p.Warnings, "The pool at /mnt/pool also shows /mnt/array/imports, so this run is skipped unless it may close the folder.") {
		t.Errorf("check-only warnings %q %v", p.Warnings, err)
	}
}

func TestPlacementMovePlanRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*moveEnv)
		want   string
	}{
		"stale revision": {func(e *moveEnv) { e.saved.Revision = 4 }, "revision 4 now"},
		"not active":     {func(e *moveEnv) { e.saved.State = "paused" }, "only an active rule moves files"},
		"direction off":  {func(e *moveEnv) { e.saved.Rule.Direction = "off" }, "moves no files"},
		"no approval":    {func(e *moveEnv) { e.saved.Approved = e.saved.Approved[:1] }, "no approved storage"},
		"disk swapped": {func(e *moveEnv) {
			o := e.observed["/mnt/array/imports"]
			o.FSUUID = "bbbb1111-2222-4333-8444-000000000000"
			e.observed["/mnt/array/imports"] = o
		}, "not its approved storage"},
		"off the parity-protected disk": {func(e *moveEnv) {
			e.conf = "parity /mnt/parity/snapraid.parity\ndata d1 /mnt/array\n"
			e.saved.Rule.Direction = "to_primary"
			e.saved.Rule.RecoveryTargetBytes = e.saved.Rule.Primary.ReserveBytes + 1
		}, "SnapRAID protects /mnt/array/imports but not /mnt/fast/imports"},
		"blocked handoffs": {func(e *moveEnv) { e.blocked = []string{"a.raw: kept"} }, "need review"},
	} {
		t.Run(name, func(t *testing.T) {
			env := newMoveEnv()
			tc.change(env)
			p, err := plan(t, env, moveReq(3))
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(p.Steps) != 0 {
				t.Fatalf("got %v (%d steps), want %q", err, len(p.Steps), tc.want)
			}
		})
	}
	if _, err := plan(t, plainEnv{newFakeEnv()}, moveReq(3)); err == nil {
		t.Fatal("a machine that cannot read saved rules planned a move")
	}
}

// A running operation on a disk either tier is on holds a move back, and a
// running move holds back an operation on its disks.
func TestPlacementMoveReservesBothTiers(t *testing.T) {
	p, err := plan(t, newMoveEnv(), moveReq(3))
	if err != nil {
		t.Fatal(err)
	}
	k := &fakeKernel{release: make(chan struct{})}
	defer close(k.release)
	s := newStorageOperations(k.hooks(), "", 5*time.Millisecond)
	if _, err := startOp(t, s, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sda1"}}, domain.StoragePlan{Steps: []domain.StorageStep{{Op: "await"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := startOp(t, s, moveReq(3), p); err == nil || !strings.Contains(err.Error(), "disk /dev/sda1 is busy") {
		t.Fatalf("a move started on a disk in use: %v", err)
	}
	s2 := newStorageOperations(k.hooks(), "", 5*time.Millisecond)
	p.Steps = append(p.Steps, domain.StorageStep{Op: "await"})
	op, err := startOp(t, s2, moveReq(3), p)
	if err != nil || !slices.Contains(op.Devices, "/dev/nvme0n1") {
		t.Fatalf("%+v %v", op, err)
	}
	if _, err := startOp(t, s2, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/nvme0n1"}}, domain.StoragePlan{}); err == nil {
		t.Fatal("a disk under a running move was handed to another operation")
	}
}
