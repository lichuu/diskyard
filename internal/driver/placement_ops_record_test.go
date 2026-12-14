package driver

import (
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
	done := waitStatus(t, s, op.ID, "ok")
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