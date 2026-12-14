package driver

import (
	"context"
	"testing"

	"diskyard/internal/domain"
)

type placementPlanner interface {
	PlanStorageOp(context.Context, domain.StorageOpRequest) (domain.StoragePlan, error)
}

// TestPlacementActionsNotAvailable proves that moving files stays
// unexecutable, and that drain and detach plan only from a saved rule the
// server resolved: both hosts refuse in plain words and hand back no plan.
func TestPlacementActionsNotAvailable(t *testing.T) {
	saved := &domain.PlacementRequest{RuleID: "8f3a", Revision: 2}
	cases := []struct {
		req  domain.StorageOpRequest
		want string
	}{
		{domain.StorageOpRequest{Kind: "placement", Action: "move", Placement: saved}, "move is not available yet"},
		{domain.StorageOpRequest{Kind: "placement", Action: "drain", Placement: &domain.PlacementRequest{RuleID: "8f3a", Revision: 2, KeepTier: "secondary"}},
			"drain works on the saved rule as the server recorded it, and this request carries none"},
		{domain.StorageOpRequest{Kind: "placement", Action: "detach", Placement: saved},
			"detach works on the saved rule as the server recorded it, and this request carries none"},
	}
	hosts := map[string]placementPlanner{"linux": NewLinux(), "mock": NewMock()}
	for _, tc := range cases {
		for host, planner := range hosts {
			plan, err := planner.PlanStorageOp(context.Background(), tc.req)
			if err == nil || err.Error() != tc.want {
				t.Errorf("%s host %s: got %v, want %q", host, tc.req.Action, err, tc.want)
			}
			if plan.PlanID != "" || plan.ConfirmPhrase != "" || len(plan.Steps) > 0 || plan.Placement != nil {
				t.Errorf("%s host %s: refused request still produced a plan %+v", host, tc.req.Action, plan)
			}
		}
	}
}
