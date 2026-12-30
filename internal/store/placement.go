package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"diskyard/internal/domain"
)

// CheckPlacement runs before asking the privileged agent to inspect a tree.
// The agent independently applies its own root-owned path policy.
func (s *Store) CheckPlacement(ctx context.Context, req domain.StorageOpRequest) error {
	if req.Kind != "placement" && req.Placement == nil {
		return nil
	}
	if err := req.Validate(); err != nil {
		return err
	}
	if req.Placement.Saved != nil || req.Placement.Window != nil {
		return errors.New("placement saved and window are filled in by the server from its own records, never by a caller")
	}
	if req.Placement.Proposed == nil {
		// move, pause, drain and detach work on the saved rule; its stored
		// paths are checked when the store resolves it.
		return nil
	}
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return err
	}
	shares, err := s.ListShares(ctx)
	if err != nil {
		return err
	}
	for i, path := range req.Placement.Proposed.Paths() {
		allowed := false
		for _, root := range cfg.ShareRoots {
			if strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/") {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("placement path %s is outside configured share roots", path)
		}
		for _, sh := range shares {
			if i == 0 && path == sh.Path {
				continue
			}
			if path == sh.Path || strings.HasPrefix(path, sh.Path+"/") || strings.HasPrefix(sh.Path, path+"/") {
				return fmt.Errorf("placement path overlaps share %s", sh.Name)
			}
		}
	}
	return nil
}

// --- Placement rules and budgets (approved configuration) ---
//
// Rules hold the approved SSD-first policy for one client path and stay inert
// until activated. Live observations (mounts, scans, free space) never touch
// these tables. Every mutation carries the revision it was based on; a stale
// revision is refused atomically with ErrStale.

const (
	PlacementStateDraft    = "draft"
	PlacementStateActive   = "active"
	PlacementStatePaused   = "paused"
	PlacementStateDraining = "draining"
)

// PlacementRuleRecord is a saved placement policy with its approval state.
type PlacementRuleRecord struct {
	ID        string               `json:"id"`
	Revision  int64                `json:"revision"`
	State     string               `json:"state"`
	Rule      domain.PlacementRule `json:"rule"`
	CreatedAt string               `json:"createdAt"`
	UpdatedAt string               `json:"updatedAt"`
	// ApprovedAssignments is the storage an activation verified and recorded
	// under each branch directory. A rule that was never activated, and any
	// imported rule, has none: what is not verified is not approved.
	ApprovedAssignments []domain.ApprovedAssignment `json:"approvedAssignments,omitempty"`
	// KeepTier is the tier a draining rule keeps new files on; empty in
	// every other state.
	KeepTier string `json:"keepTier,omitempty"`
}

// PlacementBudget is the shared space budget for one stable pool ID.
type PlacementBudget struct {
	PoolID              string `json:"poolId"`
	Revision            int64  `json:"revision"`
	ReserveBytes        int64  `json:"reserveBytes"`
	RecoveryTargetBytes int64  `json:"recoveryTargetBytes"`
}

func validPlacementState(state string) bool {
	switch state {
	case PlacementStateDraft, PlacementStateActive, PlacementStatePaused, PlacementStateDraining:
		return true
	}
	return false
}

// placementPathClash reports whether two clean absolute paths are equal or one
// nests inside the other. One folder cannot carry two placement rules.
func placementPathClash(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func validatePlacementBudget(b PlacementBudget) error {
	if strings.TrimSpace(b.PoolID) == "" {
		return errors.New("placement budget requires a pool id")
	}
	if b.ReserveBytes < 0 {
		return errors.New("placement budget reserve cannot be negative")
	}
	if b.RecoveryTargetBytes != 0 && b.RecoveryTargetBytes <= b.ReserveBytes {
		return errors.New("placement budget recovery target must exceed the reserve")
	}
	return nil
}

// migratePlacement is the startup hook for migration 008.
func (s *Store) migratePlacement(ctx context.Context) error {
	var applied int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 8`).Scan(&applied); err != nil {
		return err
	}
	if applied > 0 {
		return nil
	}
	sqlBytes, err := migrationsFS.ReadFile("migrations/008_placement.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 008_placement.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(8, ?)`, nowUTC())
	return err
}

