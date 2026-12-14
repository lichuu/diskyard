package web_test

import (
	"context"
	"encoding/json"
	"errors"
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

// A rule with a branch outside the share roots is refused with the policy
// file that sets the roots named, the way the agent's own refusal is.
func TestPlacementRuleOutsideRootsNamesAgentPolicy(t *testing.T) {
	_, _, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	_, wTok, err := authMgr.CreateAPIKey(context.Background(), "storage-w", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	rec := doJSON(h, "POST", "/api/v1/storage/folders", placementRule("/srv/imports", "/var/lib/fast", "off"), nil, wTok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("outside-root rule: want 400, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "/etc/diskyard/agent.json") {
		t.Fatalf("the refusal must name the policy file that sets the share roots: %s", rec.Body.String())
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

// A pool has one shared free-space budget: two folders on one pool cannot ask
// for different reserves or recovery targets, and the refusal names both.
// The demo machine's /mnt/disk1 and /mnt/disk2 are separate pools and /mnt/tank
// a third; two folders under /mnt/disk1 share one pool.
func TestPlacementRulePoolBudgetConflict(t *testing.T) {
	_, _, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	_, wTok, err := authMgr.CreateAPIKey(context.Background(), "storage-w", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	rule := func(clientPath, dir string, reserve int64) domain.PlacementRule {
		return domain.PlacementRule{
			ClientPath: clientPath,
			Primary:    domain.PlacementTier{Directories: []string{dir}, ReserveBytes: reserve},
			Direction:  "off",
		}
	}
	find := func(t *testing.T, clientPath string) store.PlacementRuleRecord {
		t.Helper()
		rec := doJSON(h, "GET", "/api/v1/storage/folders", nil, nil, wTok)
		var list struct {
			Rules []store.PlacementRuleRecord `json:"rules"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		for _, r := range list.Rules {
			if r.Rule.ClientPath == clientPath {
				return r
			}
		}
		t.Fatalf("rule %s not in the list: %s", clientPath, rec.Body.String())
		return store.PlacementRuleRecord{}
	}

	// Two folders on one pool with the same values save.
	if rec := doJSON(h, "POST", "/api/v1/storage/folders", rule("/srv/one", "/mnt/disk1/a", 16<<20), nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("create one: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "POST", "/api/v1/storage/folders", rule("/srv/two", "/mnt/disk1/b", 16<<20), nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("create two: %d %s", rec.Code, rec.Body.String())
	}
	// A third on the same pool asking a different reserve is refused, naming
	// both folders and the pool, and is not saved.
	rec := doJSON(h, "POST", "/api/v1/storage/folders", rule("/srv/three", "/mnt/disk1/c", 32<<20), nil, wTok)
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflicting reserve: want 409, got %d %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"/srv/three", "/srv/one", "different reserves", "one reserve for every folder"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("conflict message missing %q: %s", want, rec.Body.String())
		}
	}
	// The refusal saved nothing.
	if listed := doJSON(h, "GET", "/api/v1/storage/folders", nil, nil, wTok); strings.Contains(listed.Body.String(), "/srv/three") {
		t.Fatalf("the refused rule was saved: %s", listed.Body.String())
	}

	// A folder on another pool asks its own budget.
	if rec := doJSON(h, "POST", "/api/v1/storage/folders", rule("/srv/four", "/mnt/disk2/d", 32<<20), nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("create four on another pool: %d %s", rec.Code, rec.Body.String())
	}
	// A recovery target two folders on one pool disagree about is refused the
	// same way, on edit.
	five := rule("/srv/five", "/mnt/disk1/e", 16<<20)
	five.RecoveryTargetBytes = 32 << 20
	if rec := doJSON(h, "POST", "/api/v1/storage/folders", five, nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("create five: %d %s", rec.Code, rec.Body.String())
	}
	two := find(t, "/srv/two")
	moved := rule("/srv/two", "/mnt/disk1/b", 16<<20)
	moved.RecoveryTargetBytes = 64 << 20
	rec = doJSON(h, "PUT", "/api/v1/storage/folders/"+two.ID, updateBody(moved, two.Revision), nil, wTok)
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflicting recovery target: want 409, got %d %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"/srv/two", "/srv/five", "different recovery targets"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("recovery conflict message missing %q: %s", want, rec.Body.String())
		}
	}

	// An edit never conflicts with the rule's own saved values: the only rule
	// on its pool may change its mind.
	if rec := doJSON(h, "POST", "/api/v1/storage/folders", rule("/srv/seven", "/mnt/tank/g", 16<<20), nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("create seven: %d %s", rec.Code, rec.Body.String())
	}
	seven := find(t, "/srv/seven")
	rec = doJSON(h, "PUT", "/api/v1/storage/folders/"+seven.ID, updateBody(rule("/srv/seven", "/mnt/tank/g", 32<<20), seven.Revision), nil, wTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit conflicting with its own saved values: %d %s", rec.Code, rec.Body.String())
	}
}

// A pool's budget goes with the last rule that asks for it; a pool another
// rule still uses keeps its budget.
func TestPlacementDeleteFreesPoolBudgets(t *testing.T) {
	mock := driver.NewMock()
	_, st, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, mock)
	_, wTok, err := authMgr.CreateAPIKey(context.Background(), "storage-w", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	disk1Pool, err := mock.PlacementPoolID(ctx, "/mnt/disk1/a")
	if err != nil || disk1Pool == "" {
		t.Fatalf("demo pool id for /mnt/disk1: %q %v", disk1Pool, err)
	}
	disk2Pool, err := mock.PlacementPoolID(ctx, "/mnt/disk2/d")
	if err != nil || disk2Pool == "" || disk2Pool == disk1Pool {
		t.Fatalf("demo pool id for /mnt/disk2: %q %v", disk2Pool, err)
	}
	for _, pool := range []string{disk1Pool, disk2Pool} {
		if _, err := st.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: pool, ReserveBytes: 16 << 20}); err != nil {
			t.Fatalf("seed budget %s: %v", pool, err)
		}
	}
	create := func(clientPath, dir string) store.PlacementRuleRecord {
		rec := doJSON(h, "POST", "/api/v1/storage/folders", domain.PlacementRule{
			ClientPath: clientPath,
			Primary:    domain.PlacementTier{Directories: []string{dir}, ReserveBytes: 16 << 20},
			Direction:  "off",
		}, nil, wTok)
		if rec.Code != http.StatusOK {
			t.Fatalf("create %s: %d %s", clientPath, rec.Code, rec.Body.String())
		}
		var saved store.PlacementRuleRecord
		if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
			t.Fatal(err)
		}
		return saved
	}
	one := create("/srv/one", "/mnt/disk1/a")
	oneB := create("/srv/one-b", "/mnt/disk1/b")
	create("/srv/two", "/mnt/disk2/d")

	// Deleting one of the two rules on the disk1 pool leaves the budget: the
	// other rule still asks for it.
	if rec := doJSON(h, "DELETE", "/api/v1/storage/folders/"+one.ID+"?revision=1", nil, nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("delete one: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := st.GetPlacementBudget(ctx, disk1Pool); err != nil {
		t.Fatalf("budget of a pool a rule still uses was removed: %v", err)
	}
	// Deleting the last rule on the pool removes that pool's budget, and only
	// that one.
	if rec := doJSON(h, "DELETE", "/api/v1/storage/folders/"+oneB.ID+"?revision=1", nil, nil, wTok); rec.Code != http.StatusOK {
		t.Fatalf("delete one-b: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := st.GetPlacementBudget(ctx, disk1Pool); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("freed pool kept its budget: %v", err)
	}
	if _, err := st.GetPlacementBudget(ctx, disk2Pool); err != nil {
		t.Fatalf("in-use pool lost its budget: %v", err)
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

// handoffWatchHost is the demo machine with a watch that says the agent left
// an interrupted move for review.
type handoffWatchHost struct{ *driver.MockHost }

func (h handoffWatchHost) WatchPlacementRules(ctx context.Context, rules []driver.PlacementWatchRule) ([]driver.PlacementRuleWatch, error) {
	out, err := h.MockHost.WatchPlacementRules(ctx, rules)
	for i := range out {
		out[i].Handoffs = []string{"done/disk.img (handoff ab12, published): kept for review"}
	}
	return out, err
}

// An interrupted move the agent could not finish shows in the Overview's
// problems list, naming the folder and the file.
func TestPlacementInterruptedMoveIsAStorageProblem(t *testing.T) {
	_, st, _, h, roTok, _ := setupSnapshotFilesTestServer(t, handoffWatchHost{driver.NewMock()})
	ctx := context.Background()
	rec, err := st.CreatePlacementDraft(ctx, placementRule("/srv/imports", "/mnt/disk1", "off"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ActivatePlacementRule(ctx, rec.ID, rec.Revision, []domain.ApprovedAssignment{{DirPath: "/mnt/disk1"}}); err != nil {
		t.Fatal(err)
	}
	res := doJSON(h, "GET", "/api/v1/status", nil, nil, roTok)
	if res.Code != http.StatusOK {
		t.Fatalf("status: %d %s", res.Code, res.Body.String())
	}
	var out struct {
		Problems []string `json:"problems"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range out.Problems {
		if strings.Contains(p, "interrupted move") && strings.Contains(p, "/srv/imports") && strings.Contains(p, "done/disk.img") {
			found = true
		}
	}
	if !found {
		t.Fatalf("problems %q do not name the interrupted move", out.Problems)
	}
}
