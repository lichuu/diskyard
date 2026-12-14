package driver

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// An activation records the rule and the approved storage on the operation,
// and the record survives a diskyardd restart: the web finishes the rule
// from the record alone, even when it was down while the run happened.
func TestPlacementActivationIsRecordedOnTheOperationAndSurvivesARestart(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "ops.json")
	k := &fakeKernel{release: make(chan struct{})}
	close(k.release)
	s := newStorageOperations(k.hooks(), file, 5*time.Millisecond)

	req := domain.StorageOpRequest{Action: "activate", Kind: "placement",
		Placement: &domain.PlacementRequest{RuleID: "pl_deadbeef", Revision: 4}}
	plan := domain.StoragePlan{Action: "activate", Kind: "placement",
		Summary: "Put the placement view over 2 branches at /srv/imports",
		Steps: []domain.StorageStep{
			{Description: "Make the view directory", Program: "mkdir", Args: []string{"/srv/imports"}},
		},
		Undo: []domain.StorageStep{
			{Description: "Take the folder back", Program: "rmdir", Args: []string{"/srv/imports"}},
		},
		ApprovedAssignments: []domain.ApprovedAssignment{
			{DirPath: "/mnt/tank/imports", FSType: "zfs", DatasetID: "demo-ds"},
			{DirPath: "/mnt/disk1/imports", FSType: "ext4", FSUUID: "demo-fs"},
		}}
	op, err := startOp(t, s, req, plan)
	if err != nil {
		t.Fatal(err)
	}
	// Wait for the run to end, not just to read ok: the record a restart
	// reads is saved after the status changes in memory.
	done, err := s.wait(context.Background(), op.ID)
	if err != nil || done.Status != "ok" {
		t.Fatalf("run: %+v %v", done, err)
	}
	if done.Placement == nil || done.Placement.RuleID != "pl_deadbeef" || done.Placement.Revision != 4 ||
		len(done.Placement.Assignments) != 2 || done.Placement.Assignments[1].DirPath != "/mnt/disk1/imports" {
		t.Fatalf("operation did not carry the activation: %+v", done.Placement)
	}

	// A restart: the record is what the new registry reads.
	s2 := newStorageOperations(k.hooks(), file, 0)
	again, err := s2.get(op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != "ok" || again.Placement == nil || again.Placement.RuleID != "pl_deadbeef" ||
		again.Placement.Revision != 4 || len(again.Placement.Assignments) != 2 {
		t.Fatalf("after restart: %+v %v", again, err)
	}

	// Every other operation carries nothing.
	scrub, err := startOp(t, s2, domain.StorageOpRequest{Action: "scrub_pool", Kind: "mdadm", Pool: "md100"},
		domain.StoragePlan{Summary: "Scrub mdadm pool md100",
			Steps: []domain.StorageStep{{Description: "Wait for the check", Op: "await", Text: "md100"}}})
	if err != nil {
		t.Fatal(err)
	}
	if scrubEnd := waitStatus(t, s2, scrub.ID, "ok"); scrubEnd.Placement != nil {
		t.Fatalf("a scrub carried a placement: %+v", scrubEnd.Placement)
	}
}

// The record gate itself: only an activation plan of a named saved rule
// carries one. A preview (no rule id yet) and a non-activate plan of a named
// rule both carry none.
func TestOperationPlacementOnlyRecordsActivations(t *testing.T) {
	req := domain.StorageOpRequest{Action: "activate", Kind: "placement",
		Placement: &domain.PlacementRequest{RuleID: "pl_deadbeef", Revision: 4}}
	plan := domain.StoragePlan{Action: "activate", Kind: "placement"}
	got := operationPlacement(req, plan)
	if got == nil || got.RuleID != "pl_deadbeef" || got.Revision != 4 {
		t.Fatalf("activation was not recorded: %+v", got)
	}

	preview := domain.StorageOpRequest{Action: "preview", Kind: "placement",
		Placement: &domain.PlacementRequest{Proposed: &domain.PlacementRule{ClientPath: "/srv/imports"}}}
	if got := operationPlacement(preview, domain.StoragePlan{Action: "preview", Kind: "placement"}); got != nil {
		t.Fatalf("a preview carried a placement: %+v", got)
	}
	other := domain.StoragePlan{Action: "preview", Kind: "placement"}
	if got := operationPlacement(req, other); got != nil {
		t.Fatalf("a non-activate plan carried a placement: %+v", got)
	}
	unnamed := domain.StorageOpRequest{Action: "activate", Kind: "placement"}
	if got := operationPlacement(unnamed, plan); got != nil {
		t.Fatalf("an unnamed rule carried a placement: %+v", got)
	}
}
