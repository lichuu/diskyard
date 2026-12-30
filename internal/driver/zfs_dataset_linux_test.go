package driver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The dataset found through the mount table is the one the list of all
// datasets names, and only other cases still read that list.
func TestZFSDatasetForPath(t *testing.T) {
	dir := t.TempDir()
	fake := `#!/bin/sh
echo "$*" >>"$D/calls"
[ -e "$D/broken" ] && [ $# -gt 3 ] && exit 1
if [ $# -gt 3 ]; then grep "^$4	" "$D/datasets"; else cat "$D/datasets"; fi
`
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("zfs", strings.ReplaceAll(fake, "$D", dir), 0o755)
	write("datasets", "tank\t/tank\ntank/media\t/tank/media\ntank/old\t/tank/media2\ntank/new\t/tank/media2\ntank/locked\t/tank/locked\ntank/legacy\tlegacy\ntank/my films\t/tank/my films\ntank/moved\t/tank/moved\ntank/parent\t/tank/parent\ntank/parent/child\t/tank/parent/child\ntank/media/sub\t/tank/media/sub\n", 0o644)
	var points []string
	line := func(root, point, fs, source string) string {
		// Each mount is on the last of the deepest ones above it.
		id, parent, above := len(points)+1, 0, ""
		for i, p := range points {
			if pathUnder(point, p) && len(p) >= len(above) {
				parent, above = i+1, p
			}
		}
		points = append(points, point)
		return fmt.Sprintf("%d %d 0:50 ", id, parent) + root + " " + point + " rw,noatime shared:1 - " + fs + " " + source + " rw,xattr\n"
	}
	write("mountinfo", line("/", "/", "ext4", "/dev/sda1")+
		line("/", "/tank", "zfs", "tank")+
		line("/", "/tank/media", "zfs", "tank/media")+
		line("/", "/tank/media2", "zfs", "tank/new")+
		line("/", "/tank/media/sub", "zfs", "tank/media/sub")+
		line("/", "/tank/parent/child", "zfs", "tank/parent/child")+
		line("/", "/srv/legacy", "zfs", "tank/legacy")+
		line("/", `/tank/my\040films`, "zfs", `tank/my\040films`)+
		line("/films", "/srv/bound", "zfs", "tank/media")+
		line("/", "/tank/moved", "zfs", "tank/moved")+
		line("/", "/tank/moved", "ext4", "/dev/sdb1")+
		line("/", "/srv/elsewhere", "zfs", "tank/media"), 0o644)
	if err := os.Symlink("/tank/media", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	tools, info := toolDirs, mountinfoFile
	t.Cleanup(func() { toolDirs, mountinfoFile = tools, info })
	toolDirs, mountinfoFile = []string{dir}, filepath.Join(dir, "mountinfo")

	for _, tc := range []struct {
		name, path, want string
		listsAll         bool
	}{
		{"mounted dataset", "/tank/media", "tank/media", false},
		{"trailing slash", "/tank/media/", "tank/media", false},
		{"pool", "/tank", "tank", false},
		{"blank in the name", "/tank/my films", "tank/my films", true},
		{"of two with one mount point, the mounted one", "/tank/media2", "tank/new", false},
		{"dataset with another one mounted inside", "/tank/media", "tank/media", false},
		{"dataset nested under a share", "/tank/media/sub", "tank/media/sub", false},
		{"canmount=off, only its children are mounted", "/tank/parent", "tank/parent", true},
		{"symbolic link to a mounted dataset", filepath.Join(dir, "link"), "", true},
		{"not mounted", "/tank/locked", "tank/locked", true},
		{"folder inside a dataset", "/tank/media/films", "", true},
		{"legacy mount", "/srv/legacy", "", true},
		{"mounted somewhere else than its property says", "/srv/elsewhere", "", true},
		{"bind mount of a folder", "/srv/bound", "", true},
		{"covered by another file system", "/tank/moved", "tank/moved", true},
		{"no ZFS", "/srv/x", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(dir, "calls"))
			got, err := zfsDatasetForPath(t.Context(), tc.path)
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v, want %q", got, err, tc.want)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if all := strings.Contains("\n"+string(calls), "\nlist -Ho name,mountpoint\n"); all != tc.listsAll {
				t.Fatalf("listed every dataset: %v, want %v (%q)", all, tc.listsAll, calls)
			}
		})
	}
	write("broken", "", 0o644)
	if got, err := zfsDatasetForPath(t.Context(), "/tank/media"); err != nil || got != "tank/media" {
		t.Fatalf("when asking for one dataset fails: %q, %v", got, err)
	}
	// The tool without any pool: it says so on stderr and lists nothing.
	write("datasets", "", 0o644)
	write("mountinfo", line("/", "/", "ext4", "/dev/sda1"), 0o644)
	if got, err := zfsDatasetForPath(t.Context(), "/srv/x"); err != nil || got != "" {
		t.Fatalf("without a pool: %q, %v", got, err)
	}
}
