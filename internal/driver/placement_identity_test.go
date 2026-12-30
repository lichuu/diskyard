package driver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// These fixtures are recorded tool output shaped the way the real machines this
// project runs on print it, with invented serials, uuids, sizes and paths. No
// test here touches real storage: every read is a fixture.

// identityFixture plays back one machine: installed tools, command output keyed
// by the exact command, files, directories with their stat, udev's by-id links
// and the device symlinks a mount was given.
type identityFixture struct {
	tools   map[string]bool
	output  map[string]string
	files   map[string]string
	dirs    map[string]fixturePath
	links   map[string]string
	targets map[string]string
}

type fixturePath struct {
	dev, ino uint64
	readOnly bool
	notDir   bool
}

func (f identityFixture) env() identityEnv {
	return identityEnv{
		procRoot: "/proc",
		sysRoot:  "/sys",
		byIDDir:  "/dev/disk/by-id",
		has:      func(tool string) bool { return f.tools[tool] },
		run: func(_ context.Context, tool string, args []string, _ string) (string, string, int, error) {
			cmd := strings.TrimSpace(tool + " " + strings.Join(args, " "))
			out, ok := f.output[cmd]
			if !ok {
				return "", "", 1, nil
			}
			code := 0
			if rest, found := strings.CutPrefix(out, "exit=2 "); found {
				code, out = 2, rest
			}
			return out, "", code, nil
		},
		readFile: func(p string) ([]byte, error) {
			if s, ok := f.files[p]; ok {
				return []byte(s), nil
			}
			return nil, errors.New("no such file")
		},
		stat: func(p string) (unix.Stat_t, error) {
			d, ok := f.dirs[p]
			if !ok {
				return unix.Stat_t{}, errors.New("no such file or directory")
			}
			st := unix.Stat_t{Dev: uint64(d.dev), Ino: d.ino}
			st.Mode = unix.S_IFDIR | 0o755
			if d.notDir {
				st.Mode = unix.S_IFREG | 0o644
			}
			return st, nil
		},
		statfs: func(p string) (unix.Statfs_t, error) {
			d, ok := f.dirs[p]
			if !ok {
				return unix.Statfs_t{}, errors.New("no such file or directory")
			}
			st := unix.Statfs_t{Flags: unix.ST_RDONLY}
			if !d.readOnly {
				st.Flags = 0
			}
			return st, nil
		},
		resolve: func(p string) (string, error) {
			if t, ok := f.targets[p]; ok {
				return t, nil
			}
			return "", errors.New("not a symlink")
		},
		byID: func() map[string]string {
			if f.links == nil {
				return map[string]string{}
			}
			return f.links
		},
	}
}

// observe runs the observation for a fixture.
func observe(t *testing.T, f identityFixture, dir string) domain.ObservedAssignment {
	t.Helper()
	out, err := observeAssignment(context.Background(), dir, f.env())
	if err != nil {
		t.Fatalf("observe %s: %v", dir, err)
	}
	return out
}

// approvedAs records an observation the way an approval would have: the same
// facts, kept as the thing to compare future observations against.
func approvedAs(o domain.ObservedAssignment) domain.ApprovedAssignment {
	return o.ApprovedAssignment
}

// The commands observation runs, spelled as the fixtures key them.
func cmd(tool string, args ...string) string {
	return strings.TrimSpace(tool + " " + strings.Join(args, " "))
}

var (
	lsblkExt4Cmd = cmd("lsblk", assignmentLsblkArgs...)
	blkidFS      = func(dev string) string { return cmd("blkid", "-p", "-o", "export", "-s", "UUID", "-s", "LABEL", dev) }
	blkidValue   = func(dev string) string { return cmd("blkid", "-p", "-s", "UUID", "-o", "value", dev) }
	btrfsShowCmd = func(path string) string { return cmd("btrfs", "filesystem", "show", path) }
	lvsCmd       = cmd("lvs", assignmentLVMArgs...)
	pvsCmd       = cmd("pvs", lvmPVArgs...)
)

// ext4 on one disk: the simplest thing an admin can approve, and the shape a
// single-drive NAS or a passed-through disk shows.
const ext4DataLSBLK = `{
   "blockdevices": [
      {"name":"nvme0n1", "path":"/dev/nvme0n1", "type":"disk", "size":1000204886016, "serial":"NVME-OSDISK-0001", "uuid":null, "fstype":null, "label":null,
         "children": [
            {"name":"nvme0n1p1", "path":"/dev/nvme0n1p1", "type":"part", "size":536870912, "serial":null, "uuid":"ABCD-0123", "fstype":"vfat", "label":"EFI"},
            {"name":"nvme0n1p2", "path":"/dev/nvme0n1p2", "type":"part", "size":999667187712, "serial":null, "uuid":"11111111-2222-3333-4444-555555555555", "fstype":"ext4", "label":"root"}
         ]
      },
      {"name":"sdc", "path":"/dev/sdc", "type":"disk", "size":4000787030016, "serial":"WD-WXA1A22B3C4D", "uuid":null, "fstype":null, "label":null,
         "children": [
            {"name":"sdc1", "path":"/dev/sdc1", "type":"part", "size":4000785653760, "serial":null, "uuid":"2f6c1d8a-7b3e-4a55-9c11-64e8d2b0f77a", "fstype":"ext4", "label":"data"}
         ]
      }
   ]
}`

