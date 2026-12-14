package alerts_test

// The placement watch drives the engine end to end: what a rule's live
// storage verdicts raise, that an alert waits for Confirm evaluations before
// it fires and stays until the problem is really gone, and that a watch which
// cannot run holds what is already known instead of pretending all is well.

import (
	"context"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// watchPlacementHost is the demo host plus a hand-fed placement watch: the
// tests below play the machine, deciding what each branch's storage looks
// like, and watch what the engine does with it.
type watchPlacementHost struct {
	*statusHost
	mu       sync.Mutex
	watches  []driver.PlacementRuleWatch
	watchErr error
}

func newWatchPlacementHost() *watchPlacementHost {
	m := driver.NewMock()
	on := true
	return &watchPlacementHost{statusHost: &statusHost{
		MockHost: m,
		status: domain.HostStatus{
			SMB:           domain.ServiceStatus{Name: "smbd", Installed: true, Active: true, BootEnabled: &on},
			NFS:           domain.ServiceStatus{Name: "nfs-server", Installed: true, Active: true, BootEnabled: &on},
			IncludeActive: true,
			InSync:        true,
		},
		mounted: map[string]bool{"/": true, "/var": true},
		report:  healthyMockReport(m),
	}}
}

func (h *watchPlacementHost) setWatches(watches []driver.PlacementRuleWatch, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.watches = watches
	h.watchErr = err
}

func (h *watchPlacementHost) WatchPlacementRules(_ context.Context, _ []driver.PlacementWatchRule) ([]driver.PlacementRuleWatch, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watchErr != nil {
		return nil, h.watchErr
	}
	return h.watches, nil
}

// placementFixture is one activated rule with a healthy machine around it and
// a hand-fed watch, so a test only ever changes what the branches look like.
type placementFixture struct {
	id  string
	st  *store.Store
	eng *alerts.Engine
	h   *watchPlacementHost
}

func newPlacementAlertFixture(t *testing.T, dirs ...string) placementFixture {
	t.Helper()
	st := openTestStore(t)
	ctx := context.Background()
	rule := domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{dirs[0]}, ReserveBytes: 1 << 20},
		Direction:  "off",
	}
	// A completed activation records one approved assignment per branch
	// directory, in rule order.
	assignments := []domain.ApprovedAssignment{{DirPath: dirs[0]}}
	if len(dirs) > 1 {
		rule.Secondary = &domain.PlacementTier{Directories: []string{dirs[1]}, ReserveBytes: 1 << 20}
		assignments = append(assignments, domain.ApprovedAssignment{DirPath: dirs[1]})
	}
	rec, err := st.CreatePlacementDraft(ctx, rule)
	if err != nil {
		t.Fatal(err)
	}
	rec, err = st.ActivatePlacementRule(ctx, rec.ID, rec.Revision, assignments)
	if err != nil {
		t.Fatal(err)
	}
	h := newWatchPlacementHost()
	eng := alerts.NewEngine(st, h, nil)
	eng.Confirm = 2
	return placementFixture{id: rec.ID, st: st, eng: eng, h: h}
}

// The alert may promise only what the product enforces: the move plan refuses
// a branch that is not its approved storage, and nothing stops writes.
const blockedPromise = "Moves for this folder are refused until this is resolved; writes are not stopped."

func evalPlacement(t *testing.T, f placementFixture) []domain.ActiveAlert {
	t.Helper()
	active, err := f.eng.Evaluate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return active
}

func placementKeys(list []domain.ActiveAlert) map[string]domain.ActiveAlert {
	out := map[string]domain.ActiveAlert{}
	for _, a := range list {
		if strings.HasPrefix(a.Key, "placement:") {
			out[a.Key] = a
		}
	}
	return out
}

func watchRule(f placementFixture, branches ...driver.PlacementBranchWatch) []driver.PlacementRuleWatch {
	return []driver.PlacementRuleWatch{{
		ID: f.id, ClientPath: "/srv/imports", ViewOK: true, Branches: branches,
	}}
}

func branch(dir, tier string, kind domain.VerdictKind) driver.PlacementBranchWatch {
	return driver.PlacementBranchWatch{Dir: dir, Tier: tier, Verdict: domain.Verdict{Kind: kind, Reason: "because storage says so."}}
}