// migratePlacementAssignments is the startup hook for migration 009.
func (s *Store) migratePlacementAssignments(ctx context.Context) error {
	var applied int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 9`).Scan(&applied); err != nil {
		return err
	}
	if applied > 0 {
		return nil
	}
	sqlBytes, err := migrationsFS.ReadFile("migrations/009_placement_assignments.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 009_placement_assignments.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(9, ?)`, nowUTC())
	return err
}

// migratePlacementKeepTier is the startup hook for migration 010.
func (s *Store) migratePlacementKeepTier(ctx context.Context) error {
	var applied int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 10`).Scan(&applied); err != nil {
		return err
	}
	if applied > 0 {
		return nil
	}
	sqlBytes, err := migrationsFS.ReadFile("migrations/010_placement_keep_tier.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 010_placement_keep_tier.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(10, ?)`, nowUTC())
	return err
}

const placementRuleSelect = `SELECT id, client_path, revision, policy_json, state, created_at, updated_at, COALESCE(approved_assignments, ''), COALESCE(keep_tier, '') FROM placement_rules`

func scanPlacementRule(sc scanner) (PlacementRuleRecord, error) {
	var rec PlacementRuleRecord
	var policyRaw, assignmentsRaw string
	if err := sc.Scan(&rec.ID, &rec.Rule.ClientPath, &rec.Revision, &policyRaw, &rec.State, &rec.CreatedAt, &rec.UpdatedAt, &assignmentsRaw, &rec.KeepTier); err != nil {
		return PlacementRuleRecord{}, err
	}
	if err := json.Unmarshal([]byte(policyRaw), &rec.Rule); err != nil {
		return PlacementRuleRecord{}, fmt.Errorf("decode placement policy %s: %w", rec.ID, err)
	}
	if assignmentsRaw != "" {
		if err := json.Unmarshal([]byte(assignmentsRaw), &rec.ApprovedAssignments); err != nil {
			return PlacementRuleRecord{}, fmt.Errorf("decode placement assignments %s: %w", rec.ID, err)
		}
	}
	return rec, nil
}

