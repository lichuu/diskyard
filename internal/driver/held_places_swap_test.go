package driver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// As in held_swap_test.go, a folder is swapped for a link to a victim folder
// once Diskyard has checked it: here for new subvolumes, mount points and the
// folder list.

// ensureSwap installs a btrfs stand-in that swaps at moment.
func ensureSwap(t *testing.T, moment, swapped, victim string) {
	t.Helper()
	fakeTools(t, map[string]string{"btrfs": fmt.Sprintf(`case "$1 $2" in
%q) mv %q %q && ln -s %q %q || exit 9 ;;
esac
case "$1 $2" in
"subvolume show") [ -e "$3/.subvolume" ] ;;
"subvolume create") mkdir "$3" && touch "$3/.subvolume" ;;
"quota enable") touch "$3/.quota" ;;
"qgroup limit") echo "$3" > "$4/.limit" ;;
*) exit 2 ;;
esac
`, moment, swapped, swapped+".held", victim, swapped)})
}

func TestEnsureSubvolumeKeepsToTheCheckedFolder(t *testing.T) {
	for _, tc := range []struct {
		moment, swap, below string
		there               bool // the subvolume exists already
		quota               int
		limit               string
	}{
		{"subvolume create", "team", "new", false, 5, "5G\n"},
		{"subvolume create", "team", "new", false, 0, ""},
		{"quota enable", "team", "new", false, 5, "5G\n"},
		{"quota enable", "team/new", "", false, 5, "5G\n"},
		{"quota enable", "team/new", "", true, 5, "5G\n"},
		{"subvolume show", "team", "new", true, 0, "none\n"},
	} {
		t.Run(fmt.Sprintf("%s, %s, there %v, quota %d", tc.moment, tc.swap, tc.there, tc.quota), func(t *testing.T) {
			base := t.TempDir()
			path, swapped, victim := filepath.Join(base, "team/new"), filepath.Join(base, tc.swap), filepath.Join(base, "victim")
			layFiles(t, map[string]string{filepath.Join(base, "team/mine"): "", filepath.Join(victim, "theirs"): ""})
			if tc.there {
				layFiles(t, map[string]string{filepath.Join(path, ".subvolume"): "", filepath.Join(victim, tc.below, ".subvolume"): ""})
			}
			before := contentOf(t, victim)
			ensureSwap(t, tc.moment, swapped, victim)
			if err := NewLinux().EnsureShareDataset(context.Background(), []string{base}, path, "btrfs", tc.quota); err != nil {
				t.Error(err)
			}
			wantUntouched(t, victim, before)
			after := filepath.Join(swapped+".held", tc.below)
			if _, err := os.Stat(filepath.Join(after, ".subvolume")); err != nil {
				t.Error(err)
			}
			if limit, _ := os.ReadFile(filepath.Join(after, ".limit")); string(limit) != tc.limit {
				t.Errorf("limit %q, want %q", limit, tc.limit)
			}
		})
	}
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMountRemoteKeepsToTheCheckedFolder(t *testing.T) {
	saved, savedRun := copyMount, runDir
	t.Cleanup(func() { copyMount, runDir = saved, savedRun })
	for _, protocol := range []string{"nfs", "smb"} {
		for _, tc := range []struct{ swap, below string }{{"team", "far/away"}, {"team/far/away", ""}} {
			t.Run(protocol+", "+tc.swap, func(t *testing.T) {
				base := t.TempDir()
				runDir = filepath.Join(t.TempDir(), "run")
				swapped, victim := filepath.Join(base, tc.swap), filepath.Join(base, "victim")
				layFiles(t, map[string]string{filepath.Join(victim, tc.below, "theirs"): ""})
				before := contentOf(t, victim)
				dir := fakeTools(t, map[string]string{"mount": fmt.Sprintf(`for last; do :; done
echo "$last" >> "@DIR@/at"
[ ! -e "@DIR@/fail" ] || { echo "mount: $last: no" >&2; exit 32; }
[ ! -e "@DIR@/idle" ] || exit 0
mv %[1]q %[2]q && ln -s %[3]q %[1]q || exit 9
echo "far $last nfs4 rw 0 0" >> "@DIR@/table"
`, swapped, swapped+".held", victim), "umount": `: > "@DIR@/table"`})
				savedTable := mountTable
				mountTable = filepath.Join(dir, "table")
				t.Cleanup(func() { mountTable = savedTable })
				mustOK(t, os.WriteFile(mountTable, nil, 0o600))
				var from, onto string
				copyMount = func(f string, to *os.File) error {
					from = f
					var err error
					onto, err = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", to.Fd()))
					return err
				}
				source := "server:/export"
				if protocol == "smb" {
					source = "//server/share"
				}
				h := NewLinux()
				h.ShareRoots = []string{base}
				path := filepath.Join(base, "team/far/away")
				mount := func() error {
					return h.MountRemote(context.Background(), domain.RemoteMount{ID: "m1", Name: "far", Protocol: protocol, Source: source, Mountpoint: path}, "")
				}
				for name, want := range map[string]string{"fail": "mount failed: mount: " + path + ": no", "idle": "mount failed: it reported no error, but nothing is mounted"} {
					mustOK(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
					if err := mount(); err == nil || err.Error() != want {
						t.Errorf("%v, want %q", err, want)
					}
					mustOK(t, os.Remove(filepath.Join(dir, name)))
				}
				if from != "" {
					t.Errorf("a mount that failed was put on %s", onto)
				}
				if err := mount(); err != nil {
					t.Error(err)
				}
				wantUntouched(t, victim, before)
				if want := filepath.Join(swapped+".held", tc.below); onto != want {
					t.Errorf("mounted on %s, want %s", onto, want)
				}
				tried := readLines(t, filepath.Join(dir, "at"))
				if from != tried[len(tried)-1] {
					t.Errorf("mount worked on %q, and %q was taken from there", tried, from)
				}
				for _, at := range tried {
					if filepath.Dir(at) != runDir {
						t.Errorf("mount was given %s", at)
					}
				}
				if left := entries(t, runDir); len(left) != 0 {
					t.Errorf("left behind: %q", left)
				}
			})
		}
	}
}

func TestMountRemoteDoesNotCoverAnotherShare(t *testing.T) {
	base := t.TempDir()
	dir := fakeTools(t, map[string]string{"mount": `touch "@DIR@/ran"`})
	setMountTable(t, "nas:/y "+base+"/off nfs4 rw 0 0\n")
	err := NewLinux().MountRemote(t.Context(), domain.RemoteMount{ID: "m1", Name: "far", Protocol: "nfs", Source: "server:/export", Mountpoint: base + "/off"}, "")
	if err == nil || !strings.Contains(err.Error(), "is mounted on "+base+"/off already") || fileExists(filepath.Join(dir, "ran")) {
		t.Error(err)
	}
}

func TestUnmountRemoteKeepsToTheCheckedFolder(t *testing.T) {
	base := t.TempDir()
	team, victim := filepath.Join(base, "team"), filepath.Join(base, "victim")
	layFiles(t, map[string]string{filepath.Join(team, "far/mine"): "", filepath.Join(victim, "far/theirs"): ""})
	before := contentOf(t, victim)
	fakeTools(t, map[string]string{"umount": fmt.Sprintf(`for last; do :; done
mv %[1]q %[1]q.held && ln -s %[2]q %[1]q || exit 9
rm "$last/mine" || exit 8
echo "umount: $last: target is busy." >&2
exit 32
`, team, victim)})
	setMountTable(t, "nas:/y "+team+"/far nfs4 rw 0 0\n")
	err := NewLinux().UnmountRemote(t.Context(), team+"/far")
	if want := "umount failed: umount: " + team + "/far: target is busy."; err == nil || err.Error() != want {
		t.Errorf("%v, want %q", err, want)
	}
	wantUntouched(t, victim, before)
	if left := entries(t, team+".held/far"); len(left) != 0 {
		t.Errorf("umount did not find the folder: %q", left)
	}
}

func TestMountRemoteRefusesALink(t *testing.T) {
	base := t.TempDir()
	dir := fakeTools(t, map[string]string{"mount": `touch "@DIR@/ran"`})
	for _, d := range []string{"srv", "out", "srv/in"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"srv/link": "srv/in", "srv/up": "out"} {
		if err := os.Symlink(filepath.Join(base, to), filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	h := NewLinux()
	h.ShareRoots = []string{filepath.Join(base, "srv")}
	for path, want := range map[string]string{"srv/link": "is a link, not a folder", "srv/up/new": "outside allowed share roots"} {
		err := h.MountRemote(context.Background(), domain.RemoteMount{ID: "m1", Name: "far", Protocol: "nfs", Source: "server:/export", Mountpoint: filepath.Join(base, path)}, "")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", path, err, want)
		}
	}
	if left := entries(t, filepath.Join(base, "out")); len(left) != 0 || fileExists(filepath.Join(dir, "ran")) {
		t.Errorf("made %q, or ran mount", left)
	}
}

func TestMakeEmptyDirKeepsToTheCheckedFolder(t *testing.T) {
	for _, there := range []bool{false, true} {
		t.Run(fmt.Sprintf("there %v", there), func(t *testing.T) {
			base := t.TempDir()
			p, victim := filepath.Join(base, "team/disk1"), filepath.Join(base, "victim")
			layFiles(t, map[string]string{filepath.Join(base, "team/mine"): ""})
			if there {
				layFiles(t, map[string]string{filepath.Join(p, "mine"): "", filepath.Join(victim, "disk1/.x"): ""})
				if err := os.Remove(filepath.Join(victim, "disk1/.x")); err != nil {
					t.Fatal(err)
				}
			} else {
				layFiles(t, map[string]string{filepath.Join(victim, "theirs"): ""})
			}
			before := contentOf(t, victim)
			holdHook(t, func(string) { swapForLink(t, filepath.Join(base, "team"), victim) })
			if err := makeEmptyDir(p); err == nil {
				t.Error("worked on the folder behind the link")
			}
			wantUntouched(t, victim, before)
		})
	}
}

func TestMakeEmptyDir(t *testing.T) {
	base := t.TempDir()
	layFiles(t, map[string]string{filepath.Join(base, "full/file"): ""})
	if err := os.Symlink(base, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"new/deep":     "",
		"link/through": "",
		"full":         "is not empty",
		"full/file":    "exists and is not a folder",
		"link":         "exists and is not a folder",
	} {
		p := filepath.Join(base, path)
		if err := makeEmptyDir(p); (err == nil) != (want == "") || err != nil && err.Error() != p+" "+want {
			t.Errorf("%s: %v, want %q", path, err, want)
		}
		if want == "" {
			if err := makeEmptyDir(p); err != nil {
				t.Errorf("%s, which is there and empty: %v", path, err)
			}
		}
	}
}

func TestListFoldersListsTheCheckedFolder(t *testing.T) {
	base := t.TempDir()
	share, victim := filepath.Join(base, "srv/share"), filepath.Join(base, "victim")
	layFiles(t, map[string]string{filepath.Join(share, "mine/f"): "", filepath.Join(victim, "secret/f"): ""})
	holdHook(t, func(string) { swapForLink(t, share, victim) })
	list, _ := NewLinux().ListFolders(context.Background(), []string{filepath.Join(base, "srv")}, share)
	for _, f := range list {
		if f.Name != "mine" {
			t.Errorf("listed %+v", f)
		}
	}
}

// The roots themselves are listed however they are written.
func TestListFoldersOfARootWithASlash(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "media"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := paths(NewLinux().ListFolders(context.Background(), []string{root + "/"}, "")); err != nil || len(got) != 1 {
		t.Errorf("listed %q, %v", got, err)
	}
}
