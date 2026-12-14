//go:build linux && realtools

package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
//	restart    start the agent's host on the state directory, as diskyardd
//	           does when it starts (NewLinux().UseStateDir), which finishes or
//	           undoes the moves a kill interrupted; it prints what is left.
//	           DISKYARD_MOVE_EXPECT=done fails unless nothing is left and no
//	           note asks for review; =deferred expects the note instead when
//	           a handoff still needs the folder to itself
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
	case "restart":
		state := os.Getenv("DISKYARD_MOVE_STATE")
		if state == "" || filepath.Join(state, "placement-handoffs", job.RuleID) != job.JournalDir {
			t.Fatalf("DISKYARD_MOVE_STATE must hold the journal: %q, %q", state, job.JournalDir)
		}
		NewLinux().UseStateDir(state)
		journal, err := OpenHandoffJournal(job.JournalDir)
		if err != nil {
			t.Fatal(err)
		}
		notes := placementUnresolvedLines(state, job.RuleID)
		fmt.Printf("RESTARTED left=%d unresolved=%d\n", journal.Len(), len(notes))
		for _, n := range notes {
			fmt.Println("UNRESOLVED", n)
		}
		switch os.Getenv("DISKYARD_MOVE_EXPECT") {
		case "done":
			if journal.Len() > 0 || len(notes) > 0 {
				t.Fatalf("a start with the folder to itself left %d handoffs and %q", journal.Len(), notes)
			}
		case "deferred":
			if journal.Len() > 0 && len(notes) == 0 {
				t.Fatalf("a start left %d handoffs and no note naming them", journal.Len())
			}
		}
	default:
		t.Fatalf("unknown mode %q", mode)
	}
}
