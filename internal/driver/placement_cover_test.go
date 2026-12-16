//go:build linux

package driver

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPlacementPoolsOver(t *testing.T) {
	mergerfs := func(at, source string, maj, min uint32) accessMount {
		return accessMount{maj: maj, min: min, root: "/", mountPoint: at, fstype: "fuse.mergerfs", source: source}
	}
	branches := map[string][]string{
		"/mnt/pool":      {"/mnt/disk1", "/mnt/disk2"},
		"/mnt/pool2":     {"/mnt/disk1", "/mnt/disk2"}, // a second mount of the same pool
		"/mnt/whole":     {"/mnt/disk1/media", "/mnt/disk2"},
		"/mnt/inside":    {"/mnt/disk2/media/films"},
		"/mnt/nested":    {"/mnt/pool"}, // a pool over the pool: it reaches the folder only through it
		"/mnt/root":      {"/"},
		"/srv/media":     {"/mnt/disk1/media", "/mnt/disk2/media"}, // the rule's own view
		"/mnt/alias":     {"/mnt/disk1/media", "/mnt/disk2/media"}, // a bind of it
		"/mnt/elsewhere": {"/mnt/disk3"},
	}
	mounts := []accessMount{
		{maj: 8, min: 17, root: "/", mountPoint: "/mnt/disk1", fstype: "ext4", source: "/dev/sdb1"},
		mergerfs("/mnt/pool", "pool", 0, 50),
		mergerfs("/mnt/pool2", "pool", 0, 50),
		mergerfs("/mnt/whole", "whole", 0, 51),
		mergerfs("/mnt/inside", "inside", 0, 52),
		mergerfs("/mnt/nested", "nested", 0, 53),
		mergerfs("/mnt/root", "root", 0, 54),
		mergerfs("/srv/media", "placement-r1", 0, 55),
		mergerfs("/mnt/alias", "placement-r1", 0, 55),
		mergerfs("/mnt/elsewhere", "elsewhere", 0, 56),
		mergerfs("/mnt/unread", "unread", 0, 57),
		{maj: 0, min: 50, root: "/sub", mountPoint: "/mnt/sub", fstype: "fuse.mergerfs", source: "pool"},
	}
	read := func(at string) ([]string, error) {
		if b, ok := branches[at]; ok {
			return b, nil
		}
		return nil, errors.New("no control file")
	}
	dirs := []string{"/mnt/disk1/media", "/mnt/disk2/media"}
	got := placementPoolsOver(mounts, dirs, ownPlacementView("/srv/media", "placement-r1"), read)
	byMount := map[string]placementPool{}
	for _, p := range got {
		byMount[p.Mount] = p
	}
	if len(got) != 4 {
		t.Fatalf("pools %+v", got)
	}
	if p := byMount["/mnt/pool"]; p.Dev != unix.Mkdev(0, 50) || len(p.Open) != 0 ||
		!slices.Equal(p.Dirs, dirs) || !slices.Equal(p.Shown, []string{"/mnt/pool/media", "/mnt/pool/media"}) {
		t.Errorf("pool over whole disks: %+v", p)
	}
	if p := byMount["/mnt/whole"]; !slices.Equal(p.Open, []string{"/mnt/disk1/media"}) || !slices.Equal(p.Dirs, dirs) {
		t.Errorf("pool whose branch is the folder: %+v", p)
	}
	if p := byMount["/mnt/inside"]; !slices.Equal(p.Open, []string{"/mnt/disk2/media"}) {
		t.Errorf("pool whose branch is inside the folder: %+v", p)
	}
	if p := byMount["/mnt/root"]; len(p.Open) != 0 || !slices.Equal(p.Shown, []string{"/mnt/root/mnt/disk1/media", "/mnt/root/mnt/disk2/media"}) {
		t.Errorf("pool over /: %+v", p)
	}
	for _, m := range []string{"/srv/media", "/mnt/alias", "/mnt/nested", "/mnt/pool2", "/mnt/elsewhere", "/mnt/unread", "/mnt/sub"} {
		if _, ok := byMount[m]; ok {
			t.Errorf("%s counted as a pool over the folder", m)
		}
	}

	// Without the rule's name (a preview) any placement view is its own.
	got = placementPoolsOver(mounts, dirs, ownPlacementView("/srv/other", ""), read)
	if slices.ContainsFunc(got, func(p placementPool) bool { return p.Mount == "/srv/media" || p.Mount == "/mnt/alias" }) {
		t.Errorf("a placement view counted as a pool: %+v", got)
	}
}

