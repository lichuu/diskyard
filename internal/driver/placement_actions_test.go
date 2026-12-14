package driver

import (
	"context"
	"testing"

	"diskyard/internal/domain"
)

type placementPlanner interface {
	PlanStorageOp(context.Context, domain.StorageOpRequest) (domain.StoragePlan, error)
}

// TestPlacementActionsNotAvailable proves that every placement action the
// domain accepts except preview, activate and (on a real machine) move stays
// unexecutable: both hosts
// refuse it in plain words and hand back no plan.
func TestPlacementActionsNotAvailable(t *testing.T) {
	saved := &domain.PlacementRequest{RuleID: "8f3a", Revision: 2}
	reqs := []domain.StorageOpRequest{
		{Kind: "placement", Action: "move", Placement: saved},
		{Kind: "placement", Action: "pause", Placement: saved},
		{Kind: "placement", Action: "drain", Placement: &domain.PlacementRequest{RuleID: "8f3a", Revision: 2, KeepTier: "secondary"}},
		{Kind: "placement", Action: "detach", Placement: saved},
	}
	hosts := map[string]placementPlanner{"linux": NewLinux(), "mock": NewMock()}
	for _, req := range reqs {
		for host, planner := range hosts {
			plan, err := planner.PlanStorageOp(context.Background(), req)
			want := req.Action + " is not available yet"
			if host == "linux" && req.Action == "move" {
				// Moves are planned, but only against a saved rule the agent can read.
				want = "this agent cannot read saved placement rules, so it cannot move files for one"
			}
			if err == nil || err.Error() != want {
				t.Errorf("%s host %s: got %v, want %q", host, req.Action, err, want)
			}
			if plan.PlanID != "" || plan.ConfirmPhrase != "" || len(plan.Steps) > 0 || plan.Placement != nil {
				t.Errorf("%s host %s: refused request still produced a plan %+v", host, req.Action, plan)
			}
		}
	}
}
