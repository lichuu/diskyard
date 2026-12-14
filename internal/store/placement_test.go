package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func openPlacementStore(t *testing.T, name string) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, name), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st, dir
}

func placementFixture(clientPath string) domain.PlacementRule {
	return domain.PlacementRule{
		ClientPath: clientPath,
		Primary: domain.PlacementTier{
			Directories:  []string{"/mnt/fast" + clientPath},
			ReserveBytes: 16 << 20,
		},
		Direction: "off",
	}
}

// activationAssignments stands in for what an activation records: one
// assignment per branch directory of the rule, with made-up storage ids.
func activationAssignments(rule domain.PlacementRule) []domain.ApprovedAssignment {
	var out []domain.ApprovedAssignment
	for i, dir := range rule.Paths()[1:] {
		out = append(out, domain.ApprovedAssignment{
			DirPath:    dir,
			MountPoint: dir,
			FSType:     "ext4",
			FSUUID:     fmt.Sprintf("11111111-2222-4333-8444-%012x", i),
			PoolKind:   "single",
		})
	}
	return out
}

func TestPlacementRuleLifecycle(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "lifecycle.db")

	rule := placementFixture("/srv/media")
	created, err := st.CreatePlacementDraft(ctx, rule)
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	if created.ID == "" || created.Revision != 1 || created.State != "draft" {
		t.Fatalf("unexpected created record: %+v", created)
	}

	got, err := st.GetPlacementRule(ctx, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Rule.ClientPath != "/srv/media" || got.State != "draft" || got.Revision != 1 {
		t.Fatalf("get returned %+v", got)
	}

	other, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/photos"))
	if err != nil {
		t.Fatalf("create second draft: %v", err)
	}
	list, err := st.ListPlacementRules(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 || list[0].Rule.ClientPath != "/srv/media" || list[1].Rule.ClientPath != "/srv/photos" {
		t.Fatalf("list returned %+v", list)
	}

	updatedRule := rule
	updatedRule.Direction = "to_secondary"
	updatedRule.Secondary = &domain.PlacementTier{Directories: []string{"/mnt/archive/media"}, ReserveBytes: 16 << 20}
	updated, err := st.UpdatePlacementRule(ctx, created.ID, 1, updatedRule)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Revision != 2 || updated.Rule.Secondary == nil || updated.State != "draft" {
		t.Fatalf("update returned %+v", updated)
	}

	activated, err := st.ActivatePlacementRule(ctx, created.ID, 2, activationAssignments(updated.Rule))
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if activated.State != "active" || activated.Revision != 3 {
		t.Fatalf("activate returned %+v", activated)
	}
	if len(activated.ApprovedAssignments) != len(updated.Rule.Paths())-1 {
		t.Fatalf("activated without recording the storage: %+v", activated)
	}
	if again, err := st.GetPlacementRule(ctx, created.ID); err != nil || !reflect.DeepEqual(again.ApprovedAssignments, activated.ApprovedAssignments) {
		t.Fatalf("recorded assignments did not survive the round trip: %+v %v", again, err)
	}
	// A second activation of the same rule is refused: it is not a draft anymore.
	if _, err := st.ActivatePlacementRule(ctx, created.ID, 3, activationAssignments(updated.Rule)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("activating an active rule: %v", err)
	}
	// Assignments that do not name every branch directory exactly once are refused.
	short, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/short"))
	if err != nil {
		t.Fatalf("create short: %v", err)
	}
	slim := activationAssignments(short.Rule)
	if _, err := st.ActivatePlacementRule(ctx, short.ID, short.Revision, slim[:0]); err == nil {
		t.Fatal("activating with no recorded storage was accepted")
	}
	if _, err := st.ActivatePlacementRule(ctx, short.ID, short.Revision, append(slim, domain.ApprovedAssignment{DirPath: "/somewhere/else"})); err == nil {
		t.Fatal("activating with an assignment outside the rule was accepted")
	}
	if got, err := st.GetPlacementRule(ctx, short.ID); err != nil || got.State != "draft" {
		t.Fatalf("refused activation changed the rule: %+v %v", got, err)
	}
	// A rule with no recorded storage cannot be moved out of draft any other
	// way either; the storage is what activation verifies first.
	if _, err := st.PausePlacementRule(ctx, short.ID, short.Revision); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("pausing an unactivated rule: %v", err)
	}
	if err := st.DeletePlacementRule(ctx, short.ID, short.Revision); err != nil {
		t.Fatalf("delete short: %v", err)
	}
	if _, err := st.DrainPlacementRule(ctx, created.ID, 3, "tertiary"); err == nil {
		t.Fatal("expected an unknown kept tier to be refused")
	}

	// A rule in use describes a live view: it is neither edited nor deleted.
	if _, err := st.UpdatePlacementRule(ctx, created.ID, 3, updated.Rule); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("edit of a rule in use: %v", err)
	}
	if err := st.DeletePlacementRule(ctx, created.ID, 3); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("delete of a rule in use: %v", err)
	}
	back, err := st.DetachPlacementRule(ctx, created.ID, 3)
	if err != nil {
		t.Fatalf("back to draft: %v", err)
	}
	if err := st.DeletePlacementRule(ctx, created.ID, back.Revision); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.GetPlacementRule(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get after delete: %v", err)
	}
	if rules, err := st.ListPlacementRules(ctx); err != nil || len(rules) != 1 || rules[0].ID != other.ID {
		t.Fatalf("unrelated rule removed: %+v err=%v", rules, err)
	}
	if _, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/bad",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/bad"}, ReserveBytes: 1},
		Direction:  "to_secondary", // no secondary tier
	}); err == nil {
		t.Fatal("expected invalid rule to be refused")
	}
}

