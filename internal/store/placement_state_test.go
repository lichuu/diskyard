package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

func twoTierFixture(clientPath string) domain.PlacementRule {
	r := placementFixture(clientPath)
	r.Direction = "to_secondary"
	r.Secondary = &domain.PlacementTier{Directories: []string{"/mnt/archive" + clientPath}, ReserveBytes: 16 << 20}
	return r
}

// activeRule saves a two-tier draft and activates it, the only way a rule
// leaves draft.
func activeRule(t *testing.T, st *store.Store, clientPath string) store.PlacementRuleRecord {
	t.Helper()
	ctx := context.Background()
	d, err := st.CreatePlacementDraft(ctx, twoTierFixture(clientPath))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	a, err := st.ActivatePlacementRule(ctx, d.ID, d.Revision, activationAssignments(d.Rule))
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	return a
}

// Every state change a rule can make, and every one it cannot: each call is
// tried from each state, and only the moves the state table allows land.
func TestPlacementStateTransitions(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "states.db")

	type move struct {
		name string
		call func(id string, rev int64) (store.PlacementRuleRecord, error)
	}
	pause := move{"pause", func(id string, rev int64) (store.PlacementRuleRecord, error) {
		return st.PausePlacementRule(ctx, id, rev)
	}}
	resume := move{"resume", func(id string, rev int64) (store.PlacementRuleRecord, error) {
		return st.ResumePlacementRule(ctx, id, rev)
	}}
	drain := move{"drain", func(id string, rev int64) (store.PlacementRuleRecord, error) {
		return st.DrainPlacementRule(ctx, id, rev, "primary")
	}}
	detach := move{"detach", func(id string, rev int64) (store.PlacementRuleRecord, error) {
		return st.DetachPlacementRule(ctx, id, rev)
	}}
	moves := []move{pause, resume, drain, detach}

	// reach puts a fresh rule into a state through allowed moves only.
	n := 0
	reach := func(state string) store.PlacementRuleRecord {
		n++
		path := "/srv/s" + strings.Repeat("x", n)
		if state == "draft" {
			d, err := st.CreatePlacementDraft(ctx, twoTierFixture(path))
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			return d
		}
		rec := activeRule(t, st, path)
		var err error
		switch state {
		case "paused":
			rec, err = st.PausePlacementRule(ctx, rec.ID, rec.Revision)
		case "draining":
			rec, err = st.DrainPlacementRule(ctx, rec.ID, rec.Revision, "primary")
		}
		if err != nil {
			t.Fatalf("reach %s: %v", state, err)
		}
		return rec
	}
	allowed := map[string]map[string]string{
		"draft":    {},
		"active":   {"pause": "paused", "drain": "draining", "detach": "draft"},
		"paused":   {"resume": "active", "drain": "draining", "detach": "draft"},
		"draining": {"detach": "draft"},
	}
	for _, from := range []string{"draft", "active", "paused", "draining"} {
		for _, m := range moves {
			rec := reach(from)
			got, err := m.call(rec.ID, rec.Revision)
			want, ok := allowed[from][m.name]
			if !ok {
				if !errors.Is(err, store.ErrConflict) {
					t.Errorf("%s from %s: got %+v %v, want a conflict", m.name, from, got, err)
				}
				if again, _ := st.GetPlacementRule(ctx, rec.ID); again.State != from || again.Revision != rec.Revision {
					t.Errorf("refused %s from %s changed the rule: %+v", m.name, from, again)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s from %s: %v", m.name, from, err)
				continue
			}
			stored, _ := st.GetPlacementRule(ctx, rec.ID)
			if got.State != want || stored.State != want || stored.Revision != rec.Revision+1 {
				t.Errorf("%s from %s: returned %s, stored %s at %d, want %s at %d", m.name, from, got.State, stored.State, stored.Revision, want, rec.Revision+1)
			}
		}
	}
}

