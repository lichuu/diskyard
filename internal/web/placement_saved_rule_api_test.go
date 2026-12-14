package web_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// A move, drain or detach is planned from the rule the server stored: the
// caller names it by id and revision and can bring neither the rule nor the
// window the server fills in.
func TestSavedRulePlansResolveOnTheServer(t *testing.T) {
	t.Parallel()
	_, st, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	ctx := context.Background()
	_, tok, err := authMgr.CreateAPIKey(ctx, "stor", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "to_secondary",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan := func(action string, q domain.PlacementRequest) (int, string) {
		r := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{Kind: "placement", Action: action, Placement: &q}, nil, tok)
		return r.Code, r.Body.String()
	}

	// A draft has nothing to move, drain or detach.
	for _, action := range []string{"move", "detach"} {
		if code, body := plan(action, domain.PlacementRequest{RuleID: rec.ID, Revision: rec.Revision}); code != http.StatusConflict {
			t.Fatalf("%s of a draft: %d %s", action, code, body)
		}
	}
	active, err := st.ActivatePlacementRule(ctx, rec.ID, rec.Revision, []domain.ApprovedAssignment{
		{DirPath: "/mnt/tank/imports", FSType: "zfs", DatasetID: "ds-1"},
		{DirPath: "/mnt/disk1/imports", FSType: "ext4", FSUUID: "fs-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	q := domain.PlacementRequest{RuleID: active.ID, Revision: active.Revision}

	// A caller cannot bring the server's own fields.
	withWindow := q
	withWindow.Window = &domain.PlacementWindow{ApprovedBy: "someone else", ApprovedAt: "2026-01-01T00:00:00Z"}
	if code, body := plan("move", withWindow); code != http.StatusBadRequest || !strings.Contains(body, "never by a caller") {
		t.Fatalf("move with a caller's window: %d %s", code, body)
	}
	withSaved := q
	withSaved.Saved = &domain.SavedPlacement{State: "active", Rule: active.Rule}
	if code, body := plan("detach", withSaved); code != http.StatusBadRequest || !strings.Contains(body, "never by a caller") {
		t.Fatalf("detach with a caller's saved rule: %d %s", code, body)
	}

	// A stale revision is a conflict, for each action.
	stale := domain.PlacementRequest{RuleID: active.ID, Revision: active.Revision - 1}
	if code, body := plan("move", stale); code != http.StatusConflict {
		t.Fatalf("stale move: %d %s", code, body)
	}

	// The demo machine has no view and moves nothing: it says so, after the
	// server resolved the rule (so the refusal is the machine's, not a
	// missing rule).
	if code, body := plan("move", q); code != http.StatusBadRequest || !strings.Contains(body, "cannot move files") {
		t.Fatalf("move on the demo machine: %d %s", code, body)
	}
	drain := q
	drain.KeepTier = "secondary"
	if code, body := plan("drain", drain); code != http.StatusBadRequest || strings.Contains(body, "carries none") {
		t.Fatalf("drain on the demo machine: %d %s", code, body)
	}
}