func TestPlacementRuleStaleWritesRefusedAndChangeNothing(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "stale.db")

	created, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/media"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := st.UpdatePlacementRule(ctx, created.ID, 99, placementFixture("/srv/media")); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale update: %v", err)
	}
	if _, err := st.DetachPlacementRule(ctx, created.ID, 99); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale detach: %v", err)
	}
	if err := st.DeletePlacementRule(ctx, created.ID, 99); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale delete: %v", err)
	}

	got, err := st.GetPlacementRule(ctx, created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Revision != 1 || got.State != "draft" || got.UpdatedAt != created.UpdatedAt {
		t.Fatalf("stale writes changed the rule: %+v", got)
	}

	budget := store.PlacementBudget{PoolID: "pool-ssd", ReserveBytes: 16 << 20, RecoveryTargetBytes: 32 << 20}
	createdBudget, err := st.UpsertPlacementBudget(ctx, budget)
	if err != nil {
		t.Fatalf("budget create: %v", err)
	}
	if createdBudget.Revision != 1 {
		t.Fatalf("budget create returned %+v", createdBudget)
	}
	stale := createdBudget
	stale.Revision = 7
	if _, err := st.UpsertPlacementBudget(ctx, stale); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale budget upsert: %v", err)
	}
	gotBudget, err := st.GetPlacementBudget(ctx, "pool-ssd")
	if err != nil {
		t.Fatalf("budget get: %v", err)
	}
	if gotBudget.ReserveBytes != 16<<20 || gotBudget.Revision != 1 {
		t.Fatalf("stale budget upsert changed the row: %+v", gotBudget)
	}
	if _, err := st.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: "pool-x", ReserveBytes: -1}); err == nil {
		t.Fatal("expected negative reserve to be refused")
	}
	if _, err := st.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: "pool-x", ReserveBytes: 100, RecoveryTargetBytes: 100}); err == nil {
		t.Fatal("expected recovery target not above reserve to be refused")
	}
	if _, err := st.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: "  ", ReserveBytes: 10}); err == nil {
		t.Fatal("expected empty pool id to be refused")
	}
}