// Drain remembers the kept tier while the rule drains; detach clears it and
// forgets the approved storage, so the draft cannot be put back to active
// except by an activation that verifies the machine again.
func TestPlacementDrainAndDetachRecords(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "drain.db")
	rec := activeRule(t, st, "/srv/imports")

	drained, err := st.DrainPlacementRule(ctx, rec.ID, rec.Revision, "secondary")
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	got, err := st.GetPlacementRule(ctx, rec.ID)
	if err != nil || got.State != "draining" || got.KeepTier != "secondary" || len(got.ApprovedAssignments) != 2 {
		t.Fatalf("after drain: %+v %v", got, err)
	}
	if drained.KeepTier != "secondary" {
		t.Errorf("drain returned %+v", drained)
	}

	for _, pool := range []string{"pool-fast", "pool-shared"} {
		if _, err := st.UpsertPlacementBudget(ctx, store.PlacementBudget{PoolID: pool, ReserveBytes: 1 << 20}); err != nil {
			t.Fatalf("budget: %v", err)
		}
	}
	// A refused detach frees nothing.
	if _, err := st.DetachPlacementRule(ctx, rec.ID, got.Revision-1, "pool-fast"); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale detach: %v", err)
	}
	if _, err := st.GetPlacementBudget(ctx, "pool-fast"); err != nil {
		t.Fatalf("a refused detach removed a budget: %v", err)
	}
	back, err := st.DetachPlacementRule(ctx, rec.ID, got.Revision, "pool-fast")
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	if _, err := st.GetPlacementBudget(ctx, "pool-fast"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the freed budget survived the detach: %v", err)
	}
	if _, err := st.GetPlacementBudget(ctx, "pool-shared"); err != nil {
		t.Errorf("a budget another rule uses was removed: %v", err)
	}
	got, err = st.GetPlacementRule(ctx, rec.ID)
	if err != nil || got.State != "draft" || got.KeepTier != "" || len(got.ApprovedAssignments) != 0 || got.Revision != back.Revision {
		t.Fatalf("after detach: %+v %v", got, err)
	}
	// A new activation takes it out of draft again.
	if _, err := st.ActivatePlacementRule(ctx, rec.ID, got.Revision, activationAssignments(got.Rule)); err != nil {
		t.Errorf("activating the detached draft again: %v", err)
	}

	// A single-tier rule has nothing to drain.
	single, err := st.CreatePlacementDraft(ctx, placementFixture("/srv/single"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	single, err = st.ActivatePlacementRule(ctx, single.ID, single.Revision, activationAssignments(single.Rule))
	if err != nil {
		t.Fatalf("activate single: %v", err)
	}
	if _, err := st.DrainPlacementRule(ctx, single.ID, single.Revision, "primary"); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "one tier") {
		t.Errorf("drain of a single-tier rule: %v", err)
	}
}

// A stale revision changes nothing, for every move.
func TestPlacementStateStaleRevisions(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "stale-states.db")
	rec := activeRule(t, st, "/srv/imports")
	paused, err := st.PausePlacementRule(ctx, rec.ID, rec.Revision)
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	old := rec.Revision // what a second browser tab still holds
	for name, call := range map[string]func() (store.PlacementRuleRecord, error){
		"pause":  func() (store.PlacementRuleRecord, error) { return st.PausePlacementRule(ctx, rec.ID, old) },
		"resume": func() (store.PlacementRuleRecord, error) { return st.ResumePlacementRule(ctx, rec.ID, old) },
		"drain":  func() (store.PlacementRuleRecord, error) { return st.DrainPlacementRule(ctx, rec.ID, old, "primary") },
		"detach": func() (store.PlacementRuleRecord, error) { return st.DetachPlacementRule(ctx, rec.ID, old) },
	} {
		if _, err := call(); !errors.Is(err, store.ErrStale) {
			t.Errorf("stale %s: %v", name, err)
		}
	}
	got, _ := st.GetPlacementRule(ctx, rec.ID)
	if got.State != "paused" || got.Revision != paused.Revision || got.UpdatedAt != paused.UpdatedAt {
		t.Fatalf("stale moves changed the rule: %+v", got)
	}
	if _, err := st.PausePlacementRule(ctx, "pl_missing", 1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown rule: %v", err)
	}
}

// The server, not the caller, says what the saved rule is.
func TestResolvePlacementAction(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "resolve.db")
	rec := activeRule(t, st, "/srv/imports")
	req := func(action string, rev int64) domain.StorageOpRequest {
		q := &domain.PlacementRequest{RuleID: rec.ID, Revision: rev}
		if action == "drain" {
			q.KeepTier = "primary"
		}
		return domain.StorageOpRequest{Kind: "placement", Action: action, Placement: q}
	}

	got, err := st.ResolvePlacementAction(ctx, req("detach", rec.Revision))
	if err != nil {
		t.Fatalf("resolve detach: %v", err)
	}
	s := got.Placement.Saved
	if s == nil || s.State != "active" || s.Rule.ClientPath != "/srv/imports" || len(s.ApprovedAssignments) != 2 {
		t.Fatalf("resolved %+v", s)
	}
	if got.Validate() != nil {
		t.Errorf("a resolved request does not validate: %v", got.Validate())
	}

	// A caller that brings its own saved rule is refused, here and by the
	// gate HTTP and MCP run before planning.
	forged := req("detach", rec.Revision)
	forged.Placement.Saved = &domain.SavedPlacement{State: "active", Rule: twoTierFixture("/srv/elsewhere")}
	if _, err := st.ResolvePlacementAction(ctx, forged); err == nil || !strings.Contains(err.Error(), "never by a caller") {
		t.Errorf("caller-supplied rule: %v", err)
	}
	if err := st.CheckPlacement(ctx, forged); err == nil || !strings.Contains(err.Error(), "never by a caller") {
		t.Errorf("check of a caller-supplied rule: %v", err)
	}

	if _, err := st.ResolvePlacementAction(ctx, req("detach", rec.Revision-1)); !errors.Is(err, store.ErrStale) {
		t.Errorf("stale resolve: %v", err)
	}
	if _, err := st.ResolvePlacementAction(ctx, req("pause", rec.Revision)); err == nil {
		t.Error("pause was resolved into a plan")
	}
	draft, _ := st.CreatePlacementDraft(ctx, twoTierFixture("/srv/draft"))
	if _, err := st.ResolvePlacementAction(ctx, domain.StorageOpRequest{Kind: "placement", Action: "detach",
		Placement: &domain.PlacementRequest{RuleID: draft.ID, Revision: draft.Revision}}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("detach of a draft: %v", err)
	}
	drained, err := st.DrainPlacementRule(ctx, rec.ID, rec.Revision, "primary")
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if _, err := st.ResolvePlacementAction(ctx, req("drain", drained.Revision)); !errors.Is(err, store.ErrConflict) {
		t.Errorf("drain of a draining rule: %v", err)
	}
	got, err = st.ResolvePlacementAction(ctx, req("detach", drained.Revision))
	if err != nil || got.Placement.Saved.State != "draining" || got.Placement.Saved.KeepTier != "primary" {
		t.Fatalf("resolve detach of a draining rule: %+v %v", got.Placement, err)
	}
}