const ext4DataMountinfo = `22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw,errors=remount-ro
91 22 8:33 / /mnt/data rw,relatime shared:7 - ext4 /dev/sdc1 rw,errors=remount-ro
`

var ext4DataLinks = map[string]string{
	"/dev/disk/by-id/ata-WDC_WD40EFZX_WXA1A22B3C4D":       "/dev/sdc",
	"/dev/disk/by-id/ata-WDC_WD40EFZX_WXA1A22B3C4D-part1": "/dev/sdc1",
	"/dev/disk/by-id/nvme-eui.0000000000000001":           "/dev/nvme0n1",
}

// ext4Fixture is a writable /mnt/data on its own disk. lsblk's uuid is the one
// udev recorded before the disk was reformatted, so only a superblock read can
// find the filesystem that is really there.
func ext4Fixture() identityFixture {
	return identityFixture{
		tools: map[string]bool{"lsblk": true, "blkid": true},
		output: map[string]string{
			lsblkExt4Cmd: ext4DataLSBLK,
			// Only the uuid is on the superblock here, so the label still comes
			// from the device list.
			blkidFS("/dev/sdc1"): "UUID=9d1c0f3b-8a44-4f21-b6d7-3c58e1f0a442",
		},
		files: map[string]string{"/proc/self/mountinfo": ext4DataMountinfo},
		dirs: map[string]fixturePath{
			"/":         {dev: 66313, ino: 2},
			"/mnt":      {dev: 66313, ino: 1048577},
			"/mnt/data": {dev: 2051, ino: 128},
		},
		links:   ext4DataLinks,
		targets: map[string]string{},
	}
}

func TestObserveAssignmentExt4SingleDisk(t *testing.T) {
	got := observe(t, ext4Fixture(), "/mnt/data/")
	want := domain.ApprovedAssignment{
		DirPath:     "/mnt/data",
		MountPoint:  "/mnt/data",
		MountSource: "/dev/sdc1",
		FSType:      "ext4",
		FSUUID:      "9d1c0f3b-8a44-4f21-b6d7-3c58e1f0a442", // from the superblock, not udev
		FSLabel:     "data",
		PoolKind:    "single",
		Members: []domain.AssignmentMember{{
			KernelName: "sdc1",
			DevicePath: "/dev/sdc1",
			ByID:       "/dev/disk/by-id/ata-WDC_WD40EFZX_WXA1A22B3C4D",
			Serial:     "WD-WXA1A22B3C4D",
			SizeBytes:  4000787030016, // the whole disk's capacity, not the partition's
		}},
		DirDevice: 2051,
		DirInode:  128,
	}
	if got.Problem != "" {
		t.Fatalf("problem reported: %s", got.Problem)
	}
	if !got.Found || !got.OwnMount || got.ReadOnly {
		t.Errorf("found=%v ownMount=%v readOnly=%v, want true true false", got.Found, got.OwnMount, got.ReadOnly)
	}
	if diff := compareSummary(got.ApprovedAssignment, want); diff != "" {
		t.Errorf("observed the wrong storage:\n%s", diff)
	}
	// Unchanged, it is the same storage.
	if v := domain.CompareAssignment(want, got); v.Kind != domain.VerdictSame {
		t.Errorf("comparing the observation with itself gave %q: %s", v.Kind, v.Reason)
	}
}

// A second filesystem mounted over the approved one is where files go now, so
// it is the one that is looked at.
func TestObserveAssignmentSeesTheMountOnTop(t *testing.T) {
	f := ext4Fixture()
	approved := observe(t, f, "/mnt/data").ApprovedAssignment
	f.files["/proc/self/mountinfo"] = ext4DataMountinfo + "92 91 259:1 / /mnt/data rw,relatime shared:8 - ext4 /dev/nvme0n1p1 rw\n"
	f.output[blkidFS("/dev/nvme0n1p1")] = "UUID=0b7e2a55-90f1-4c0e-8b7d-2f1a9c3e6d10"

	got := observe(t, f, "/mnt/data")
	if got.Problem != "" || got.MountSource != "/dev/nvme0n1p1" || got.FSUUID != "0b7e2a55-90f1-4c0e-8b7d-2f1a9c3e6d10" {
		t.Errorf("observed %s with uuid %s (problem %q), want the filesystem mounted last", got.MountSource, got.FSUUID, got.Problem)
	}
	if v := domain.CompareAssignment(approved, got); v.Kind != domain.VerdictWrong {
		t.Errorf("verdict %q, want %q: %s", v.Kind, domain.VerdictWrong, v.Reason)
	}
}

