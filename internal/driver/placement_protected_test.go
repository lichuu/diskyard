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

// chattr stands in for the flags, which only root can set: the paths in it
// have them. Tests that use it do not run in parallel.
type chattr map[string]uint64

func fakeChattr(t *testing.T) chattr {
	t.Helper()
	was, flags := placementAttrs, chattr{}
	placementAttrs = func(st *unix.Statx_t) uint64 {
		for p, attr := range flags {
			var have unix.Stat_t
			if unix.Lstat(p, &have) == nil && have.Ino == st.Ino && uint64(have.Dev) == unix.Mkdev(st.Dev_major, st.Dev_minor) {
				return attr
			}
		}
		return 0
	}
	t.Cleanup(func() { placementAttrs = was })
	return flags
}

// One file with chattr +i was copied and published, its original could not be
// taken away, and no file of the rule moved after that.
func TestPlacementMoveSkipsProtectedFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		path  string
		attr  uint64
		kept  []string
		moved int
	}{
		"chattr +i": {"done/report.pdf", unix.STATX_ATTR_IMMUTABLE, []string{"done/report.pdf"}, 2},
		"chattr +a": {"done/report.pdf", unix.STATX_ATTR_APPEND, []string{"done/report.pdf"}, 2},
		// The files below it can still go: only its own names are held.
		"on the folder": {"done", unix.STATX_ATTR_IMMUTABLE, []string{"done/disk.img", "done/report.pdf"}, 1},
		"another flag":  {"done/report.pdf", unix.STATX_ATTR_NODUMP, nil, 3},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMoveFixture(t)
			fakeChattr(t)[filepath.Join(f.primary, tc.path)] = tc.attr
			v, err := scanPlacement(context.Background(), f.rule, f.deps(nil).probe, map[fileKey]string{})
			if err != nil || !v.Complete || v.EligibleFiles != tc.moved {
				t.Fatalf("preview: %+v %v", v, err)
			}
			rep, err, _ := f.run(nil)
			if err != nil || rep.MovedFiles != tc.moved || rep.PendingFiles != 0 {
				t.Fatalf("%+v %v", rep, err)
			}
			for _, rel := range tc.kept {
				if !hasFinding(v.Skipped, "write_protected", rel) || !hasFinding(rep.Skipped, "write_protected", rel) {
					t.Errorf("%s is not named: preview %+v, move %+v", rel, v.Skipped, rep.Skipped)
				}
				if _, err := os.Lstat(filepath.Join(f.secondary, rel)); err == nil {
					t.Errorf("%s was copied", rel)
				}
			}
			f.settled(t)
		})
	}
}

// A folder with chattr +i on the destination stopped the run at its first
// file, and every later run at the same one.
func TestPlacementMoveSkipsAProtectedDestination(t *testing.T) {
	const photo = "done/2026/photos/a.raw" // the oldest file, so the first to move
	for name, tc := range map[string]struct {
		have, path string // the folders that are there, and the one with the flag
		attr       uint64
		kept       []string
	}{
		"its folder":                  {"done/2026/photos", "done/2026/photos", unix.STATX_ATTR_IMMUTABLE, []string{photo}},
		"the nearest that is there":   {"done/2026", "done/2026", unix.STATX_ATTR_IMMUTABLE, []string{photo}},
		"the branch":                  {"", "", unix.STATX_ATTR_IMMUTABLE, []string{photo, "done/disk.img", "done/report.pdf"}},
		"further up than its folder":  {"done/2026/photos", "done/2026", unix.STATX_ATTR_IMMUTABLE, nil},
		"chattr +a on its folder":     {"done/2026/photos", "done/2026/photos", unix.STATX_ATTR_APPEND, nil},
		"chattr +a, folder not there": {"done/2026", "done/2026", unix.STATX_ATTR_APPEND, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMoveFixture(t)
			mkdirsLike(t, f, tc.have)
			flags := fakeChattr(t)
			flags[filepath.Join(f.secondary, tc.path)] = tc.attr
			for i, moved := range []int{len(f.want) - len(tc.kept), 0} {
				rep, err, _ := f.run(func(p string) {
					if i > 0 && p == "before copy" {
						t.Error("a file that has to stay is copied")
					}
				})
				if err != nil || rep.MovedFiles != moved || rep.PendingFiles != len(tc.kept) {
					t.Fatalf("run %d: %+v %v", i+1, rep, err)
				}
				for _, rel := range tc.kept {
					if !hasFinding(rep.Skipped, "write_protected", rel) {
						t.Errorf("run %d: %s is not named: %+v", i+1, rel, rep.Skipped)
					}
				}
				if got := f.settled(t); len(got) != len(f.want)-len(tc.kept) {
					t.Errorf("run %d: moved %v", i+1, got)
				}
			}
			clear(flags)
			rep, err, _ := f.run(nil)
			if err != nil || rep.MovedFiles != len(tc.kept) || len(f.settled(t)) != len(f.want) {
				t.Fatalf("the flag is off: %+v %v", rep, err)
			}
		})
	}
}

