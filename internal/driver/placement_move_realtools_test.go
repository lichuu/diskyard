//go:build linux && realtools

package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"diskyard/internal/domain"
)

// TestRealPlacementMove is driven by test/placement_move_realtools.sh in the
// shared test VM, against two real filesystems. DISKYARD_MOVE_MODE picks what
// it does:
//
//	view       print the mergerfs options and branches placementViewFor builds
//	run        one mover pass with the real access check, mount probe and
//	           open-file scan; DISKYARD_MOVE_FAULT (a fault point) and
//	           DISKYARD_MOVE_FAULT_NTH kill the process with SIGKILL there
//	reconcile  reconcile the rule's journal once, as a restart does
//
// It never runs on a workstation: it needs the script's mounts.
func TestRealPlacementMove(t *testing.T) {
	mode := os.Getenv("DISKYARD_MOVE_MODE")
	if mode == "" {
		t.Skip("run by test/placement_move_realtools.sh in the test VM")
	}
	rule := domain.PlacementRule{
		ClientPath: os.Getenv("DISKYARD_MOVE_VIEW"), Direction: "to_secondary",
		Primary:   domain.PlacementTier{Directories: []string{os.Getenv("DISKYARD_MOVE_PRIMARY")}, ReserveBytes: 16 << 20},
		Secondary: &domain.PlacementTier{Directories: []string{os.Getenv("DISKYARD_MOVE_SECONDARY")}, ReserveBytes: 16 << 20},
	}
	if err := rule.Validate(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	job := placementMoveJob{RuleID: "dymove", Revision: 1, Rule: rule, JournalDir: os.Getenv("DISKYARD_MOVE_JOURNAL")}
	switch mode {
	case "view":
		mounts, _ := os.ReadFile("/proc/mounts")
		v, err := placementViewFor(rule, job.RuleID, "mergerfs vunknown", string(mounts))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("OPTIONS=%s\nBRANCHES=%s\n", strings.Join(v.Options, ","), v.BranchSpec)
	case "run":
		var fault func(string)
		if point := os.Getenv("DISKYARD_MOVE_FAULT"); point != "" {
			nth, _ := strconv.Atoi(os.Getenv("DISKYARD_MOVE_FAULT_NTH"))
			hits := 0
			fault = func(p string) {
				if p == point {
					if hits++; hits == max(nth, 1) {
						fmt.Printf("killing myself at %q (hit %d)\n", p, hits)
						_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
						select {}
					}
				}
			}
		}
		rep, err := runPlacementMove(ctx, job, placementMoveDeps{
			access: checkOnlyAccess{check: NewAccessObserver().CheckExclusiveAccess},
			probe:  func(path string, fd int) (string, int64, error) { return placementMount(ctx, path, fd) },
			busy:   placementBusyNow,
			fault:  fault,
		})
		out, _ := json.Marshal(rep)
		fmt.Printf("REPORT %s\n", out)
		if err != nil {
			t.Fatal(err)
		}
	case "reconcile":
		journal, err := OpenHandoffJournal(job.JournalDir)
		if err != nil {
			t.Fatal(err)
		}
		m := &placementMover{ruleID: job.RuleID, ruleRev: job.Revision, journal: journal, busy: placementBusyNow}
		branches, _ := placementViewBranches(rule)
		for _, b := range branches {
			s, err := openPlacementSide(b.Dir, b.Tier, b.Reserve, 0, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			m.sides = append(m.sides, s)
		}
		rr, err := m.reconcile(ctx, true)
		fmt.Printf("RECONCILED finished=%d blocked=%d awaiting=%d reclaimed=%d\n", rr.finished, len(rr.blocked), len(rr.awaiting), rr.reclaimed)
		for _, b := range rr.blocked {
			fmt.Println("BLOCKED", b)
		}
		if err != nil || len(rr.blocked) > 0 {
			t.Fatalf("reconcile: %v %v", err, rr.blocked)
		}
	default:
		t.Fatalf("unknown mode %q", mode)
	}
}
