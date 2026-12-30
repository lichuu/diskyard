package web

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// Folder placement rules: an admin saves a per-folder SSD-first policy as a
// draft. Drafts change no storage: activation is its own step, planned from
// the saved rule and run as a storage operation (see placement_activate.go).
// A pool has one shared free-space budget, so a save that would ask one pool
// for different reserves or recovery targets than another saved rule on that
// pool already asks is refused with 409, naming both folders; a pool's budget
// is removed with the last rule that asks for it. Listing needs the read
// scope (every caller sees the same summary); saving, editing and deleting
// need storage:write and are audited. Updates and deletes carry the revision
// they were read at; a stale revision is refused with HTTP 409.

type placementRuleListBody struct {
	Rules   []store.PlacementRuleRecord `json:"rules"`
	Budgets []store.PlacementBudget     `json:"budgets"`
	// Watch is the live storage status of every active rule: per branch the
	// verdict, the reason and the expected and observed summaries, and whether
	// the view is mounted with exactly the recorded branches. Rules without an
	// approved assignment (drafts, imports) have no status to report.
	Watch []driver.PlacementRuleWatch `json:"watch,omitempty"`
}

// placementWatchInput is the active rules with their recorded approved
// assignments, in the shape the agent's watch takes.
func placementWatchInput(rules []store.PlacementRuleRecord) []driver.PlacementWatchRule {
	in := make([]driver.PlacementWatchRule, 0, len(rules))
	for _, rec := range rules {
		if rec.State != store.PlacementStateActive || len(rec.ApprovedAssignments) == 0 {
			continue
		}
		in = append(in, driver.PlacementWatchRule{ID: rec.ID, Rule: rec.Rule, Approved: rec.ApprovedAssignments})
	}
	return in
}

// placementWatch asks the machine what the storage under the active rules is
// now. A watch that cannot run leaves the list without status rather than
// failing it: the saved rules are still readable, and the alerts engine
// reports the failed watch on its own.
func (s *Server) placementWatch(ctx context.Context, rules []store.PlacementRuleRecord) []driver.PlacementRuleWatch {
	in := placementWatchInput(rules)
	if len(in) == 0 {
		return nil
	}
	out, err := s.Host.WatchPlacementRules(ctx, in)
	if err != nil {
		return nil
	}
	return out
}

// placementProblemLines turns the watch into one plain line per problem, for
// the Overview's problems list the way pool problems appear there. Only rules
// that are not what was approved, or hold a move the agent could not finish
// or undo by itself, are listed.
func (s *Server) placementProblemLines(ctx context.Context) []string {
	rules, err := s.Store.ListPlacementRules(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, w := range s.placementWatch(ctx, rules) {
		if !w.ViewOK {
			out = append(out, fmt.Sprintf("The placement view for %s: %s", w.ClientPath, w.ViewReason))
		}
		for _, b := range w.Branches {
			if b.Verdict.Kind == domain.VerdictSame {
				continue
			}
			out = append(out, fmt.Sprintf("The %s branch %s of placement folder %s: %s", b.Tier, b.Dir, w.ClientPath, b.Verdict.Reason))
		}
		for _, h := range w.Handoffs {
			out = append(out, fmt.Sprintf("An interrupted move in placement folder %s needs review: %s", w.ClientPath, h))
		}
	}
	return out
}

// placementRuleSaveBody is one rule plus the revision an edit was read at.
// Creating takes no revision; the embedded rule keeps the JSON flat.
type placementRuleSaveBody struct {
	domain.PlacementRule
	Revision int64 `json:"revision,omitempty" minimum:"0"`
}

// checkPlacementProposal runs the shared gate: domain validation of the rule,
// then the store's check that every path sits below a configured share root
// and overlaps no share.
func (s *Server) checkPlacementProposal(ctx context.Context, rule domain.PlacementRule) error {
	req := domain.StorageOpRequest{
		Kind:      "placement",
		Action:    "preview",
		Placement: &domain.PlacementRequest{Proposed: &rule},
	}
	err := s.Store.CheckPlacement(ctx, req)
	if err != nil && strings.Contains(err.Error(), "outside configured share roots") {
		// The roots the agent enforces live in its root-owned policy file and
		// the console's settings cannot go beyond them, so name that file the
		// way the agent's own refusal does.
		return fmt.Errorf("%w; to allow it, add its parent folder to \"shareRoots\" in /etc/diskyard/agent.json and restart diskyardd", err)
	}
	return err
}

func placementRuleErr(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("folder rule not found")
	case errors.Is(err, store.ErrStale):
		return huma.Error409Conflict("this folder rule changed since you read it; reload the list and try again")
	case errors.Is(err, store.ErrConflict):
		return huma.Error409Conflict(err.Error())
	default:
		return huma.Error400BadRequest(err.Error())
	}
}