// mkdirsLike makes the folders of rel on the destination as they are on the
// source.
func mkdirsLike(t *testing.T, f *moveFixture, rel string) {
	t.Helper()
	at := ""
	for _, name := range strings.Split(rel, "/") {
		at = filepath.Join(at, name)
		if at == "" {
			return
		}
		p := filepath.Join(f.secondary, at)
		mustOK(t, os.Mkdir(p, 0o750))
		mustOK(t, os.Chmod(p, 0o750))
		if w := f.dirs[at]; w.xattr != "" {
			mustOK(t, unix.Setxattr(p, testXattr, []byte(w.xattr), 0))
		}
	}
}

// The destination folder gets the flag during the copy. The kernel's refusal
// is made up here, as only root can set the flag.
func TestPlacementMoveDestinationProtectedDuringTheCopy(t *testing.T) {
	const rel = "done/2026/photos/a.raw"
	refusal := fmt.Errorf("cannot publish: %w", unix.EPERM)
	for name, tc := range map[string]struct {
		have, path string
		cause      error
		skip       string
	}{
		"before publish":          {"done/2026/photos", "done/2026/photos", refusal, "write_protected"},
		"before its folders":      {"done", "done", refusal, "write_protected"},
		"refused without a flag":  {"done", "", refusal, ""},
		"flag further up":         {"done/2026/photos", "done", refusal, ""},
		"failed in some way else": {"done", "done", unix.EIO, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMoveFixture(t)
			mkdirsLike(t, f, tc.have)
			flags := fakeChattr(t)
			if _, _, crashed := f.run(crashAt("after journal copied", 1)); crashed == nil {
				t.Fatal("the move did not stop")
			}
			j, err := OpenHandoffJournal(f.journal)
			mustOK(t, err)
			recs := j.Unfinished()
			if len(recs) != 1 || recs[0].RelPath != rel || len(privateFiles(t, f.secondary, placementStagingName)) != 1 {
				t.Fatalf("want one staged copy: %+v", recs)
			}
			dst, err := openPlacementSide(f.secondary, "secondary", 1, 0, true)
			mustOK(t, err)
			defer dst.close()
			if tc.path != "" {
				flags[filepath.Join(f.secondary, tc.path)] = unix.STATX_ATTR_IMMUTABLE
			}
			res, err := (&placementMover{journal: j}).abortBeforePublish(recs[0], dst, tc.cause)
			if res.skip != tc.skip || (tc.skip == "") != errors.Is(err, tc.cause) {
				t.Fatalf("%+v %v", res, err)
			}
			if moved := f.settled(t); len(moved) != 0 {
				t.Errorf("moved %v", moved)
			}
		})
	}
}

// The flag is set after the scan, or after the copy.
func TestPlacementMoveLooksForTheFlagAgain(t *testing.T) {
	const rel = "done/report.pdf"
	f := newMoveFixture(t)
	flags := fakeChattr(t)
	deps := f.deps(nil)
	busy := deps.busy
	calls := 0
	deps.busy = func(ctx context.Context) (map[fileKey]string, error) {
		if calls++; calls == 2 { // the first is for the scan
			flags[filepath.Join(f.primary, rel)] = unix.STATX_ATTR_IMMUTABLE
		}
		return busy(ctx)
	}
	rep, err, _ := f.runWith(context.Background(), deps)
	if err != nil || rep.MovedFiles != 2 || !hasFinding(rep.Skipped, "write_protected", rel) {
		t.Fatalf("after the scan: %+v %v", rep, err)
	}

	delete(flags, filepath.Join(f.primary, rel))
	rep, err, _ = f.run(func(p string) {
		if p == "before retire" {
			flags[filepath.Join(f.primary, rel)] = unix.STATX_ATTR_APPEND
		}
	})
	if err == nil || len(rep.Blocked) != 1 || !strings.Contains(rep.Blocked[0], "chattr -i -a") {
		t.Fatalf("after the copy: %+v %v", rep, err)
	}
	checkFile(t, filepath.Join(f.primary, rel), f.want[rel], "original")
	checkFile(t, filepath.Join(f.secondary, rel), f.want[rel], "published")
}

