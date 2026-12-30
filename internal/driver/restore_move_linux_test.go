package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// withoutExclusiveRename has the kernel answer as for mergerfs and NFS.
func withoutExclusiveRename(t *testing.T) {
	t.Helper()
	saved := restoreMove
	restoreMove.rename = func(int, string, int, string, uint) error { return unix.EINVAL }
	t.Cleanup(func() { restoreMove = saved })
}

func eachRestoreMove(t *testing.T, test func(t *testing.T)) {
	t.Run("exclusive rename", test)
	t.Run("no exclusive rename", func(t *testing.T) {
		withoutExclusiveRename(t)
		test(t)
	})
}

// putItem makes path a file, a folder with a file or a link that holds text.
func putItem(t *testing.T, kind, path, text string) {
	t.Helper()
	switch kind {
	case "file":
		put(t, path, text)
	case "folder":
		put(t, path+"/in.txt", text)
	case "link":
		put(t, filepath.Dir(path)+"/"+text, "")
		if err := os.Symlink(text, path); err != nil {
			t.Fatal(err)
		}
	}
}

func itemText(t *testing.T, kind, path string) string {
	t.Helper()
	switch kind {
	case "folder":
		return readText(t, path+"/in.txt")
	case "link":
		to, err := os.Readlink(path)
		if err != nil {
			t.Fatal(err)
		}
		return to
	}
	return readText(t, path)
}

func TestRestoreInPlaceOfEachKind(t *testing.T) {
	eachRestoreMove(t, func(t *testing.T) {
		for _, kind := range []string{"file", "folder", "link"} {
			for _, when := range []string{"replaces", "is gone", "saved meanwhile"} {
				t.Run(kind+" "+when, func(t *testing.T) {
					repo, live := fakeResticRepo(t), t.TempDir()
					item := live + "/item"
					putItem(t, kind, repo+item, "backup")
					if when != "is gone" {
						putItem(t, kind, item, "current")
					}
					log := restoreLogFunc(func(line string) {
						if when == "saved meanwhile" && strings.Contains(line, "Moved the current") {
							putItem(t, kind, item, "newer")
						}
					})
					_, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
						Repo: repo, SnapshotID: "a1b2c3d4", Path: item, TargetDir: live, InPlace: true,
					}, testCreds, log)
					want := "backup"
					if when == "saved meanwhile" {
						want = "newer"
						if !errors.Is(err, os.ErrExist) {
							t.Errorf("error %v", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
					if got := itemText(t, kind, item); got != want {
						t.Errorf("the item is %q, want %q", got, want)
					}
					kept, _ := filepath.Glob(item + ".before-restore-*")
					if when == "is gone" {
						if len(kept) != 0 {
							t.Errorf("kept %q", kept)
						}
					} else if len(kept) != 1 || itemText(t, kind, kept[0]) != "current" {
						t.Errorf("kept %q", kept)
					}
					if left, _ := filepath.Glob(live + "/.diskyard-restore-*"); len(left) != 0 {
						t.Errorf("left %q", left)
					}
				})
			}
		}
	})
}

func TestKeepBeforeRestore(t *testing.T) {
	keep := func(t *testing.T, dir string) (string, error) {
		t.Helper()
		dest, err := holdDir(dir, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer dest.Close()
		return keepBeforeRestore(dest, "item", "now")
	}
	eachRestoreMove(t, func(t *testing.T) {
		for _, kind := range []string{"file", "folder", "link"} {
			dir := t.TempDir()
			put(t, dir+"/item.before-restore-now", "earlier")
			putItem(t, kind, dir+"/item", "current")
			kept, err := keep(t, dir)
			if err != nil || kept != dir+"/item.before-restore-now-2" || itemText(t, kind, kept) != "current" {
				t.Errorf("%s: kept %q: %v", kind, kept, err)
			}
			if got := readText(t, dir+"/item.before-restore-now"); got != "earlier" {
				t.Errorf("%s: the earlier one is %q", kind, got)
			}
		}
		if kept, err := keep(t, t.TempDir()); kept != "" || err != nil {
			t.Errorf("nothing there: %q %v", kept, err)
		}
	})

	// A client replaces or removes the item just before it moves.
	withoutExclusiveRename(t)
	for _, tc := range []struct {
		name, before, after string
		fails               bool
	}{
		{"a new version", "file", "file", false},
		{"a folder now", "file", "folder", true},
		{"a file now", "folder", "file", true},
		{"a file removed", "file", "", false},
		{"a folder removed", "folder", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			item := dir + "/item"
			putItem(t, tc.before, item, "current")
			holdHook(t, func(path string) {
				if path != item {
					return
				}
				if err := os.RemoveAll(item); err != nil {
					t.Fatal(err)
				}
				putItem(t, tc.after, item, "newer")
			})
			kept, err := keep(t, dir)
			at := item
			switch {
			case (err != nil) != tc.fails:
				t.Fatalf("kept %q: %v", kept, err)
			case tc.after == "":
				if left := entries(t, dir); kept != "" || len(left) != 0 {
					t.Errorf("kept %q, left %q", kept, left)
				}
				return
			case !tc.fails:
				at = kept
			}
			if got := itemText(t, tc.after, at); got != "newer" {
				t.Errorf("%s is %q", at, got)
			}
			if left := entries(t, dir); !slices.Equal(left, []string{filepath.Base(at)}) {
				t.Errorf("left %q", left)
			}
		})
	}
}

func TestRestoreInPlaceFailsBeforeItStartsWhereNothingCanBePutInPlace(t *testing.T) {
	withoutExclusiveRename(t)
	restoreMove.link = func(int, string, int, string, int) error { return unix.EPERM }
	repo, live := fakeResticRepo(t), t.TempDir()
	put(t, repo+live+"/doc.txt", "backup")
	put(t, live+"/doc.txt", "current")
	before := contentOf(t, live)
	var log strings.Builder
	_, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
		Repo: repo, SnapshotID: "a1b2c3d4", Path: live + "/doc.txt", TargetDir: live, InPlace: true,
	}, testCreds, &log)
	if !errors.Is(err, unix.EPERM) || !strings.Contains(err.Error(), "nothing was restored") || strings.Contains(log.String(), "Restoring") {
		t.Errorf("%v\n%s", err, log.String())
	}
	wantUntouched(t, live, before)
}

// The engine restores into the work folder, which has to be empty.
func TestExclusiveMoveCheckLeavesNothing(t *testing.T) {
	eachRestoreMove(t, func(t *testing.T) {
		dir := t.TempDir()
		work, err := holdDir(dir, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer work.Close()
		if err := checkExclusiveMove(work); err != nil || len(entries(t, dir)) != 0 {
			t.Errorf("%v, left %q", err, entries(t, dir))
		}
	})
}
