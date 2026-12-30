package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

// Activation planning works on the saved rule: the caller names it by id and
// the revision it read it at, the server loads the rule itself, and a
// caller-sent rule body, an unknown rule, a stale revision and a rule that is
// no longer a draft are all refused before a plan is built. The plan carries
// the approved storage, and on the demo machine the run ends failed at its
// verification step, so the rule honestly stays a draft.
func TestActivationPlansTheSavedRule(t *testing.T) {
	t.Parallel()
	host := driver.NewMock()
	srv, st, authMgr, h, roTok, _ := setupSnapshotFilesTestServer(t, host)
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "stor", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	rule := domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "off",
	}
	rec := doJSON(h, "POST", "/api/v1/storage/folders", rule, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("save rule: %d %s", rec.Code, rec.Body.String())
	}
	var saved store.PlacementRuleRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}

	// A read-only caller cannot plan an activation.
	if rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
		Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{RuleID: saved.ID, Revision: 1},
	}, nil, roTok); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer planned an activation: %d %s", rec.Code, rec.Body.String())
	}

	// A caller that sends its own rule body is refused, not trusted.
	proposed := rule
	if rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
		Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{Proposed: &proposed, RuleID: saved.ID, Revision: 1},
	}, nil, tok); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "activation plans the saved rule itself") {
		t.Fatalf("caller-sent rule: %d %s", rec.Code, rec.Body.String())
	}
	// So is a request that names no rule, or an unknown one.
	if rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
		Kind: "placement", Action: "activate", Placement: &domain.PlacementRequest{},
	}, nil, tok); rec.Code != http.StatusBadRequest {
		t.Fatalf("no rule named: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
		Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{RuleID: "pl_nosuchrule", Revision: 1},
	}, nil, tok); rec.Code != http.StatusNotFound ||
		!strings.Contains(rec.Body.String(), "folder rule not found") {
		t.Fatalf("unknown rule: %d %s", rec.Code, rec.Body.String())
	}
	// A stale revision is refused with the route's own message.
	if rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
		Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{RuleID: saved.ID, Revision: 9},
	}, nil, tok); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "changed since you read it") {
		t.Fatalf("stale revision: %d %s", rec.Code, rec.Body.String())
	}
	// A rule that is no longer a draft is refused.
	other := rule
	other.ClientPath = "/srv/other"
	other.Primary.Directories = []string{"/mnt/tank/other"}
	other.Secondary.Directories = []string{"/mnt/disk1/other"}
	rec2 := doJSON(h, "POST", "/api/v1/storage/folders", other, nil, tok)
	if rec2.Code != http.StatusOK {
		t.Fatalf("save second rule: %d %s", rec2.Code, rec2.Body.String())
	}
	var savedOther store.PlacementRuleRecord
	if err := json.Unmarshal(rec2.Body.Bytes(), &savedOther); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ActivatePlacementRule(ctx, savedOther.ID, 1, []domain.ApprovedAssignment{
		{DirPath: "/mnt/tank/other"}, {DirPath: "/mnt/disk1/other"},
	}); err != nil {
		t.Fatal(err)
	}
	if rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
		Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{RuleID: savedOther.ID, Revision: 2},
	}, nil, tok); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "only a draft can be activated") {
		t.Fatalf("active rule: %d %s", rec.Code, rec.Body.String())
	}

	// The plan for the saved draft: its own confirmation phrase, the storage
	// read under both branches, and nothing destructive about it.
	rec = doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
		Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{RuleID: saved.ID, Revision: 1},
	}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("plan activation: %d %s", rec.Code, rec.Body.String())
	}
	var plan domain.StoragePlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.ConfirmPhrase != "activate /srv/imports" || plan.Destructive || len(plan.Steps) == 0 || len(plan.Undo) == 0 {
		t.Fatalf("plan: %+v", plan)
	}
	if len(plan.ApprovedAssignments) != 2 {
		t.Fatalf("plan did not read the branches: %+v", plan.ApprovedAssignments)
	}
	got := map[string]bool{}
	for _, a := range plan.ApprovedAssignments {
		got[a.DirPath] = true
	}
	if !got["/mnt/tank/imports"] || !got["/mnt/disk1/imports"] {
		t.Fatalf("approved storage names %v, not the rule's branches", got)
	}

	// Running it on the demo machine ends failed at the verification step:
	// the operation carries the rule and the approved storage, and the rule
	// stays the draft it was planned at.
	op := planAndStart(t, h, tok, domain.StorageOpRequest{
		Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{RuleID: saved.ID, Revision: 1},
	})
	end := waitOp(t, h, tok, op.ID)
	if end.Status != "failed" || !strings.Contains(end.Result, "cannot be verified") {
		t.Fatalf("demo activation ended %+v", end)
	}
	if end.Placement == nil || end.Placement.RuleID != saved.ID || end.Placement.Revision != 1 ||
		len(end.Placement.Assignments) != 2 {
		t.Fatalf("operation did not carry the activation: %+v", end.Placement)
	}
	list := doJSON(h, "GET", "/api/v1/storage/folders", nil, nil, tok)
	var rules struct {
		Rules []store.PlacementRuleRecord `json:"rules"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &rules); err != nil {
		t.Fatal(err)
	}
	for _, r := range rules.Rules {
		if r.ID == saved.ID && (r.State != store.PlacementStateDraft || r.Revision != 1) {
			t.Fatalf("rule after a failed activation: %+v", r)
		}
	}

	// The helper still has the first plan after the web server restarts.
	rule.Primary.ReserveBytes = 32 << 20
	if _, err := st.UpdatePlacementRule(ctx, saved.ID, saved.Revision, rule); err != nil {
		t.Fatal(err)
	}
	restarted := web.NewServer(st, host, authMgr, srv.Jobs, srv.Alerts, srv.Metrics, srv.Events, srv.Version, srv.Mode, false)
	execute := domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase}
	if r := doJSON(restarted.Handler(), "POST", "/api/v1/storage/execute", execute, nil, tok); r.Code != http.StatusConflict {
		t.Fatalf("stale activation after restart: %d %s", r.Code, r.Body.String())
	}
}
