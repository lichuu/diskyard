//go:build realtools

package driver

// Restores by the real programs into folders held open, as they are and
// swapped for a link while the program starts:
// test/restore_held_realtools.sh runs it as root and names the programs in
// DISKYARD_RESTORE_ENGINES.

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// ownedTree is every item from dir down with what a restore brings back.
func ownedTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, what := fi.Sys().(*syscall.Stat_t), ""
		switch {
		case fi.Mode().IsRegular():
			what = readText(t, p)
		case fi.Mode()&os.ModeSymlink != 0:
			what, _ = os.Readlink(p)
		}
		for _, attr := range []string{xattrACLAccess, xattrACLDefault, "user.note"} {
			buf := make([]byte, 1024)
			if n, err := unix.Lgetxattr(p, attr, buf); err == nil {
				what += fmt.Sprintf(" %s=%x", attr, buf[:n])
			}
		}
		out[strings.TrimPrefix(p, dir)] = fmt.Sprintf("%v %d:%d %d.%d %s", fi.Mode(), st.Uid, st.Gid, st.Mtim.Sec, st.Mtim.Nsec, what)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRealRestoreIntoHeldFolders(t *testing.T) {
	engines := strings.Fields(os.Getenv("DISKYARD_RESTORE_ENGINES"))
	if len(engines) == 0 {
		t.Fatal("DISKYARD_RESTORE_ENGINES is not set")
	}
	if os.Geteuid() != 0 {
		t.Fatal("run it as root")
	}
	for _, engine := range engines {
		bin := findTool(engine)
		if bin == "" {
			t.Fatalf("%s is not installed", engine)
		}
		version, _ := exec.Command(bin, "version").CombinedOutput()
		if engine == "rustic" {
			version, _ = exec.Command(bin, "--version").CombinedOutput()
		}
		t.Logf("%s", strings.TrimSpace(string(version)))
		for _, item := range []string{"cron.d", "cron.d/job", "cron.d/sub"} {
			for _, how := range []string{"in place", "beside", "whole"} {
				if how == "whole" && item != "cron.d" {
					continue
				}
				for _, swap := range []string{"", "a", "team"} {
					t.Run(fmt.Sprintf("%s, %s, %s, swap %q", engine, item, how, swap), func(t *testing.T) {
						realHeldRestore(t, engine, bin, item, how, swap)
					})
				}
			}
		}
	}
}

func realHeldRestore(t *testing.T, engine, bin, item, how, swap string) {
	ctx, h := context.Background(), NewLinux()
	base := t.TempDir()
	top := filepath.Join(base, "team/a")
	orig := filepath.Join(top, "cron.d")
	layFiles(t, map[string]string{filepath.Join(orig, "job"): "backup", filepath.Join(orig, "sub/deep"): "deep"})
	mustOK(t, os.Symlink("sub/deep", filepath.Join(orig, "link")))
	when := time.Date(2020, 1, 2, 3, 4, 5, 678000000, time.UTC)
	for _, p := range []string{"sub/deep", "sub", "job", ""} {
		p = filepath.Join(orig, p)
		fi, err := os.Stat(p)
		mustOK(t, err)
		mode := os.FileMode(0o640)
		if fi.IsDir() {
			mode = 0o750 | os.ModeSetgid
		}
		mustOK(t, os.Chown(p, 1234, 2345))
		mustOK(t, os.Chmod(p, mode))
		if p == orig {
			// sub has none, and must not get this one's or the destination's.
			mustOK(t, unix.Setxattr(p, xattrACLAccess, namedUserACL(t, 1002, 7, 5), 0))
			mustOK(t, unix.Setxattr(p, xattrACLDefault, namedUserACL(t, 1002, 5, 5), 0))
			mustOK(t, unix.Setxattr(p, "user.note", []byte("kept"), 0))
		}
		mustOK(t, os.Chtimes(p, when, when))
	}

	bins, repo := t.TempDir(), filepath.Join(t.TempDir(), "repo")
	saved := toolDirs
	toolDirs = []string{bins}
	t.Cleanup(func() { toolDirs = saved })
	mustOK(t, os.Symlink(bin, filepath.Join(bins, engine)))
	init := exec.Command(bin, "init")
	init.Env = []string{"HOME=" + t.TempDir(), "RESTIC_PASSWORD=pw", "RESTIC_REPOSITORY=" + repo, "RUSTIC_PASSWORD=pw", "RUSTIC_REPOSITORY=" + repo}
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	// The folder above cron.d, so that the snapshot has cron.d's own owner.
	var log strings.Builder
	if _, err := h.RunBackup(ctx, domain.BackupRequest{Repo: repo, Creds: testCreds, Engine: engine, Paths: []string{top}, SkipPrune: true}, &log); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	snaps, err := h.ListBackupSnapshots(ctx, repo, testCreds, engine)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("%+v %v", snaps, err)
	}

	want := ownedTree(t, filepath.Join(top, item))
	if len(want[""]) < 40 && item == "cron.d" {
		t.Fatalf("the ACL is not in %q", want[""])
	}
	mustOK(t, unix.Setxattr(top, xattrACLDefault, namedUserACL(t, 4321, 7, 7), 0))
	live := filepath.Join(top, item)
	if item != "cron.d/sub" {
		live = filepath.Join(orig, "job")
	} else {
		live = filepath.Join(live, "deep")
	}
	mustOK(t, os.WriteFile(live, []byte("changed since"), 0o640))

	s := &restoreSwap{dest: filepath.Dir(filepath.Join(top, item)), victim: filepath.Join(base, "victim")}
	s.after = s.dest
	if swap != "" {
		s.swapped = filepath.Join(base, "team")
		if swap == "a" {
			s.swapped = top
		}
		below := strings.TrimPrefix(s.dest, s.swapped)
		s.after, s.theirs = s.swapped+".held"+below, s.victim+below
		layFiles(t, map[string]string{filepath.Join(s.theirs, "theirs"): "victim"})
		s.atRestore(t, engine, false)
	}
	req := domain.BackupRestoreRequest{Repo: repo, SnapshotID: snaps[0].ID, Path: filepath.Join(top, item), TargetDir: s.dest, Engine: engine, InPlace: how == "in place"}
	if how == "whole" {
		req.Path = ""
	}
	log.Reset()
	sum, err := h.RestoreBackup(ctx, req, testCreds, &log)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	t.Logf("%s\n%s", sum, log.String())
	wantUserPaths(t, sum, log.String())
	if swap != "" {
		wantUntouched(t, s.victim, contentOf(t, s.victim+".before"))
	}

	name := filepath.Base(item)
	got := filepath.Join(s.after, name)
	if how != "in place" {
		made, _ := filepath.Glob(filepath.Join(s.after, "diskyard-restore-*"))
		if len(made) != 1 {
			t.Fatalf("restore folders %q", made)
		}
		got = filepath.Join(made[0], name)
		if how == "whole" {
			got = filepath.Join(made[0], top, item)
		}
	}
	if have := ownedTree(t, got); !maps.Equal(want, have) {
		t.Errorf("restored:\n %q\nwant:\n %q", have, want)
	}
	if hidden, _ := filepath.Glob(filepath.Join(s.after, ".diskyard-restore-*")); len(hidden) != 0 {
		t.Errorf("left behind %q", hidden)
	}
}
