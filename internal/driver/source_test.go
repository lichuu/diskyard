package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

const testMountinfo = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
40 22 8:17 / /srv/disk1 rw,relatime shared:20 - ext4 /dev/sdb1 rw
41 22 0:50 / /mnt/tank rw,relatime shared:21 - zfs tank rw
42 41 0:51 / /mnt/tank/docs rw,relatime shared:22 - zfs tank/docs rw
43 22 0:52 / /srv/my\040media rw,relatime shared:23 - xfs /dev/sdc1 rw
`

func TestSourceMountFacts(t *testing.T) {
	fstab := `# <fs> <mp> <type> <opts>
UUID=1 / ext4 defaults 0 1
UUID=2 /srv/disk1 ext4 defaults 0 2
UUID=3 /srv/disk2 ext4 defaults,nofail 0 2
UUID=4 none swap sw 0 0
/srv/disk1:/srv/disk2 /srv/pool fuse.mergerfs defaults 0 0
`
	zfs := "tank\t/mnt/tank\tyes\ton\n" +
		"tank/docs\t/mnt/tank/docs\tyes\ton\n" +
		"tank/media\t/mnt/tank/media\tno\ton\n" +
		"tank/parent\t/mnt/tank/parent\tno\toff\n" +
		"rpool/ROOT/a\t/\tno\tnoauto\n" +
		"rpool/ROOT/b\t/\tyes\tnoauto\n" +
		"tank/legacy\tlegacy\tno\ton\n"
	for _, tc := range []struct {
		path, mount, fsType, problem string
	}{
		{"/srv/disk1/photos", "/srv/disk1", "ext4", ""},
		{"/srv/disk1", "/srv/disk1", "ext4", ""},
		// disk2 is in fstab and not mounted: its folder is on /.
		{"/srv/disk2/photos", "/", "ext4", "under /srv/disk2, a mount point in /etc/fstab"},
		{"/srv/disk2", "/", "ext4", "/srv/disk2 is a mount point in /etc/fstab"},
		{"/srv/pool/media", "/", "ext4", "under /srv/pool, a mount point in /etc/fstab"},
		// Not named in fstab: nothing to compare with here.
		{"/srv/docs", "/", "ext4", ""},
		{"/srv/disk10", "/", "ext4", ""},
		{"/mnt/tank/docs/x", "/mnt/tank/docs", "zfs", ""},
		{"/mnt/tank/media", "/mnt/tank", "zfs", "ZFS dataset tank/media (mountpoint /mnt/tank/media), which is not mounted"},
		// canmount=off holds nothing at its mountpoint.
		{"/mnt/tank/parent/x", "/mnt/tank", "zfs", ""},
		{"/srv/my media/a", "/srv/my media", "xfs", ""},
	} {
		st := domain.SourceState{Path: tc.path}
		sourceMountFacts(&st, tc.path, testMountinfo, fstab, zfs)
		if st.MountPoint != tc.mount || st.FSType != tc.fsType {
			t.Errorf("%s: on %s (%s), want %s (%s)", tc.path, st.MountPoint, st.FSType, tc.mount, tc.fsType)
		}
		if (tc.problem == "") != (st.Problem == "") || !strings.Contains(st.Problem, tc.problem) {
			t.Errorf("%s: problem %q, want one with %q", tc.path, st.Problem, tc.problem)
		}
	}
}

func TestLookAtFolder(t *testing.T) {
	base := t.TempDir()
	empty := filepath.Join(base, "empty")
	onlyOurs := filepath.Join(base, "ours")
	full := filepath.Join(base, "full")
	for _, d := range []string{empty, filepath.Join(onlyOurs, ".snapshots"), filepath.Join(onlyOurs, ".recycle"), filepath.Join(onlyOurs, "lost+found"), full} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(full, ".hidden"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path                 string
		exists, isDir, empty bool
	}{
		{empty, true, true, true},
		{onlyOurs, true, true, true},
		{full, true, true, false},
		{file, true, false, false},
		{filepath.Join(base, "missing"), false, false, false},
	} {
		l, err := lookAtFolder(tc.path)
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		if l.exists != tc.exists || l.isDir != tc.isDir || l.empty != tc.empty {
			t.Errorf("%s: exists %v dir %v empty %v, want %v %v %v", tc.path, l.exists, l.isDir, l.empty, tc.exists, tc.isDir, tc.empty)
		}
	}
}

// The whole look, with the host's files swapped for test ones.
func TestInspectSourceFindsAnUnmountedDisk(t *testing.T) {
	base := t.TempDir()
	share := filepath.Join(base, "disk2", "media")
	if err := os.MkdirAll(share, 0o755); err != nil {
		t.Fatal(err)
	}
	mi := filepath.Join(base, "mountinfo")
	fstab := filepath.Join(base, "fstab")
	if err := os.WriteFile(mi, []byte("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fstab, []byte("UUID=2 "+filepath.Join(base, "disk2")+" ext4 defaults 0 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	savedMI, savedFstab, savedTools := sourceMountinfoPath, sourceFstabPath, toolDirs
	sourceMountinfoPath, sourceFstabPath, toolDirs = mi, fstab, []string{base}
	t.Cleanup(func() { sourceMountinfoPath, sourceFstabPath, toolDirs = savedMI, savedFstab, savedTools })

	st, err := NewLinux().InspectSource(context.Background(), share)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exists || !st.IsDir || !st.Empty || st.MountPoint != "/" || !strings.Contains(st.Problem, "a mount point in /etc/fstab") {
		t.Fatalf("unexpected state for a folder under an unmounted disk: %+v", st)
	}
	if _, err := NewLinux().InspectSource(context.Background(), "relative/path"); err == nil {
		t.Fatal("a relative path was inspected")
	}
}
