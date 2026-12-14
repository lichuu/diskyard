package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"diskyard/internal/domain"
)

// --- Placement rule states ---
//
// A rule leaves draft only through ActivatePlacementRule, which records the
// storage a verified activation found. From there the moves are few and each
// one has its own call, so no caller can name a state the rule may not reach:
//
//	draft    → active    ActivatePlacementRule (the view is verified up)
//	active   → paused    PausePlacementRule    (automatic runs stop; storage untouched)
//	paused   → active    ResumePlacementRule   (automatic runs may start again)
//	active   → draining  DrainPlacementRule    (the view now sends new files to the kept tier)
//	paused   → draining  DrainPlacementRule
//	active   → draft     DetachPlacementRule   (the view is gone, verified)
//	paused   → draft     DetachPlacementRule
//	draining → draft     DetachPlacementRule
//
// Every move is one statement guarded by the revision the caller read, so a
// stale request changes nothing and returns ErrStale. Drain and detach change
// storage first; their records are written only after the plan that did so
// verified the machine.

// PausePlacementRule stops automatic runs for an active rule. It changes no
// storage: the view stays exactly as it is and clients see no difference.
func (s *Store) PausePlacementRule(ctx context.Context, id string, revision int64) (PlacementRuleRecord, error) {
	return s.placementTransition(ctx, id, revision, "paused", []string{PlacementStateActive}, PlacementStatePaused, "", false)
}

// ResumePlacementRule lets automatic runs start again for a paused rule.
func (s *Store) ResumePlacementRule(ctx context.Context, id string, revision int64) (PlacementRuleRecord, error) {
	return s.placementTransition(ctx, id, revision, "resumed", []string{PlacementStatePaused}, PlacementStateActive, "", false)
}

// DrainPlacementRule records that a verified drain plan now routes every new
// file of the rule to keepTier. Only a rule with two tiers can drain.
func (s *Store) DrainPlacementRule(ctx context.Context, id string, revision int64, keepTier string) (PlacementRuleRecord, error) {
	if keepTier != "primary" && keepTier != "secondary" {
		return PlacementRuleRecord{}, errors.New("drain keeps the primary or the secondary tier")
	}
	return s.placementTransition(ctx, id, revision, "drained", []string{PlacementStateActive, PlacementStatePaused}, PlacementStateDraining, keepTier, false)
}

// DetachPlacementRule records that a verified detach took the view away. The
// rule is a draft again and forgets the storage its activation approved: what
// is not verified again by a new activation is not approved. freedPools are
// the pool budgets no other saved rule asks for, worked out by the caller the
// way a delete does; they go in the same transaction, and a new activation
// writes them again.
func (s *Store) DetachPlacementRule(ctx context.Context, id string, revision int64, freedPools ...string) (PlacementRuleRecord, error) {
	return s.placementTransition(ctx, id, revision, "detached", []string{PlacementStateActive, PlacementStatePaused, PlacementStateDraining}, PlacementStateDraft, "", true, freedPools...)
}

