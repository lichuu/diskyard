package web

import (
	"context"
	"fmt"
	"log"
	"time"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// Activation of a saved folder placement rule. The caller names the rule by
// id and the revision it read it at; the server loads the saved rule itself
// and plans the activation from it, so a caller never substitutes a rule
// body. The operation carries the rule, its revision and the approved
// storage; once it ends ok, the rule is recorded active. Reconciliation runs
// when the served process starts and every few seconds after, and lazily
// when a rule list or one operation is read, so a rule never shows a state
// older than what the machine actually ran.

// resolveActivationRequest turns an activation request into one the server
// trusts. A caller that sends its own rule body for activation is refused
// rather than trusted; the saved rule is loaded here at the revision the
// caller says it read it at, so a stale revision, an unknown rule and a rule
// that is no longer a draft are all refused before any plan is built.
func (s *Server) resolveActivationRequest(ctx context.Context, req *domain.StorageOpRequest) error {
	if req.Kind != "placement" || req.Action != "activate" {
		return nil
	}
	q := req.Placement
	if q == nil || q.RuleID == "" || q.Revision < 1 {
		return fmt.Errorf("activation works on a saved rule: name it by id and the revision you read it at")
	}
	if q.Proposed != nil {
		return fmt.Errorf("activation plans the saved rule itself; send only its id and revision")
	}
	rec, err := s.Store.GetPlacementRule(ctx, q.RuleID)
	if err != nil {
		return err
	}
	if rec.Revision != q.Revision {
		return store.ErrStale
	}
	if rec.State != store.PlacementStateDraft {
		return fmt.Errorf("%w: the rule for %s is %s; only a draft can be activated",
			store.ErrConflict, rec.Rule.ClientPath, rec.State)
	}
	q.Proposed = &rec.Rule
	return nil
}

// recordPlacementActivation finishes one activation operation that ended ok:
// the saved rule is recorded active with the storage the plan approved, if
// it is still the draft the operation was planned for. A rule edited or
// activated since is left alone, so an activation is recorded exactly once.
func (s *Server) recordPlacementActivation(ctx context.Context, op domain.StorageOperation) {
	if op.Placement == nil || op.Status != "ok" {
		return
	}
	p := op.Placement
	rec, err := s.Store.GetPlacementRule(ctx, p.RuleID)
	if err != nil {
		// The rule is gone or unreadable: there is nothing to record.
		return
	}
	if p.Action == "drain" || p.Action == "detach" {
		s.recordPlacementOperate(ctx, op, rec)
		return
	}
	if rec.State != store.PlacementStateDraft {
		return
	}
	if rec.Revision != p.Revision {
		// The reconciler comes back to a kept operation every few seconds.
		if _, said := s.staleActivations.LoadOrStore(op.ID, struct{}{}); said {
			return
		}
		log.Printf("warning: the activation of folder rule %s (storage operation %s) finished, but the rule is at revision %d now; it stays draft — plan the activation again",
			rec.ID, op.ID, rec.Revision)
		return
	}
	next, err := s.Store.ActivatePlacementRuleWithBudgets(ctx, rec.ID, rec.Revision, p.Assignments, s.activationBudgets(ctx, rec))
	if err != nil {
		log.Printf("warning: recording the activation of folder rule %s (storage operation %s): %v", rec.ID, op.ID, err)
		return
	}
	s.audit(ctx, auth.Principal{Actor: "system", Role: "admin", AuthMethod: "system"},
		"placement.activate", next.Rule.ClientPath, "ok", "storage operation "+op.ID+" verified the view")
	s.Events.Publish("storage")
	log.Printf("folder rule %s (%s) is active: storage operation %s verified its view", next.ID, next.Rule.ClientPath, op.ID)
}

// recordPlacementActivations finishes every activation among ops that the
// machine recorded as done while the rule was still draft.
func (s *Server) recordPlacementActivations(ctx context.Context, ops []domain.StorageOperation) {
	for _, op := range ops {
		if op.Placement != nil {
			s.recordPlacementActivation(ctx, op)
		}
	}
}

// placementFindings reports rules the machine left half-activated: a draft
// whose view is mounted (an activation interrupted after the mount), or an
// active rule nothing mounts (a view taken down outside Diskyard). A finding
// is a report, not a refusal: it changes nothing.
func (s *Server) placementFindings(ctx context.Context) []string {
	rules, err := s.Store.ListPlacementRules(ctx)
	if err != nil {
		return nil
	}
	mounts, err := s.Host.PlacementMountTable(ctx)
	if err != nil {
		log.Printf("warning: placement findings: cannot read the mount table: %v", err)
		return nil
	}
	recs := make([]driver.PlacementActivationRecord, 0, len(rules))
	for _, r := range rules {
		recs = append(recs, driver.PlacementActivationRecord{ID: r.ID, State: r.State, Rule: r.Rule})
	}
	return driver.PlacementActivationFindings(recs, mounts)
}

// StartPlacementActivationReconcile keeps folder rules in step with what
// diskyardd actually ran: it does one pass at once — the machine may have
// run activations while the web was down — and then every few seconds,
// reporting each finding once. The CLI and the MCP server serve the same
// routes in-process, where the rule list and the operation routes reconcile
// lazily instead, so this loop belongs to the served process.
func (s *Server) StartPlacementActivationReconcile(ctx context.Context) {
	reported := map[string]bool{}
	lastErr := ""
	pass := func() {
		ops, err := s.Host.ListStorageOperations(ctx)
		if err != nil {
			msg := err.Error()
			if msg != lastErr {
				lastErr = msg
				log.Printf("placement activation: cannot reach diskyardd (%s); it will keep trying", msg)
			}
			return
		}
		lastErr = ""
		s.recordPlacementActivations(ctx, ops)
		for _, f := range s.placementFindings(ctx) {
			if !reported[f] {
				reported[f] = true
				log.Printf("placement: %s", f)
			}
		}
	}
	pass()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}

// activationBudgets are the shared free-space budgets of the pools the rule's
// tiers are on, as every saved rule on those pools asks for them. Saving a
// rule already refused a disagreement, so this resolves; if the pools cannot
// be read now the activation is still recorded, because the view is already
// mounted, and the budgets are written with the next save or activation.
func (s *Server) activationBudgets(ctx context.Context, rec store.PlacementRuleRecord) []store.PlacementBudget {
	saved, err := s.Store.ListPlacementRules(ctx)
	if err != nil {
		log.Printf("warning: budgets for folder rule %s: %v", rec.ID, err)
		return nil
	}
	all := append([]domain.PlacementRule{rec.Rule}, otherPlacementRules(saved, rec.ID)...)
	pools, err := s.placementPools(ctx, all)
	if err != nil {
		log.Printf("warning: budgets for folder rule %s: %v", rec.ID, err)
		return nil
	}
	resolved, err := domain.ResolvePlacementBudgets(all, func(dirs []string) string { return tierPool(pools, dirs) })
	if err != nil {
		log.Printf("warning: budgets for folder rule %s: %v", rec.ID, err)
		return nil
	}
	mine := map[string]bool{}
	for _, dirs := range ruleTiers(rec.Rule) {
		mine[tierPool(pools, dirs)] = true
	}
	var out []store.PlacementBudget
	for _, b := range resolved {
		if mine[b.PoolID] {
			out = append(out, store.PlacementBudget{PoolID: b.PoolID, ReserveBytes: b.ReserveBytes, RecoveryTargetBytes: b.RecoveryTargetBytes})
		}
	}
	return out
}

// savedRuleAction reports a plan that works on a saved, live folder rule.
func savedRuleAction(req domain.StorageOpRequest) bool {
	if req.Kind != "placement" {
		return false
	}
	switch req.Action {
	case "move", "drain", "detach":
		return true
	}
	return false
}

// resolveSavedRuleRequest fills in what the server knows for a move, drain or
// detach: the saved rule at the revision the caller read, and for a move the
// shares as last applied and who consented to closing the folder.
func (s *Server) resolveSavedRuleRequest(ctx context.Context, p auth.Principal, req *domain.StorageOpRequest) error {
	resolved, err := s.Store.ResolvePlacementAction(ctx, *req)
	if err != nil {
		return err
	}
	// An unattended move that closes nothing carries no window or consent.
	if resolved.Action == "move" && (!resolved.Placement.Unattended || resolved.Placement.DisconnectClients) {
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return err
		}
		shares, err := s.Store.ListShares(ctx)
		if err != nil {
			return err
		}
		resolved.Placement.Window = &domain.PlacementWindow{
			Config: cfg, Shares: shares, ApprovedBy: p.Actor, ApprovedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
	}
	*req = resolved
	return nil
}

// rulePlan is the saved rule a handed-out plan was made for.
type rulePlan struct {
	ruleID   string
	revision int64
	at       time.Time
}

// rememberRulePlan notes which rule and revision a plan belongs to, so the
// plan is refused at execution if the rule changed in between (paused,
// detached, edited): the agent only knows the rule as it was planned.
func (s *Server) rememberRulePlan(plan domain.StoragePlan, req domain.StorageOpRequest) {
	if plan.PlanID == "" || req.Placement == nil || req.Placement.RuleID == "" {
		return
	}
	s.rulePlans.Range(func(k, v any) bool {
		if time.Since(v.(rulePlan).at) > time.Hour {
			s.rulePlans.Delete(k)
		}
		return true
	})
	s.rulePlans.Store(plan.PlanID, rulePlan{ruleID: req.Placement.RuleID, revision: req.Placement.Revision, at: time.Now()})
}

func (s *Server) checkRulePlanStillCurrent(ctx context.Context, planID string) error {
	v, ok := s.rulePlans.Load(planID)
	if !ok {
		return nil
	}
	rp := v.(rulePlan)
	rec, err := s.Store.GetPlacementRule(ctx, rp.ruleID)
	if err != nil {
		return err
	}
	if rec.Revision != rp.revision {
		return store.ErrStale
	}
	return nil
}

// recordPlacementOperate finishes a drain or detach that ended ok: the rule
// is recorded draining, or back to draft with the pool budgets no other rule
// asks for removed. A rule changed since the plan was made is left alone.
func (s *Server) recordPlacementOperate(ctx context.Context, op domain.StorageOperation, rec store.PlacementRuleRecord) {
	p := op.Placement
	if rec.Revision != p.Revision {
		return // already recorded, or changed since
	}
	var err error
	switch p.Action {
	case "drain":
		_, err = s.Store.DrainPlacementRule(ctx, rec.ID, rec.Revision, p.KeepTier)
	case "detach":
		var freed []string
		if freed, err = s.freedPlacementPools(ctx, rec); err == nil {
			_, err = s.Store.DetachPlacementRule(ctx, rec.ID, rec.Revision, freed...)
		}
	}
	if err != nil {
		log.Printf("warning: recording the %s of folder rule %s (storage operation %s): %v", p.Action, rec.ID, op.ID, err)
		return
	}
	s.audit(ctx, auth.Principal{Actor: "system", Role: "admin", AuthMethod: "system"},
		"placement."+p.Action, rec.Rule.ClientPath, "ok", "storage operation "+op.ID+" verified it")
	s.Events.Publish("storage")
	log.Printf("folder rule %s (%s): %s recorded after storage operation %s", rec.ID, rec.Rule.ClientPath, p.Action, op.ID)
}
