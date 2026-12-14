package web_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// Pause and resume change only the saved state of an active rule: they need
// storage:write, follow the revision rule and are audited either way.
func TestPlacementRulePauseAndResume(t *testing.T) {
	ctx := context.Background()
	_, st, authMgr, h, roTok, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	_, wTok, err := authMgr.CreateAPIKey(ctx, "storage-w", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := st.CreatePlacementDraft(ctx, placementRule("/srv/imports", "/mnt/fast/imports", "to_secondary"))
	if err != nil {
		t.Fatal(err)
	}
	post := func(action string, rev int64, tok string) (int, store.PlacementRuleRecord, string) {
		rec := doJSON(h, "POST", fmt.Sprintf("/api/v1/storage/folders/%s/%s?revision=%d", draft.ID, action, rev), nil, nil, tok)
		var out store.PlacementRuleRecord
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out, rec.Body.String()
	}

	// A draft has nothing running to pause.
	if code, _, body := post("pause", draft.Revision, wTok); code != http.StatusConflict || !strings.Contains(body, "is draft") {
		t.Fatalf("pause of a draft: %d %s", code, body)
	}

	var assignments []domain.ApprovedAssignment
	for i, dir := range draft.Rule.Paths()[1:] {
		assignments = append(assignments, domain.ApprovedAssignment{DirPath: dir, MountPoint: dir, FSType: "ext4", FSUUID: fmt.Sprintf("11111111-2222-4333-8444-%012x", i)})
	}
	active, err := st.ActivatePlacementRule(ctx, draft.ID, draft.Revision, assignments)
	if err != nil {
		t.Fatal(err)
	}

	if code, _, body := post("pause", active.Revision, roTok); code != http.StatusForbidden {
		t.Fatalf("viewer pause: %d %s", code, body)
	}
	if code, _, body := post("pause", active.Revision-1, wTok); code != http.StatusConflict || !strings.Contains(body, "changed since you read it") {
		t.Fatalf("stale pause: %d %s", code, body)
	}
	code, paused, body := post("pause", active.Revision, wTok)
	if code != http.StatusOK || paused.State != store.PlacementStatePaused || paused.Revision != active.Revision+1 {
		t.Fatalf("pause: %d %s", code, body)
	}
	if code, _, body := post("pause", paused.Revision, wTok); code != http.StatusConflict {
		t.Fatalf("pause of a paused rule: %d %s", code, body)
	}
	code, resumed, body := post("resume", paused.Revision, wTok)
	if code != http.StatusOK || resumed.State != store.PlacementStateActive {
		t.Fatalf("resume: %d %s", code, body)
	}
	if got, _ := st.GetPlacementRule(ctx, draft.ID); got.State != "active" || len(got.ApprovedAssignments) != 2 {
		t.Fatalf("after resume the rule is %+v", got)
	}

	entries, err := st.ListAudit(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string][]string{}
	for _, e := range entries {
		if strings.HasPrefix(e.Action, "placement.pause") || strings.HasPrefix(e.Action, "placement.resume") {
			seen[e.Action] = append(seen[e.Action], e.Outcome)
		}
	}
	// pause: draft refused, stale refused, ok, paused refused; resume: ok.
	if len(seen["placement.pause"]) != 4 || len(seen["placement.resume"]) != 1 {
		t.Fatalf("audit: %v", seen)
	}
}