func TestPlacementRuleConcurrentUpdatesOneWins(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "concurrent.db")
	created, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/media"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rule := placementFixture("/srv/media")
			rule.RecoveryTargetBytes = int64(i+1) * (64 << 20)
			_, err := st.UpdatePlacementRule(ctx, created.ID, created.Revision, rule)
			results[i] = err
		}(i)
	}
	wg.Wait()

	ok, stale := 0, 0
	for _, err := range results {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, store.ErrStale):
			stale++
		default:
			t.Fatalf("unexpected update result: %v", err)
		}
	}
	if ok != 1 || stale != 1 {
		t.Fatalf("expected exactly one winner, got ok=%d stale=%d (%v)", ok, stale, results)
	}
	got, err := st.GetPlacementRule(ctx, created.ID)
	if err != nil || got.Revision != 2 {
		t.Fatalf("rule after concurrent updates: %+v err=%v", got, err)
	}
}

func TestPlacementRuleOverlappingClientPathsRefused(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "overlap.db")
	if _, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/media")); err != nil {
		t.Fatalf("create: %v", err)
	}
	other, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/photos"))
	if err != nil {
		t.Fatalf("create sibling: %v", err)
	}

	for _, path := range []string{"/srv/media", "/srv/media/inbound", "/srv"} {
		if _, err := st.CreatePlacementDraft(ctx, placementFixture(path)); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("create %s: want ErrConflict, got %v", path, err)
		}
	}
	// Updating onto another rule's path is refused too...
	if _, err := st.UpdatePlacementRule(ctx, other.ID, other.Revision, placementFixture("/srv/media")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("update onto taken path: want ErrConflict, got %v", err)
	}
	// ...but keeping one's own path is fine (a rule never conflicts with itself).
	if _, err := st.UpdatePlacementRule(ctx, other.ID, other.Revision, placementFixture("/srv/photos")); err != nil {
		t.Fatalf("update own path: %v", err)
	}
}

func TestPlacementBudgetsRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "budgets.db")
	if _, err := st.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: "pool-ssd", ReserveBytes: 16 << 20, RecoveryTargetBytes: 32 << 20}); err != nil {
		t.Fatalf("create budget: %v", err)
	}
	updated, err := st.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: "pool-ssd", Revision: 1, ReserveBytes: 64 << 20})
	if err != nil {
		t.Fatalf("update budget: %v", err)
	}
	if updated.Revision != 2 || updated.RecoveryTargetBytes != 0 {
		t.Fatalf("update returned %+v", updated)
	}
	list, err := st.ListPlacementBudgets(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].ReserveBytes != 64<<20 {
		t.Fatalf("list returned %+v", list)
	}
	if _, err := st.GetPlacementBudget(ctx, "pool-missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing budget: %v", err)
	}
}

// Activation writes the pool budgets it decided in the same transaction that
// moves the rule to active: a refused activation writes neither, and a second
// activation on the same pool replaces the budget at the next revision.
func TestPlacementActivateWritesBudgetsAtomically(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "activate-budgets.db")

	rule, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/media"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	budgets := []store.PlacementBudget{
		{PoolID: "pool-ssd", ReserveBytes: 16 << 20, RecoveryTargetBytes: 32 << 20},
		{PoolID: "pool-array", ReserveBytes: 8 << 20},
	}
	activated, err := st.ActivatePlacementRuleWithBudgets(ctx, rule.ID, rule.Revision, activationAssignments(rule.Rule), budgets)
	if err != nil {
		t.Fatalf("activate with budgets: %v", err)
	}
	if activated.State != store.PlacementStateActive || activated.Revision != 2 {
		t.Fatalf("activate returned %+v", activated)
	}
	for _, want := range budgets {
		got, err := st.GetPlacementBudget(ctx, want.PoolID)
		if err != nil {
			t.Fatalf("budget %s not written with the activation: %v", want.PoolID, err)
		}
		if got.ReserveBytes != want.ReserveBytes || got.RecoveryTargetBytes != want.RecoveryTargetBytes || got.Revision != 1 {
			t.Fatalf("budget %s: %+v", want.PoolID, got)
		}
	}

	// A refused activation writes neither the rule nor any budget, not even
	// the valid ones beside the invalid.
	other, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/photos"))
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	bad := []store.PlacementBudget{
		{PoolID: "pool-fresh", ReserveBytes: 4 << 20},
		{PoolID: "pool-broken", ReserveBytes: -1},
	}
	if _, err := st.ActivatePlacementRuleWithBudgets(ctx, other.ID, other.Revision, activationAssignments(other.Rule), bad); err == nil {
		t.Fatal("activation with an invalid budget was accepted")
	}
	for _, pool := range []string{"pool-broken", "pool-fresh"} {
		if _, err := st.GetPlacementBudget(ctx, pool); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("refused activation wrote budget %s: %v", pool, err)
		}
	}
	if got, err := st.GetPlacementRule(ctx, other.ID); err != nil || got.State != store.PlacementStateDraft {
		t.Fatalf("refused activation changed the rule: %+v %v", got, err)
	}

	// A second activation on the same pool replaces the budget at the next
	// revision; a pool it does not name keeps its budget.
	third, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/videos"))
	if err != nil {
		t.Fatalf("create third: %v", err)
	}
	if _, err := st.ActivatePlacementRuleWithBudgets(ctx, third.ID, third.Revision, activationAssignments(third.Rule),
		[]store.PlacementBudget{{PoolID: "pool-ssd", ReserveBytes: 64 << 20}}); err != nil {
		t.Fatalf("second activation: %v", err)
	}
	got, err := st.GetPlacementBudget(ctx, "pool-ssd")
	if err != nil || got.Revision != 2 || got.ReserveBytes != 64<<20 {
		t.Fatalf("budget after the second activation: %+v %v", got, err)
	}
	if kept, err := st.GetPlacementBudget(ctx, "pool-array"); err != nil || kept.Revision != 1 || kept.ReserveBytes != 8<<20 {
		t.Fatalf("untouched budget changed: %+v %v", kept, err)
	}
}

