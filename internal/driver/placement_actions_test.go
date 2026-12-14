package driver

import (
	"context"
	"testing"

	"diskyard/internal/domain"
)

type placementPlanner interface {
	PlanStorageOp(context.Context, domain.StorageOpRequest) (domain.StoragePlan, error)
}

// TestPlacementActionsNotAvailable proves that a move is planned only against
// a saved rule the agent can read (and never on the demo machine), and that
// drain and detach plan only from a saved rule the server resolved: both
// hosts refuse in plain words and hand back no plan.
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
			want := tc.want
			if tc.req.Action == "move" {
				want = "move works on the saved rule and the shares as the server recorded them, and this request carries none"
				if host == "mock" {
					want = "this machine cannot read saved placement rules and the storage under them, so it cannot move files"
				}
			}
			if err == nil || err.Error() != want {
				t.Errorf("%s host %s: got %v, want %q", host, tc.req.Action, err, want)
			}
			if plan.PlanID != "" || plan.ConfirmPhrase != "" || len(plan.Steps) > 0 || plan.Placement != nil {
				t.Errorf("%s host %s: refused request still produced a plan %+v", host, tc.req.Action, plan)
			}
		}
	}
}
