//go:build linux

package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The start of the agent: every rule's journal reconciled from the rule the
// last run recorded beside it, with nothing but the state directory to go on.

func (f *moveFixture) stateDir() string { return filepath.Join(f.root, "state") }

func exclusiveCheck(context.Context, []string) (*AccessReport, error) {
	return &AccessReport{Exclusive: true}, nil
}

// viewOpenCheck is what the access check says while the view serves the
// branches: a mergerfs view in the way.
func viewOpenCheck(_ context.Context, dirs []string) (*AccessReport, error) {
	rep := &AccessReport{CheckedDirectories: dirs}
	rep.Mounts = AccessCategory{Status: AccessInUse, Items: []AccessItem{{Kind: "mergerfs_view", MountPoint: "/srv/imports"}}}
	return rep, nil
}

// restart is a start of diskyardd, as far as moves go.
func (f *moveFixture) restart(t *testing.T, check func(context.Context, []string) (*AccessReport, error)) placementRecovery {
	t.Helper()
	out := recoverPlacementHandoffs(context.Background(), f.stateDir(), placementRecoverDeps{check: check})
	if len(out) != 1 || out[0].RuleID != "r1" {
		t.Fatalf("recovery saw %+v, want rule r1 alone", out)
	}
	return out[0]
}

func (f *moveFixture) note() []string { return placementUnresolvedLines(f.stateDir(), "r1") }

// handoffsLeft is how many records the rule's journal still holds.
func (f *moveFixture) handoffsLeft(t *testing.T) int {
	t.Helper()
	j, err := OpenHandoffJournal(f.journal)
	if err != nil {
		t.Fatal(err)
	}
	return j.Len()
}

// TestPlacementRecoverAtStartFromEveryPoint stops a move at every point a
// handoff passes, on its second file, and starts the agent again twice with
// nothing else to go on. Each journal state the crash leaves (planned,
// copied, published, retired, released) is finished or undone at the first
// start; the second has nothing left to do; clients see one whole copy of
// every file throughout; nothing is left for review.
func TestPlacementRecoverAtStartFromEveryPoint(t *testing.T) {
	for _, point := range placementFaultPoints {
		t.Run(strings.ReplaceAll(point, " ", "_"), func(t *testing.T) {
			f := newMoveFixture(t)
			if _, _, crashed := f.run(crashAt(point, 2)); crashed == nil {
				t.Fatalf("never reached %q", point)
			}
			first := f.restart(t, exclusiveCheck)
			f.checkVisible(t)
			if n := f.handoffsLeft(t); n != 0 {
				t.Errorf("the start left %d handoffs in the journal", n)
			}
			second := f.restart(t, exclusiveCheck)
			if len(first.Unresolved)+len(second.Unresolved) > 0 {
				t.Fatalf("left for review: %v %v", first.Unresolved, second.Unresolved)
			}
			if second.Finished != 0 {
				t.Errorf("the second start still had work: %+v", second)
			}
			if n := f.note(); n != nil {
				t.Errorf("a note was left: %v", n)
			}
			moved := f.settled(t)
			if !moved["done/2026/photos/a.raw"] {
				t.Errorf("the file before the crash did not stay moved: %v", moved)
			}
			if _, err, _ := f.run(nil); err != nil {
				t.Fatalf("run after the start: %v", err)
			}
			if moved = f.settled(t); len(moved) != 3 {
				t.Fatalf("after the rerun moved %v", moved)
			}
		})
	}
}

