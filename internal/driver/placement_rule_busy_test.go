//go:build linux

package driver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// ruleOp is an operation of a saved rule that runs until the kernel is
// released: the request the server sends and a plan as the agent makes it.
func ruleOp(t *testing.T, action, rule, folder string) (domain.StorageOpRequest, domain.StoragePlan) {
	t.Helper()
	r := placementTestRule()
	r.ClientPath = folder
	q := &domain.PlacementRequest{RuleID: rule, Revision: 4}
	if action == "activate" {
		q.Proposed = &r
	} else {
		q.Saved = &domain.SavedPlacement{State: "active", Rule: r}
	}
	req := domain.StorageOpRequest{Kind: "placement", Action: action, Placement: q}
	p := domain.StoragePlan{Summary: action + " " + folder}
	if action == "move" {
		text, err := json.Marshal(placementMoveSpec{RuleID: rule, Devices: []string{"/dev/" + rule}})
		if err != nil {
			t.Fatal(err)
		}
		p.Steps = append(p.Steps, domain.StorageStep{Op: placementMoveOp, Text: string(text)})
	}
	p.Steps = append(p.Steps, domain.StorageStep{Description: "Go on", Op: "await"})
	return req, p
}

// A drain or detach that ran beside a move opened the folder, or took it away,
// while its files were being moved.
func TestARuleHasOneOperationAtATime(t *testing.T) {
	t.Parallel()
	actions := []string{"move", "drain", "detach", "activate"}
	for _, first := range actions {
		k := &fakeKernel{release: make(chan struct{})}
		s := newStorageOperations(k.hooks(), "", 5*time.Millisecond)
		req, p := ruleOp(t, first, "r1", "/srv/w")
		op, err := startOp(t, s, req, p)
		if err != nil {
			t.Fatal(err)
		}
		for _, second := range actions {
			req, p := ruleOp(t, second, "r1", "/srv/w")
			taken := false
			_, err := s.start(func() (domain.StorageOpRequest, error) { return req, nil },
				func() (domain.StoragePlan, domain.StorageOpRequest, error) { taken = true; return p, req, nil })
			want := `folder /srv/w is busy: "` + first + ` /srv/w" is running (started ` + op.StartedAt + `). Wait for it to finish or stop it first.`
			if !errors.Is(err, domain.ErrStorageBusy) || err.Error() != want || taken {
				t.Errorf("%s beside %s: %v (plan used up: %v)", second, first, err, taken)
			}
		}
		// The view is a mergerfs mount, and can be changed as one.
		if _, err := startOp(t, s, domain.StorageOpRequest{Kind: "mergerfs", Action: "remove_disk", Pool: "w", TargetMember: "/mnt/slow/w"},
			domain.StoragePlan{Steps: []domain.StorageStep{{Op: "branches", File: "/srv/w", Text: "-/mnt/slow/w"}}}); !errors.Is(err, domain.ErrStorageBusy) {
			t.Errorf("a branch of the view removed beside %s: %v", first, err)
		}
		if _, err := startOp(t, s, domain.StorageOpRequest{Kind: "mergerfs", Action: "destroy_pool", Pool: "w"},
			domain.StoragePlan{Mountpoints: []string{"/srv/w"}, Steps: []domain.StorageStep{{Op: "await"}}}); !errors.Is(err, domain.ErrStorageBusy) {
			t.Errorf("the view removed beside %s: %v", first, err)
		}
		req, p = ruleOp(t, "drain", "r2", "/srv/v")
		other, err := startOp(t, s, req, p)
		if err != nil {
			t.Errorf("another rule beside %s: %v", first, err)
		}
		// However it ends, the rule is free again.
		if _, err := s.stop(op.ID); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s, op.ID, "stopped")
		req, p = ruleOp(t, "detach", "r1", "/srv/w")
		again, err := startOp(t, s, req, p)
		if err != nil {
			t.Errorf("after %s was stopped: %v", first, err)
		}
		close(k.release)
		waitStatus(t, s, other.ID, "ok")
		waitStatus(t, s, again.ID, "ok")
	}
}

func TestARuleIsFreeAfterAFailure(t *testing.T) {
	t.Parallel()
	hooks := (&fakeKernel{}).hooks()
	hooks.run = func(context.Context, opRef, domain.StorageStep, io.Writer) error { return errors.New("no") }
	s := newStorageOperations(hooks, "", 5*time.Millisecond)
	for range 2 {
		req, p := ruleOp(t, "drain", "r1", "/srv/w")
		p.Undo = p.Steps
		op, err := startOp(t, s, req, p)
		if err != nil {
			t.Fatal(err)
		}
		waitStatus(t, s, op.ID, "failed")
	}
}