// Detach is refused while a share or job depends on a branch directory or
// the rule; a share of the client path keeps working and does not block.
func TestResolveDetachRefusesDependents(t *testing.T) {
	ctx := context.Background()
	st, _ := openPlacementStore(t, "deps.db")
	rec := activeRule(t, st, "/srv/imports")
	detach := domain.StorageOpRequest{Kind: "placement", Action: "detach", Placement: &domain.PlacementRequest{RuleID: rec.ID, Revision: rec.Revision}}

	if _, err := st.UpsertShareDirect(ctx, domain.Share{Name: "imports", Path: "/srv/imports", SMB: domain.SMBConfig{Enabled: true, Access: "public"}}); err != nil {
		t.Fatalf("share: %v", err)
	}
	if _, err := st.ResolvePlacementAction(ctx, detach); err != nil {
		t.Fatalf("a share of the client path blocked detach: %v", err)
	}

	cases := []struct {
		name  string
		add   func() error
		want  string
		clean func()
	}{
		{name: "share on a branch", want: "share raw",
			add: func() error {
				_, err := st.UpsertShareDirect(ctx, domain.Share{Name: "raw", Path: "/mnt/archive/srv/imports/old", SMB: domain.SMBConfig{Enabled: true, Access: "public"}})
				return err
			},
			clean: func() {
				_, _ = st.UpsertShareDirect(ctx, domain.Share{Name: "raw", Path: "/srv/raw", SMB: domain.SMBConfig{Enabled: true, Access: "public"}})
			}},
		{name: "job naming a branch path", want: "job nightly",
			add: func() error {
				spec, _ := json.Marshal(map[string]any{"sources": []string{"/mnt/fast/srv/imports"}})
				return st.UpsertJob(ctx, domain.Job{ID: "j1", Name: "nightly", Kind: "backup.restic", Spec: spec})
			},
			clean: func() { _ = st.DeleteJob(ctx, "j1") }},
		{name: "job naming the rule", want: "works on this rule",
			add: func() error {
				spec, _ := json.Marshal(map[string]any{"ruleId": rec.ID})
				return st.UpsertJob(ctx, domain.Job{ID: "j2", Name: "mover", Kind: "storage.op", Spec: spec})
			},
			clean: func() { _ = st.DeleteJob(ctx, "j2") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.add(); err != nil {
				t.Fatalf("add: %v", err)
			}
			_, err := st.ResolvePlacementAction(ctx, detach)
			if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a conflict naming %q", err, tc.want)
			}
			tc.clean()
			if _, err := st.ResolvePlacementAction(ctx, detach); err != nil {
				t.Fatalf("still refused after removing it: %v", err)
			}
		})
	}
}

// The note of a plan goes an hour after it was made; the helper has long
// dropped the plan itself.
func TestOldPlacementPlansAreForgotten(t *testing.T) {
	ctx := context.Background()
	st, dir := openPlacementStore(t, "plans.db")
	for _, id := range []string{"old", "recent"} {
		if err := st.RememberPlacementPlan(ctx, id, "pl_gone", 1); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := store.OpenRawForTest(filepath.Join(dir, "plans.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE placement_plans SET created_at = created_at - CASE plan_id WHEN 'old' THEN 3660 ELSE 3000 END`); err != nil {
		t.Fatal(err)
	}
	if err := st.RememberPlacementPlan(ctx, "new", "pl_gone", 1); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := raw.QueryRow(`SELECT group_concat(plan_id, ' ') FROM (SELECT plan_id FROM placement_plans ORDER BY plan_id)`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != "new recent" {
		t.Fatalf("notes left: %q", left)
	}
}
