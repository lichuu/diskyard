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
		sourceMountFacts(&st, tc.path, testMountinfo, fstab, zfs, nil)
		if st.MountPoint != tc.mount || st.FSType != tc.fsType {
			t.Errorf("%s: on %s (%s), want %s (%s)", tc.path, st.MountPoint, st.FSType, tc.mount, tc.fsType)
		}
		if (tc.problem == "") != (st.Problem == "") || !strings.Contains(st.Problem, tc.problem) {
			t.Errorf("%s: problem %q, want one with %q", tc.path, st.Problem, tc.problem)
		}
	}
}

func TestSourceMountIdentity(t *testing.T) {
	mountinfo := `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
40 22 8:17 / /srv/disk1 rw,relatime shared:20 - ext4 /dev/sdb1 rw
41 22 0:50 / /mnt/tank/docs rw,relatime shared:21 - zfs tank/docs rw
42 22 0:51 /@media /srv/btrfs rw,relatime shared:22 - btrfs /dev/sdd1 rw
43 22 0:52 / /srv/nfs rw,relatime shared:23 - nfs4 10.0.0.5:/export/media rw
44 22 0:53 / /srv/pool rw,relatime shared:24 - fuse.mergerfs /srv/disk1:/srv/disk2 rw
45 22 253:0 / /srv/lvm rw,relatime shared:25 - ext4 /dev/mapper/vg0-media rw
46 22 0:54 / /srv/tmp rw,relatime shared:26 - tmpfs tmpfs rw
`
	zfs := "tank/docs\t/mnt/tank/docs\tyes\ton\t1234567890\n"
	uuids := map[string]string{
		"/dev/sdb1": "1111-aaaa",
		"/dev/sdd1": "2222-bbbb",
	}
	lookup := func(dev string) string { return uuids[dev] }

	for _, tc := range []struct {
		path string
		want string
	}{
		// Volatile /dev/sda1 with no UUID resolved must not produce a device-name identity.
		{"/srv/docs", ""},
		{"/srv/disk1/photos", "uuid:1111-aaaa"},
		{"/mnt/tank/docs/a", "zfs:tank/docs:1234567890"},
		{"/srv/btrfs/x", "uuid:2222-bbbb#/@media"},
		{"/srv/nfs/x", "nfs4:10.0.0.5:/export/media"},
		{"/srv/pool/x", "fuse.mergerfs:/srv/disk1:/srv/disk2"},
		// Stable /dev/mapper path falls back to dev: when UUID is unavailable.
		{"/srv/lvm/x", "dev:/dev/mapper/vg0-media"},
		// Generic tmpfs has no unique identity.
		{"/srv/tmp/x", ""},
	} {
		st := domain.SourceState{Path: tc.path}
		sourceMountFacts(&st, tc.path, mountinfo, "", zfs, lookup)
		if st.MountIdentity != tc.want {
			t.Errorf("%s: MountIdentity = %q, want %q", tc.path, st.MountIdentity, tc.want)
		}
	}

	// Same disk renumbered from /dev/sdb1 to /dev/sdc1 across a reboot keeps the same identity.
	rebooted := strings.Replace(mountinfo, "/dev/sdb1", "/dev/sdc1", 1)
	uuids["/dev/sdc1"] = "1111-aaaa"
	var before, after domain.SourceState
	sourceMountFacts(&before, "/srv/disk1/photos", mountinfo, "", zfs, lookup)
	sourceMountFacts(&after, "/srv/disk1/photos", rebooted, "", zfs, lookup)
	if before.MountIdentity != after.MountIdentity || before.MountIdentity != "uuid:1111-aaaa" {
		t.Fatalf("device rename changed identity: before=%q after=%q", before.MountIdentity, after.MountIdentity)
	}

	// Different Btrfs subvolume on the same disk produces a different identity.
	otherSubvol := strings.Replace(mountinfo, "/@media", "/@other", 1)
	var subA, subB domain.SourceState
	sourceMountFacts(&subA, "/srv/btrfs/x", mountinfo, "", zfs, lookup)
	sourceMountFacts(&subB, "/srv/btrfs/x", otherSubvol, "", zfs, lookup)
	if subA.MountIdentity == subB.MountIdentity {
		t.Fatalf("different Btrfs subvolumes had the same identity %q", subA.MountIdentity)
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

func TestBlockUUIDFromByUUID(t *testing.T) {
	base := t.TempDir()
	devDir := filepath.Join(base, "dev")
	byUUID := filepath.Join(devDir, "disk", "by-uuid")
	if err := os.MkdirAll(byUUID, 0o755); err != nil {
		t.Fatal(err)
	}
	sdb1 := filepath.Join(devDir, "sdb1")
	if err := os.WriteFile(sdb1, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../sdb1", filepath.Join(byUUID, "1111-2222-3333")); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(devDir, "disk-alias")
	if err := os.Symlink(sdb1, alias); err != nil {
		t.Fatal(err)
	}

	if got := blockUUIDFromByUUID(byUUID, sdb1); got != "1111-2222-3333" {
		t.Fatalf("direct device: got %q, want 1111-2222-3333", got)
	}
	if got := blockUUIDFromByUUID(byUUID, alias); got != "1111-2222-3333" {
		t.Fatalf("symlink alias: got %q, want 1111-2222-3333", got)
	}
	if got := blockUUIDFromByUUID(byUUID, filepath.Join(devDir, "sdc1")); got != "" {
		t.Fatalf("unknown device: got %q, want empty", got)
	}
}

func TestInspectSourceFallsBackToLsblkForBlockUUID(t *testing.T) {
	base := t.TempDir()
	share := filepath.Join(base, "media")
	if err := os.MkdirAll(share, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "photo.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mi := filepath.Join(base, "mountinfo")
	fstab := filepath.Join(base, "fstab")
	emptyByUUID := filepath.Join(base, "by-uuid")
	if err := os.MkdirAll(emptyByUUID, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mi, []byte("40 22 8:17 / "+share+" rw - btrfs /dev/sdb1 rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fstab, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	fakeLsblk := filepath.Join(base, "lsblk")
	if err := os.WriteFile(fakeLsblk, []byte("#!/bin/sh\necho 9999-aaaa-bbbb\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	savedMI, savedFstab, savedByUUID, savedTools := sourceMountinfoPath, sourceFstabPath, sourceByUUIDDir, toolDirs
	sourceMountinfoPath, sourceFstabPath, sourceByUUIDDir, toolDirs = mi, fstab, emptyByUUID, []string{base}
	t.Cleanup(func() {
		sourceMountinfoPath, sourceFstabPath, sourceByUUIDDir, toolDirs = savedMI, savedFstab, savedByUUID, savedTools
	})

	st, err := NewLinux().InspectSource(context.Background(), share)
	if err != nil {
		t.Fatal(err)
	}
	if st.MountIdentity != "uuid:9999-aaaa-bbbb" {
		t.Fatalf("MountIdentity = %q, want uuid:9999-aaaa-bbbb", st.MountIdentity)
	}
}

// A disk reformatted while udev missed the event has no /dev/disk/by-uuid
// link, or still has its old one, and lsblk reports udev's stale record. The
// superblock is read first, so the mount still gets the UUID it has now.
func TestInspectSourceReadsBlockUUIDFromSuperblockBeforeUdev(t *testing.T) {
	cases := []struct {
		name, blkid, wantID string
		staleLink           bool
	}{
		{"no udev link", "#!/bin/sh\n[ \"$1 $2 $3 $4 $5\" = \"-p -s UUID -o value\" ] || exit 9\necho new-uuid\n", "uuid:new-uuid", false},
		{"stale udev link", "#!/bin/sh\necho new-uuid\n", "uuid:new-uuid", true},
		{"probe finds nothing", "#!/bin/sh\nexit 2\n", "uuid:old-uuid", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			share := filepath.Join(base, "media")
			if err := os.MkdirAll(share, 0o755); err != nil {
				t.Fatal(err)
			}
			// The mount source has to be under /dev and exist for the
			// by-uuid link to resolve to it; /dev/null stands in for the disk.
			const dev = "/dev/null"
			byUUID := filepath.Join(base, "by-uuid")
			if err := os.MkdirAll(byUUID, 0o755); err != nil {
				t.Fatal(err)
			}
			if c.staleLink {
				if err := os.Symlink(dev, filepath.Join(byUUID, "old-uuid")); err != nil {
					t.Fatal(err)
				}
			}
			mi := filepath.Join(base, "mountinfo")
			if err := os.WriteFile(mi, []byte("40 22 8:16 / "+share+" rw - ext4 "+dev+" rw\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			fstab := filepath.Join(base, "fstab")
			if err := os.WriteFile(fstab, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(base, "blkid"), []byte(c.blkid), 0o755); err != nil {
				t.Fatal(err)
			}
			// udev's record has no UUID for the reformatted disk.
			if err := os.WriteFile(filepath.Join(base, "lsblk"), []byte("#!/bin/sh\necho\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			savedMI, savedFstab, savedByUUID, savedTools := sourceMountinfoPath, sourceFstabPath, sourceByUUIDDir, toolDirs
			sourceMountinfoPath, sourceFstabPath, sourceByUUIDDir, toolDirs = mi, fstab, byUUID, []string{base}
			t.Cleanup(func() {
				sourceMountinfoPath, sourceFstabPath, sourceByUUIDDir, toolDirs = savedMI, savedFstab, savedByUUID, savedTools
			})

			st, err := NewLinux().InspectSource(context.Background(), share)
			if err != nil {
				t.Fatal(err)
			}
			if st.MountIdentity != c.wantID {
				t.Fatalf("MountIdentity = %q, want %q", st.MountIdentity, c.wantID)
			}
		})
	}
}

func TestMountOnParentHidesEarlierDisk(t *testing.T) {
	const covered = testMountinfo + "44 22 8:18 / /srv rw - xfs /dev/sde1 rw\n"
	const where = "/srv/disk1/photos"
	st := domain.SourceState{Path: where}
	sourceMountFacts(&st, where, covered, "UUID=2 /srv/disk1 ext4 defaults 0 2", "", nil)
	if st.MountPoint != "/srv" || !strings.Contains(st.Problem, "/srv/disk1") {
		t.Errorf("hidden disk still serves backups: %+v", st)
	}
	if m := mountHolding(parseMountinfo(covered), where); m == nil || m.source != "/dev/sde1" {
		t.Errorf("placement sees %+v", m)
	}
	const remounted = covered + "45 44 8:19 / /srv/disk1 rw - ext4 /dev/sdf1 rw\n"
	if m := mountHolding(parseMountinfo(remounted), where); m == nil || m.source != "/dev/sdf1" {
		t.Errorf("new disk missing: %+v", m)
	}
}

func TestVisibleMounts(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"a machine mounts its own folders before the root", `28 35 0:21 / /proc rw - proc proc rw
31 35 0:23 / /run rw - tmpfs run rw
35 1 8:1 / / rw - ext4 /dev/sda1 rw
40 31 0:40 / /run/lock rw - tmpfs lock rw`, "proc run /dev/sda1 lock"},
		{"on the same folder", `1 0 8:1 / / rw - ext4 root rw
2 1 0:30 / /srv/a rw - autofs waiting rw
3 2 8:2 / /srv/a rw - ext4 first rw
4 3 8:3 / /srv/a rw - ext4 second rw`, "root second"},
		{"below one that is covered", `1 0 8:1 / / rw - ext4 root rw
2 1 8:2 / /srv rw - ext4 old rw
3 2 8:3 / /srv/a rw - ext4 disk rw
4 3 8:4 / /srv/a/b rw - ext4 deep rw
5 2 8:5 / /srv rw - ext4 new rw
6 5 8:6 / /srv/a/b rw - ext4 again rw`, "root new again"},
		{"a parent this process does not see", `9 5 8:1 / /data rw - ext4 a rw
8 5 8:2 / /data/x rw - ext4 b rw
7 7 8:3 / / rw - ext4 self rw`, "a self"},
		{"a name that only begins the same", `1 0 8:1 / / rw - ext4 root rw
2 1 8:2 / /srv/disk1 rw - ext4 one rw
3 1 8:3 / /srv/disk rw - ext4 two rw`, "root one two"},
	} {
		var got []string
		for _, m := range parseMountinfo(tc.raw) {
			got = append(got, m.source)
		}
		if s := strings.Join(got, " "); s != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, s, tc.want)
		}
	}
}