// Deleting a rule removes the budgets of the pools no saved rule asks for any
// more, in the same transaction as the rule; a stale delete frees nothing.
func TestPlacementDeleteFreesPoolBudgets(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "delete-budgets.db")
	for _, b := range []store.PlacementBudget{
		{PoolID: "pool-ssd", ReserveBytes: 16 << 20},
		{PoolID: "pool-array", ReserveBytes: 8 << 20},
		{PoolID: "pool-videos", ReserveBytes: 4 << 20},
	} {
		if _, err := st.UpsertPlacementBudget(ctx, b); err != nil {
			t.Fatalf("seed budget: %v", err)
		}
	}

	one, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/one"))
	if err != nil {
		t.Fatalf("create one: %v", err)
	}
	// Deleting one frees pool-ssd: the rule and that budget go together, and
	// only that budget.
	if err := st.DeletePlacementRule(ctx, one.ID, one.Revision, "pool-ssd"); err != nil {
		t.Fatalf("delete one: %v", err)
	}
	if _, err := st.GetPlacementRule(ctx, one.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rule survived delete: %v", err)
	}
	if _, err := st.GetPlacementBudget(ctx, "pool-ssd"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("freed pool kept its budget: %v", err)
	}
	if _, err := st.GetPlacementBudget(ctx, "pool-array"); err != nil {
		t.Fatalf("unrelated budget removed: %v", err)
	}

	// A stale delete frees nothing, in the transaction it never commits.
	third, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/three"))
	if err != nil {
		t.Fatalf("create third: %v", err)
	}
	if err := st.DeletePlacementRule(ctx, third.ID, third.Revision+5, "pool-videos"); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale delete: %v", err)
	}
	if _, err := st.GetPlacementBudget(ctx, "pool-videos"); err != nil {
		t.Fatalf("stale delete freed a budget: %v", err)
	}
	if got, err := st.GetPlacementRule(ctx, third.ID); err != nil || got.Revision != 1 {
		t.Fatalf("stale delete changed the rule: %+v %v", got, err)
	}

	// A delete with no freed pools leaves every budget alone.
	two, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/two"))
	if err != nil {
		t.Fatalf("create two: %v", err)
	}
	if err := st.DeletePlacementRule(ctx, two.ID, two.Revision); err != nil {
		t.Fatalf("delete two: %v", err)
	}
	if _, err := st.GetPlacementBudget(ctx, "pool-videos"); err != nil {
		t.Fatalf("plain delete removed a budget: %v", err)
	}
}