// A Btrfs RAID1 pair: one filesystem uuid shared by both devices, distinct
// per-device ids underneath, mounted as a subvolume.
const btrfsRaid1LSBLK = `{
   "blockdevices": [
      {"name":"sdb", "path":"/dev/sdb", "type":"disk", "size":8001563222016, "serial":"WD-WXA1A22B3C4D", "uuid":null, "fstype":null, "label":null,
         "children": [
            {"name":"sdb1", "path":"/dev/sdb1", "type":"part", "size":8001560220160, "serial":null, "uuid":"8c1f4b6a-2d7e-4c11-9f0a-7be0c2d41a55", "fstype":"btrfs", "label":"nas"}
         ]
      },
      {"name":"sdc", "path":"/dev/sdc", "type":"disk", "size":8001563222016, "serial":"WD-WXA1A22B3C4E", "uuid":null, "fstype":null, "label":null,
         "children": [
            {"name":"sdc1", "path":"/dev/sdc1", "type":"part", "size":8001560220160, "serial":null, "uuid":"8c1f4b6a-2d7e-4c11-9f0a-7be0c2d41a55", "fstype":"btrfs", "label":"nas"}
         ]
      }
   ]
}`

// The mount names one member and exposes a subvolume; the kernel prints the
// subvolume's number in the mount's own options.
const btrfsRaid1Mountinfo = `22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw
104 22 8:17 /imports /srv/imports rw,relatime shared:9 - btrfs /dev/sdb1 rw,space_cache=v2,subvolid=257,subvol=/imports
`

const btrfsRaid1Show = `Label: 'nas'  uuid: 8c1f4b6a-2d7e-4c11-9f0a-7be0c2d41a55
	Total devices 2 FS bytes used 1.18TiB
	devid    1 size 7.28TiB used 1.62TiB path /dev/sdb1
	devid    2 size 7.28TiB used 1.62TiB path /dev/sdc1
`

const btrfsRaid1ShowDegraded = `Label: 'nas'  uuid: 8c1f4b6a-2d7e-4c11-9f0a-7be0c2d41a55
	Total devices 2 FS bytes used 1.18TiB
	devid    1 size 7.28TiB used 1.62TiB path /dev/sdb1
	devid    2 size 0 used 0 path <missing disk> MISSING

`

var btrfsRaid1Links = map[string]string{
	"/dev/disk/by-id/ata-WDC_WD80EFZX_WXA1A22B3C4D": "/dev/sdb",
	"/dev/disk/by-id/ata-WDC_WD80EFZX_WXA1A22B3C4E": "/dev/sdc",
}

func btrfsFixture() identityFixture {
	return identityFixture{
		tools: map[string]bool{"lsblk": true, "blkid": true, "btrfs": true},
		output: map[string]string{
			lsblkExt4Cmd:                 btrfsRaid1LSBLK,
			blkidFS("/dev/sdb1"):         "UUID=8c1f4b6a-2d7e-4c11-9f0a-7be0c2d41a55",
			btrfsShowCmd("/srv/imports"): btrfsRaid1Show,
		},
		files: map[string]string{"/proc/self/mountinfo": btrfsRaid1Mountinfo},
		dirs: map[string]fixturePath{
			"/":            {dev: 66313, ino: 2},
			"/srv":         {dev: 66313, ino: 917505},
			"/srv/imports": {dev: 2049, ino: 1326448},
		},
		links: btrfsRaid1Links,
	}
}

func TestObserveAssignmentBtrfsRaid1(t *testing.T) {
	got := observe(t, btrfsFixture(), "/srv/imports")
	if got.Problem != "" {
		t.Fatalf("problem reported: %s", got.Problem)
	}
	if got.PoolKind != "btrfs" || got.PoolName != "nas" {
		t.Errorf("pool = %q %q, want btrfs nas", got.PoolKind, got.PoolName)
	}
	if got.FSUUID != "8c1f4b6a-2d7e-4c11-9f0a-7be0c2d41a55" || got.PoolID != got.FSUUID {
		t.Errorf("filesystem uuid %q pool id %q, want the filesystem's own uuid in both", got.FSUUID, got.PoolID)
	}
	if got.Dataset != "/imports" || got.DatasetID != "257" {
		t.Errorf("subvolume = %q %q, want /imports 257", got.Dataset, got.DatasetID)
	}
	if got.PoolDegraded {
		t.Error("a complete mirror reported degraded")
	}
	if len(got.Members) != 2 {
		t.Fatalf("members = %d, want 2: %+v", len(got.Members), got.Members)
	}
	// Both members of the mirror share one filesystem uuid, so only the devices
	// under them tell them apart.
	wantSerials := []string{"WD-WXA1A22B3C4D", "WD-WXA1A22B3C4E"}
	for i, m := range got.Members {
		if m.Absent || m.Serial != wantSerials[i] || m.ByID == "" || m.SizeBytes != 8001563222016 {
			t.Errorf("member %d = %+v, want present, serial %s, a by-id name and the disk capacity", i, m, wantSerials[i])
		}
	}
	if v := domain.CompareAssignment(approvedAs(got), got); v.Kind != domain.VerdictSame {
		t.Errorf("comparing the observation with itself gave %q: %s", v.Kind, v.Reason)
	}
}

