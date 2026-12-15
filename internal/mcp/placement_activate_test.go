package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// activate_placement_rule goes through the same routes as the console: the
// server loads the saved rule, the plan's own confirmation phrase confirms
// the run, and only an operation that ends verified records the rule active.
// On the demo machine the verification step cannot check a view the machine
// cannot mount, so the activation ends failed and the rule stays a draft.
func TestActivatePlacementRuleTool(t *testing.T) {
	srv, st, _ := newAPIBackedMCP(t)

	// A viewer cannot activate.
	if r := callToolHTTP(t, srv, viewerKey, "activate_placement_rule", map[string]any{"id": "pl_x", "revision": 1}); r.Error == nil || r.Error.Code != -32003 {
		t.Fatalf("viewer was not refused activate_placement_rule: %+v", r)
	}

	rule := domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "off",
	}
	var created struct {
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
	}
	if err := json.Unmarshal([]byte(mustTool(t, srv, adminKey, "create_placement_draft", rule)), &created); err != nil {
		t.Fatal(err)
	}

	// A stale revision is refused with the route's message.
	if r := callToolHTTP(t, srv, adminKey, "activate_placement_rule", map[string]any{"id": created.ID, "revision": 9}); !r.Result.IsError ||
		!strings.Contains(r.Result.Content[0].Text, "changed since you read it") {
		t.Fatalf("stale activate: %+v", r)
	}
	// An unknown rule is refused too.
	if r := callToolHTTP(t, srv, adminKey, "activate_placement_rule", map[string]any{"id": "pl_nosuchrule", "revision": 1}); !r.Result.IsError ||
		!strings.Contains(r.Result.Content[0].Text, "folder rule not found") {
		t.Fatalf("unknown rule: %+v", r)
	}
	// A rule that is no longer a draft is refused.
	other := rule
	other.ClientPath = "/srv/other"
	otherRec, err := st.CreatePlacementDraft(t.Context(), other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ActivatePlacementRule(t.Context(), otherRec.ID, 1, []domain.ApprovedAssignment{
		{DirPath: "/mnt/tank/imports"}, {DirPath: "/mnt/disk1/imports"},
	}); err != nil {
		t.Fatal(err)
	}
	if r := callToolHTTP(t, srv, adminKey, "activate_placement_rule", map[string]any{"id": otherRec.ID, "revision": 2}); !r.Result.IsError ||
		!strings.Contains(r.Result.Content[0].Text, "only a draft can be activated") {
		t.Fatalf("active rule: %+v", r)
	}

	// The demo activation: planned from the saved rule, run with the plan's
	// own phrase, ended failed by the verification step. The operation
	// carried the rule and the approved storage; the rule stays a draft at
	// the revision it was planned at.
	out := mustTool(t, srv, adminKey, "activate_placement_rule", map[string]any{"id": created.ID, "revision": 1})
	var result struct {
		Operation struct {
			Status    string `json:"status"`
			Result    string `json:"result"`
			Placement *struct {
				RuleID      string `json:"ruleId"`
				Revision    int64  `json:"revision"`
				Assignments []struct {
					DirPath string `json:"dirPath"`
				} `json:"assignments"`
			} `json:"placement"`
		} `json:"operation"`
		Rule struct {
			ID       string `json:"id"`
			State    string `json:"state"`
			Revision int64  `json:"revision"`
		} `json:"rule"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("tool output %q: %v", out, err)
	}
	if result.Operation.Status != "failed" || !strings.Contains(result.Operation.Result, "cannot be verified") {
		t.Fatalf("operation: %+v", result.Operation)
	}
	if result.Operation.Placement == nil || result.Operation.Placement.RuleID != created.ID ||
		len(result.Operation.Placement.Assignments) != 2 {
		t.Fatalf("operation did not carry the approved storage: %+v", result.Operation.Placement)
	}
	if result.Rule.State != "draft" || result.Rule.Revision != 1 {
		t.Fatalf("rule after a failed activation: %+v", result.Rule)
	}

	// The run is audited as the routes' own actions, and the tool as itself.
	entries, err := st.ListAudit(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Action] = true
	}
	for _, want := range []string{"storage.execute", "mcp.activate_placement_rule"} {
		if !seen[want] {
			t.Errorf("missing audit action %q", want)
		}
	}
}