func TestPlacementBundleRoundTripRestoresDraftRules(t *testing.T) {
	ctx := context.Background()
	src, _ := openPlacementStore(t, "bundle-src.db")

	media, err := src.CreatePlacementDraft(ctx, placementFixture("/srv/media"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := src.ActivatePlacementRule(ctx, media.ID, media.Revision, activationAssignments(media.Rule)); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if _, err := src.CreatePlacementDraft(ctx, placementFixture("/srv/photos")); err != nil {
		t.Fatalf("create photos: %v", err)
	}
	budget, err := src.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: "pool-ssd", ReserveBytes: 16 << 20, RecoveryTargetBytes: 32 << 20})
	if err != nil {
		t.Fatalf("budget: %v", err)
	}

	bundle, err := src.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if len(bundle.PlacementRules) != 2 || len(bundle.PlacementBudgets) != 1 {
		t.Fatalf("export missing placement: %+v", bundle.PlacementBudgets)
	}
	exportedHas := false
	for _, r := range bundle.PlacementRules {
		if r.ID == media.ID && len(r.ApprovedAssignments) > 0 {
			exportedHas = true
		}
	}
	if !exportedHas {
		t.Fatal("export dropped the recorded storage of the active rule")
	}
	// The bundle crosses a real JSON boundary (file download/upload).
	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded store.ConfigBundle
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	dst, _ := openPlacementStore(t, "bundle-dst.db")
	host := driver.NewMock()
	summary, err := dst.ImportConfigBundle(ctx, host, decoded, "tester")
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if summary.PlacementRules != 2 || summary.PlacementBudgets != 1 {
		t.Fatalf("summary: %+v", summary)
	}
	rules, err := dst.ListPlacementRules(ctx)
	if err != nil {
		t.Fatalf("list imported: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("want 2 rules, got %+v", rules)
	}
	for _, r := range rules {
		// "Restored rules start disabled": active must not survive the round trip.
		if r.State != "draft" {
			t.Fatalf("imported rule %s has state %s", r.ID, r.State)
		}
		// And with it the recorded storage goes: what the other machine
		// verified is not approved here.
		if len(r.ApprovedAssignments) != 0 {
			t.Fatalf("imported rule %s carries approved assignments: %+v", r.ID, r.ApprovedAssignments)
		}
	}
	importedMedia := rules[0]
	for _, r := range rules {
		if r.Rule.ClientPath == "/srv/media" {
			importedMedia = r
		}
	}
	if importedMedia.ID != media.ID {
		t.Fatalf("rule identity not preserved: %s vs %s", importedMedia.ID, media.ID)
	}
	if len(importedMedia.Rule.Primary.Directories) != 1 || importedMedia.Rule.Primary.ReserveBytes != 16<<20 {
		t.Fatalf("policy not preserved: %+v", importedMedia.Rule)
	}
	gotBudget, err := dst.GetPlacementBudget(ctx, "pool-ssd")
	if err != nil {
		t.Fatalf("imported budget: %v", err)
	}
	if gotBudget.ReserveBytes != budget.ReserveBytes || gotBudget.RecoveryTargetBytes != budget.RecoveryTargetBytes {
		t.Fatalf("budget not preserved: %+v", gotBudget)
	}

	// A bundle with two nested client paths is rejected before anything is written.
	nested := decoded
	nested.PlacementRules = append(append([]store.PlacementRuleRecord{}, decoded.PlacementRules...), store.PlacementRuleRecord{Rule: placementFixture("/srv/media/inbound")})
	if err := store.ValidateConfigBundle(nested); err == nil {
		t.Fatal("expected nested bundle rule paths to be rejected")
	}
	if _, err := dst.ImportConfigBundle(ctx, host, nested, "tester"); err == nil {
		t.Fatal("expected import of nested bundle to be rejected")
	}

	// A bundle written before placement existed (fields absent) still imports.
	var legacy map[string]any
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatalf("decode map: %v", err)
	}
	delete(legacy, "placementRules")
	delete(legacy, "placementBudgets")
	legacyRaw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	var legacyBundle store.ConfigBundle
	if err := json.Unmarshal(legacyRaw, &legacyBundle); err != nil {
		t.Fatalf("decode legacy: %v", err)
	}
	dst2, _ := openPlacementStore(t, "bundle-legacy.db")
	if _, err := dst2.CreatePlacementDraft(ctx, placementFixture("/srv/keep")); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := dst2.ImportConfigBundle(ctx, host, legacyBundle, "tester"); err != nil {
		t.Fatalf("import legacy bundle: %v", err)
	}
	if rules, err := dst2.ListPlacementRules(ctx); err != nil || len(rules) != 0 {
		t.Fatalf("legacy import left placement rules behind: %+v err=%v", rules, err)
	}
}