// A folder inside the mount is on the same devices as its mount point, and
// `btrfs filesystem show` answers only for the mount point.
func TestObserveAssignmentBtrfsFolderInsideTheMount(t *testing.T) {
	const dir = "/srv/imports/movies"
	fixture := func(show string) identityFixture {
		f := btrfsFixture()
		f.dirs[dir] = fixturePath{dev: f.dirs["/srv/imports"].dev, ino: 4711}
		f.output[btrfsShowCmd("/srv/imports")] = show
		f.output[btrfsShowCmd(dir)] = "exit=1 ERROR: not a valid btrfs filesystem: " + dir
		return f
	}
	mount := observe(t, btrfsFixture(), "/srv/imports")
	got := observe(t, fixture(btrfsRaid1Show), dir)
	if got.Problem != "" {
		t.Fatalf("problem reported: %s", got.Problem)
	}
	if got.OwnMount || got.DirInode != 4711 {
		t.Errorf("own mount %v, inode %d, want a folder with inode 4711", got.OwnMount, got.DirInode)
	}
	want := mount.ApprovedAssignment
	want.DirPath, want.DirInode = dir, 4711
	if diff := compareSummary(got.ApprovedAssignment, want); diff != "" {
		t.Errorf("the folder is not on the storage of its mount point:\n%s", diff)
	}
	approved := approvedAs(got)
	if v := domain.CompareAssignment(approved, got); v.Kind != domain.VerdictSame {
		t.Errorf("verdict = %q, want same: %s", v.Kind, v.Reason)
	}
	if v := domain.CompareAssignment(approved, observe(t, fixture(btrfsRaid1ShowDegraded), dir)); v.Kind != domain.VerdictDegraded {
		t.Errorf("verdict with a device gone = %q, want degraded: %s", v.Kind, v.Reason)
	}
	other := fixture(btrfsRaid1Show)
	other.dirs[dir] = fixturePath{dev: other.dirs[dir].dev, ino: 4712}
	if v := domain.CompareAssignment(approved, observe(t, other, dir)); v.Kind != domain.VerdictWrong {
		t.Errorf("verdict for another folder = %q, want wrong: %s", v.Kind, v.Reason)
	}
}

// Another subvolume, or a snapshot of this one, can take the place of a
// subvolume that is not mounted itself with nothing to show for it.
func TestObserveAssignmentBtrfsUnmountedSubvolumeIsRefused(t *testing.T) {
	const dir = "/srv/imports/movies"
	f := btrfsFixture()
	f.dirs[dir] = fixturePath{dev: f.dirs["/srv/imports"].dev + 1, ino: 256}
	if got := observe(t, f, dir); !strings.Contains(got.Problem, "subvolume that is not mounted itself") {
		t.Errorf("problem = %q, want the subvolume refused", got.Problem)
	}
	delete(f.dirs, "/srv/imports")
	if got := observe(t, f, dir); !strings.Contains(got.Problem, "cannot read the mount point") {
		t.Errorf("problem = %q, want an unreadable mount point refused", got.Problem)
	}
}

func TestObserveAssignmentBtrfsMissingMemberIsDegraded(t *testing.T) {
	f := btrfsFixture()
	f.output[btrfsShowCmd("/srv/imports")] = btrfsRaid1ShowDegraded
	approved := approvedAs(observe(t, btrfsFixture(), "/srv/imports"))

	got := observe(t, f, "/srv/imports")
	if !got.PoolDegraded {
		t.Error("a Btrfs filesystem with a missing device was not reported degraded")
	}
	var absent int
	for _, m := range got.Members {
		if m.Absent {
			absent++
		}
	}
	if absent != 1 {
		t.Errorf("%d members reported gone, want 1: %+v", absent, got.Members)
	}
	v := domain.CompareAssignment(approved, got)
	if v.Kind != domain.VerdictDegraded {
		t.Fatalf("verdict = %q, want degraded: %s", v.Kind, v.Reason)
	}
	if !strings.Contains(v.Reason, "WD-WXA1A22B3C4E") {
		t.Errorf("the reason does not name the member that is gone: %s", v.Reason)
	}
}

// mdadm with a filesystem on the array: /proc/mdstat is what lists the members.
const mdLSBLK = `{
   "blockdevices": [
      {"name":"sdd", "path":"/dev/sdd", "type":"disk", "size":2000398934016, "serial":"ST-ST1200NM_A1", "uuid":null, "fstype":null, "label":null,
         "children": [
            {"name":"sdd1", "path":"/dev/sdd1", "type":"part", "size":2000397984256, "serial":null, "uuid":"44d2f0aa-1111-2222-3333-000000000001", "fstype":"linux_raid_member", "label":null}
         ]
      },
      {"name":"sde", "path":"/dev/sde", "type":"disk", "size":2000398934016, "serial":"ST-ST1200NM_A2", "uuid":null, "fstype":null, "label":null,
         "children": [
            {"name":"sde1", "path":"/dev/sde1", "type":"part", "size":2000397984256, "serial":null, "uuid":"44d2f0aa-1111-2222-3333-000000000001", "fstype":"linux_raid_member", "label":null}
         ]
      },
      {"name":"md1", "path":"/dev/md1", "type":"raid1", "size":2000258162688, "serial":null, "uuid":null, "fstype":null, "label":null,
         "children": [
            {"name":"md1p1", "path":"/dev/md1p1", "type":"part", "size":2000257113600, "serial":null, "uuid":"7a55e2b1-6c9d-4b7e-8a11-4f0b2d8c9e63", "fstype":"ext4", "label":"archive"}
         ]
      }
   ]
}`

const mdMountinfo = `22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw
110 22 9:65 / /mnt/archive rw,relatime shared:11 - ext4 /dev/md1p1 rw
`