// placementPathFreeTx rejects a client path equal to or nested with another
// rule's path inside the caller's transaction.
func (s *Store) placementPathFreeTx(ctx context.Context, tx *sql.Tx, clientPath, exceptID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, client_path FROM placement_rules`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, existing string
		if err := rows.Scan(&id, &existing); err != nil {
			return err
		}
		if id != exceptID && placementPathClash(existing, clientPath) {
			return fmt.Errorf("%w: client path %s is covered by rule %s (%s)", ErrConflict, clientPath, id, existing)
		}
	}
	return rows.Err()
}

func (s *Store) getPlacementRuleTx(ctx context.Context, q *sql.Tx, id string) (PlacementRuleRecord, error) {
	rec, err := scanPlacementRule(q.QueryRowContext(ctx, placementRuleSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return PlacementRuleRecord{}, ErrNotFound
	}
	return rec, err
}

// CreatePlacementDraft saves a validated rule in state draft; storage does not
// change until it is activated.
func (s *Store) CreatePlacementDraft(ctx context.Context, rule domain.PlacementRule) (PlacementRuleRecord, error) {
	if err := rule.Validate(); err != nil {
		return PlacementRuleRecord{}, err
	}
	policyRaw, err := json.Marshal(rule)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
	defer tx.Rollback()
	if err := s.placementPathFreeTx(ctx, tx, rule.ClientPath, ""); err != nil {
		return PlacementRuleRecord{}, err
	}
	rec := PlacementRuleRecord{
		ID:        "pl_" + randHex8(),
		Revision:  1,
		State:     PlacementStateDraft,
		Rule:      rule,
		CreatedAt: nowUTC(),
	}
	rec.UpdatedAt = rec.CreatedAt
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO placement_rules(id, client_path, revision, policy_json, state, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.Rule.ClientPath, rec.Revision, string(policyRaw), rec.State, rec.CreatedAt, rec.UpdatedAt,
	); err != nil {
		return PlacementRuleRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return PlacementRuleRecord{}, err
	}
	return rec, nil
}

func (s *Store) GetPlacementRule(ctx context.Context, id string) (PlacementRuleRecord, error) {
	rec, err := scanPlacementRule(s.db.QueryRowContext(ctx, placementRuleSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return PlacementRuleRecord{}, ErrNotFound
	}
	return rec, err
}

func (s *Store) ListPlacementRules(ctx context.Context) ([]PlacementRuleRecord, error) {
	rows, err := s.db.QueryContext(ctx, placementRuleSelect+` ORDER BY client_path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PlacementRuleRecord, 0)
	for rows.Next() {
		rec, err := scanPlacementRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// UpdatePlacementRule replaces a saved rule's policy. A stale revision is
// refused with ErrStale and changes nothing. Only a draft can be edited: a
// rule in use describes a live view.
func (s *Store) UpdatePlacementRule(ctx context.Context, id string, revision int64, rule domain.PlacementRule) (PlacementRuleRecord, error) {
	if id == "" {
		return PlacementRuleRecord{}, errors.New("placement rule id required")
	}
	if err := rule.Validate(); err != nil {
		return PlacementRuleRecord{}, err
	}
	policyRaw, err := json.Marshal(rule)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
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
	if cur.State != PlacementStateDraft {
		return PlacementRuleRecord{}, fmt.Errorf("%w: the rule for %s is %s; only a draft can be edited", ErrConflict, cur.Rule.ClientPath, cur.State)
	}
	if err := s.placementPathFreeTx(ctx, tx, rule.ClientPath, id); err != nil {
		return PlacementRuleRecord{}, err
	}
	next := PlacementRuleRecord{
		ID:        id,
		Revision:  cur.Revision + 1,
		State:     cur.State,
		Rule:      rule,
		CreatedAt: cur.CreatedAt,
		UpdatedAt: nowUTC(),
	}
	// The revision guard stays in the statement itself: the write only lands
	// on the row the caller actually saw.
	res, err := tx.ExecContext(ctx,
		`UPDATE placement_rules SET client_path = ?, revision = ?, policy_json = ?, updated_at = ?
		 WHERE id = ? AND revision = ?`,
		next.Rule.ClientPath, next.Revision, string(policyRaw), next.UpdatedAt, id, revision,
	)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return PlacementRuleRecord{}, ErrStale
	}
	if err := tx.Commit(); err != nil {
		return PlacementRuleRecord{}, err
	}
	return next, nil
}

// ActivatePlacementRule records the storage a completed and verified
// activation found under the rule's branch directories and moves the rule
// from draft to active, in one step under the usual revision rule. Only
// activation may read as active: a rule whose state is not draft, an old
// revision, or assignments that do not name every branch directory exactly
// once are refused and change nothing.
func (s *Store) ActivatePlacementRule(ctx context.Context, id string, revision int64, assignments []domain.ApprovedAssignment) (PlacementRuleRecord, error) {
	return s.ActivatePlacementRuleWithBudgets(ctx, id, revision, assignments, nil)
}

