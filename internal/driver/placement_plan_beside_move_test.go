//go:build linux

package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// besideFS runs look just before each record of a move gets its name.
type besideFS struct {
	handoffFS
	look func()
}

func (b besideFS) Rename(from, to string) error {
	b.look()
	return b.handoffFS.Rename(from, to)
}

// Every look at a rule deleted the journal's temporary files, also the one the
// running move was about to rename, and the move stopped halfway.
func TestPlansBesideAMoveLeaveItsJournalAlone(t *testing.T) {
	for _, parity := range []bool{false, true} {
		f := newMoveFixture(t)
		f.parity = parity
		looks := 0
		deps := f.deps(nil)
		deps.journal = func(dir string) (*HandoffJournal, error) {
			return openHandoffJournal(dir, besideFS{osHandoffFS{}, func() {
				looks++
				env := linuxStorageEnv{ctx: context.Background(), stateDir: filepath.Dir(filepath.Dir(f.journal))}
				if _, _, err := env.placementBlockedHandoffs(f.job()); err != nil {
					t.Errorf("planning a move: %v", err)
				}
				if _, _, err := env.placementHandoffs("r1"); err != nil {
					t.Errorf("planning a detach: %v", err)
				}
			}})
		}
		rep, err, _ := f.runWith(context.Background(), deps)
		if err != nil || rep.MovedFiles != 3 || looks == 0 {
			t.Fatalf("parity %v, after %d looks: %+v %v", parity, looks, rep, err)
		}
	}
}

// While a move runs its records and files change under the look, which would
// take a file on its way for one that needs review.
func TestAPlanBesideAMoveDoesNotJudgeItsFiles(t *testing.T) {
	f := newMoveFixture(t)
	if _, _, crashed := f.run(crashAt("after journal published", 1)); crashed == nil {
		t.Fatal("the move did not stop")
	}
	// The published copy is gone: this does need review.
	for rel := range userFiles(t, f.secondary) {
		if err := os.Remove(filepath.Join(f.secondary, rel)); err != nil {
			t.Fatal(err)
		}
	}
	held := false
	env := linuxStorageEnv{ctx: context.Background(), placement: placementHostState{held: func(id string) bool { return held && id == "r1" }}}
	if blocked, _, err := env.placementBlockedHandoffs(f.job()); err != nil || len(blocked) != 1 {
		t.Fatalf("with no move running: %v %v", blocked, err)
	}
	held = true
	if blocked, _, err := env.placementBlockedHandoffs(f.job()); err != nil || len(blocked) != 0 {
		t.Fatalf("beside a move: %v %v", blocked, err)
	}
}

func TestReadHandoffJournalChangesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r1")
	if _, err := ReadHandoffJournal(dir); err == nil {
		t.Error("a journal that is not there was read")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("reading made the folder: %v", err)
	}
	walkTo(t, openJournal(t, dir), handoffRecord("op-1", "a"), PhaseCopied)
	tmp := filepath.Join(dir, handoffFileName("b")+".tmp")
	if err := os.WriteFile(tmp, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	j, err := ReadHandoffJournal(dir)
	if err != nil || len(j.Unfinished()) != 1 || len(j.Corrupt()) != 0 {
		t.Fatalf("%+v %v", j, err)
	}
	_, advErr := j.Advance("op-1", PhasePublished, nil)
	for what, err := range map[string]error{"Begin": j.Begin(handoffRecord("op-2", "c")), "Advance": advErr, "Forget": j.Forget("op-1")} {
		if err == nil || !strings.Contains(err.Error(), "reading only") {
			t.Errorf("%s: %v", what, err)
		}
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Errorf("the file of a write under way is gone: %v", err)
	}
	// A record that goes between the listing and the read is finished.
	gone, err := newHandoffJournal(dir, goneFS{osHandoffFS{}}, true)
	if err != nil || gone.Len() != 0 {
		t.Errorf("a record finished meanwhile: %+v %v", gone, err)
	}
	// The operation that holds the rule tidies up.
	openJournal(t, dir)
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the left file is still there: %v", err)
	}
}

type goneFS struct{ handoffFS }

func (goneFS) ReadFile(string) ([]byte, error) { return nil, os.ErrNotExist }

func TestTheHostKnowsWhichRulesAreHeld(t *testing.T) {
	h := NewLinux()
	if h.placement.held("r1") {
		t.Fatal("held with nothing running")
	}
	h.ops.ops = append(h.ops.ops, &opState{op: domain.StorageOperation{Status: "running", Pools: []string{domain.PlacementRuleKey("r1")}}})
	if !h.placement.held("r1") || h.placement.held("r2") {
		t.Fatal("the running move's rule is not the one held")
	}
}
