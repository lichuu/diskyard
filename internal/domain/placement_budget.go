package domain

import (
	"fmt"
	"sort"
)

// PlacementBudget is the one shared free-space floor of a pool: every folder
// whose tiers sit on that pool asks for the same values, and the pool is run
// with them. Thresholds are never per folder.
type PlacementBudget struct {
	PoolID              string `json:"poolId"`
	ReserveBytes        int64  `json:"reserveBytes"`
	RecoveryTargetBytes int64  `json:"recoveryTargetBytes,omitempty"`
}

// budgetAsker names one tier so a conflict can say who disagreed.
type budgetAsker struct {
	client string
	tier   string
}

// ResolvePlacementBudgets folds the thresholds several rules propose into one
// shared budget per stable pool ID. poolOf names the stable pool a tier's
// directories live on; a tier whose pool cannot be named is left out. A
// value a rule leaves at zero proposes nothing. Two rules, or two tiers of
// one rule, that propose different values for the same pool are a conflict
// named by both folders; otherwise the shared value is kept. Budgets come
// back sorted by pool ID.
func ResolvePlacementBudgets(rules []PlacementRule, poolOf func(dirs []string) string) ([]PlacementBudget, error) {
	values := map[string]PlacementBudget{}
	reserveAsker := map[string]budgetAsker{}
	recoveryAsker := map[string]budgetAsker{}
	ask := func(rule PlacementRule, tierName string, dirs []string, reserve, recovery int64) error {
		pool := poolOf(dirs)
		if pool == "" {
			return nil
		}
		who := budgetAsker{client: rule.ClientPath, tier: tierName}
		b := values[pool]
		b.PoolID = pool
		if reserve != 0 {
			if prev, ok := reserveAsker[pool]; ok && b.ReserveBytes != reserve {
				return fmt.Errorf("folder %s (%s) and folder %s (%s) ask pool %s for different reserves (%d and %d bytes); a pool has one reserve for every folder on it", prev.client, prev.tier, who.client, who.tier, pool, b.ReserveBytes, reserve)
			}
			b.ReserveBytes = reserve
			reserveAsker[pool] = who
		}
		if recovery != 0 {
			if prev, ok := recoveryAsker[pool]; ok && b.RecoveryTargetBytes != recovery {
				return fmt.Errorf("folder %s (%s) and folder %s (%s) ask pool %s for different recovery targets (%d and %d bytes); a pool has one recovery target for every folder on it", prev.client, prev.tier, who.client, who.tier, pool, b.RecoveryTargetBytes, recovery)
			}
			b.RecoveryTargetBytes = recovery
			recoveryAsker[pool] = who
		}
		if reserve != 0 || recovery != 0 {
			values[pool] = b
		}
		return nil
	}
	for _, rule := range rules {
		if err := ask(rule, "primary", rule.Primary.Directories, rule.Primary.ReserveBytes, rule.RecoveryTargetBytes); err != nil {
			return nil, err
		}
		if rule.Secondary != nil {
			// A recovery target belongs to the pool files return to, so it
			// is only ever proposed for the primary tier.
			if err := ask(rule, "secondary", rule.Secondary.Directories, rule.Secondary.ReserveBytes, 0); err != nil {
				return nil, err
			}
		}
	}
	out := make([]PlacementBudget, 0, len(values))
	for _, b := range values {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PoolID < out[j].PoolID })
	return out, nil
}
