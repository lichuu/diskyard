package driver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// As in held_swap_test.go, a folder is swapped for a link to a victim folder
// once Diskyard has checked it, here while a backup is restored.

// contentOf is every item below dir with its mode and content.
func contentOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		content := ""
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			content = string(b)
		}
		out[strings.TrimPrefix(p, dir)] = fmt.Sprintf("%v %s", fi.Mode(), content)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantUntouched(t *testing.T, dir string, before map[string]string) {
	t.Helper()
	if now := contentOf(t, dir); !maps.Equal(before, now) {
		t.Errorf("the other folder changed:\n before %q\n now    %q", before, now)
	}
}

func holdHook(t *testing.T, hook func(path string)) {
	t.Helper()
	saved := beforeHold
	beforeHold = hook
	t.Cleanup(func() { beforeHold = saved })
}

// swapRustic answers as Rustic does, from the folder $REPO that holds the
// items of a snapshot under their full paths.
const swapRustic = `shift 4
for last; do item=$arg; arg=$last; done
case "$1" in
ls)
  dir=${last#*:} sep=
  printf '['
  for f in "$REPO$dir"/*; do
    type=file time=',"mtime":"2026-01-02T03:04:05Z"'
    if [ -d "$f" ]; then type=dir; fi
    if [ -e "$f/.unrecorded" ]; then time=; fi
    printf '%s{"path":"%s","type":"%s","mode":%d%s}' "$sep" "$(basename "$f")" $type $((0x80000000 + 0755)) "$time"
    sep=,
  done
  echo ']' ;;
restore)
  echo "[INFO] restoring to $last" >&2
  case $item in *:*) item=${item#*:} ;; *) item= ;; esac
  cp -a "$REPO$item/." "$last/" ;;
*) exit 2 ;;
esac
`

// restoreSwap is a share folder base/team/a that holds cron.d, a victim that
// looks the same from the swapped folder down, and a backup of cron.d.
type restoreSwap struct {
	dest, swapped, victim string
	after                 string // where dest is after the swap
	theirs                string // what the victim has in dest's place
	req                   domain.BackupRestoreRequest
}