const mdStat = `Personalities : [raid1]
md1 : active raid1 sde1[1] sdd1[0]
      1953382304 blocks super 1.2 [2/2] [UU]
      bitmap: 0/15 pages [0KB], 65536KB chunk

unused devices: <none>
`

const mdStatDegraded = `Personalities : [raid1]
md1 : active (auto-read-only) raid1 sde1[1](F) sdd1[0]
      1953382304 blocks super 1.2 [2/1] [U_]
      resync = FAILED

unused devices: <none>
`

var mdLinks = map[string]string{
	"/dev/disk/by-id/ata-ST2000NM0055_A1": "/dev/sdd",
	"/dev/disk/by-id/ata-ST2000NM0055_A2": "/dev/sde",
}

func mdFixture() identityFixture {
	return identityFixture{
		tools: map[string]bool{"lsblk": true, "blkid": true},
		output: map[string]string{
			lsblkExt4Cmd:          mdLSBLK,
			blkidFS("/dev/md1p1"): "UUID=7a55e2b1-6c9d-4b7e-8a11-4f0b2d8c9e63",
			// The array's own id is read from a member's RAID superblock.
			blkidValue("/dev/sdd1"): "44d2f0aa-1111-2222-3333-000000000001",
		},
		files: map[string]string{
			"/proc/self/mountinfo": mdMountinfo,
			"/proc/mdstat":         mdStat,
		},
		dirs:  map[string]fixturePath{"/": {dev: 66313, ino: 2}, "/mnt": {dev: 66313, ino: 1048577}, "/mnt/archive": {dev: 2065, ino: 2}},
		links: mdLinks,
	}
}

func TestObserveAssignmentMDExt4(t *testing.T) {
	got := observe(t, mdFixture(), "/mnt/archive")
	if got.Problem != "" {
		t.Fatalf("problem reported: %s", got.Problem)
	}
	if got.PoolKind != "mdadm" || got.PoolName != "md1" {
		t.Errorf("pool = %q %q, want mdadm md1", got.PoolKind, got.PoolName)
	}
	// The array's own uuid comes from a member's RAID superblock, so a rebuilt
	// member cannot pass for the approved array.
	if got.PoolID != "44d2f0aa-1111-2222-3333-000000000001" {
		t.Errorf("array uuid = %q, want the RAID member uuid", got.PoolID)
	}
	if got.FSUUID != "7a55e2b1-6c9d-4b7e-8a11-4f0b2d8c9e63" {
		t.Errorf("filesystem uuid = %q, want the filesystem on the array", got.FSUUID)
	}
	if got.PoolDegraded {
		t.Error("a complete array reported degraded")
	}
	if len(got.Members) != 2 {
		t.Fatalf("members = %d, want 2: %+v", len(got.Members), got.Members)
	}
	want := map[string]string{"/dev/sdd1": "ST-ST1200NM_A1", "/dev/sde1": "ST-ST1200NM_A2"}
	for _, m := range got.Members {
		serial, ok := want[m.DevicePath]
		if !ok || m.Absent || m.Serial != serial || m.ByID == "" {
			t.Errorf("member %+v is not one of the array's disks by id: %+v", m, want)
		}
	}
	if v := domain.CompareAssignment(approvedAs(got), got); v.Kind != domain.VerdictSame {
		t.Errorf("comparing the observation with itself gave %q: %s", v.Kind, v.Reason)
	}
}

func TestObserveAssignmentMDFailedMemberIsDegraded(t *testing.T) {
	f := mdFixture()
	f.files["/proc/mdstat"] = mdStatDegraded
	approved := approvedAs(observe(t, mdFixture(), "/mnt/archive"))

	got := observe(t, f, "/mnt/archive")
	if !got.PoolDegraded {
		t.Error("an array with a failed disk was not reported degraded")
	}
	v := domain.CompareAssignment(approved, got)
	if v.Kind != domain.VerdictWrong && v.Kind != domain.VerdictDegraded {
		t.Fatalf("verdict = %q, want a block on writes: %s", v.Kind, v.Reason)
	}
}

// The device-mapper shape: a filesystem on a logical volume, so the devices are
// the volume group's physical volumes. This reuses the recorded lsblk output
// from the inventory tests, which shows an LV nested under its disk.
func lvmFixture() identityFixture {
	mountinfo := `22 1 253:0 / / rw,relatime shared:1 - ext4 /dev/mapper/vg0-root rw
`
	return identityFixture{
		tools: map[string]bool{"lsblk": true, "blkid": true, "lvs": true, "pvs": true},
		output: map[string]string{
			lsblkExt4Cmd:                    lsblkQEMU,
			blkidFS("/dev/mapper/vg0-root"): "UUID=3b7e2a11-5c66-4d2f-9a0b-1e4d7c8b6a20",
			lvsCmd:                          `{"report":[{"lv":[{"lv_name":"root","vg_name":"vg0","lv_uuid":"Sf8Uw2-Kg1X-b1Ym-9p2Q-v7wz-0a1b-2c3d4e5f6g7h","vg_uuid":"Ah3Np8-Qs4K-t7Uv-w2Xy-z1A2-b3C4-d5E6F7G8H9I0","lv_health_status":""}]}]}`,
			pvsCmd:                          `{"report":[{"pv":[{"pv_name":"/dev/sda2","vg_name":"vg0","pv_attr":"a-----","pv_size":"33821769728"}]}]}`,
		},
		files: map[string]string{"/proc/self/mountinfo": mountinfo},
		dirs:  map[string]fixturePath{"/": {dev: 2048, ino: 2}},
		// The mount names the udev link; the device list knows the kernel name.
		targets: map[string]string{"/dev/mapper/vg0-root": "/dev/dm-0"},
		links:   qemuLinks,
	}
}

