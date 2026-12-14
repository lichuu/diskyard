package web

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// recordPlacementActivation finishes the activation of an operation that
// ended verified, and only while the rule is still the draft the operation
// was planned for: it is recorded exactly once, and a rule edited, activated
// or gone since is left alone.

func recordTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &Server{Store: st, Host: driver.NewMock(), Events: NewEventBroker()}, st
}

func recordTestRule(t *testing.T, st *store.Store) store.PlacementRuleRecord {
	t.Helper()
	rec, err := st.CreatePlacementDraft(context.Background(), domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "off",
	})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func recordTestOp(ruleID string, status string) domain.StorageOperation {
	return domain.StorageOperation{ID: "op1", Status: status, Placement: &domain.OperationPlacement{
		RuleID:   ruleID,
		Revision: 1,
		Assignments: []domain.ApprovedAssignment{
			{DirPath: "/mnt/tank/imports", FSType: "zfs", DatasetID: "ds-1"},
			{DirPath: "/mnt/disk1/imports", FSType: "ext4", FSUUID: "fs-1"},
		},
	}}
}

func TestRecordPlacementActivationFinishesTheRuleOnce(t *testing.T) {
	s, st := recordTestServer(t)
	ctx := context.Background()
	rec := recordTestRule(t, st)

	// A run that did not end verified leaves the rule a draft.
	for _, status := range []string{"failed", "stopped", "interrupted"} {
		s.recordPlacementActivation(ctx, recordTestOp(rec.ID, status))
		got, err := st.GetPlacementRule(ctx, rec.ID)
		if err != nil || got.State != store.PlacementStateDraft || got.Revision != 1 {
			t.Fatalf("%s operation changed the rule: %+v %v", status, got, err)
		}
	}

	// The verified run records the rule active with the approved storage.
	s.recordPlacementActivation(ctx, recordTestOp(rec.ID, "ok"))
	got, err := st.GetPlacementRule(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.PlacementStateActive || got.Revision != 2 || len(got.ApprovedAssignments) != 2 ||
		got.ApprovedAssignments[0].DirPath != "/mnt/tank/imports" || got.ApprovedAssignments[1].FSUUID != "fs-1" {
		t.Fatalf("recorded rule: %+v", got)
	}

	// The pools its tiers are on get their shared free-space budget with it.
	budgets, err := st.ListPlacementBudgets(ctx)
	if err != nil || len(budgets) == 0 {
		t.Fatalf("no pool budget was written with the activation: %+v %v", budgets, err)
	}
	for _, b := range budgets {
		if b.ReserveBytes <= 0 {
			t.Fatalf("budget without a reserve: %+v", b)
		}
	}

	// Recording again does nothing: the rule stays as recorded.
	s.recordPlacementActivation(ctx, recordTestOp(rec.ID, "ok"))
	again, err := st.GetPlacementRule(ctx, rec.ID)
	if err != nil || again.Revision != 2 || again.State != store.PlacementStateActive {
		t.Fatalf("recorded twice: %+v %v", again, err)
	}

	// The recording is audited as a system action.
	entries, err := st.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Action == "placement.activate" && e.Actor == "system" && e.Outcome == "ok" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no placement.activate audit entry: %+v", entries)
	}
}

// A rule edited after the fact is not activated from the old record: it stays
// a draft, so an admin can plan the activation again at its new revision.
func TestRecordPlacementActivationRefusesAStaleRevision(t *testing.T) {
	s, st := recordTestServer(t)
	ctx := context.Background()
	rec := recordTestRule(t, st)

	rule := rec.Rule
	rule.ClientPath = "/srv/imports2"
	if _, err := st.UpdatePlacementRule(ctx, rec.ID, 1, rule); err != nil {
		t.Fatal(err)
	}

	// The reconciler returns to a kept operation every few seconds: the
	// warning is in the log once per operation, not once per pass.
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	op := recordTestOp(rec.ID, "ok")
	for range 3 {
		s.recordPlacementActivation(ctx, op)
	}
	got, err := st.GetPlacementRule(ctx, rec.ID)
	if err != nil || got.State != store.PlacementStateDraft || got.Revision != 2 {
		t.Fatalf("a stale record changed the rule: %+v %v", got, err)
	}
	if n := strings.Count(logged.String(), "plan the activation again"); n != 1 {
		t.Fatalf("the stale-revision warning was logged %d times for one operation:\n%s", n, logged.String())
	}
	other := op
	other.ID = op.ID + "-second"
	s.recordPlacementActivation(ctx, other)
	if n := strings.Count(logged.String(), "plan the activation again"); n != 2 {
		t.Fatalf("a second operation must get its own warning, got %d", n)
	}
}

// A rule gone from the database has nothing to record: the record is ignored,
// not an error the reconcile would keep retrying.
func TestRecordPlacementActivationIgnoAGoneRule(t *testing.T) {
	s, st := recordTestServer(t)
	ctx := context.Background()
	rec := recordTestRule(t, st)
	if err := st.DeletePlacementRule(ctx, rec.ID, 1); err != nil {
		t.Fatal(err)
	}

	s.recordPlacementActivation(ctx, recordTestOp(rec.ID, "ok"))
	if _, err := st.GetPlacementRule(ctx, rec.ID); err == nil {
		t.Fatal("the rule came back")
	}
}
