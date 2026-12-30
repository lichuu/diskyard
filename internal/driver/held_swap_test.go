package driver

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests swap a folder for a link to a victim folder after Diskyard has
// checked it, and want the work to go on in the folder that was checked.

func layFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for p, content := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func treeOf(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		out = append(out, strings.TrimPrefix(p, dir))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// swappingBtrfs installs a btrfs stand-in that, when it is first called as
// moment, moves the folder at swap to swap+".held" and puts a link to victim
// there, and only then does its work. A snapshot carries the share's "who".
// With failIn, receive fails and also leaves the new subvolume in that folder.
func swappingBtrfs(t *testing.T, moment, swap, victim, failIn string) {
	t.Helper()
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
%q*)
  if [ ! -e %q ]; then mv %q %q && ln -s %q %q || exit 9; fi ;;
esac
case "$1 $2" in
"subvolume show") [ -d "$3" ]; exit ;;
"subvolume snapshot") mkdir "$5" && cp "$4/who" "$5/who"; exit ;;
"subvolume delete") [ -d "$3" ] && rm -rf "$3"; exit ;;
"send "*)
  for last; do :; done
  echo "At subvol $last" >&2
  echo "$(basename "$last") $(cat "$last/who")"; exit ;;
"receive "*)
  read -r snap who
  [ -z %q ] || mkdir %q/"$snap"
  mkdir -p "$3/$snap" && echo "$who" > "$3/$snap/who"
  echo "At snapshot $3/$snap" >&2
  [ -z %q ]; exit ;;