// Importing replaces every rule, so it is refused while a rule here is in
// use, and nothing is changed.
func TestPlacementBundleImportRefusedWhileARuleIsInUse(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "bundle-live.db")
	bundle, err := st.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/media"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportConfigBundle(ctx, driver.NewMock(), bundle, "tester"); err != nil {
		t.Fatalf("import over a draft: %v", err)
	}
	rule, err = st.CreatePlacementDraft(ctx, placementFixture("/srv/media"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ActivatePlacementRule(ctx, rule.ID, rule.Revision, activationAssignments(rule.Rule)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportConfigBundle(ctx, driver.NewMock(), bundle, "tester"); err == nil {
		t.Fatal("import replaced a rule that is in use")
	}
	if got, err := st.GetPlacementRule(ctx, rule.ID); err != nil || got.State != "active" {
		t.Fatalf("rule after refused import: %+v %v", got, err)
	}
}

func TestPlacementMigrationAppliesOnExistingDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "upgrade.db")
	keyPath := filepath.Join(dir, "master.key")
	st1, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := st1.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: "pool-ssd", ReserveBytes: 1 << 20}); err != nil {
		t.Fatalf("budget: %v", err)
	}
	st1.Close()

	// Rewind the database to just before migration 008.
	rawDB, err := store.OpenRawForTest(dbPath)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	for _, stmt := range []string{
		`DELETE FROM schema_migrations WHERE version = 8`,
		`DELETE FROM schema_migrations WHERE version = 9`,
		`DELETE FROM schema_migrations WHERE version = 10`,
		`DROP TABLE placement_rules`,
		`DROP TABLE placement_budgets`,
	} {
		if _, err := rawDB.Exec(stmt); err != nil {
			t.Fatalf("downgrade %q: %v", stmt, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	st2, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()

	if _, err := st2.CreatePlacementDraft(ctx, placementFixture("/srv/media")); err != nil {
		t.Fatalf("create after migration: %v", err)
	}
	if _, err := st2.GetPlacementBudget(ctx, "pool-ssd"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("budgets table not recreated cleanly: %v", err)
	}
	check, err := store.OpenRawForTest(dbPath)
	if err != nil {
		t.Fatalf("open raw check: %v", err)
	}
	defer check.Close()
	var applied int
	if err := check.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 8`).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("migration 008 not recorded: count=%d err=%v", applied, err)
	}
	var n int
	if err := check.QueryRow(`SELECT COUNT(*) FROM placement_rules`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("placement_rules after upgrade: count=%d err=%v", n, err)
	}

	// Rewinding only 009 plays the upgrade of a machine that already has the
	// placement tables: the recorded-storage column must appear, and the rule
	// already there must keep reading, without assignments.
	for _, stmt := range []string{
		`ALTER TABLE placement_rules DROP COLUMN approved_assignments`,
		`DELETE FROM schema_migrations WHERE version = 9`,
	} {
		if _, err := check.Exec(stmt); err != nil {
			t.Fatalf("rewind 009 %q: %v", stmt, err)
		}
	}
	if err := check.Close(); err != nil {
		t.Fatalf("close raw check: %v", err)
	}
	st3, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("reopen after rewinding 009: %v", err)
	}
	defer st3.Close()
	rules, err := st3.ListPlacementRules(ctx)
	if err != nil || len(rules) != 1 || rules[0].State != "draft" || len(rules[0].ApprovedAssignments) != 0 {
		t.Fatalf("rules after the 009 upgrade: %+v %v", rules, err)
	}
}
