package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// Draft folder rules are saved policy, not live storage: an admin saves,
// edits and deletes them under revision control; viewers read the list only;
// every mutation lands in the audit log.
func placementRule(clientPath, primary string, direction string) domain.PlacementRule {
	rule := domain.PlacementRule{
		ClientPath: clientPath,
		Primary:    domain.PlacementTier{Directories: []string{primary}, ReserveBytes: 16 << 20},
		Direction:  direction,
	}
	if direction != "off" {
		rule.Secondary = &domain.PlacementTier{Directories: []string{"/mnt/archive/imports"}, ReserveBytes: 16 << 20}
		if direction == "to_primary" {
			rule.RecoveryTargetBytes = 32 << 20
		}
	}
	return rule
}

// An edit body is the rule plus the revision it was read at, flat.
func updateBody(rule domain.PlacementRule, revision int64) map[string]any {
	raw, _ := json.Marshal(rule)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["revision"] = revision
	return m
}

func TestPlacementRuleDraftLifecycle(t *testing.T) {
	srv, st, authMgr, h, roTok, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	_, wTok, err := authMgr.CreateAPIKey(context.Background(), "storage-w", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}

	// The routes are in the published schema.
	spec, err := srv.OpenAPIJSON()
	if err != nil || !strings.Contains(string(spec), "/api/v1/storage/folders") {
		t.Fatalf("openapi missing /api/v1/storage/folders: err=%v", err)
	}

	// Viewers list rules but cannot change anything.
	if rec := doJSON(h, "GET", "/api/v1/storage/folders", nil, nil, roTok); rec.Code != http.StatusOK {
		t.Fatalf("viewer list: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "POST", "/api/v1/storage/folders", placementRule("/srv/imports", "/mnt/fast/imports", "off"), nil, roTok); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer create: want 403, got %d %s", rec.Code, rec.Body.String())
	}

	// Create saves a draft at revision 1.
	rec := doJSON(h, "POST", "/api/v1/storage/folders", placementRule("/srv/imports", "/mnt/fast/imports", "to_secondary"), nil, wTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created store.PlacementRuleRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.State != store.PlacementStateDraft || created.Revision != 1 || created.ID == "" {
		t.Fatalf("created record is not a fresh draft: %+v", created)
	}

	// The list shows the saved rule.
	rec = doJSON(h, "GET", "/api/v1/storage/folders", nil, nil, roTok)
	var list struct {
		Rules   []store.PlacementRuleRecord `json:"rules"`
		Budgets []store.PlacementBudget     `json:"budgets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Rules) != 1 || list.Rules[0].ID != created.ID || list.Rules[0].Rule.Secondary == nil {
		t.Fatalf("list does not carry the saved rule: %s", rec.Body.String())
	}
	if list.Budgets == nil {
		t.Fatal("budgets must be a list, not null")
	}

	// An edit at a stale revision is a 409 with a plain message and changes nothing.
	rule := placementRule("/srv/imports", "/mnt/fast/imports", "to_secondary")
	rec = doJSON(h, "PUT", "/api/v1/storage/folders/"+created.ID, updateBody(rule, created.Revision+5), nil, wTok)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "changed since you read it") {
		t.Fatalf("stale update: %d %s", rec.Code, rec.Body.String())
	}

	// The edit at the right revision lands and raises the revision.
	rule.ClientPath = "/srv/imports2"
	rec = doJSON(h, "PUT", "/api/v1/storage/folders/"+created.ID, updateBody(rule, created.Revision), nil, wTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	var updated store.PlacementRuleRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.State != store.PlacementStateDraft || updated.Rule.ClientPath != "/srv/imports2" {
		t.Fatalf("update result: %+v", updated)
	}

	// Deleting at a stale revision is refused; deleting at the live one works.
	if rec := doJSON(h, "DELETE", "/api/v1/storage/folders/"+created.ID+"?revision=1", nil, nil, wTok); rec.Code != http.StatusConflict {
		t.Fatalf("stale delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "DELETE", "/api/v1/storage/folders/"+created.ID+"?revision=2", nil, nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "GET", "/api/v1/storage/folders", nil, nil, roTok); strings.Contains(rec.Body.String(), created.ID) {
		t.Fatalf("rule survived delete: %s", rec.Body.String())
	}
	if _, err := st.GetPlacementRule(context.Background(), created.ID); err != store.ErrNotFound {
		t.Fatalf("rule still in store: %v", err)
	}

	// Every mutation was audited, the failure and the successes alike.
	entries, err := st.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"placement.create": 0, "placement.update": 0, "placement.delete": 0}
	for _, e := range entries {
		if _, ok := want[e.Action]; ok {
			want[e.Action]++
			if e.Actor == "" || e.Outcome == "" {
				t.Fatalf("audit entry lacks actor or outcome: %+v", e)
			}
		}
	}
	// create ok + stale-update error + update ok + stale-delete error + delete ok
	if want["placement.create"] < 1 || want["placement.update"] < 2 || want["placement.delete"] < 2 {
		t.Fatalf("missing audit entries: %+v", want)
	}
}

func TestPlacementRuleValidationAndRoots(t *testing.T) {
	_, _, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	_, wTok, err := authMgr.CreateAPIKey(context.Background(), "storage-w", []string{"read", "storage:write", "shares:write"})
	if err != nil {
		t.Fatal(err)
	}

	bad := []struct {
		name string
		rule domain.PlacementRule
	}{
		{"movement without a secondary tier", domain.PlacementRule{
			ClientPath: "/srv/imports",
			Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 1 << 20},
			Direction:  "to_secondary",
		}},
		{"an empty primary", domain.PlacementRule{
			ClientPath: "/srv/imports",
			Primary:    domain.PlacementTier{ReserveBytes: 1 << 20},
			Direction:  "off",
		}},
		{"a relative client path", domain.PlacementRule{
			ClientPath: "srv/imports",
			Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 1 << 20},
			Direction:  "off",
		}},
		{"recovery target below the reserve", domain.PlacementRule{
			ClientPath:          "/srv/imports",
			Primary:             domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 32 << 20},
			Secondary:           &domain.PlacementTier{Directories: []string{"/mnt/archive/imports"}, ReserveBytes: 16 << 20},
			Direction:           "to_primary",
			RecoveryTargetBytes: 16 << 20,
		}},
		{"a client path outside the share roots", domain.PlacementRule{
			ClientPath: "/opt/imports",
			Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 1 << 20},
			Direction:  "off",
		}},
		{"a branch outside the share roots", domain.PlacementRule{
			ClientPath: "/srv/imports",
			Primary:    domain.PlacementTier{Directories: []string{"/var/lib/fast"}, ReserveBytes: 1 << 20},
			Direction:  "off",
		}},
	}
	for _, c := range bad {
		if rec := doJSON(h, "POST", "/api/v1/storage/folders", c.rule, nil, wTok); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d %s", c.name, rec.Code, rec.Body.String())
		}
	}
	// The outside-roots refusal says so.
	rec := doJSON(h, "POST", "/api/v1/storage/folders", bad[4].rule, nil, wTok)
	if !strings.Contains(rec.Body.String(), "share roots") {
		t.Fatalf("outside-roots message: %s", rec.Body.String())
	}

	// A valid draft saves...
	if rec := doJSON(h, "POST", "/api/v1/storage/folders", placementRule("/srv/imports", "/mnt/fast/imports", "off"), nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("valid draft: %d %s", rec.Code, rec.Body.String())
	}
	// ...a rule covering the same folder does not, and the server says why.
	rec = doJSON(h, "POST", "/api/v1/storage/folders", placementRule("/srv/imports/inside", "/mnt/fast/inside", "off"), nil, wTok)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "covered by rule") {
		t.Fatalf("overlapping client path: %d %s", rec.Code, rec.Body.String())
	}
	// A path that overlaps an existing share is refused too.
	if rec := doJSON(h, "POST", "/api/v1/shares", domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}}, nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("share: %d %s", rec.Code, rec.Body.String())
	}
	// A branch inside a share's folder is refused; the client path itself may
	// match a share, since shares are meant to reference the folder.
	nested := placementRule("/srv/documents", "/srv/media/films", "off")
	if rec := doJSON(h, "POST", "/api/v1/storage/folders", nested, nil, wTok); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "overlaps share") {
		t.Fatalf("branch inside a share: %d %s", rec.Code, rec.Body.String())
	}

	// Unknown shapes are refused, and editing a rule that is not there is 404.
	if rec := doJSON(h, "PUT", "/api/v1/storage/folders/pl_missing", map[string]any{
		"clientPath": "/srv/imports", "primary": map[string]any{"directories": []string{"/mnt/fast/x"}, "reserveBytes": 1},
		"direction": "off", "revision": 1,
	}, nil, wTok); rec.Code != http.StatusNotFound {
		t.Fatalf("update unknown id: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "PUT", "/api/v1/storage/folders/pl_missing", map[string]any{
		"clientPath": "/srv/imports", "direction": "off",
		"primary": map[string]any{"directories": []string{"/mnt/fast/x"}, "reserveBytes": 1},
	}, nil, wTok); rec.Code != http.StatusBadRequest {
		t.Fatalf("update without revision: %d %s", rec.Code, rec.Body.String())
	}
}

// The folder list carries the live storage status of active rules in the same
// response, so a viewer reads the badge without any separate admin-only route,
// and a rule that was never activated has nothing watched.
func TestPlacementRuleListCarriesWatchStatus(t *testing.T) {
	_, st, authMgr, h, roTok, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	_, wTok, err := authMgr.CreateAPIKey(context.Background(), "storage-w", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	rec := doJSON(h, "POST", "/api/v1/storage/folders", placementRule("/srv/imports", "/mnt/disk1", "off"), nil, wTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created store.PlacementRuleRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	decode := func(rec *httptest.ResponseRecorder) []driver.PlacementRuleWatch {
		t.Helper()
		var list struct {
			Rules []store.PlacementRuleRecord `json:"rules"`
			Watch []driver.PlacementRuleWatch `json:"watch"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		return list.Watch
	}

	// A draft rule is saved policy, not live storage: nothing is watched yet.
	rec = doJSON(h, "GET", "/api/v1/storage/folders", nil, nil, roTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer list: %d %s", rec.Code, rec.Body.String())
	}
	if watch := decode(rec); len(watch) != 0 {
		t.Fatalf("a draft rule must not be watched: %+v", watch)
	}

	// Activation records the approved storage the way the driver does: one
	// assignment per branch directory. The demo machine's /mnt/disk1 holds a
	// different filesystem uuid than the approved one, so the honest verdict
	// is wrong, with a reason.
	approved := []domain.ApprovedAssignment{{
		DirPath: "/mnt/disk1", MountPoint: "/mnt/disk1", MountSource: "/dev/demo",
		FSType: "ext4", FSUUID: "approved-uuid", PoolKind: "single",
	}}
	if _, err := st.ActivatePlacementRule(ctx, created.ID, created.Revision, approved); err != nil {
		t.Fatal(err)
	}

	rec = doJSON(h, "GET", "/api/v1/storage/folders", nil, nil, roTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer list: %d %s", rec.Code, rec.Body.String())
	}
	watch := decode(rec)
	if len(watch) != 1 {
		t.Fatalf("want one watched rule, got %+v", watch)
	}
	w := watch[0]
	if w.ID != created.ID || w.ClientPath != "/srv/imports" {
		t.Fatalf("watch names the wrong rule: %+v", w)
	}
	// The demo machine mounts no placement view, and says so honestly.
	if w.ViewOK {
		t.Fatal("the demo machine claims a view it does not mount")
	}
	if !strings.Contains(w.ViewReason, "not mounted") {
		t.Errorf("view reason: %q", w.ViewReason)
	}
	if len(w.Branches) != 1 {
		t.Fatalf("want one branch, got %+v", w.Branches)
	}
	b := w.Branches[0]
	if b.Dir != "/mnt/disk1" || b.Tier != "primary" {
		t.Fatalf("branch identity: %+v", b)
	}
	if b.Verdict.Kind != domain.VerdictWrong {
		t.Errorf("approved uuid vs the demo's uuid must read wrong, got %s (%s)", b.Verdict.Kind, b.Verdict.Reason)
	}
	if b.Verdict.Reason == "" || b.Verdict.Expected == "" || b.Verdict.Observed == "" {
		t.Errorf("a non-same verdict must carry reason and both identities: %+v", b.Verdict)
	}
}