// TestPlacementRecoverWhileAborting: a crash while a handoff aborts (a name
// taken at the destination during the copy) leaves an aborted record beside
// a file at the destination the mover did not write. The start cannot tell
// that file from a publish it lost, so it changes nothing and leaves the
// handoff for review: the intruder and the source stay as they are.
func TestPlacementRecoverWhileAborting(t *testing.T) {
	const rel = "done/2026/photos/a.raw"
	intruder := []byte("someone else's file")
	for _, point := range []string{"after journal aborted", "after discard"} {
		t.Run(strings.ReplaceAll(point, " ", "_"), func(t *testing.T) {
			f := newMoveFixture(t)
			crash := crashAt(point, 1)
			_, _, crashed := f.run(func(p string) {
				if p == "before publish" {
					if err := os.WriteFile(filepath.Join(f.secondary, rel), intruder, 0o644); err != nil {
						panic(err)
					}
				}
				crash(p)
			})
			if crashed == nil {
				t.Fatalf("never reached %q", point)
			}
			for range 2 {
				r := f.restart(t, exclusiveCheck)
				if len(r.Unresolved) != 1 || !strings.Contains(r.Unresolved[0], "aborted") || r.Finished != 0 {
					t.Fatalf("start: %+v", r)
				}
			}
			if got, err := os.ReadFile(filepath.Join(f.secondary, rel)); err != nil || !bytes.Equal(got, intruder) {
				t.Fatalf("the intruder was touched: %q %v", got, err)
			}
			checkFile(t, filepath.Join(f.primary, rel), f.want[rel], "source")
			if n := f.note(); len(n) != 1 {
				t.Errorf("note %v", n)
			}
		})
	}
}

// TestPlacementRecoverWithTheViewOpen: at a start where clients can still
// reach the branches, no name they see changes. A published handoff keeps
// its original until a start or run with the folder to itself, says so in
// the note the watch reads, and both copies stay whole.
func TestPlacementRecoverWithTheViewOpen(t *testing.T) {
	const rel = "done/disk.img"
	f := newMoveFixture(t)
	if _, _, crashed := f.run(crashAt("after journal published", 2)); crashed == nil {
		t.Fatal("never reached the point")
	}
	for range 2 {
		r := f.restart(t, viewOpenCheck)
		if len(r.Unresolved) != 1 || !strings.Contains(r.Unresolved[0], rel) || !strings.Contains(r.Unresolved[0], "next move") {
			t.Fatalf("start with the view open: %+v", r)
		}
	}
	checkFile(t, filepath.Join(f.primary, rel), f.want[rel], "original")
	checkFile(t, filepath.Join(f.secondary, rel), f.want[rel], "published copy")
	f.checkVisible(t)
	if n := f.note(); len(n) != 1 || !strings.Contains(n[0], rel) {
		t.Fatalf("the note says %v", n)
	}
	// The watch reads the same note.
	h := &LinuxHost{}
	h.placement.stateDir = f.stateDir()
	if got := placementUnresolvedLines(h.placement.stateDir, "r1"); len(got) != 1 {
		t.Fatalf("watch lines %v", got)
	}
	// With the folder to itself the next start finishes it and the note goes.
	if r := f.restart(t, exclusiveCheck); len(r.Unresolved) > 0 || r.Finished != 1 {
		t.Fatalf("start with the folder closed: %+v", r)
	}
	if n := f.note(); n != nil {
		t.Errorf("the note stayed: %v", n)
	}
	f.settled(t)
}

// TestPlacementRecoverWithTheViewOpenDoesPrivateWork: what touches only the
// mover's private area is still done with the view open: a partial copy is
// removed and a verified recovery copy released.
func TestPlacementRecoverWithTheViewOpenDoesPrivateWork(t *testing.T) {
	for _, point := range []string{"after copy", "after journal retired"} {
		t.Run(strings.ReplaceAll(point, " ", "_"), func(t *testing.T) {
			f := newMoveFixture(t)
			if _, _, crashed := f.run(crashAt(point, 1)); crashed == nil {
				t.Fatalf("never reached %q", point)
			}
			if r := f.restart(t, viewOpenCheck); len(r.Unresolved) > 0 || r.Finished != 1 {
				t.Fatalf("start: %+v", r)
			}
			f.settled(t)
		})
	}
}