func TestObserveAssignmentLVM(t *testing.T) {
	got := observe(t, lvmFixture(), "/")
	if got.Problem != "" {
		t.Fatalf("problem reported: %s", got.Problem)
	}
	if got.PoolKind != "lvm" || got.PoolName != "vg0" {
		t.Errorf("pool = %q %q, want lvm vg0", got.PoolKind, got.PoolName)
	}
	if got.PoolID != "Ah3Np8-Qs4K-t7Uv-w2Xy-z1A2-b3C4-d5E6F7G8H9I0" {
		t.Errorf("volume group uuid = %q, want the group's own uuid", got.PoolID)
	}
	if got.Dataset != "vg0/root" || got.DatasetID == "" {
		t.Errorf("volume = %q %q, want vg0/root and its uuid", got.Dataset, got.DatasetID)
	}
	if len(got.Members) != 1 {
		t.Fatalf("members = %d, want the one physical volume: %+v", len(got.Members), got.Members)
	}
	m := got.Members[0]
	if m.Absent || m.Serial != "drive-scsi0" || m.ByID == "" {
		t.Errorf("member %+v does not name the disk the volume group is on", m)
	}
}

// A ZFS mount names a dataset, and the dataset's GUID is its identity: a
// received copy has another one, so it can never be mistaken for the original.
func zfsFixture(health string, degraded bool) identityFixture {
	status := `  pool: tank
 state: ONLINE
  scan: scrub repaired 0 in 0 days 00:42:11 with 0 errors on Sun Mar  8 01:06:11 2026
config:

	NAME        STATE     READ WRITE CKSUM
	tank        ONLINE       0     0     0
	  mirror-0  ONLINE       0     0     0
	    /dev/sda  ONLINE       0     0     0
	    /dev/sdb  ONLINE       0     0     0

errors: No known data errors
`
	if degraded {
		health = "DEGRADED"
		status = strings.Replace(status, "state: ONLINE", "state: DEGRADED", 1)
		status = strings.Replace(status, "\t    /dev/sdb  ONLINE       0     0     0", "\t    /dev/sdb  UNAVAIL      0     0     0  offline", 1)
	}
	return identityFixture{
		tools: map[string]bool{"lsblk": true, "zpool": true, "zfs": true},
		output: map[string]string{
			lsblkExt4Cmd:                         zfsPoolLSBLK,
			"zpool list -Hp -o name,guid,health": "tank\t9876543210987654321\t" + health + "\n",
			"zfs list -Hp -o name,guid":          "tank\t1111111111111111111\ntank/media\t1234567890123456789\n",
			"zpool status -P tank":               status,
		},
		files: map[string]string{"/proc/self/mountinfo": "22 1 0:34 / /tank/media rw,noatime shared:5 - zfs tank/media rw,xattr,noacl\n"},
		dirs:  map[string]fixturePath{"/": {dev: 66313, ino: 2}, "/tank": {dev: 66313, ino: 100}, "/tank/media": {dev: 12345, ino: 32}},
		links: map[string]string{
			"/dev/disk/by-id/ata-WDC_WD80EFZX_WXA1A22B3C4D": "/dev/sda",
			"/dev/disk/by-id/ata-WDC_WD80EFZX_WXA1A22B3C4E": "/dev/sdb",
		},
	}
}

const zfsPoolLSBLK = `{
   "blockdevices": [
      {"name":"sda", "path":"/dev/sda", "type":"disk", "size":8001563222016, "serial":"WD-WXA1A22B3C4D", "uuid":null, "fstype":null, "label":null},
      {"name":"sdb", "path":"/dev/sdb", "type":"disk", "size":8001563222016, "serial":"WD-WXA1A22B3C4E", "uuid":null, "fstype":null, "label":null}
   ]
}`

func TestObserveAssignmentZFS(t *testing.T) {
	got := observe(t, zfsFixture("ONLINE", false), "/tank/media")
	if got.Problem != "" {
		t.Fatalf("problem reported: %s", got.Problem)
	}
	if got.PoolKind != "zfs" || got.PoolName != "tank" || got.PoolID != "9876543210987654321" {
		t.Errorf("pool = %q %q %q, want zfs tank and the pool guid", got.PoolKind, got.PoolName, got.PoolID)
	}
	if got.Dataset != "tank/media" || got.FSUUID != "1234567890123456789" || got.DatasetID != got.FSUUID {
		t.Errorf("dataset = %q uuid %q %q, want the dataset's own guid", got.Dataset, got.FSUUID, got.DatasetID)
	}
	if got.PoolDegraded {
		t.Error("an online pool reported degraded")
	}
	if len(got.Members) != 2 {
		t.Fatalf("members = %d, want the pool's two disks: %+v", len(got.Members), got.Members)
	}
	for _, m := range got.Members {
		if m.Absent || m.ByID == "" || m.Serial == "" {
			t.Errorf("member %+v does not name a disk by hardware id", m)
		}
	}
	if v := domain.CompareAssignment(approvedAs(got), got); v.Kind != domain.VerdictSame {
		t.Errorf("comparing the observation with itself gave %q: %s", v.Kind, v.Reason)
	}
}

