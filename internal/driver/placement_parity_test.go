//go:build linux

package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeSnapRAID answers list and status the way snapraid's log does. A sync
// records what stands on the secondary now.
type fakeSnapRAID struct {
	root     string
	files    []string
	unsynced int
	bad      int
	fail     error
	lists    int
}

func (s *fakeSnapRAID) sync(t *testing.T) {
	t.Helper()
	s.files, s.unsynced = nil, 0
	for rel := range userFiles(t, s.root) {
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(s.root, rel), &st); err != nil {
			t.Fatal(err)
		}
		esc := strings.NewReplacer(`\`, `\\`, ":", `\d`, "\n", `\n`).Replace(rel)
		s.files = append(s.files, fmt.Sprintf("file:d1:%s:%d:%d:%d:%d", esc, st.Size, st.Mtim.Sec, st.Mtim.Nsec, st.Ino))
	}
}

func (s *fakeSnapRAID) run(_ context.Context, command string, line func(string)) error {
	if s.fail != nil {
		return s.fail
	}
	line("version:none")
	line("data:d1:" + s.root + "/")
	switch command {
	case "list":
		s.lists++
		for _, f := range s.files {
			line(f)
		}
	case "status":
		line(fmt.Sprintf("summary:has_unsynced:%d", s.unsynced))
		line(fmt.Sprintf("summary:has_bad:%d:0:0", s.bad))
	}
	return nil
}

// parityMoved is a fixture whose three files moved to the array, with their
// recovery copies kept.
func parityMoved(t *testing.T) (*moveFixture, *fakeSnapRAID, placementParityDeps) {
	t.Helper()
	f := newMoveFixture(t)
	f.write(t, "done/a:b \\c.txt", 40, 0o644)
	f.parity = true
	if rep, err, _ := f.run(nil); err != nil || rep.AwaitingParityFiles != 4 {
		t.Fatalf("%+v %v", rep, err)
	}
	s := &fakeSnapRAID{root: f.secondary}
	return f, s, placementParityDeps{run: s.run, now: time.Now, fsid: func(dir string) (string, error) { return "uuid:" + dir, nil }}
}

func (f *moveFixture) kept(t *testing.T) int {
	t.Helper()
	return len(privateFiles(t, f.primary, placementRecoveryName))
}

func (f *moveFixture) releaseCovered(t *testing.T, deps placementParityDeps) placementParityRelease {
	t.Helper()
	r, err := releaseCoveredCopies(context.Background(), f.journal, deps)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestParityReleaseAfterASync(t *testing.T) {
	f, s, deps := parityMoved(t)
	// The last sync is from before the move: nothing is covered.
	if r := f.releaseCovered(t, deps); r.released != 0 || r.waiting != 4 || f.kept(t) != 4 {
		t.Fatalf("before a sync: %+v, %d kept", r, f.kept(t))
	}
	s.sync(t)
	if r := f.releaseCovered(t, deps); r.released != 4 || r.waiting != 0 || len(r.review) != 0 || r.bytes == 0 || f.kept(t) != 0 {
		t.Fatalf("after a sync: %+v, %d kept", r, f.kept(t))
	}
	f.settled(t)
	f.checkVisible(t)
	lists := s.lists
	if r := f.releaseCovered(t, deps); r.released != 0 || s.lists != lists {
		t.Fatalf("nothing is kept, yet SnapRAID was asked again: %+v", r)
	}
}

// Anything short of SnapRAID's word that the array is whole keeps every copy.
func TestParityReleaseNeedsAFinishedSync(t *testing.T) {
	for name, spoil := range map[string]func(*fakeSnapRAID){
		"interrupted sync":  func(s *fakeSnapRAID) { s.unsynced = 800 },
		"bad blocks":        func(s *fakeSnapRAID) { s.bad = 1 },
		"snapraid failed":   func(s *fakeSnapRAID) { s.fail = errors.New("exit status 1") },
		"no word on blocks": func(s *fakeSnapRAID) { s.unsynced = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			f, s, deps := parityMoved(t)
			s.sync(t)
			spoil(s)
			if _, err := releaseCoveredCopies(context.Background(), f.journal, deps); err == nil {
				t.Error("no error")
			}
			if f.kept(t) != 4 {
				t.Errorf("%d copies kept", f.kept(t))
			}
		})
	}
}

// The content on the array is not what was moved although size, time and
// inode say so: the hash decides.
func TestParityReleaseChecksTheContents(t *testing.T) {
	f, s, deps := parityMoved(t)
	p := filepath.Join(f.secondary, "done/report.pdf")
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		t.Fatal(err)
	}
	fh, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fh.WriteAt([]byte("rot"), 1000)
	_ = fh.Close()
	ts := time.Unix(st.Mtim.Unix())
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
	s.sync(t)
	if r := f.releaseCovered(t, deps); r.released != 3 || len(r.review) != 1 || f.kept(t) != 1 {
		t.Fatalf("%+v, %d kept", r, f.kept(t))
	}
}

// A file changed or deleted since it moved is ordinary use: the rule goes on
// moving files, and the copy from before goes a week later.
func TestParityReleaseOfChangedAndDeletedFiles(t *testing.T) {
	f, s, deps := parityMoved(t)
	if err := os.WriteFile(filepath.Join(f.secondary, "done/report.pdf"), []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.secondary, "done/disk.img")); err != nil {
		t.Fatal(err)
	}
	s.sync(t)
	if r := f.releaseCovered(t, deps); r.released != 2 || r.replaced != 2 || len(r.review) != 0 || f.kept(t) != 2 {
		t.Fatalf("%+v, %d kept", r, f.kept(t))
	}
	// The deleted name is used again on the fast disk: it stays there while
	// the old copy is kept, and other files still move.
	for _, rel := range []string{"done/disk.img", "done/new.bin"} {
		if err := os.WriteFile(filepath.Join(f.primary, rel), []byte("new "+rel), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rep, err, _ := f.run(nil)
	if err != nil || rep.MovedFiles != 1 || len(rep.Skipped) != 1 || rep.Skipped[0].Code != "awaiting_parity" {
		t.Fatalf("the next move: %+v %v", rep, err)
	}
	s.sync(t)
	deps.now = func() time.Time { return time.Now().Add(placementKeepReplaced + time.Hour) }
	// The edited file has to be covered as it is now.
	covered := s.files
	s.files = nil
	if r := f.releaseCovered(t, deps); r.released != 1 || r.replaced != 1 {
		t.Fatalf("with the edited file not covered: %+v", r)
	}
	s.files = covered
	if r := f.releaseCovered(t, deps); r.released != 2 || f.kept(t) != 0 {
		t.Fatalf("a week later: %+v, %d kept", r, f.kept(t))
	}
	if got, _ := os.ReadFile(filepath.Join(f.secondary, "done/report.pdf")); string(got) != "edited" {
		t.Errorf("the edited file holds %q", got)
	}
	if rep, err, _ = f.run(nil); err != nil || rep.MovedFiles != 1 {
		t.Fatalf("the name is free again: %+v %v", rep, err)
	}
}

// Device numbers change at a boot; the filesystem's UUID does not. The
// records are rewritten with other numbers, as if made before one.
func TestParityReleaseAfterAReboot(t *testing.T) {
	for _, tc := range []struct {
		renumber bool
		otherID  string
	}{
		{true, "same"}, {true, "another disk"}, {false, "another disk"}, {false, ""},
	} {
		sameDisk := tc.otherID == "same"
		f := newMoveFixture(t)
		f.parity = true
		job := f.job()
		job.Filesystems = map[string]string{f.primary: "uuid:" + f.primary, f.secondary: "uuid:" + f.secondary}
		if _, err := runPlacementMove(context.Background(), job, f.deps(nil)); err != nil {
			t.Fatal(err)
		}
		j, err := OpenHandoffJournal(f.journal)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range j.Unfinished() {
			for _, d := range []*uint64{&rec.SrcFilesystem, &rec.DstFilesystem, &rec.Source.Device, &rec.Staged.Device, &rec.Recovery.Device} {
				if tc.renumber {
					*d += 7
				}
			}
			if err := j.store(rec); err != nil {
				t.Fatal(err)
			}
		}
		s := &fakeSnapRAID{root: f.secondary}
		s.sync(t)
		deps := placementParityDeps{run: s.run, now: time.Now, fsid: func(dir string) (string, error) {
			if !sameDisk && dir == f.secondary {
				return tc.otherID, nil
			}
			return "uuid:" + dir, nil
		}}
		r := f.releaseCovered(t, deps)
		if sameDisk && (r.released != 3 || f.kept(t) != 0) {
			t.Errorf("the same disks under new numbers: %+v", r)
		}
		if !sameDisk && (r.released != 0 || len(r.review) != 3 || f.kept(t) != 3) {
			t.Errorf("another disk in its place: %+v", r)
		}
	}
}

// A scheduled run does not close the folder for copies that wait on a sync.
func TestParityCopiesAreNoWorkForARun(t *testing.T) {
	f, _, _ := parityMoved(t)
	branches, err := placementViewBranches(f.rule)
	if err != nil {
		t.Fatal(err)
	}
	some, err := placementWorkWaits(context.Background(), f.job(), f.deps(nil), branches, "primary")
	if err != nil || some {
		t.Fatalf("work waits: %v %v", some, err)
	}
}