// ActivatePlacementRuleWithBudgets is ActivatePlacementRule plus the pool
// budgets the activation decided: each budget is written in the same
// transaction that moves the rule to active, so the shared budget and the rule
// that asked for it land together or not at all. The caller resolves the
// budgets (domain.ResolvePlacementBudgets) for the rule's pools; removing a
// budget whose last rule went is DeletePlacementRule's freedPools.
func (s *Store) ActivatePlacementRuleWithBudgets(ctx context.Context, id string, revision int64, assignments []domain.ApprovedAssignment, budgets []PlacementBudget) (PlacementRuleRecord, error) {
	for _, b := range budgets {
		if err := validatePlacementBudget(b); err != nil {
			return PlacementRuleRecord{}, err
		}
	}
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
	if cur.State != PlacementStateDraft {
		return PlacementRuleRecord{}, fmt.Errorf("%w: rule %s is recorded %s; only a draft rule is activated", ErrConflict, id, cur.State)
	}
	if err := checkPlacementAssignments(cur.Rule, assignments); err != nil {
		return PlacementRuleRecord{}, err
	}
	raw, err := json.Marshal(assignments)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
	next := PlacementRuleRecord{
		ID:                  id,
		Revision:            cur.Revision + 1,
		State:               PlacementStateActive,
		Rule:                cur.Rule,
		CreatedAt:           cur.CreatedAt,
		UpdatedAt:           nowUTC(),
		ApprovedAssignments: assignments,
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE placement_rules SET state = ?, approved_assignments = ?, revision = ?, updated_at = ? WHERE id = ? AND revision = ?`,
		next.State, string(raw), next.Revision, next.UpdatedAt, id, revision,
	)
	if err != nil {
		return PlacementRuleRecord{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return PlacementRuleRecord{}, ErrStale
	}
	for _, b := range budgets {
		if _, err := writePlacementBudgetTx(ctx, tx, b); err != nil {
			return PlacementRuleRecord{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return PlacementRuleRecord{}, err
	}
	return next, nil
}

// checkPlacementAssignments requires exactly one assignment per branch
// directory of the rule: the activation was asked about these directories and
// must say what every one of them sits on, and nothing else.
func checkPlacementAssignments(rule domain.PlacementRule, assignments []domain.ApprovedAssignment) error {
	want := map[string]int{}
	for _, dir := range rule.Paths()[1:] {
		want[dir] = 0
	}
	for _, a := range assignments {
		if _, ok := want[a.DirPath]; !ok {
			return fmt.Errorf("assignment for %s names a directory outside the rule", a.DirPath)
		}
		want[a.DirPath]++
	}
	for _, dir := range rule.Paths()[1:] {
		switch n := want[dir]; n {
		case 0:
			return fmt.Errorf("no recorded storage for branch directory %s", dir)
		case 1:
		default:
			return fmt.Errorf("%d recorded storages for branch directory %s", n, dir)
		}
	}
	return nil
}

// DeletePlacementRule removes a saved rule under the same revision rule.
// freedPools names the pool budgets no saved rule asks for any more: the
// caller works them out from the rules that remain after this one, and each
// budget is removed with the rule in the same transaction. A pool another
// rule still uses keeps its budget.
func (s *Store) DeletePlacementRule(ctx context.Context, id string, revision int64, freedPools ...string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cur, err := s.getPlacementRuleTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if cur.Revision != revision {
		return ErrStale
	}
	// A rule in use has a live view over its folder: it is detached first.
	if cur.State != PlacementStateDraft {
		return fmt.Errorf("%w: the rule for %s is %s; only a draft can be deleted", ErrConflict, cur.Rule.ClientPath, cur.State)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM placement_rules WHERE id = ? AND revision = ?`, id, revision); err != nil {
		return err
	}
	for _, pool := range freedPools {
		if _, err := tx.ExecContext(ctx, `DELETE FROM placement_budgets WHERE pool_id = ?`, pool); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func scanPlacementBudget(sc scanner) (PlacementBudget, error) {
	var b PlacementBudget
	if err := sc.Scan(&b.PoolID, &b.Revision, &b.ReserveBytes, &b.RecoveryTargetBytes); err != nil {
		return PlacementBudget{}, err
	}
	return b, nil
}

const placementBudgetSelect = `SELECT pool_id, revision, reserve_bytes, recovery_target_bytes FROM placement_budgets`

// UpsertPlacementBudget creates a pool budget at revision 1, or replaces an
// existing one under the same revision rule as placement rules.
func (s *Store) UpsertPlacementBudget(ctx context.Context, b PlacementBudget) (PlacementBudget, error) {
	if err := validatePlacementBudget(b); err != nil {
		return PlacementBudget{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PlacementBudget{}, err
	}
	defer tx.Rollback()
	// An existing row must be at the revision the caller read; a pool with no
	// budget yet has nothing to be stale against.
	var curRev int64
	err = tx.QueryRowContext(ctx, `SELECT revision FROM placement_budgets WHERE pool_id = ?`, b.PoolID).Scan(&curRev)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return PlacementBudget{}, err
	case b.Revision != curRev:
		return PlacementBudget{}, ErrStale
	}
	out, err := writePlacementBudgetTx(ctx, tx, b)
	if err != nil {
		return PlacementBudget{}, err
	}
	if err := tx.Commit(); err != nil {
		return PlacementBudget{}, err
	}
	return out, nil
}

// writePlacementBudgetTx writes one pool budget inside the caller's
// transaction: a pool with no budget yet starts at revision 1, an existing row
// takes the values at the next revision. The revision guard stays in the
// statement itself: the write only lands on the row that was just read.
func writePlacementBudgetTx(ctx context.Context, tx *sql.Tx, b PlacementBudget) (PlacementBudget, error) {
	now := nowUTC()
	var curRev int64
	err := tx.QueryRowContext(ctx, `SELECT revision FROM placement_budgets WHERE pool_id = ?`, b.PoolID).Scan(&curRev)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		b.Revision = 1
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO placement_budgets(pool_id, revision, reserve_bytes, recovery_target_bytes, created_at, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			b.PoolID, b.Revision, b.ReserveBytes, b.RecoveryTargetBytes, now, now,
		); err != nil {
			return PlacementBudget{}, err
		}
		return b, nil
	case err != nil:
		return PlacementBudget{}, err
	default:
		b.Revision = curRev + 1
		res, err := tx.ExecContext(ctx,
			`UPDATE placement_budgets SET revision = ?, reserve_bytes = ?, recovery_target_bytes = ?, updated_at = ?
			 WHERE pool_id = ? AND revision = ?`,
			b.Revision, b.ReserveBytes, b.RecoveryTargetBytes, now, b.PoolID, curRev,
		)
		if err != nil {
			return PlacementBudget{}, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return PlacementBudget{}, ErrStale
		}
		return b, nil
	}
}

func (s *Store) GetPlacementBudget(ctx context.Context, poolID string) (PlacementBudget, error) {
	b, err := scanPlacementBudget(s.db.QueryRowContext(ctx, placementBudgetSelect+` WHERE pool_id = ?`, poolID))
	if errors.Is(err, sql.ErrNoRows) {
		return PlacementBudget{}, ErrNotFound
	}
	return b, err
}

func (s *Store) ListPlacementBudgets(ctx context.Context) ([]PlacementBudget, error) {
	rows, err := s.db.QueryContext(ctx, placementBudgetSelect+` ORDER BY pool_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PlacementBudget, 0)
	for rows.Next() {
		b, err := scanPlacementBudget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// RememberPlacementPlan keeps the revision while the helper can still run
// the plan, even across a web restart. The helper expires plans in ten minutes.
func (s *Store) RememberPlacementPlan(ctx context.Context, planID, ruleID string, revision int64) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM placement_plans WHERE created_at < unixepoch('now','-1 hour')"); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO placement_plans(plan_id,rule_id,revision,created_at) VALUES(?,?,?,unixepoch())", planID, ruleID, revision)
	return err
}

// CheckPlacementPlan rejects a plan if its saved rule changed or went away.
func (s *Store) CheckPlacementPlan(ctx context.Context, planID string) error {
	var revision int64
	var current sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT p.revision, r.revision FROM placement_plans p
		LEFT JOIN placement_rules r ON r.id=p.rule_id WHERE p.plan_id=?`, planID).Scan(&revision, &current)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil // Not a plan for a saved rule.
	case err != nil:
		return err
	case !current.Valid:
		return ErrNotFound
	case current.Int64 != revision:
		return ErrStale
	}
	return nil
}
