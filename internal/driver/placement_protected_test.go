//go:build linux

package driver

import (
	"context"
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