// TestPlacementRecoverKeepsWhatItCannotExplain: a new version saved under the
// name while the agent was down is never touched; the handoff is left for
// review in the note, at every start, and blocks the next run.
func TestPlacementRecoverKeepsWhatItCannotExplain(t *testing.T) {
	const rel = "done/disk.img"
	f := newMoveFixture(t)
	if _, _, crashed := f.run(crashAt("after journal published", 2)); crashed == nil {
		t.Fatal("never reached the point")
	}
	p := filepath.Join(f.primary, rel)
	replacement := []byte("a new version saved while the agent was down")
	if err := os.WriteFile(p+".saving", replacement, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p+".saving", p); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r := f.restart(t, exclusiveCheck)
		if len(r.Unresolved) != 1 || !strings.Contains(r.Unresolved[0], "kept for review") {
			t.Fatalf("start: %+v", r)
		}
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, replacement) {
		t.Fatal("the new version was touched")
	}
	checkFile(t, filepath.Join(f.secondary, rel), f.want[rel], "published copy")
	if n := f.note(); len(n) != 1 {
		t.Fatalf("note %v", n)
	}
	if _, err, _ := f.run(nil); err == nil || !strings.Contains(err.Error(), "need review") {
		t.Fatalf("a run went ahead: %v", err)
	}
	if n := f.note(); len(n) != 1 {
		t.Fatalf("the run lost the note: %v", n)
	}
}

// TestPlacementRecoverChangesNothingItCannotPlace: without the record of the
// rule's branches, or with a branch that is not its approved directory (a
// filesystem not mounted yet), a start changes nothing and says why.
func TestPlacementRecoverChangesNothingItCannotPlace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(t *testing.T, f *moveFixture)
		want   string
	}{
		{"no rule record", func(t *testing.T, f *moveFixture) {
			if err := os.Remove(filepath.Join(f.journal, placementRuleFile)); err != nil {
				t.Fatal(err)
			}
		}, "next move of the rule"},
		{"damaged rule record", func(t *testing.T, f *moveFixture) {
			if err := os.WriteFile(filepath.Join(f.journal, placementRuleFile), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "damaged"},
		{"branch not the approved directory", func(t *testing.T, f *moveFixture) {
			raw, _ := os.ReadFile(filepath.Join(f.journal, placementRuleFile))
			var r placementRecoveryRule
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatal(err)
			}
			r.DirInodes = map[string]uint64{f.secondary: 1}
			if err := writePlacementState(f.journal, placementRuleFile, r); err != nil {
				t.Fatal(err)
			}
		}, "not the approved directory"},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
			f := newMoveFixture(t)
			if _, _, crashed := f.run(crashAt("after journal published", 1)); crashed == nil {
				t.Fatal("never reached the point")
			}
			tc.break_(t, f)
			before := userFiles(t, f.primary)
			r := f.restart(t, exclusiveCheck)
			if len(r.Unresolved) != 1 || !strings.Contains(r.Unresolved[0], tc.want) || r.Finished != 0 {
				t.Fatalf("start: %+v", r)
			}
			j, err := OpenHandoffJournal(f.journal)
			if err != nil {
				t.Fatal(err)
			}
			if u := j.Unfinished(); len(u) != 1 || u[0].Phase != PhasePublished {
				t.Fatalf("the journal changed: %+v", u)
			}
			if after := userFiles(t, f.primary); len(after) != len(before) {
				t.Errorf("files changed on the primary: %v → %v", before, after)
			}
			f.checkVisible(t)
		})
	}
}