func TestObserveAssignmentZFSDegradedPool(t *testing.T) {
	f := zfsFixture("DEGRADED", true)
	approved := approvedAs(observe(t, zfsFixture("ONLINE", false), "/tank/media"))
	got := observe(t, f, "/tank/media")
	if !got.PoolDegraded {
		t.Error("a degraded pool was not reported degraded")
	}
	if v := domain.CompareAssignment(approved, got); v.Kind == domain.VerdictSame {
		t.Errorf("a pool with a disk gone compared as the same storage: %s", v.Reason)
	}
}

func TestObserveAssignmentNothingThere(t *testing.T) {
	// The approved disk is gone from the machine and /mnt/data was never
	// created: the folder does not exist at all.
	f := ext4Fixture()
	delete(f.dirs, "/mnt/data")
	got := observe(t, f, "/mnt/data")
	if got.Found || got.Problem != "" {
		t.Errorf("found=%v problem=%q, want a plain answer that nothing is there", got.Found, got.Problem)
	}
	approved := approvedAs(observe(t, ext4Fixture(), "/mnt/data"))
	if v := domain.CompareAssignment(approved, got); v.Kind != domain.VerdictMissing {
		t.Errorf("verdict = %q, want missing: %s", v.Kind, v.Reason)
	}
}

func TestObserveAssignmentNotMounted(t *testing.T) {
	// The array never mounted, so the directory is a plain folder on the
	// operating system's filesystem.
	f := ext4Fixture()
	f.files["/proc/self/mountinfo"] = "22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw\n"
	f.dirs["/mnt/data"] = fixturePath{dev: 66313, ino: 393216}
	got := observe(t, f, "/mnt/data")
	if !got.Found || got.OwnMount {
		t.Fatalf("found=%v ownMount=%v, want found on a mount above it", got.Found, got.OwnMount)
	}
	if got.MountPoint != "/" || got.FSUUID != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("observed %q %q, want the root filesystem", got.MountPoint, got.FSUUID)
	}
	approved := approvedAs(observe(t, ext4Fixture(), "/mnt/data"))
	v := domain.CompareAssignment(approved, got)
	if v.Kind != domain.VerdictNotMounted {
		t.Fatalf("verdict = %q, want not-mounted: %s", v.Kind, v.Reason)
	}
	if !strings.Contains(v.Reason, "2f6c1d8a") && !strings.Contains(v.Reason, "9d1c0f3b") {
		t.Errorf("the reason does not name the approved filesystem: %s", v.Reason)
	}
}

func TestObserveAssignmentReadOnly(t *testing.T) {
	f := ext4Fixture()
	f.dirs["/mnt/data"] = fixturePath{dev: 2051, ino: 128, readOnly: true}
	got := observe(t, f, "/mnt/data")
	if !got.ReadOnly {
		t.Fatal("a read-only mount was not reported read-only")
	}
	approved := approvedAs(observe(t, ext4Fixture(), "/mnt/data"))
	if v := domain.CompareAssignment(approved, got); v.Kind != domain.VerdictReadOnly {
		t.Errorf("verdict = %q, want read-only: %s", v.Kind, v.Reason)
	}
}

func TestObserveAssignmentCopiedFilesystemIsAmbiguous(t *testing.T) {
	// A second disk carrying the same filesystem uuid: a copy of the approved
	// data, indistinguishable from it by uuid.
	f := ext4Fixture()
	f.output[lsblkExt4Cmd] = strings.Replace(ext4DataLSBLK,
		`{"name":"sdc", "path":"/dev/sdc"`,
		`{"name":"sdd", "path":"/dev/sdd", "type":"disk", "size":4000787030016, "serial":"WD-COPY-9999", "uuid":null, "fstype":null, "label":null,
         "children": [
            {"name":"sdd1", "path":"/dev/sdd1", "type":"part", "size":4000785653632, "serial":null, "uuid":"9d1c0f3b-8a44-4f21-b6d7-3c58e1f0a442", "fstype":"ext4", "label":"data-copy"}
         ]
      },
      {"name":"sdc", "path":"/dev/sdc"`, 1)
	got := observe(t, f, "/mnt/data")
	if len(got.Clones) != 1 || got.Clones[0] != "/dev/sdd1" {
		t.Errorf("clones = %v, want the other device carrying the same uuid", got.Clones)
	}
	approved := approvedAs(observe(t, ext4Fixture(), "/mnt/data"))
	if v := domain.CompareAssignment(approved, got); v.Kind != domain.VerdictAmbiguous {
		t.Errorf("verdict = %q, want ambiguous: %s", v.Kind, v.Reason)
	}
}