// A record of a version that did not reserve rules, cut short by a restart:
// it holds nothing, with or without the keys of this version.
func TestARuleIsFreeAfterARestart(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "ops.json")
	for _, pools := range [][]string{nil, {"folder:/srv/w", "rule:r1", "zfs:fast"}} {
		req, p := ruleOp(t, "move", "r1", "/srv/w")
		raw, err := json.Marshal([]savedOp{{Req: req, StorageOperation: domain.StorageOperation{ID: "old", Kind: "placement", Action: "move",
			Status: "running", Step: "Move", StepIndex: 1, StepCount: 1, Steps: p.Steps[:1], Pools: pools}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		k := &fakeKernel{release: make(chan struct{})}
		close(k.release)
		s := newStorageOperations(k.hooks(), file, 5*time.Millisecond)
		req, p = ruleOp(t, "drain", "r1", "/srv/w")
		op, err := startOp(t, s, req, p)
		if err != nil {
			t.Fatalf("reserved %v before the restart: %v", pools, err)
		}
		waitStatus(t, s, op.ID, "ok")
	}
}

// After a sync the kept copies of every rule are looked at, with its journal:
// not beside a move of the rule, and no move starts meanwhile.
func TestASyncHoldsARuleWhileItReleasesCopies(t *testing.T) {
	t.Parallel()
	k := &fakeKernel{release: make(chan struct{})}
	s := newStorageOperations(k.hooks(), "", 5*time.Millisecond)
	sync, err := startOp(t, s, domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "array"},
		domain.StoragePlan{Summary: "Sync", Steps: []domain.StorageStep{{Op: "await"}}})
	if err != nil {
		t.Fatal(err)
	}
	release, why := s.hold(sync.ID, domain.PlacementRuleKey("r1"))
	if why != "" {
		t.Fatal(why)
	}
	req, p := ruleOp(t, "move", "r1", "/srv/w")
	if _, err := startOp(t, s, req, p); !errors.Is(err, domain.ErrStorageBusy) || !strings.Contains(err.Error(), `"Sync" is running`) {
		t.Fatalf("a move while the copies are released: %v", err)
	}
	release()
	move, err := startOp(t, s, req, p)
	if err != nil {
		t.Fatalf("a move beside the rest of the sync: %v", err)
	}
	if _, why := s.hold(sync.ID, domain.PlacementRuleKey("r1")); !strings.Contains(why, `"move /srv/w" is running`) {
		t.Fatalf("copies released beside a move: %q", why)
	}
	close(k.release)
	waitStatus(t, s, move.ID, "ok")
	waitStatus(t, s, sync.ID, "ok")
}

func TestParityReleaseLeavesARuleThatIsHeld(t *testing.T) {
	f, s, deps := parityMoved(t)
	s.sync(t)
	deps.hold = func() (func(), string) { return nil, "folder /srv/imports is busy" }
	if _, err := releaseCoveredCopies(context.Background(), f.journal, deps); err == nil || f.kept(t) != 4 {
		t.Fatalf("released beside a move: %v, %d kept", err, f.kept(t))
	}
	freed := false
	deps.hold = func() (func(), string) { return func() { freed = true }, "" }
	if r := f.releaseCovered(t, deps); r.released != 4 || !freed {
		t.Fatalf("%+v, freed %v", r, freed)
	}
}

// A window a failed move left behind remembers the branches from before the
// drain. Put back later, it would undo the drain.
func TestADrainPutsBackTheWindowOfAnEarlierMove(t *testing.T) {
	newTestGate(t)
	for _, tc := range []struct{ action, rule, want string }{
		{"drain", "01RULE", "could not be put back"},
		{"detach", "01RULE", "could not be put back"},
		{"drain", "r2", "no longer safe to run"},
	} {
		h := NewLinux()
		dir := t.TempDir()
		h.opsFile = filepath.Join(dir, storageOpsFile)
		if err := h.placementGate().writeRecord(placementGateRecord{RuleID: tc.rule, ClientPath: filepath.Join(dir, "gone"), FSName: "placement-" + tc.rule}); err != nil {
			t.Fatal(err)
		}
		env := newOperateEnv()
		p, err := h.plans.make(env, operateReq(tc.action, savedActive(env)))
		if err != nil {
			t.Fatal(err)
		}
		confirm := domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}
		if _, err := h.StartStoragePlan(context.Background(), confirm); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s with a window of %s left behind: %v", tc.action, tc.rule, err)
		}
		// The plan is still there once the window could be put back.
		if _, err := h.plans.peek(confirm); (err == nil) != (tc.rule == "01RULE") {
			t.Errorf("%s with a window of %s left behind, the plan: %v", tc.action, tc.rule, err)
		}
	}
}