// placementBudgetConflict is the resolver's refusal that two rules ask one
// pool for different values. It stays plain — the folders it names are the
// answer — and it is a conflict with the saved rules, so it is answered 409.
type placementBudgetConflict struct{ msg string }

func (e placementBudgetConflict) Error() string { return e.msg }
func (e placementBudgetConflict) Unwrap() error { return store.ErrConflict }

// tierPool names the one stable pool a tier's directories sit on, or "" when
// they do not all sit on one pool the machine could name. A budget is per
// pool, so a tier that cannot be placed on one proposes nothing.
func tierPool(pools map[string]string, dirs []string) string {
	pool := ""
	for _, dir := range dirs {
		id := pools[dir]
		if id == "" || (pool != "" && pool != id) {
			return ""
		}
		pool = id
	}
	return pool
}

// ruleTiers lists a rule's tier directories in order.
func ruleTiers(rule domain.PlacementRule) [][]string {
	out := [][]string{rule.Primary.Directories}
	if rule.Secondary != nil {
		out = append(out, rule.Secondary.Directories)
	}
	return out
}

func otherPlacementRules(saved []store.PlacementRuleRecord, exceptID string) []domain.PlacementRule {
	out := make([]domain.PlacementRule, 0, len(saved))
	for _, rec := range saved {
		if rec.ID != exceptID {
			out = append(out, rec.Rule)
		}
	}
	return out
}

// placementPools asks the machine which stable pool every branch directory of
// the rules sits on. A directory the machine cannot place is simply absent
// from the answer; a machine that cannot be read at all is an error, because a
// save that cannot tell whether the pools agree is refused, not saved unchecked.
func (s *Server) placementPools(ctx context.Context, rules []domain.PlacementRule) (map[string]string, error) {
	dirs := map[string]bool{}
	for _, rule := range rules {
		for _, dir := range rule.Paths()[1:] {
			dirs[dir] = true
		}
	}
	pools := make(map[string]string, len(dirs))
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		id, err := s.Host.PlacementPoolID(ctx, dir)
		if err != nil {
			return nil, fmt.Errorf("cannot read the storage under %s: %w", dir, err)
		}
		pools[dir] = id
	}
	return pools, nil
}

// checkPlacementBudgets refuses a rule whose tiers ask a pool for a different
// reserve or recovery target than another saved rule on that pool already
// asks: a pool has one shared budget, and two folders on it cannot disagree.
// exceptID is the rule being edited, which never conflicts with itself.
func (s *Server) checkPlacementBudgets(ctx context.Context, rule domain.PlacementRule, exceptID string) error {
	saved, err := s.Store.ListPlacementRules(ctx)
	if err != nil {
		return err
	}
	all := append([]domain.PlacementRule{rule}, otherPlacementRules(saved, exceptID)...)
	pools, err := s.placementPools(ctx, all)
	if err != nil {
		return err
	}
	poolOf := func(dirs []string) string { return tierPool(pools, dirs) }
	if _, err := domain.ResolvePlacementBudgets(all, poolOf); err != nil {
		return placementBudgetConflict{err.Error()}
	}
	return nil
}

// freedPlacementPools names the pools the rule's tiers sit on that no other
// saved rule's tiers sit on: with this rule gone those pools have no folder
// asking for a budget any more, and the budget goes with the rule.
func (s *Server) freedPlacementPools(ctx context.Context, rec store.PlacementRuleRecord) ([]string, error) {
	saved, err := s.Store.ListPlacementRules(ctx)
	if err != nil {
		return nil, err
	}
	others := otherPlacementRules(saved, rec.ID)
	pools, err := s.placementPools(ctx, append([]domain.PlacementRule{rec.Rule}, others...))
	if err != nil {
		return nil, err
	}
	kept := map[string]bool{}
	for _, rule := range others {
		for _, dirs := range ruleTiers(rule) {
			if pool := tierPool(pools, dirs); pool != "" {
				kept[pool] = true
			}
		}
	}
	var freed []string
	seen := map[string]bool{}
	for _, dirs := range ruleTiers(rec.Rule) {
		pool := tierPool(pools, dirs)
		if pool != "" && !kept[pool] && !seen[pool] {
			seen[pool] = true
			freed = append(freed, pool)
		}
	}
	return freed, nil
}