// stuckOriginal is a move of an earlier version that published its copies of
// one file and could not take the original away.
func stuckOriginal(t *testing.T) (*moveFixture, string) {
	t.Helper()
	f := newMoveFixture(t)
	if _, _, crashed := f.run(crashAt("before retire", 1)); crashed == nil {
		t.Fatal("the move did not stop")
	}
	for rel := range userFiles(t, f.secondary) {
		return f, rel
	}
	t.Fatal("nothing was published")
	return nil, ""
}

// touchChangeTime is what chattr -i does to a file.
func touchChangeTime(t *testing.T, p string) {
	t.Helper()
	var before, after unix.Stat_t
	if err := unix.Lstat(p, &before); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		time.Sleep(2 * time.Millisecond)
		if err := os.Chmod(p, os.FileMode(before.Mode&0o777)); err != nil {
			t.Fatal(err)
		}
		if err := unix.Lstat(p, &after); err != nil {
			t.Fatal(err)
		}
		if after.Ctim != before.Ctim {
			return
		}
	}
	t.Fatal("the change time did not move")
}

func TestPlacementMoveFinishesAStuckOriginal(t *testing.T) {
	f, rel := stuckOriginal(t)
	flags := fakeChattr(t)
	orig := filepath.Join(f.primary, rel)
	flags[orig] = unix.STATX_ATTR_IMMUTABLE
	rep, err, _ := f.run(nil)
	if err == nil || rep.MovedFiles != 0 || !strings.Contains(err.Error(), "chattr -i -a") {
		t.Fatalf("still protected: %+v %v", rep, err)
	}
	if lines := placementUnresolvedLines(filepath.Dir(filepath.Dir(f.journal)), "r1"); len(lines) != 1 || !strings.Contains(lines[0], "chattr -i -a") {
		t.Errorf("the storage problems say %q", lines)
	}
	delete(flags, orig)
	touchChangeTime(t, orig)
	rep, err, _ = f.run(nil)
	if err != nil || rep.ReconciledHandoffs != 1 || rep.MovedFiles != 2 {
		t.Fatalf("the protection is off: %+v %v", rep, err)
	}
	if moved := f.settled(t); len(moved) != 3 {
		t.Fatalf("moved %v", moved)
	}
}

// Whatever else changed since the copy is on the original alone, so both stay.
func TestPlacementMoveKeepsAStuckOriginalThatChanged(t *testing.T) {
	for name, change := range map[string]func(orig, pub string) error{
		"mode":  func(orig, _ string) error { return os.Chmod(orig, 0o711) },
		"xattr": func(orig, _ string) error { return unix.Setxattr(orig, testXattr, []byte("new"), 0) },
		"added xattr": func(orig, _ string) error {
			return unix.Setxattr(orig, testXattr+"2", []byte("new"), 0)
		},
		"contents, times put back": func(orig, _ string) error {
			var st unix.Stat_t
			if err := unix.Lstat(orig, &st); err != nil {
				return err
			}
			fh, err := os.OpenFile(orig, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			if _, err = fh.WriteAt([]byte("edited"), 0); err != nil {
				return err
			}
			_ = fh.Close()
			return os.Chtimes(orig, time.Unix(st.Mtim.Unix()), time.Unix(st.Mtim.Unix()))
		},
		"the published copy": func(_, pub string) error { return os.Chmod(pub, 0o711) },
	} {
		t.Run(name, func(t *testing.T) {
			f, rel := stuckOriginal(t)
			orig, pub := filepath.Join(f.primary, rel), filepath.Join(f.secondary, rel)
			touchChangeTime(t, orig)
			if err := change(orig, pub); err != nil {
				if strings.Contains(name, "xattr") {
					t.Skip(err)
				}
				t.Fatal(err)
			}
			rep, err, _ := f.run(nil)
			if err == nil || rep.MovedFiles != 0 || len(rep.Blocked) != 1 {
				t.Fatalf("%+v %v", rep, err)
			}
			for _, p := range []string{orig, pub} {
				if _, err := os.Lstat(p); err != nil {
					t.Errorf("a copy is gone: %v", err)
				}
			}
		})
	}
}