func newRestoreSwap(t *testing.T, engine, swap, below string) *restoreSwap {
	t.Helper()
	base := t.TempDir()
	s := &restoreSwap{dest: filepath.Join(base, "team/a"), swapped: filepath.Join(base, swap), victim: filepath.Join(base, "victim")}
	s.after, s.theirs = filepath.Join(s.swapped+".held", below), filepath.Join(s.victim, below)
	repo := fakeResticRepo(t)
	if engine == "rustic" {
		body := strings.ReplaceAll(swapRustic, "$REPO", repo)
		if err := os.WriteFile(filepath.Join(toolDirs[0], "rustic"), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	item := filepath.Join(s.dest, "cron.d")
	layFiles(t, map[string]string{
		filepath.Join(item, "job"):               "live",
		filepath.Join(s.theirs, "cron.d/job"):    "victim",
		filepath.Join(repo, item, "job"):         "backup",
		filepath.Join(repo, item, ".unrecorded"): "",
	})
	for dir, mode := range map[string]os.FileMode{item: 0o710, filepath.Join(s.theirs, "cron.d"): 0o777} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	s.req = domain.BackupRestoreRequest{Repo: repo, SnapshotID: "a1b2c3d4", Path: item, TargetDir: s.dest, Engine: engine}
	return s
}

// swap gives the victim a folder with the name of the unfinished restore, so
// that work by path would find all it needs there, and swaps.
func (s *restoreSwap) swap(t *testing.T) (before map[string]string) {
	t.Helper()
	for _, name := range entries(t, s.dest) {
		if strings.Contains(name, "diskyard-restore-") {
			layFiles(t, map[string]string{filepath.Join(s.theirs, name, s.dest, "cron.d/job"): "victim"})
		}
	}
	before = contentOf(t, s.victim)
	swapForLink(t, s.swapped, s.victim)
	return before
}

// atRestore has the engine stop as its restore starts until the folder is
// swapped, and fail in the end when fail is set.
func (s *restoreSwap) atRestore(t *testing.T, engine string, fail bool) {
	t.Helper()
	if engine == "" {
		engine = "restic"
	}
	tool := filepath.Join(toolDirs[0], engine)
	if err := os.Rename(tool, tool+".real"); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
*" restore "*)
  for w in %[1]q/*diskyard-restore-* %[1]q/.diskyard-restore-*; do
    if [ -d "$w" ]; then d=%[2]q/$(basename "$w")%[1]q/cron.d; mkdir -p "$d"; echo victim > "$d/job"; fi
  done
  cp -a %[3]q %[3]q.before
  mv %[4]q %[4]q.held && ln -s %[3]q %[4]q || exit 9
  "$0.real" "$@" || exit
  if %[5]t; then echo "cannot write below $4 or $9" >&2; exit 1; fi
  exit 0 ;;
esac
exec "$0.real" "$@"
`, s.dest, s.theirs, s.victim, s.swapped, fail)
	if err := os.WriteFile(tool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func (s *restoreSwap) wantInPlace(t *testing.T) {
	t.Helper()
	if got := readText(t, filepath.Join(s.after, "cron.d/job")); got != "backup" {
		t.Errorf("restored %q", got)
	}
	if fi, err := os.Stat(filepath.Join(s.after, "cron.d")); err != nil || fi.Mode().Perm() != 0o710 {
		t.Errorf("the restored folder: %v, %v; want the mode of the current one", fi.Mode(), err)
	}
	kept, _ := filepath.Glob(filepath.Join(s.after, "cron.d.before-restore-*/job"))
	if len(kept) != 1 || readText(t, kept[0]) != "live" {
		t.Errorf("kept %q", kept)
	}
	if left := entries(t, s.after); len(left) != 2 {
		t.Errorf("the folder holds %q", left)
	}
}

func eachRestoreSwap(t *testing.T, test func(t *testing.T, engine string, s *restoreSwap)) {
	for _, engine := range []string{"", "rustic"} {
		for _, tc := range []struct{ name, swap, below string }{
			{"destination", "team/a", ""},
			{"folder above", "team", "a"},
		} {
			t.Run(fmt.Sprintf("%s, %s", domain.BackupEngineName(engine), tc.name), func(t *testing.T) {
				test(t, engine, newRestoreSwap(t, engine, tc.swap, tc.below))
			})
		}
	}
}

func wantUserPaths(t *testing.T, texts ...string) {
	t.Helper()
	for _, s := range texts {
		if strings.Contains(s, "/proc/") {
			t.Errorf("a path nobody knows: %s", s)
		}
	}
}

func TestRestoreInPlaceKeepsToTheCheckedFolder(t *testing.T) {
	eachRestoreMove(t, restoreInPlaceKeepsToTheCheckedFolder)
}

func restoreInPlaceKeepsToTheCheckedFolder(t *testing.T) {
	eachRestoreSwap(t, func(t *testing.T, engine string, s *restoreSwap) {
		s.atRestore(t, engine, false)
		s.req.InPlace = true
		var log strings.Builder
		sum, err := NewLinux().RestoreBackup(context.Background(), s.req, testCreds, &log)
		if err != nil {
			t.Errorf("%v\n%s", err, log.String())
		}
		wantUserPaths(t, sum, log.String())
		wantUntouched(t, s.victim, contentOf(t, s.victim+".before"))
		s.wantInPlace(t)
		if !strings.Contains(sum, "kept as "+s.dest+"/cron.d.before-restore-") {
			t.Errorf("summary %q", sum)
		}
	})
}

func TestRestoreBesideKeepsToTheCheckedFolder(t *testing.T) {
	for _, whole := range []bool{false, true} {
		t.Run(fmt.Sprintf("whole snapshot %v", whole), func(t *testing.T) {
			eachRestoreSwap(t, func(t *testing.T, engine string, s *restoreSwap) {
				s.atRestore(t, engine, false)
				at := "cron.d"
				if whole {
					at, s.req.Path = s.req.Path, ""
				}
				var log strings.Builder
				sum, err := NewLinux().RestoreBackup(context.Background(), s.req, testCreds, &log)
				if err != nil {
					t.Errorf("%v\n%s", err, log.String())
				}
				wantUserPaths(t, sum, log.String())
				wantUntouched(t, s.victim, contentOf(t, s.victim+".before"))
				made, _ := filepath.Glob(filepath.Join(s.after, "diskyard-restore-*"))
				if len(made) != 1 {
					t.Fatalf("restore folders %q", made)
				}
				if got := readText(t, filepath.Join(made[0], at, "job")); got != "backup" {
					t.Errorf("restored %q", got)
				}
				if !strings.Contains(sum, filepath.Join(s.dest, filepath.Base(made[0]))) {
					t.Errorf("summary %q", sum)
				}
				if engine == "rustic" && !strings.Contains(log.String(), "restoring to "+filepath.Join(s.dest, filepath.Base(made[0]))) {
					t.Errorf("log:\n%s", log.String())
				}
			})
		})
	}
}

func TestFailedBackupRestoreCleansUpInTheCheckedFolder(t *testing.T) {
	eachRestoreSwap(t, func(t *testing.T, engine string, s *restoreSwap) {
		s.atRestore(t, engine, true)
		s.req.InPlace = true
		var log strings.Builder
		_, err := NewLinux().RestoreBackup(context.Background(), s.req, testCreds, &log)
		if err == nil || !strings.Contains(err.Error(), "cannot write below") {
			t.Fatalf("%v\n%s", err, log.String())
		}
		wantUserPaths(t, err.Error(), log.String())
		wantUntouched(t, s.victim, contentOf(t, s.victim+".before"))
		if left := entries(t, s.after); !slices.Equal(left, []string{"cron.d"}) {
			t.Errorf("the failed restore left %q", left)
		}
		if got := readText(t, filepath.Join(s.after, "cron.d/job")); got != "live" {
			t.Errorf("the folder now holds %q", got)
		}
	})
}

// The folder is swapped between the two renames; the second one succeeds, or
// fails and the first is undone.
func TestRestoreRenamesInTheCheckedFolder(t *testing.T) {
	eachRestoreMove(t, restoreRenamesInTheCheckedFolder)
}

func restoreRenamesInTheCheckedFolder(t *testing.T) {
	for _, undo := range []bool{false, true} {
		t.Run(fmt.Sprintf("undone %v", undo), func(t *testing.T) {
			eachRestoreSwap(t, func(t *testing.T, _ string, s *restoreSwap) {
				s.req.InPlace = true
				var before map[string]string
				var log strings.Builder
				_, err := NewLinux().RestoreBackup(context.Background(), s.req, testCreds, restoreLogFunc(func(line string) {
					log.WriteString(line)
					if !strings.Contains(line, "Moved the current") {
						return
					}
					if undo {
						items, _ := filepath.Glob(filepath.Join(s.dest, ".diskyard-restore-*", s.req.Path))
						if len(items) != 1 {
							t.Fatalf("restored items %q", items)
						}
						if err := os.RemoveAll(items[0]); err != nil {
							t.Fatal(err)
						}
					}
					before = s.swap(t)
				}))
				if (err != nil) != undo {
					t.Errorf("%v\n%s", err, log.String())
				}
				wantUserPaths(t, log.String(), fmt.Sprint(err))
				wantUntouched(t, s.victim, before)
				if !undo {
					s.wantInPlace(t)
				} else if got := readText(t, filepath.Join(s.after, "cron.d/job")); got != "live" || len(entries(t, s.after)) != 1 {
					t.Errorf("after undoing: %q in %q", got, entries(t, s.after))
				}
			})
		})
	}
}

func TestRestoreRefusesADestinationSwappedBeforeItIsOpened(t *testing.T) {
	eachRestoreSwap(t, func(t *testing.T, _ string, s *restoreSwap) {
		var before map[string]string
		holdHook(t, func(path string) {
			if path == s.dest {
				before = s.swap(t)
			}
		})
		if sum, err := NewLinux().RestoreBackup(context.Background(), s.req, testCreds, nil); err == nil {
			t.Errorf("restored: %s", sum)
		} else {
			wantUserPaths(t, err.Error())
		}
		wantUntouched(t, s.victim, before)
	})
}

// The agent has checked the path, and the driver finds it leading elsewhere.
func TestRestoreRefusesADestinationOutsideTheRoots(t *testing.T) {
	s := newRestoreSwap(t, "", "team", "a")
	h := NewLinux()
	h.ShareRoots = []string{filepath.Join(filepath.Dir(s.swapped), "team")}
	if _, err := h.RestoreBackup(context.Background(), s.req, testCreds, nil); err != nil {
		t.Fatalf("inside the roots: %v", err)
	}
	before := s.swap(t)
	if err := os.Mkdir(s.swapped+".root", 0o755); err != nil {
		t.Fatal(err)
	}
	h.ShareRoots = []string{s.swapped + ".root"}
	if _, err := h.RestoreBackup(context.Background(), s.req, testCreds, nil); err == nil || !strings.Contains(err.Error(), "outside allowed share roots") {
		t.Errorf("outside the roots: %v", err)
	}
	wantUntouched(t, s.victim, before)
}

func TestRestoreRefusesAFolderPutInPlaceOfItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name string
		put  func(path string) error
	}{
		{"a folder with a link in it", func(p string) error {
			return errors.Join(os.Mkdir(p, 0o700), os.Symlink("/", filepath.Join(p, "x")))
		}},
		{"a folder of a share user", func(p string) error {
			return errors.Join(os.Mkdir(p, 0o777), os.Chown(p, 1234, 1234))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Contains(tc.name, "share user") && os.Geteuid() != 0 {
				t.Skip("needs root")
			}
			s := newRestoreSwap(t, "", "team", "a")
			holdHook(t, func(path string) {
				if strings.Contains(path, "diskyard-restore-") {
					if err := errors.Join(os.Rename(path, path+".gone"), tc.put(path)); err != nil {
						t.Error(err)
					}
				}
			})
			if _, err := NewLinux().RestoreBackup(context.Background(), s.req, testCreds, nil); !errors.Is(err, errRestoreFolderSwapped) {
				t.Errorf("restored into it: %v", err)
			}
		})
	}
}

// An empty folder that belongs to root and is open to others passes for the
// new one. Nobody else may write to it while root restores into it.
func TestRestoreClosesAnOpenFolderPutInPlaceOfItsOwn(t *testing.T) {
	s := newRestoreSwap(t, "", "team", "a")
	holdHook(t, func(path string) {
		if strings.Contains(path, "diskyard-restore-") {
			if err := errors.Join(os.Rename(path, path+".gone"), os.Mkdir(path, 0o700), os.Chmod(path, 0o777)); err != nil {
				t.Error(err)
			}
		}
	})
	dest, _, err := NewLinux().holdRestoreDest(s.dest)
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()
	work, err := makeRestoreFolder(dest, "diskyard-restore-")
	if err != nil {
		t.Fatal(err)
	}
	defer work.Close()
	if fi, err := work.Stat(); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the folder is open to others: %v %v", fi.Mode(), err)
	}
}
