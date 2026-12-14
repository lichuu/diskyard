package alerts

// Watching placement storage: every active rule's approved assignments are
// read back through the agent (driver.WatchPlacementRules) and turned into
// alert conditions, one stable key per rule and branch. This only reports:
// the move plan is what refuses a folder whose storage is not what was
// approved, and nothing stops writes; the condition simply says the status
// is available and what is wrong with it.

import (
	"context"
	"fmt"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// placementSource names the condition source, so a watch that cannot run holds
// the earlier placement problems instead of resolving them.
const placementSource = "placement"

// placementProblems gathers the storage status of every active rule with
// recorded approved assignments. Draft, paused and draining rules and rules
// without recorded storage are not watched: nothing about them was approved
// from the machine.
func (e *Engine) placementProblems(ctx context.Context, g *gathered) {
	rules, err := e.store.ListPlacementRules(ctx)
	if err != nil {
		g.failed[placementSource] = true
		return
	}
	watch := make([]driver.PlacementWatchRule, 0, len(rules))
	for _, rec := range rules {
		if rec.State != store.PlacementStateActive || len(rec.ApprovedAssignments) == 0 {
			continue
		}
		watch = append(watch, driver.PlacementWatchRule{ID: rec.ID, Rule: rec.Rule, Approved: rec.ApprovedAssignments})
	}
	if len(watch) == 0 {
		return
	}
	watches, err := e.host.WatchPlacementRules(ctx, watch)
	if err != nil {
		g.failed[placementSource] = true
		g.add("placement:watch-failed", placementSource, "warning",
			fmt.Sprintf("Folder placement storage is unknown right now: the agent could not be asked (%v). What was known stays.", err))
		return
	}
	for _, w := range watches {
		if level, msg := placementViewAlert(w); level != "" {
			g.add("placement:"+w.ID+":view", placementSource, level, msg)
		}
		if len(w.Handoffs) > 0 {
			g.add("placement:"+w.ID+":handoffs", placementSource, "warning", placementHandoffAlert(w))
		}
		seen := map[string]int{}
		for _, b := range w.Branches {
			n := seen[b.Tier]
			seen[b.Tier]++
			if level, msg := placementBranchAlert(w, b); level != "" {
				g.add(fmt.Sprintf("placement:%s:%s:%d", w.ID, b.Tier, n), placementSource, level, msg)
			}
		}
	}
}

// placementBranchAlert maps one branch verdict to the alert it raises: the
// level and the message in plain words. An empty level raises nothing — the
// storage is the approved storage. Anything that cannot be confirmed is not
// the approved storage and reads as critical; reduced redundancy and a
// read-only mount are warnings. The critical text promises only what is
// enforced: the move plan compares each branch with its approved storage and
// refuses; the view keeps serving, so writes are not stopped.
func placementBranchAlert(w driver.PlacementRuleWatch, b driver.PlacementBranchWatch) (level, message string) {
	folder := fmt.Sprintf("The %s branch %s of placement folder %s", b.Tier, b.Dir, w.ClientPath)
	switch b.Verdict.Kind {
	case domain.VerdictSame:
		return "", ""
	case domain.VerdictDegraded, domain.VerdictReadOnly:
		return "warning", folder + ": " + verdictReason(b)
	case domain.VerdictWrong, domain.VerdictMissing, domain.VerdictNotMounted, domain.VerdictAmbiguous:
		return "critical", folder + ": " + verdictReason(b) + " Moves for this folder are refused until this is resolved; writes are not stopped."
	default:
		// A verdict nobody knows is not a confirmation either.
		return "critical", folder + ": cannot be confirmed (" + string(b.Verdict.Kind) + "). Moves for this folder are refused until this is resolved; writes are not stopped."
	}
}

// placementViewAlert maps the state of the view to the alert it raises: a view
// that is not mounted, or is mounted serving other branches than the rule
// recorded, is critical because the folder is not being served as approved.
func placementViewAlert(w driver.PlacementRuleWatch) (level, message string) {
	if w.ViewOK {
		return "", ""
	}
	reason := strings.TrimSpace(w.ViewReason)
	if reason == "" {
		reason = "no reason was given"
	}
	return "critical", fmt.Sprintf("The placement view for folder %s is not serving as recorded: %s", w.ClientPath, reason)
}

// verdictReason is the plain-language reason, trimmed of a trailing period so
// a sentence can follow it.
func verdictReason(b driver.PlacementBranchWatch) string {
	return strings.TrimSuffix(strings.TrimSpace(b.Verdict.Reason), ".")
}

// placementHandoffAlert says which interrupted moves the agent left for
// review. Every copy of those files is kept; new moves of the folder wait.
func placementHandoffAlert(w driver.PlacementRuleWatch) string {
	return fmt.Sprintf("%d interrupted moves in placement folder %s need review; every copy is kept and the folder's next moves wait: %s",
		len(w.Handoffs), w.ClientPath, strings.Join(w.Handoffs, "; "))
}