// Anything the machine cannot answer must not read as the approved storage.
func TestObserveAssignmentCannotTell(t *testing.T) {
	tests := []struct {
		name    string
		dir     string
		base    func() identityFixture
		mutate  func(*identityFixture)
		problem string
	}{
		{
			name:    "no lsblk",
			dir:     "/mnt/data",
			base:    ext4Fixture,
			mutate:  func(f *identityFixture) { delete(f.tools, "lsblk") },
			problem: "lsblk is not installed",
		},
		{
			name:    "lsblk fails",
			dir:     "/mnt/data",
			base:    ext4Fixture,
			mutate:  func(f *identityFixture) { f.output[lsblkExt4Cmd] = "exit=2 " },
			problem: "cannot read the device tree",
		},
		{
			name:    "the path is a file",
			dir:     "/mnt/data",
			base:    ext4Fixture,
			mutate:  func(f *identityFixture) { f.dirs["/mnt/data"] = fixturePath{notDir: true} },
			problem: "is not a directory",
		},
		{
			name:    "no mount table",
			dir:     "/mnt/data",
			base:    ext4Fixture,
			mutate:  func(f *identityFixture) { delete(f.files, "/proc/self/mountinfo") },
			problem: "no entry holding",
		},
		{
			name:    "no btrfs tool for a btrfs mount",
			dir:     "/srv/imports",
			base:    btrfsFixture,
			mutate:  func(f *identityFixture) { delete(f.tools, "btrfs") },
			problem: "btrfs is not installed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.base()
			tc.mutate(&f)
			got := observe(t, f, tc.dir)
			if !strings.Contains(got.Problem, tc.problem) {
				t.Fatalf("problem = %q, want it to say %q", got.Problem, tc.problem)
			}
			approved := approvedAs(observe(t, tc.base(), tc.dir))
			if v := domain.CompareAssignment(approved, got); v.Kind != domain.VerdictAmbiguous {
				t.Errorf("verdict = %q, want ambiguous so nothing proceeds: %s", v.Kind, v.Reason)
			}
		})
	}
}

// A label left in udev's cache from before a rename is no more authoritative
// than a uuid left there.
func TestObserveAssignmentPrefersWhatIsOnTheDisk(t *testing.T) {
	f := ext4Fixture()
	f.output[blkidFS("/dev/sdc1")] = "UUID=9d1c0f3b-8a44-4f21-b6d7-3c58e1f0a442\nLABEL=renamed\n"
	got := observe(t, f, "/mnt/data")
	if got.FSLabel != "renamed" {
		t.Errorf("label = %q, want the one on the disk, not the one recorded last", got.FSLabel)
	}
}

// The device ids come from udev normally; for a device udev has not tagged, sysfs
// still holds them.
func TestObserveAssignmentUsesSysfsWhenUdevHasNoIds(t *testing.T) {
	f := ext4Fixture()
	f.output[lsblkExt4Cmd] = strings.Replace(ext4DataLSBLK, `"serial":"WD-WXA1A22B3C4D"`, `"serial":null`, 1)
	f.links = nil
	f.files["/sys/block/sdc/device/serial"] = "WD-WXA1A22B3C4D\n"
	f.files["/sys/block/sdc/device/wwid"] = "t10.ATA     WDC WD40EFZX            WD-WXA1A22B3C4D\n"
	got := observe(t, f, "/mnt/data")
	if len(got.Members) != 1 {
		t.Fatalf("members = %d, want one: %+v", len(got.Members), got.Members)
	}
	m := got.Members[0]
	if m.Serial != "WD-WXA1A22B3C4D" || m.WWN == "" {
		t.Errorf("member %+v, want the serial and WWN sysfs holds", m)
	}
}

// compareSummary reports what differs between two assignments, so a fixture
// test says which field went wrong instead of printing both.
func compareSummary(got, want domain.ApprovedAssignment) string {
	out := ""
	same := func(name, a, b string) {
		if a != b {
			out += fmt.Sprintf("%s = %q, want %q\n", name, a, b)
		}
	}
	num := func(name string, a, b int64) {
		if a != b {
			out += fmt.Sprintf("%s = %d, want %d\n", name, a, b)
		}
	}
	same("dirPath", got.DirPath, want.DirPath)
	same("mountPoint", got.MountPoint, want.MountPoint)
	same("mountSource", got.MountSource, want.MountSource)
	same("fsType", got.FSType, want.FSType)
	same("fsUuid", got.FSUUID, want.FSUUID)
	same("fsLabel", got.FSLabel, want.FSLabel)
	same("poolKind", got.PoolKind, want.PoolKind)
	same("poolName", got.PoolName, want.PoolName)
	num("dirDevice", int64(got.DirDevice), int64(want.DirDevice))
	num("dirInode", int64(got.DirInode), int64(want.DirInode))
	if len(got.Members) != len(want.Members) {
		return out + fmt.Sprintf("members = %+v, want %d of them\n", got.Members, len(want.Members))
	}
	for i := range got.Members {
		g, w := got.Members[i], want.Members[i]
		same("member.devicePath", g.DevicePath, w.DevicePath)
		same("member.byId", g.ByID, w.ByID)
		same("member.serial", g.Serial, w.Serial)
		num("member.size", g.SizeBytes, w.SizeBytes)
	}
	return out
}
