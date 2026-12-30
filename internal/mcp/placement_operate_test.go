package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// The operate tools: pause and resume are audited state calls under the
// revision rule; move, drain and detach are plan-based, and on the demo
// machine the machine itself refuses them — it cannot read saved placement
// rules, and it mounts no view to move, drain or detach.
func TestPlacementOperateToolsRefuseViewers(t *testing.T) {
	srv, _, _ := newAPIBackedMCP(t)
	for _, name := range []string{"pause_placement_rule", "resume_placement_rule", "move_placement_files", "drain_placement_rule", "detach_placement_rule"} {
		r := callToolHTTP(t, srv, viewerKey, name, map[string]any{"id": "pl_x", "revision": 1})
		if r.Error == nil || r.Error.Code != -32003 {
			t.Errorf("viewer %s: %+v", name, r.Error)
		}
	}
}

func TestPlacementOperateTools(t *testing.T) {
	srv, st, _ := newAPIBackedMCP(t)
	ctx := t.Context()

	rec, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "off",
	})
	if err != nil {
		t.Fatal(err)
	}
	active, err := st.ActivatePlacementRule(ctx, rec.ID, rec.Revision, []domain.ApprovedAssignment{
		{DirPath: "/mnt/tank/imports", FSType: "zfs", DatasetID: "ds-1"},
		{DirPath: "/mnt/disk1/imports", FSType: "ext4", FSUUID: "fs-1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// A pause at a stale revision changes nothing.
	r := callToolHTTP(t, srv, adminKey, "pause_placement_rule", map[string]any{"id": active.ID, "revision": 1})
	if r.Error != nil || !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "changed since you read it") {
		t.Errorf("stale pause: %+v", r)
	}

	// The real pause returns the record as it stands.
	got := decodeRecord(t, mustTool(t, srv, adminKey, "pause_placement_rule",
		map[string]any{"id": active.ID, "revision": active.Revision}))
	if got.State != "paused" || got.Revision != active.Revision+1 {
		t.Errorf("paused rule: %+v", got)
	}
	resumed := decodeRecord(t, mustTool(t, srv, adminKey, "resume_placement_rule",
		map[string]any{"id": active.ID, "revision": got.Revision}))
	if resumed.State != "active" || resumed.Revision != got.Revision+1 {
		t.Errorf("resumed rule: %+v", resumed)
	}

	// A move needs the consent that closes the folder for the run.
	r = callToolHTTP(t, srv, adminKey, "move_placement_files", map[string]any{"id": active.ID, "revision": resumed.Revision})
	if r.Error != nil || !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "closeFolder") {
		t.Errorf("move without consent: %+v", r)
	}
	// With consent, the demo machine refuses the plan itself.
	r = callToolHTTP(t, srv, adminKey, "move_placement_files", map[string]any{"id": active.ID, "revision": resumed.Revision, "closeFolder": true})
	if r.Error != nil || !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "cannot move files") {
		t.Errorf("demo move: %+v", r)
	}

	// Drain needs the tier that keeps new files.
	r = callToolHTTP(t, srv, adminKey, "drain_placement_rule", map[string]any{"id": active.ID, "revision": resumed.Revision})
	if r.Error != nil || !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "keepTier") {
		t.Errorf("drain without keepTier: %+v", r)
	}
	r = callToolHTTP(t, srv, adminKey, "drain_placement_rule", map[string]any{"id": active.ID, "revision": resumed.Revision, "keepTier": "both"})
	if r.Error != nil || !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "keepTier") {
		t.Errorf("drain with a tier that is not one: %+v", r)
	}
	// With a real tier, the demo machine refuses: it mounts no view.
	r = callToolHTTP(t, srv, adminKey, "drain_placement_rule", map[string]any{"id": active.ID, "revision": resumed.Revision, "keepTier": "secondary"})
	if r.Error != nil || !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "no view is mounted") {
		t.Errorf("demo drain: %+v", r)
	}

	// Detach likewise needs a view the demo machine does not have.
	r = callToolHTTP(t, srv, adminKey, "detach_placement_rule", map[string]any{"id": active.ID, "revision": resumed.Revision})
	if r.Error != nil || !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "no view is mounted") {
		t.Errorf("demo detach: %+v", r)
	}

	// None of the refusals left the rule in a changed state.
	final, err := st.GetPlacementRule(ctx, active.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != "active" || final.Revision != resumed.Revision {
		t.Errorf("rule after refusals: %+v", final)
	}
}

// The console can plan on a saved rule and the tool can start that plan, so
// the tool refuses it too once the rule changed or went away.
func TestExecutePlanOfAChangedRuleIsRefused(t *testing.T) {
	srv, st, host := newAPIBackedMCP(t)
	ctx := t.Context()
	rec, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Direction:  "off",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := host.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "create_pool", Kind: "zfs", Pool: "archive", Layout: "mirror", Devices: []string{"/dev/sdc", "/dev/sdd"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RememberPlacementPlan(ctx, plan.PlanID, rec.ID, rec.Revision); err != nil {
		t.Fatal(err)
	}
	refused := func(phrase, want string) {
		t.Helper()
		r := callToolHTTP(t, srv, adminKey, "execute_storage_plan", map[string]any{"planId": plan.PlanID, "confirmPhrase": phrase})
		if r.Error != nil || !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, want) {
			t.Fatalf("want a refusal with %q, got %+v", want, r)
		}
	}
	refused("wrong phrase", "mismatch") // the rule is as planned

	rule := rec.Rule
	rule.Primary.ReserveBytes = 32 << 20
	changed, err := st.UpdatePlacementRule(ctx, rec.ID, rec.Revision, rule)
	if err != nil {
		t.Fatal(err)
	}
	refused(plan.ConfirmPhrase, "changed since it was planned")

	if err := st.DeletePlacementRule(ctx, rec.ID, changed.Revision); err != nil {
		t.Fatal(err)
	}
	refused(plan.ConfirmPhrase, "folder rule not found")
	if ops, err := host.ListStorageOperations(ctx); err != nil || len(ops) != 0 {
		t.Fatalf("a refused plan was started: %+v %v", ops, err)
	}
}

func decodeRecord(t *testing.T, text string) store.PlacementRuleRecord {
	t.Helper()
	var rec store.PlacementRuleRecord
	if err := json.Unmarshal([]byte(text), &rec); err != nil {
		t.Fatalf("record %q: %v", text, err)
	}
	return rec
}