func TestPlacementWatchAlertRaiseAndClear(t *testing.T) {
	f := newPlacementAlertFixture(t, "/mnt/fast/imports")

	// Storage as approved raises nothing, twice.
	f.h.setWatches(watchRule(f, branch("/mnt/fast/imports", "primary", domain.VerdictSame)), nil)
	if keys := placementKeys(evalPlacement(t, f)); len(keys) != 0 {
		t.Fatalf("approved storage raised %v", keys)
	}
	if keys := placementKeys(evalPlacement(t, f)); len(keys) != 0 {
		t.Fatalf("approved storage raised %v", keys)
	}

	// A wrong disk raises after Confirm evaluations, not before.
	f.h.setWatches(watchRule(f, branch("/mnt/fast/imports", "primary", domain.VerdictWrong)), nil)
	if keys := placementKeys(evalPlacement(t, f)); len(keys) != 0 {
		t.Fatalf("one bad evaluation must not fire yet: %v", keys)
	}
	active := evalPlacement(t, f)
	keys := placementKeys(active)
	a, ok := keys["placement:"+f.id+":primary:0"]
	if !ok {
		t.Fatalf("the wrong disk did not raise its alert: %v", keys)
	}
	if a.Level != "critical" {
		t.Errorf("a wrong disk is critical, got %q", a.Level)
	}
	for _, want := range []string{"because storage says so", "/srv/imports", blockedPromise} {
		if !strings.Contains(a.Message, want) {
			t.Errorf("message %q must contain %q", a.Message, want)
		}
	}

	// Fixed storage clears only after Confirm clean evaluations: still up
	// after one, gone after two.
	f.h.setWatches(watchRule(f, branch("/mnt/fast/imports", "primary", domain.VerdictSame)), nil)
	if keys := placementKeys(evalPlacement(t, f)); len(keys) == 0 {
		t.Fatal("one clean evaluation must not clear yet")
	}
	if keys := placementKeys(evalPlacement(t, f)); len(keys) != 0 {
		t.Fatalf("the alert did not clear: %v", keys)
	}
}

func TestPlacementWatchAlertLevels(t *testing.T) {
	f := newPlacementAlertFixture(t, "/mnt/fast/imports", "/mnt/slow/imports")

	// Reduced redundancy and a read-only mount warn.
	f.h.setWatches(watchRule(f,
		branch("/mnt/fast/imports", "primary", domain.VerdictDegraded),
		branch("/mnt/slow/imports", "secondary", domain.VerdictReadOnly)), nil)
	evalPlacement(t, f)
	keys := placementKeys(evalPlacement(t, f))
	if a, ok := keys["placement:"+f.id+":primary:0"]; !ok || a.Level != "warning" {
		t.Fatalf("degraded redundancy must warn: %+v %v", a, keys)
	}
	if a, ok := keys["placement:"+f.id+":secondary:0"]; !ok || a.Level != "warning" {
		t.Fatalf("a read-only branch must warn: %+v %v", a, keys)
	}

	// The second branch goes missing: that one becomes critical, the first
	// keeps warning, and the critical one carries the blocked promise.
	f.h.setWatches(watchRule(f,
		branch("/mnt/fast/imports", "primary", domain.VerdictDegraded),
		branch("/mnt/slow/imports", "secondary", domain.VerdictMissing)), nil)
	evalPlacement(t, f)
	keys = placementKeys(evalPlacement(t, f))
	a, ok := keys["placement:"+f.id+":secondary:0"]
	if !ok || a.Level != "critical" {
		t.Fatalf("a missing branch must be critical: %+v %v", a, keys)
	}
	if !strings.Contains(a.Message, blockedPromise) {
		t.Errorf("a missing branch must carry the blocked promise: %q", a.Message)
	}

	// The view not up as recorded raises its own critical alert; branches
	// that are the approved storage stop raising.
	f.h.setWatches([]driver.PlacementRuleWatch{{
		ID: f.id, ClientPath: "/srv/imports", ViewOK: false, ViewReason: "/srv/imports is not mounted",
		Branches: []driver.PlacementBranchWatch{
			branch("/mnt/fast/imports", "primary", domain.VerdictSame),
			branch("/mnt/slow/imports", "secondary", domain.VerdictSame),
		},
	}}, nil)
	evalPlacement(t, f)
	keys = placementKeys(evalPlacement(t, f))
	a, ok = keys["placement:"+f.id+":view"]
	if !ok || a.Level != "critical" {
		t.Fatalf("an unmounted view must be critical: %+v %v", a, keys)
	}
	if !strings.Contains(a.Message, "/srv/imports is not mounted") {
		t.Errorf("view alert lost the reason: %q", a.Message)
	}
	if len(keys) != 1 {
		t.Errorf("healthy branches must stop raising with the view alert: %v", keys)
	}
}