// TestPlacementRecoverLeavesParityCopiesUnread: retired handoffs kept for
// parity wait on a sync, so a start does not hash them again.
func TestPlacementRecoverLeavesParityCopiesUnread(t *testing.T) {
	f := newMoveFixture(t)
	f.parity = true
	if _, err, _ := f.run(nil); err != nil {
		t.Fatal(err)
	}
	opened := 0
	r := recoverPlacementHandoffs(context.Background(), f.stateDir(), placementRecoverDeps{
		check: exclusiveCheck,
		journal: func(dir string) (*HandoffJournal, error) {
			opened++
			return OpenHandoffJournal(dir)
		},
	})
	if opened != 1 || len(r) != 1 || len(r[0].Unresolved) > 0 || r[0].Finished != 0 {
		t.Fatalf("recovery %+v (journals opened %d)", r, opened)
	}
	if left := privateFiles(t, f.primary, placementRecoveryName); len(left) != 3 {
		t.Fatalf("recovery copies %v", left)
	}
}

// TestPlacementRecoverNothingToDo: no journal at all, or an empty one, is no
// work and no note.
func TestPlacementRecoverNothingToDo(t *testing.T) {
	dir := t.TempDir()
	if out := recoverPlacementHandoffs(context.Background(), dir, placementRecoverDeps{check: exclusiveCheck}); out != nil {
		t.Fatalf("no state: %+v", out)
	}
	f := newMoveFixture(t)
	if _, err, _ := f.run(nil); err != nil {
		t.Fatal(err)
	}
	if r := f.restart(t, exclusiveCheck); r.Finished != 0 || len(r.Unresolved) > 0 || f.note() != nil {
		t.Fatalf("after a clean run: %+v %v", r, f.note())
	}
}

// TestPlacementRecoverRunsWhereTheAgentStarts: UseStateDir, diskyardd's own
// start, is what finishes a move the crash stopped.
func TestPlacementRecoverRunsWhereTheAgentStarts(t *testing.T) {
	f := newMoveFixture(t)
	if _, _, crashed := f.run(crashAt("after copy", 1)); crashed == nil {
		t.Fatal("never reached the point")
	}
	if left := privateFiles(t, f.secondary, placementStagingName); len(left) != 1 {
		t.Fatalf("staging holds %v", left)
	}
	NewLinux().UseStateDir(f.stateDir())
	if left := privateFiles(t, f.secondary, placementStagingName); len(left) != 0 {
		t.Fatalf("the start left the partial copy: %v", left)
	}
	f.settled(t)
}

// TestPlacementRunClearsTheNote: a run that finds nothing to review removes
// the note an earlier start left.
func TestPlacementRunClearsTheNote(t *testing.T) {
	f := newMoveFixture(t)
	if _, _, crashed := f.run(crashAt("after journal published", 1)); crashed == nil {
		t.Fatal("never reached the point")
	}
	f.restart(t, viewOpenCheck)
	if f.note() == nil {
		t.Fatal("no note after a start with the view open")
	}
	if _, err, _ := f.run(nil); err != nil {
		t.Fatal(err)
	}
	if n := f.note(); n != nil {
		t.Fatalf("the note stayed: %v", n)
	}
	if _, err := os.Stat(filepath.Join(f.journal, placementUnresolvedFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("note file: %v", err)
	}
	f.settled(t)
}

// The published file has the old permissions if someone changed the
// original while the agent was down. Matching content alone is insufficient.
func TestPlacementRecoverKeepsChangedPermissions(t *testing.T) {
	const rel = "done/2026/photos/a.raw"
	f := newMoveFixture(t)
	if _, _, crashed := f.run(crashAt("after journal published", 1)); crashed == nil {
		t.Fatal("never reached publish")
	}
	src := filepath.Join(f.primary, rel)
	if err := os.Chmod(src, 0400); err != nil {
		t.Fatal(err)
	}
	r := f.restart(t, exclusiveCheck)
	if r.Finished != 0 || len(r.Unresolved) != 1 || f.handoffsLeft(t) != 1 {
		t.Fatalf("reconciliation silently retired the changed original: %+v", r)
	}
	if st, err := os.Stat(src); err != nil || st.Mode().Perm() != 0400 {
		t.Fatalf("lost source permissions: %v %v", st, err)
	}
	checkFile(t, filepath.Join(f.secondary, rel), f.want[rel], "published copy")
}