func TestPlacementPoolWarnings(t *testing.T) {
	keep := placementPool{Mount: "/mnt/pool", Dirs: []string{"/mnt/disk1/media", "/mnt/disk2/media", "/mnt/disk3/media"}}
	open := placementPool{Mount: "/mnt/whole", Dirs: []string{"/mnt/disk1/media"}, Open: []string{"/mnt/disk1/media"}}
	got := placementPoolWarnings([]placementPool{keep, open}, true, false)
	want := []string{
		"The pool at /mnt/pool also shows /mnt/disk1/media, /mnt/disk2/media and /mnt/disk3/media. While files move, those folders are empty and read-only in the pool too.",
		"The pool at /mnt/whole is built on /mnt/disk1/media itself, so files cannot move while it is mounted. Use a folder inside its disks.",
		"Because of that pool, scheduled moves have to close the folder.",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	if got := placementPoolWarnings(nil, true, false); got == nil || len(got) != 0 {
		t.Errorf("no pools: %#v", got)
	}
}

// withCovers pretends this process covers dir with a cover showing root of
// device 0:99, its handle beneath on fd.
func withCovers(t *testing.T, dir string, fd int) {
	t.Helper()
	placementCovers.Lock()
	placementCovers.id = coverID{maj: 0, min: 99, root: "/var/lib/diskyardd/placement-gate-cover"}
	placementCovers.fds = map[string]int{dir: fd}
	placementCovers.Unlock()
	t.Cleanup(func() {
		placementCovers.Lock()
		placementCovers.id, placementCovers.fds = coverID{}, nil
		placementCovers.Unlock()
		_ = unix.Close(fd)
	})
}

func TestCoveredDirectoriesAreReadBeneath(t *testing.T) {
	real := t.TempDir()
	if err := os.MkdirAll(real+"/a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	fd, err := openDirNoFollow(real)
	if err != nil {
		t.Fatal(err)
	}
	withCovers(t, "/mnt/disk1/media", fd)

	if got := placementDirPath("/mnt/disk1/media/"); got != fmt.Sprintf("/proc/self/fd/%d", fd) {
		t.Errorf("path %q", got)
	}
	if got := placementDirPath("/mnt/disk2/media"); got != "/mnt/disk2/media" {
		t.Errorf("an uncovered folder's path %q", got)
	}
	var a, b unix.Stat_t
	if err := unix.Stat(placementDirPath("/mnt/disk1/media"), &a); err != nil || unix.Stat(real, &b) != nil || a.Ino != b.Ino {
		t.Errorf("beneath the cover is not the folder: %v", err)
	}
	dfd, err := openPlacementDir("/mnt/disk1/media")
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Fstat(dfd, &a); err != nil || a.Ino != b.Ino || dfd == fd {
		t.Errorf("openPlacementDir: %v", err)
	}
	unix.Close(dfd)
	if got, rel, ok := coveredAbove("/mnt/disk1/media/a/b"); !ok || got != fd || rel != "a/b" {
		t.Errorf("coveredAbove %d %q %v", got, rel, ok)
	}
	if _, rel, ok := coveredAbove("/mnt/disk1/media"); !ok || rel != "." {
		t.Errorf("coveredAbove the folder itself: %q %v", rel, ok)
	}
	if _, _, ok := coveredAbove("/mnt/disk1/mediax"); ok {
		t.Error("a sibling counted as covered")
	}
	if !isCoverHandle(fd) || isCoverHandle(fd+1000) {
		t.Error("isCoverHandle")
	}
}

func TestMountTablesWithoutCovers(t *testing.T) {
	const table = `25 1 8:17 / /mnt/disk1 rw,relatime shared:1 - ext4 /dev/sdb1 rw
26 1 0:99 / /var/lib/diskyardd rw,relatime shared:2 - ext4 /dev/sda2 rw
40 25 0:99 /var/lib/diskyardd/placement-gate-cover /mnt/disk1/media ro,nosuid,nodev,noexec shared:1 - ext4 /dev/sda2 rw
41 1 0:50 / /mnt/pool rw shared:3 - fuse.mergerfs pool rw
`
	if got := mountinfoWithoutCovers(table); got != table {
		t.Error("filtered without a cover")
	}
	fd, err := unix.Open(t.TempDir(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	withCovers(t, "/mnt/disk1/media", fd)
	got := mountinfoWithoutCovers(table)
	if strings.Contains(got, "placement-gate-cover") || strings.Count(got, "\n") != 3 {
		t.Errorf("filtered:\n%s", got)
	}
	path := t.TempDir() + "/mountinfo"
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	mounts, _ := parseAccessMounts(path)
	if kept := withoutCovers(mounts); len(kept) != 3 || slices.ContainsFunc(kept, func(m accessMount) bool { return m.mountPoint == "/mnt/disk1/media" }) {
		t.Errorf("withoutCovers %+v", kept)
	}
	// What the folder is on is the disk again, not the agent's own.
	if _, m := dirWithinFilesystem(withoutCovers(mounts), "/mnt/disk1/media"); m == nil || m.mountPoint != "/mnt/disk1" {
		t.Errorf("the folder is on %+v", m)
	}
}