// A watch that cannot run holds what is already known instead of clearing it,
// and says it could not look.
func TestPlacementWatchFailedHolds(t *testing.T) {
	f := newPlacementAlertFixture(t, "/mnt/fast/imports")

	f.h.setWatches(watchRule(f, branch("/mnt/fast/imports", "primary", domain.VerdictWrong)), nil)
	evalPlacement(t, f)
	if keys := placementKeys(evalPlacement(t, f)); len(keys) != 1 {
		t.Fatalf("setup: want the wrong-disk alert raised, got %v", keys)
	}

	f.h.setWatches(nil, context.DeadlineExceeded)
	// The watch-failed warning is itself debounced: Confirm evaluations.
	evalPlacement(t, f)
	active := evalPlacement(t, f)
	keys := placementKeys(active)
	if _, ok := keys["placement:"+f.id+":primary:0"]; !ok {
		t.Fatalf("a watch that failed must hold the known alert: %v", keys)
	}
	var sawWarning bool
	for _, a := range active {
		if a.Key == "placement:watch-failed" && a.Level == "warning" {
			sawWarning = true
		}
	}
	if !sawWarning {
		t.Fatalf("a watch that failed must say so: %v", active)
	}

	// Readable again and fixed: the held alert clears like any other.
	f.h.setWatches(watchRule(f, branch("/mnt/fast/imports", "primary", domain.VerdictSame)), nil)
	evalPlacement(t, f)
	if keys := placementKeys(evalPlacement(t, f)); len(keys) != 0 {
		t.Fatalf("the held alert did not clear once storage was fixed: %v", keys)
	}
}

// A rule that was never activated has no approved storage to compare against,
// so nothing raises for it even when the watch is fed bad news.
func TestPlacementWatchIgnoresUnactivatedRules(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	rec, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}},
		Direction:  "off",
	})
	if err != nil {
		t.Fatal(err)
	}
	h := newWatchPlacementHost()
	h.setWatches([]driver.PlacementRuleWatch{{
		ID: rec.ID, ClientPath: "/srv/imports", ViewOK: false, ViewReason: "it should never even be asked",
	}}, nil)
	eng := alerts.NewEngine(st, h, nil)
	eng.Confirm = 2
	for i := 0; i < 2; i++ {
		active, err := eng.Evaluate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if keys := placementKeys(active); len(keys) != 0 {
			t.Fatalf("an unactivated rule raised %v", keys)
		}
	}
}

// An interrupted move the agent left for review raises one warning per rule
// naming each handoff, and clears once the agent no longer lists it.
func TestPlacementWatchAlertInterruptedMoves(t *testing.T) {
	f := newPlacementAlertFixture(t, "/mnt/fast/imports")
	w := watchRule(f, branch("/mnt/fast/imports", "primary", domain.VerdictSame))
	w[0].Handoffs = []string{"done/disk.img (handoff ab12, published): source a different file"}
	f.h.setWatches(w, nil)
	evalPlacement(t, f)
	keys := placementKeys(evalPlacement(t, f))
	a, ok := keys["placement:"+f.id+":handoffs"]
	if !ok {
		t.Fatalf("no alert for the interrupted move: %v", keys)
	}
	if a.Level != "warning" || !strings.Contains(a.Message, "done/disk.img") || !strings.Contains(a.Message, "/srv/imports") {
		t.Fatalf("alert %+v", a)
	}
	f.h.setWatches(watchRule(f, branch("/mnt/fast/imports", "primary", domain.VerdictSame)), nil)
	evalPlacement(t, f)
	if keys := placementKeys(evalPlacement(t, f)); len(keys) != 0 {
		t.Fatalf("the alert did not clear: %v", keys)
	}
}
