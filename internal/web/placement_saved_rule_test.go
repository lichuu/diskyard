package web

import (
	"context"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// A drain or detach that ended verified is recorded on the rule once: the
// rule goes draining with its kept tier, or back to draft.
func TestRecordDrainAndDetach(t *testing.T) {
	s, st := recordTestServer(t)
	ctx := context.Background()
	rec := recordTestRule(t, st)
	s.recordPlacementActivation(ctx, recordTestOp(rec.ID, "ok"))
	active, err := st.GetPlacementRule(ctx, rec.ID)
	if err != nil || active.State != store.PlacementStateActive {
		t.Fatalf("activate: %+v %v", active, err)
	}
	op := func(action, status string, rev int64) domain.StorageOperation {
		return domain.StorageOperation{ID: "op-" + action, Status: status,
			Placement: &domain.OperationPlacement{RuleID: rec.ID, Revision: rev, Action: action, KeepTier: "secondary"}}
	}

	// A drain that failed changes nothing.
	s.recordPlacementActivation(ctx, op("drain", "failed", active.Revision))
	if got, _ := st.GetPlacementRule(ctx, rec.ID); got.State != store.PlacementStateActive || got.Revision != active.Revision {
		t.Fatalf("failed drain changed the rule: %+v", got)
	}
	s.recordPlacementActivation(ctx, op("drain", "ok", active.Revision))
	draining, _ := st.GetPlacementRule(ctx, rec.ID)
	if draining.State != store.PlacementStateDraining || draining.KeepTier != "secondary" {
		t.Fatalf("drain not recorded: %+v", draining)
	}
	// Reading the same finished operation again records nothing more.
	s.recordPlacementActivation(ctx, op("drain", "ok", active.Revision))
	if got, _ := st.GetPlacementRule(ctx, rec.ID); got.Revision != draining.Revision {
		t.Fatalf("drain recorded twice: %+v", got)
	}

	s.recordPlacementActivation(ctx, op("detach", "ok", draining.Revision))
	draft, _ := st.GetPlacementRule(ctx, rec.ID)
	if draft.State != store.PlacementStateDraft || len(draft.ApprovedAssignments) != 0 || draft.KeepTier != "" {
		t.Fatalf("detach not recorded: %+v", draft)
	}
	if budgets, _ := st.ListPlacementBudgets(ctx); len(budgets) != 0 {
		t.Fatalf("budgets of the detached rule's pools were kept: %+v", budgets)
	}
	// The old activation record cannot bring the detached rule back.
	s.recordPlacementActivation(ctx, recordTestOp(rec.ID, "ok"))
	if got, _ := st.GetPlacementRule(ctx, rec.ID); got.State != store.PlacementStateDraft {
		t.Fatalf("an old activation re-activated the rule: %+v", got)
	}
}

// A plan made for a rule is refused at execution once the rule has changed.
func TestRulePlanRefusedAfterTheRuleChanged(t *testing.T) {
	s, st := recordTestServer(t)
	ctx := context.Background()
	rec := recordTestRule(t, st)
	s.rememberRulePlan(domain.StoragePlan{PlanID: "p1"}, domain.StorageOpRequest{Placement: &domain.PlacementRequest{RuleID: rec.ID, Revision: rec.Revision}})
	if err := s.checkRulePlanStillCurrent(ctx, "p1"); err != nil {
		t.Fatalf("unchanged rule: %v", err)
	}
	if err := s.checkRulePlanStillCurrent(ctx, "another plan"); err != nil {
		t.Fatalf("a plan for no rule: %v", err)
	}
	rule := rec.Rule
	rule.Primary.ReserveBytes = 32 << 20
	rule.Secondary.ReserveBytes = 32 << 20
	if _, err := st.UpdatePlacementRule(ctx, rec.ID, rec.Revision, rule); err != nil {
		t.Fatal(err)
	}
	if err := s.checkRulePlanStillCurrent(ctx, "p1"); err != store.ErrStale {
		t.Fatalf("changed rule: %v", err)
	}
}