esac
exit 1
`, moment, swap+".held", swap, swap+".held", victim, swap, failIn, failIn, failIn)
	if err := os.WriteFile(filepath.Join(bin, "btrfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := toolDirs
	toolDirs = []string{bin}
	t.Cleanup(func() { toolDirs = saved })
	standInDestroy(t)
}

// swapCases are the folders on the way to a share's snapshots that somebody
// may swap: base/team/share/.snapshots.
var swapCases = []struct{ name, swap, below string }{
	{"snapshot folder", "team/share/.snapshots", ""},
	{"share folder", "team/share", ".snapshots"},
	{"folder above", "team", "share/.snapshots"},
}

// swapSetup makes the share, and a victim that looks the same from the
// swapped folder down. It returns the share's path, the swapped one, the
// victim's and where the share's snapshots are after the swap.
func swapSetup(t *testing.T, swap, below string) (share, swapped, victim, after string) {
	t.Helper()
	base := t.TempDir()
	share, swapped, victim = filepath.Join(base, "team/share"), filepath.Join(base, swap), filepath.Join(base, "victim")
	victimSnaps := filepath.Join(victim, below)
	layFiles(t, map[string]string{
		filepath.Join(share, "who"):                     "mine",
		filepath.Join(share, ".snapshots/s1/who"):       "mine",
		filepath.Join(victimSnaps, "s1/who"):            "victim",
		filepath.Join(filepath.Dir(victimSnaps), "who"): "victim",
	})
	return share, swapped, victim, filepath.Join(swapped+".held", below)
}

func TestCreateSnapshotKeepsToTheCheckedFolder(t *testing.T) {
	for _, tc := range swapCases {
		t.Run(tc.name, func(t *testing.T) {
			share, swapped, victim, after := swapSetup(t, tc.swap, tc.below)
			swappingBtrfs(t, "subvolume snapshot", swapped, victim, "")
			before := treeOf(t, victim)
			if _, err := NewLinux().CreateSnapshot(context.Background(), "share", share, "s2"); err != nil {
				t.Fatal(err)
			}
			if now := treeOf(t, victim); !slices.Equal(before, now) {
				t.Errorf("the snapshot was made elsewhere:\n before %q\n now    %q", before, now)
			}
			if who, err := os.ReadFile(filepath.Join(after, "s2/who")); string(who) != "mine" {
				t.Errorf("snapshot of %q, %v", who, err)
			}
		})
	}
}

func TestDeleteSnapshotKeepsToTheCheckedFolder(t *testing.T) {
	for _, tc := range swapCases {
		t.Run(tc.name, func(t *testing.T) {
			share, swapped, victim, after := swapSetup(t, tc.swap, tc.below)
			swappingBtrfs(t, "subvolume delete", swapped, victim, "")
			before := treeOf(t, victim)
			if err := NewLinux().DeleteSnapshot(context.Background(), "share", share, "s1"); err != nil {
				t.Fatal(err)
			}
			if now := treeOf(t, victim); !slices.Equal(before, now) {
				t.Errorf("a snapshot was deleted elsewhere:\n before %q\n now    %q", before, now)
			}
			if _, err := os.Stat(filepath.Join(after, "s1")); !os.IsNotExist(err) {
				t.Errorf("the snapshot is still there: %v", err)
			}
		})
	}
}

func TestBtrfsReplicationKeepsToTheCheckedShare(t *testing.T) {
	for _, moment := range []string{"subvolume snapshot", "send "} {
		for _, tc := range swapCases {
			t.Run(moment+", "+tc.name, func(t *testing.T) {
				share, swapped, victim, after := swapSetup(t, tc.swap, tc.below)
				old := "repl-job-20200101-000000"
				victimSnaps := filepath.Join(victim, tc.below)
				layFiles(t, map[string]string{
					filepath.Join(share, ".snapshots", old, "who"): "mine",
					filepath.Join(victimSnaps, old, "who"):         "victim",
				})
				swappingBtrfs(t, moment, swapped, victim, "")
				before := treeOf(t, victim)
				target := filepath.Join(t.TempDir(), "copy")
				var log bytes.Buffer
				if _, err := NewLinux().RunReplication(context.Background(), "job", share, target, "", 0, &log); err != nil {
					t.Errorf("%v\n%s", err, log.String())
				}
				if now := treeOf(t, victim); !slices.Equal(before, now) {
					t.Errorf("replication worked elsewhere:\n before %q\n now    %q", before, now)
				}
				if left, _ := filepath.Glob(filepath.Join(after, "repl-job-*")); len(left) != 1 || filepath.Base(left[0]) == old {
					t.Errorf("want only the new snapshot on the share, got %q", left)
				}
				sent, _ := filepath.Glob(filepath.Join(target, "repl-job-*/who"))
				if len(sent) != 1 {
					t.Fatalf("on the copy: %q", sent)
				}
				if who, _ := os.ReadFile(sent[0]); string(who) != "mine\n" {
					t.Errorf("sent %q", who)
				}
				if s := log.String(); strings.Contains(s, "/proc/") || !strings.Contains(s, "At subvol "+share+"/.snapshots/repl-job-") {
					t.Errorf("log:\n%s", s)
				}
			})
		}
	}
}

// The target is swapped as receive starts. After a good run the old copies
// are pruned, after a failed one the partly received copy is removed: both in
// the folder that was checked.
func TestBtrfsReplicationKeepsToTheCheckedTarget(t *testing.T) {
	for _, tc := range []struct{ name, swap, below string }{
		{"target folder", "backup/copy", ""},
		{"folder above", "backup", "copy"},
	} {
		for _, code := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s, receive exits %d", tc.name, code), func(t *testing.T) {
				base := t.TempDir()
				share, target := filepath.Join(base, "share"), filepath.Join(base, "backup/copy")
				swapped, victim := filepath.Join(base, tc.swap), filepath.Join(base, "victim")
				victimCopy := filepath.Join(victim, tc.below)
				old := "repl-job-20200101-000000"
				layFiles(t, map[string]string{
					filepath.Join(share, "who"):           "mine",
					filepath.Join(target, old, "who"):     "mine",
					filepath.Join(victimCopy, old, "who"): "victim",
				})
				failIn := ""
				if code != 0 {
					failIn = victimCopy
				}
				swappingBtrfs(t, "receive ", swapped, victim, failIn)
				var log bytes.Buffer
				_, err := NewLinux().RunReplication(context.Background(), "job", share, target, "", 1, &log)
				if (err != nil) != (code != 0) {
					t.Errorf("%v\n%s", err, log.String())
				}
				if err != nil && strings.Contains(err.Error(), "/proc/") || strings.Contains(log.String(), "/proc/") {
					t.Errorf("error %v, log:\n%s", err, log.String())
				}
				names := func(dir string) (out []string) {
					entries, _ := os.ReadDir(dir)
					for _, e := range entries {
						out = append(out, e.Name())
					}
					return out
				}
				theirs, ours := names(victimCopy), names(filepath.Join(swapped+".held", tc.below))
				// On failure the stand-in left the victim a subvolume of the
				// new name, which must stay too.
				if len(theirs) != 1+code || theirs[0] != old {
					t.Errorf("the victim holds %q", theirs)
				}
				if len(ours) != 1 || (ours[0] == old) != (code != 0) {
					t.Errorf("the target holds %q", ours)
				}
			})
		}
	}
}

// swapDuring runs swap once a goroutine is inside the driver function fn, and
// reports whether it still was when swap had finished.
func swapDuring(fn string, swap func()) (inTime func() bool) {
	inside := func() bool {
		buf := make([]byte, 1<<20)
		return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "driver."+fn+"(")
	}
	var ok atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Microsecond) {
			if inside() {
				swap()
				ok.Store(inside())
				return
			}
		}
	}()
	return func() bool { <-done; return ok.Load() }
}

// slowRoots makes the check of a resolved path against the share roots take
// long enough to swap the folder during it.
func slowRoots(root string) []string {
	roots := make([]string, 0, 100001)
	for i := range 100000 {
		roots = append(roots, fmt.Sprintf("%s/none/%d", root, i))
	}
	return append(roots, root)
}

func swapForLink(t *testing.T, dir, victim string) {
	if err := os.Rename(dir, dir+".held"); err != nil {
		t.Error(err)
	}
	if err := os.Symlink(victim, dir); err != nil {
		t.Error(err)
	}
}

func TestListSnapshotFilesOpensTheCheckedShare(t *testing.T) {
	base := t.TempDir()
	share, victim := filepath.Join(base, "srv/share"), filepath.Join(base, "victim")
	layFiles(t, map[string]string{
		filepath.Join(share, ".snapshots/s1/mine"):    "mine",
		filepath.Join(victim, ".snapshots/s1/secret"): "secret",
	})
	inTime := swapDuring("insideRealRoots", func() { swapForLink(t, share, victim) })
	files, err := NewLinux().ListSnapshotFiles(context.Background(), slowRoots(filepath.Join(base, "srv")), share, "s1", "")
	if !inTime() {
		t.Fatal("the folder was not swapped in time")
	}
	if err == nil {
		t.Fatalf("listed a folder outside the share roots: %+v", files)
	}
}

func TestRestoreSnapshotFileWritesToTheCheckedFolder(t *testing.T) {
	base := t.TempDir()
	share, dest, victim := filepath.Join(base, "srv/share"), filepath.Join(base, "srv/dest"), filepath.Join(base, "victim")
	layFiles(t, map[string]string{
		filepath.Join(share, ".snapshots/s1/a.txt"): "a",
		filepath.Join(dest, "mine"):                 "mine",
		filepath.Join(victim, "theirs"):             "theirs",
	})
	before := treeOf(t, victim)
	inTime := swapDuring("insideRealRoots", func() { swapForLink(t, dest, victim) })
	got, err := NewLinux().RestoreSnapshotFile(context.Background(), slowRoots(filepath.Join(base, "srv")), share, "s1", "a.txt", dest)
	if !inTime() {
		t.Fatal("the folder was not swapped in time")
	}
	if err == nil {
		t.Errorf("restored to %s through a link", got)
	}
	if now := treeOf(t, victim); !slices.Equal(before, now) {
		t.Errorf("restored outside the share roots:\n before %q\n now    %q", before, now)
	}
}

// A restore that fails removes what it made, not what a link that has taken
// the destination's place leads to.
func TestFailedRestoreCleansUpInTheCheckedFolder(t *testing.T) {
	base := t.TempDir()
	share, dest, victim := filepath.Join(base, "srv/share"), filepath.Join(base, "srv/dest"), filepath.Join(base, "victim")
	docs := filepath.Join(share, ".snapshots/s1/docs")
	files := map[string]string{filepath.Join(dest, "mine"): "mine", filepath.Join(docs, "z-last"): "z"}
	for i := range 5000 {
		files[filepath.Join(docs, fmt.Sprintf("a%04d", i))] = "a"
	}
	layFiles(t, files)
	var theirs string
	swapped := swapDuring("copyFileBetweenRoots", func() {
		made, _ := filepath.Glob(filepath.Join(dest, "diskyard-snap-restore-*"))
		if len(made) != 1 {
			t.Errorf("restore folders: %q", made)
			return
		}
		theirs = filepath.Join(victim, filepath.Base(made[0]), "theirs")
		layFiles(t, map[string]string{theirs: "theirs"})
		swapForLink(t, dest, victim)
		// The copy fails when it comes to this one.
		if err := os.Remove(filepath.Join(docs, "z-last")); err != nil {
			t.Error(err)
		}
	})
	_, err := NewLinux().RestoreSnapshotFile(context.Background(), []string{filepath.Join(base, "srv")}, share, "s1", "docs", dest)
	swapped()
	// z-last went after the swap, so a restore that missed it was still busy.
	if err == nil || !strings.Contains(err.Error(), "z-last") {
		t.Fatalf("the folder was not swapped in time (restore: %v)", err)
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Errorf("the clean-up removed files elsewhere: %v", err)
	}
	if left := treeOf(t, dest+".held"); len(left) != 2 {
		t.Errorf("the failed restore left %d entries behind", len(left))
	}
}