func (s *Server) registerPlacementRuleOps(api huma.API) {
	s.registerPlacementStateOps(api)
	huma.Register(api, huma.Operation{
		OperationID: "listPlacementRules",
		Method:      http.MethodGet,
		Path:        "/api/v1/storage/folders",
		Summary:     "List saved folder placement rules and pool budgets (drafts change no storage)",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body placementRuleListBody }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		// Finish any activation diskyardd recorded as done while the rule was
		// still draft, so the list never shows a state older than the machine.
		if ops, err := s.Host.ListStorageOperations(ctx); err == nil {
			s.recordPlacementActivations(ctx, ops)
		}
		rules, err := s.Store.ListPlacementRules(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		budgets, err := s.Store.ListPlacementBudgets(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body placementRuleListBody }{Body: placementRuleListBody{Rules: rules, Budgets: budgets, Watch: s.placementWatch(ctx, rules)}}, nil
	})

	saveErr := func(ctx context.Context, p auth.Principal, action, target string, err error) error {
		s.audit(ctx, p, action, target, "error", err.Error())
		return placementRuleErr(err)
	}

	huma.Register(api, huma.Operation{
		OperationID: "createPlacementRule",
		Method:      http.MethodPost,
		Path:        "/api/v1/storage/folders",
		Summary:     "Save a new folder placement rule as a draft; nothing on disk changes",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct{ Body domain.PlacementRule }) (*struct{ Body store.PlacementRuleRecord }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		if err := s.checkPlacementProposal(ctx, in.Body); err != nil {
			return nil, saveErr(ctx, p, "placement.create", in.Body.ClientPath, err)
		}
		if err := s.checkPlacementBudgets(ctx, in.Body, ""); err != nil {
			return nil, saveErr(ctx, p, "placement.create", in.Body.ClientPath, err)
		}
		rec, err := s.Store.CreatePlacementDraft(ctx, in.Body)
		if err != nil {
			return nil, saveErr(ctx, p, "placement.create", in.Body.ClientPath, err)
		}
		s.audit(ctx, p, "placement.create", rec.Rule.ClientPath, "ok", rec.ID)
		return &struct{ Body store.PlacementRuleRecord }{Body: rec}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "updatePlacementRule",
		Method:      http.MethodPut,
		Path:        "/api/v1/storage/folders/{id}",
		Summary:     "Replace a saved folder placement rule; a stale revision is refused with 409",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct {
		ID   string `path:"id" minLength:"1"`
		Body placementRuleSaveBody
	}) (*struct{ Body store.PlacementRuleRecord }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		if in.Body.Revision < 1 {
			return nil, huma.Error400BadRequest("the rule's revision is required")
		}
		rule := in.Body.PlacementRule
		if err := s.checkPlacementProposal(ctx, rule); err != nil {
			return nil, saveErr(ctx, p, "placement.update", in.ID, err)
		}
		if err := s.checkPlacementBudgets(ctx, rule, in.ID); err != nil {
			return nil, saveErr(ctx, p, "placement.update", in.ID, err)
		}
		rec, err := s.Store.UpdatePlacementRule(ctx, in.ID, in.Body.Revision, rule)
		if err != nil {
			return nil, saveErr(ctx, p, "placement.update", in.ID, err)
		}
		s.audit(ctx, p, "placement.update", rec.Rule.ClientPath, "ok", rec.ID)
		return &struct{ Body store.PlacementRuleRecord }{Body: rec}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deletePlacementRule",
		Method:      http.MethodDelete,
		Path:        "/api/v1/storage/folders/{id}",
		Summary:     "Delete a saved folder placement rule; a stale revision is refused with 409",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct {
		ID       string `path:"id" minLength:"1"`
		Revision int64  `query:"revision" required:"true" minimum:"1"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		// The rule's pools are only knowable while its directories are known:
		// read it, work out which pools no other rule asks for any more, and
		// let the store remove those budgets with the rule in one transaction.
		cur, err := s.Store.GetPlacementRule(ctx, in.ID)
		if err != nil {
			return nil, saveErr(ctx, p, "placement.delete", in.ID, err)
		}
		freed, err := s.freedPlacementPools(ctx, cur)
		if err != nil {
			return nil, saveErr(ctx, p, "placement.delete", in.ID, err)
		}
		if err := s.Store.DeletePlacementRule(ctx, in.ID, in.Revision, freed...); err != nil {
			return nil, saveErr(ctx, p, "placement.delete", in.ID, err)
		}
		s.audit(ctx, p, "placement.delete", in.ID, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})
}