func (s *Store) placementTransition(ctx context.Context, id string, revision int64, verb string, from []string, to, keepTier string, forget bool, freedPools ...string) (PlacementRuleRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
	defer tx.Rollback()
	cur, err := s.getPlacementRuleTx(ctx, tx, id)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
	if cur.Revision != revision {
		return PlacementRuleRecord{}, ErrStale
	}
	if !slices.Contains(from, cur.State) {
		return PlacementRuleRecord{}, fmt.Errorf("%w: the rule for %s is %s; only a rule that is %s can be %s",
			ErrConflict, cur.Rule.ClientPath, cur.State, strings.Join(from, " or "), verb)
	}
	if to == PlacementStateDraining && cur.Rule.Secondary == nil {
		return PlacementRuleRecord{}, fmt.Errorf("%w: the rule for %s has one tier, so there is nothing to drain", ErrConflict, cur.Rule.ClientPath)
	}
	if to != PlacementStateDraft && len(cur.ApprovedAssignments) == 0 {
		return PlacementRuleRecord{}, fmt.Errorf("%w: rule %s has no recorded storage; only activation, which verifies the machine first, takes a rule out of draft", ErrConflict, id)
	}
	next := cur
	next.Revision = cur.Revision + 1
	next.State = to
	next.KeepTier = keepTier
	next.UpdatedAt = nowUTC()
	if forget {
		next.ApprovedAssignments = nil
	}
	var assignments, keep any
	if len(next.ApprovedAssignments) > 0 {
		raw, err := json.Marshal(next.ApprovedAssignments)
		if err != nil {
			return PlacementRuleRecord{}, err
		}
		assignments = string(raw)
	}
	if keepTier != "" {
		keep = keepTier
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE placement_rules SET state = ?, keep_tier = ?, approved_assignments = ?, revision = ?, updated_at = ?
		 WHERE id = ? AND revision = ? AND state = ?`,
		to, keep, assignments, next.Revision, next.UpdatedAt, id, revision, cur.State,
	)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return PlacementRuleRecord{}, ErrStale
	}
	for _, pool := range freedPools {
		if _, err := tx.ExecContext(ctx, `DELETE FROM placement_budgets WHERE pool_id = ?`, pool); err != nil {
			return PlacementRuleRecord{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return PlacementRuleRecord{}, err
	}
	return next, nil
}

// ResolvePlacementAction fills in the saved rule a drain, detach or move plan
// works on, from the store's own records: the caller names the rule and the
// revision it read, never the rule itself. A stale revision is ErrStale; a
// rule in a state the action cannot start from is ErrConflict; a detach that
// a share or job still depends on is refused, naming them.
func (s *Store) ResolvePlacementAction(ctx context.Context, req domain.StorageOpRequest) (domain.StorageOpRequest, error) {
	if err := req.Validate(); err != nil {
		return req, err
	}
	if req.Kind != "placement" || req.Placement.Saved != nil {
		return req, errors.New("placement saved is filled in by the server from its own records, never by a caller")
	}
	var from []string
	switch req.Action {
	case "move":
		from = []string{PlacementStateActive, PlacementStatePaused, PlacementStateDraining}
	case "drain":
		from = []string{PlacementStateActive, PlacementStatePaused}
	case "detach":
		from = []string{PlacementStateActive, PlacementStatePaused, PlacementStateDraining}
	default:
		return req, fmt.Errorf("%s does not plan on a saved rule", req.Action)
	}
	q := *req.Placement
	rec, err := s.GetPlacementRule(ctx, q.RuleID)
	if err != nil {
		return req, err
	}
	if rec.Revision != q.Revision {
		return req, ErrStale
	}
	if !slices.Contains(from, rec.State) {
		return req, fmt.Errorf("%w: the rule for %s is %s; %s starts from a rule that is %s", ErrConflict, rec.Rule.ClientPath, rec.State, req.Action, strings.Join(from, " or "))
	}
	if req.Action == "detach" {
		deps, err := s.placementDependents(ctx, rec)
		if err != nil {
			return req, err
		}
		if len(deps) > 0 {
			return req, fmt.Errorf("%w: the view at %s cannot be detached while %s; change those first", ErrConflict, rec.Rule.ClientPath, strings.Join(deps, "; "))
		}
	}
	q.Saved = &domain.SavedPlacement{State: rec.State, Rule: rec.Rule, KeepTier: rec.KeepTier, ApprovedAssignments: rec.ApprovedAssignments}
	req.Placement = &q
	return req, nil
}

// placementDependents lists what would break if the rule's view went away and
// its branch directories stopped being part of a folder: a share exported from
// a branch directory or below it, and a job whose settings name a branch
// directory (or a path below one) or the rule itself. The client path stays
// where it is after a detach, so what uses the client path is not listed.
func (s *Store) placementDependents(ctx context.Context, rec PlacementRuleRecord) ([]string, error) {
	branches := rec.Rule.Paths()[1:]
	onBranch := func(p string) string {
		for _, b := range branches {
			if p == b || strings.HasPrefix(p, b+"/") {
				return b
			}
		}
		return ""
	}
	var out []string
	shares, err := s.ListShares(ctx)
	if err != nil {
		return nil, err
	}
	for _, sh := range shares {
		if b := onBranch(sh.Path); b != "" {
			out = append(out, fmt.Sprintf("share %s is exported from %s on the branch %s", sh.Name, sh.Path, b))
		}
	}
	jobs, err := s.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		var spec any
		if len(j.Spec) > 0 {
			if err := json.Unmarshal(j.Spec, &spec); err != nil {
				return nil, fmt.Errorf("job %s: its settings cannot be read, so it cannot be ruled out as depending on the rule: %w", j.Name, err)
			}
		}
		for _, v := range jsonStrings(spec) {
			if v == rec.ID {
				out = append(out, fmt.Sprintf("job %s works on this rule", j.Name))
				break
			}
			if b := onBranch(v); b != "" {
				out = append(out, fmt.Sprintf("job %s names %s on the branch %s", j.Name, v, b))
				break
			}
		}
	}
	return out, nil
}

// jsonStrings lists every string value in a decoded JSON document.
func jsonStrings(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, e := range t {
			out = append(out, jsonStrings(e)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, k := range slices.Sorted(maps.Keys(t)) {
			out = append(out, jsonStrings(t[k])...)
		}
		return out
	}
	return nil
}
