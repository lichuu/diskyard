//go:build realtools

package driver

// Watches a placement rule's branches on a real machine as its storage moves
// under it: the approved assignments are recorded once with the real observer,
// then each phase of test/placement_watch_realtools.sh checks that the watch
// reports exactly the verdict the machine now deserves — not-mounted, wrong,
// read-only, same again. This changes the machine it runs on: run it only as
// root in the Debian 13 test VM, over two of its spare disks, with that
// script, which mounts the disks and wipes them again. It needs:
//
//	DISKYARD_WATCH_PRIMARY=/mnt/dywatch1/imports DISKYARD_WATCH_SECONDARY=/mnt/dywatch2/imports
//	DISKYARD_WATCH_MODE=record            (or check)
//	DISKYARD_WATCH_EXPECT=wrong           (check mode: the verdict expected)

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

const (
	watchClient       = "/srv/dywatch-view"
	watchRuleID       = "dywatch1"
	watchApprovedPath = "/tmp/dywatch-approved.json"
)

func TestRealPlacementWatch(t *testing.T) {
	primary := os.Getenv("DISKYARD_WATCH_PRIMARY")
	secondary := os.Getenv("DISKYARD_WATCH_SECONDARY")
	mode := os.Getenv("DISKYARD_WATCH_MODE")
	if primary == "" || secondary == "" || (mode != "record" && mode != "check") {
		t.Skip("DISKYARD_WATCH_PRIMARY/SECONDARY/MODE must name the branch folders and a mode")
	}
	ctx := context.Background()
	rule := domain.PlacementRule{
		ClientPath: watchClient,
		Primary:    domain.PlacementTier{Directories: []string{primary}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{secondary}, ReserveBytes: 16 << 20},
		Direction:  "off",
	}

	if mode == "record" {
		env := linuxIdentityEnv()
		var approved []domain.ApprovedAssignment
		for _, dir := range []string{primary, secondary} {
			obs, err := observeAssignment(ctx, dir, env)
			if err != nil {
				t.Fatalf("observe %s: %v", dir, err)
			}
			if !obs.Found {
				t.Fatalf("%s is not mounted, so nothing can be recorded: %+v", dir, obs)
			}
			approved = append(approved, obs.ApprovedAssignment)
		}
		raw, err := json.Marshal(approved)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(watchApprovedPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded %d approved assignments to %s", len(approved), watchApprovedPath)
		return
	}

	raw, err := os.ReadFile(watchApprovedPath)
	if err != nil {
		t.Fatalf("read the recorded assignments: %v", err)
	}
	var approved []domain.ApprovedAssignment
	if err := json.Unmarshal(raw, &approved); err != nil {
		t.Fatal(err)
	}

	expect := domain.VerdictKind(os.Getenv("DISKYARD_WATCH_EXPECT"))
	out, err := NewLinux().WatchPlacementRules(ctx, []PlacementWatchRule{{
		ID: watchRuleID, Rule: rule, Approved: approved,
	}})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	if len(out) != 1 || len(out[0].Branches) != 2 {
		t.Fatalf("want one rule with two branches, got %+v", out)
	}
	w := out[0]
	if w.ClientPath != watchClient {
		t.Fatalf("client path: %q", w.ClientPath)
	}
	// The phase decides the verdict; the watch must name it exactly.
	b := w.Branches[0]
	if b.Dir != primary || b.Tier != "primary" {
		t.Fatalf("primary branch: %+v", b)
	}
	if b.Verdict.Kind != expect {
		t.Fatalf("primary branch verdict %s (%s), want %s\nfull watch: %+v",
			b.Verdict.Kind, b.Verdict.Reason, expect, w)
	}
	if expect != domain.VerdictSame && strings.TrimSpace(b.Verdict.Reason) == "" {
		t.Fatal("a verdict that is not same must carry a reason")
	}
	// The untouched secondary branch keeps its verdict for the same reason
	// the primary lost it only in the phases that touch it; here it is always
	// mounted and approved, so it reads the same storage throughout.
	if s := w.Branches[1]; s.Verdict.Kind != domain.VerdictSame {
		t.Errorf("secondary branch %s: %s (%s), want same throughout", s.Dir, s.Verdict.Kind, s.Verdict.Reason)
	}
	// Nothing mounts the view in this test; the watch must say so honestly
	// rather than claim a view it never saw.
	if w.ViewOK {
		t.Error("the watch claims a view that was never mounted")
	}
	if !strings.Contains(w.ViewReason, "not mounted") {
		t.Errorf("view reason: %q", w.ViewReason)
	}
}
