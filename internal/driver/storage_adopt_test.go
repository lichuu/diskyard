package driver

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

const (
	uuidBtrfs = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	uuidXFS   = "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"
	uuidExtRO = "cccccccc-3333-4333-8333-cccccccccccc"
	uuidMulti = "dddddddd-4444-4444-8444-dddddddddddd"
	uuidClone = "eeeeeeee-5555-4555-8555-eeeeeeeeeeee"
	uuidMntd  = "ffffffff-6666-4666-8666-ffffffffffff"
	uuidExt   = "12345678-7777-4777-8777-123456789abc"
	uuidKeep1 = "0a0a0a0a-8888-4888-8888-0a0a0a0a0a0a"
	uuidKeep2 = "0b0b0b0b-9999-4999-8999-0b0b0b0b0b0b"
)

// adoptEnv is the fake machine with disks that hold files, the way a disk
// moved from another NAS arrives: partitioned or not, Btrfs, XFS or ext4.
func adoptEnv() *fakeEnv {
	e := newFakeEnv()
	disk := func(name string, kids ...blockDev) blockDev {
		return blockDev{Path: "/dev/" + name, Name: name, Type: "disk", Size: 4 * tb, Model: "WD Red Plus", Serial: "SER-" + name, ByID: "/dev/disk/by-id/ata-OLD_" + name, Children: kids}
	}
	part := func(name, fs, label, uuid string, mps ...string) blockDev {
		return blockDev{Path: "/dev/" + name, Name: name, Type: "part", Size: 4 * tb, FSType: fs, Label: label, UUID: uuid, Mountpoints: mps}
	}
	add := func(d blockDev) {
		e.disks[d.Name] = d
		for _, c := range d.Children {
			e.disks[c.Name] = c
		}
	}
	add(disk("sdp", part("sdp1", "btrfs", "disk1", uuidBtrfs)))
	xfs := disk("sdq")
	xfs.FSType, xfs.Label, xfs.UUID = "xfs", "disk2", uuidXFS
	add(xfs)
	add(disk("sdr", part("sdr1", "ext4", "disk3", uuidExtRO, "/mnt/disk3")))
	add(disk("sds", part("sds1", "ntfs", "win", "0123ABCD")))
	add(disk("sdt", part("sdt1", "btrfs", "cache", uuidMulti)))
	add(disk("sdu", part("sdu1", "btrfs", "cache", uuidMulti)))
	add(disk("sdv", part("sdv1", "xfs", "copy", uuidClone)))
	add(disk("sdw", part("sdw1", "xfs", "copy", uuidClone)))
	add(disk("sdx", part("sdx1", "btrfs", "other", uuidMntd, "/mnt/other")))
	add(disk("sdy", part("sdy1", "ext4", "disk4", uuidExt)))
	// Two disks already taken over and in use, for SnapRAID to keep.
	add(disk("sdk1x", part("sdk1x1", "btrfs", "disk5", uuidKeep1, "/mnt/disk5")))
	add(disk("sdk2x", part("sdk2x1", "xfs", "disk6", uuidKeep2, "/mnt/disk6")))
	// The same filesystem on the system disk, for the system disk refusal.
	sda := e.disks["sda"]
	sda.Children[1].UUID = "99999999-0000-4000-8000-999999999999"
	e.disks["sda"] = sda
	e.disks["sda2"] = sda.Children[1]
	e.btrfsUUID = map[string]btrfsInfo{
		uuidBtrfs: {UUID: uuidBtrfs, Devices: []string{"/dev/sdp1"}},
		uuidMulti: {UUID: uuidMulti, Devices: []string{"/dev/sdt1"}, Incomplete: true},
		uuidMntd:  {UUID: uuidMntd, Devices: []string{"/dev/sdx1"}, Mountpoint: "/mnt/other"},
		uuidKeep1: {UUID: uuidKeep1, Devices: []string{"/dev/sdk1x1"}, Mountpoint: "/mnt/disk5"},
	}
	e.mounts = []procMount{
		{Source: "/dev/sda2", Target: "/", FSType: "ext4", Options: []string{"rw"}},
		{Source: "/dev/sdr1", Target: "/mnt/disk3", FSType: "ext4", Options: []string{"ro", "noload"}},
		{Source: "/dev/sdx1", Target: "/mnt/other", FSType: "btrfs", Options: []string{"rw"}},
		{Source: "/dev/sdk1x1", Target: "/mnt/disk5", FSType: "btrfs", Options: []string{"rw"}},
		{Source: "/dev/sdk2x1", Target: "/mnt/disk6", FSType: "xfs", Options: []string{"rw"}},
	}
	e.dirs["/mnt/disk3"] = dirState{Exists: true, IsDir: true, Mounted: true, ReadOnly: true}
	e.dirs["/mnt/disk5"] = dirState{Exists: true, IsDir: true, Mounted: true, Capacity: 4 * tb}
	e.dirs["/mnt/disk6"] = dirState{Exists: true, IsDir: true, Mounted: true, Capacity: 4 * tb}
	e.dirs["/mnt/other"] = dirState{Exists: true, IsDir: true, Mounted: true}
	e.dirs["/mnt/full"] = dirState{Exists: true, IsDir: true}
	e.dirs["/mnt/empty"] = dirState{Exists: true, IsDir: true, Empty: true}
	e.files[fstabPath] = "UUID=" + uuidKeep1 + " /mnt/disk5 btrfs defaults,nofail 0 0\nUUID=" + uuidKeep2 + " /mnt/disk6 xfs defaults,nofail 0 2\n"
	return e
}

func adoptReq(dev, layout, mp string) domain.StorageOpRequest {
	return domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{dev}, Layout: layout, Mountpoint: mp}
}

func TestAdoptReadOnlyWritesNothing(t *testing.T) {
	for _, c := range []struct {
		dev, mp, want string
	}{
		{"/dev/sdp", "/mnt/disk1", "mount -t btrfs -o ro,rescue=nologreplay UUID=" + uuidBtrfs + " /mnt/disk1"},
		{"/dev/sdp1", "/mnt/disk1", "mount -t btrfs -o ro,rescue=nologreplay UUID=" + uuidBtrfs + " /mnt/disk1"},
		{"/dev/disk/by-id/ata-OLD_sdq", "/mnt/disk2", "mount -t xfs -o ro,norecovery UUID=" + uuidXFS + " /mnt/disk2"},
		{"/dev/sdy1", "/mnt/empty", "mount -t ext4 -o ro,noload UUID=" + uuidExt + " /mnt/empty"},
	} {
		p := mustPlan(t, adoptEnv(), adoptReq(c.dev, "", c.mp))
		want := "mkdir " + c.mp + ":\n" + c.want
		if got := script(p); got != want {
			t.Errorf("%s: plan\n%s\nwant\n%s", c.dev, got, want)
		}
		if p.Destructive || !slices.Equal(p.Mountpoints, []string{c.mp}) || !strings.Contains(strings.Join(p.Warnings, " "), "Nothing is written to the disk") {
			t.Errorf("%s: %+v", c.dev, p)
		}
		if len(p.Undo) == 0 || p.Undo[0].Program != "umount" || p.Undo[0].Args[0] != c.mp {
			t.Errorf("%s: undo is not an unmount: %+v", c.dev, p.Undo)
		}
	}
}

func TestAdoptRefusals(t *testing.T) {
	inFstab := adoptEnv()
	inFstab.files[fstabPath] += "UUID=" + uuidBtrfs + " /mnt/old btrfs defaults 0 0\n"
	rwMounted := adoptEnv()
	rwMounted.mounts[1].Options = []string{"rw"}
	for _, c := range []struct {
		name string
		env  *fakeEnv
		req  domain.StorageOpRequest
		want string
	}{
		{"the system disk", adoptEnv(), adoptReq("/dev/sda2", "", "/mnt/sys"), "the disk the system runs from"},
		{"the system disk, whole", adoptEnv(), adoptReq("/dev/sda", "", "/mnt/sys"), "the disk the system runs from"},
		{"an incomplete multi-device Btrfs", adoptEnv(), adoptReq("/dev/sdt1", "", "/mnt/cache"), "some of its disks are missing"},
		{"a UUID already mounted elsewhere", adoptEnv(), adoptReq("/dev/sdx1", "", "/mnt/again"), "already mounted at /mnt/other"},
		{"a UUID two devices carry", adoptEnv(), adoptReq("/dev/sdv1", "", "/mnt/copy"), "2 devices carry filesystem UUID"},
		{"a folder that is not empty", adoptEnv(), adoptReq("/dev/sdp1", "", "/mnt/full"), "/mnt/full is not empty"},
		{"a folder something is mounted on", adoptEnv(), adoptReq("/dev/sdp1", "", "/mnt/other"), "already mounted at /mnt/other"},
		{"a folder fstab mounts", inFstab, adoptReq("/dev/sdq", "", "/mnt/old"), "/etc/fstab already mounts something at /mnt/old"},
		{"a filesystem fstab mounts", inFstab, adoptReq("/dev/sdp1", "", "/mnt/disk1"), "/etc/fstab already mounts /dev/sdp1"},
		{"a filesystem it does not take over", adoptEnv(), adoptReq("/dev/sds1", "", "/mnt/win"), "holds ntfs"},
		{"a blank disk", adoptEnv(), adoptReq("/dev/sdb", "", "/mnt/blank"), "holds no filesystem"},
		{"no folder", adoptEnv(), adoptReq("/dev/sdp1", "", ""), "needs the folder"},
		{"read-write before a look", adoptEnv(), adoptReq("/dev/sdp1", "readwrite", ""), "is not mounted: look at its files first"},
		{"read-write at another folder", adoptEnv(), adoptReq("/dev/sdr1", "readwrite", "/mnt/elsewhere"), "is mounted at /mnt/disk3, not /mnt/elsewhere"},
		{"read-write twice", rwMounted, adoptReq("/dev/sdr1", "readwrite", ""), "already mounted read-write"},
		{"compression on ext4", adoptEnv(), domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdr1"}, Layout: "readwrite", Compression: "zstd"}, "compression is a Btrfs option"},
		{"a degraded option", adoptEnv(), domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdr1"}, Layout: "readwrite", Compression: "zstd,degraded"}, "compression must be"},
		{"compression on the first look", adoptEnv(), domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdp1"}, Mountpoint: "/mnt/x", Compression: "zstd"}, "only valid for adopt_disk readwrite"},
	} {
		_, err := plan(t, c.env, c.req)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

func TestAdoptReadWriteWritesFstab(t *testing.T) {
	p := mustPlan(t, adoptEnv(), adoptReq("/dev/sdr1", "readwrite", ""))
	line := "UUID=" + uuidExtRO + " /mnt/disk3 ext4 defaults,nofail 0 2"
	want := "umount /mnt/disk3\nappend /etc/fstab: " + line + "\nsystemctl daemon-reload\nsystemctl start mnt-disk3.mount"
	if got := script(p); got != want {
		t.Fatalf("plan\n%s\nwant\n%s", got, want)
	}
	warn := strings.Join(p.Warnings, " ")
	for _, w := range []string{"This writes to the disk", "block-level parity", "full parity check"} {
		if !strings.Contains(warn, w) {
			t.Errorf("the plan does not say %q: %q", w, warn)
		}
	}
	if p.Destructive || p.ConfirmPhrase != "use disk3" {
		t.Errorf("%+v", p)
	}
	undo := script(domain.StoragePlan{Steps: p.Undo})
	if undo != "remove /etc/fstab: "+line+"\nsystemctl daemon-reload\numount /mnt/disk3" {
		t.Errorf("undo is not remove the line and unmount:\n%s", undo)
	}

	// Btrfs keeps the compression asked for, and never mounts degraded.
	e := adoptEnv()
	e.disks["sdp1"] = blockDev{Path: "/dev/sdp1", Name: "sdp1", Type: "part", Size: 4 * tb, FSType: "btrfs", Label: "disk1", UUID: uuidBtrfs, Mountpoints: []string{"/mnt/disk1"}}
	sdp := e.disks["sdp"]
	sdp.Children = []blockDev{e.disks["sdp1"]}
	e.disks["sdp"] = sdp
	e.mounts = append(e.mounts, procMount{Source: "/dev/sdp1", Target: "/mnt/disk1", FSType: "btrfs", Options: []string{"ro", "rescue=nologreplay"}})
	p = mustPlan(t, e, domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdp"}, Layout: "readwrite", Compression: "zstd:3"})
	if !strings.Contains(script(p), "append /etc/fstab: UUID="+uuidBtrfs+" /mnt/disk1 btrfs defaults,nofail,compress=zstd:3 0 0") || strings.Contains(script(p), "degraded") {
		t.Errorf("btrfs line:\n%s", script(p))
	}
}

func TestReleaseDisk(t *testing.T) {
	// The read-only look is taken back with an unmount.
	p := mustPlan(t, adoptEnv(), domain.StorageOpRequest{Action: "release_disk", Kind: "disk", Devices: []string{"/dev/sdr"}})
	if got := script(p); got != "umount /mnt/disk3" || p.Destructive {
		t.Errorf("release of a look:\n%s", got)
	}
	// A disk in use: the fstab line goes too.
	p = mustPlan(t, adoptEnv(), domain.StorageOpRequest{Action: "release_disk", Kind: "disk", Devices: []string{"/dev/sdk2x1"}})
	want := "systemctl stop mnt-disk6.mount\nremove /etc/fstab: UUID=" + uuidKeep2 + " /mnt/disk6 xfs defaults,nofail 0 2\nsystemctl daemon-reload"
	if got := script(p); got != want {
		t.Errorf("release of a disk in use:\n%s\nwant\n%s", got, want)
	}
	// Not while a pool or the array uses it.
	e := adoptEnv()
	e.mergerfs = []mergerFSMount{{Name: "user", Mountpoint: "/mnt/user", Branches: []string{"/mnt/disk5", "/mnt/disk6"}, Mounted: true}}
	if _, err := plan(t, e, domain.StorageOpRequest{Action: "release_disk", Kind: "disk", Devices: []string{"/dev/sdk2x"}}); err == nil || !strings.Contains(err.Error(), "in mergerfs pool user") {
		t.Errorf("a pool's disk was released: %v", err)
	}
	e = adoptEnv()
	e.files[snapRAIDConfPath] = "parity /mnt/parity1/snapraid.parity\ncontent /mnt/disk6/snapraid.content\ndata d1 /mnt/disk6/\n"
	if _, err := plan(t, e, domain.StorageOpRequest{Action: "release_disk", Kind: "disk", Devices: []string{"/dev/sdk2x"}}); err == nil || !strings.Contains(err.Error(), "part of the SnapRAID array") {
		t.Errorf("an array's disk was released: %v", err)
	}
	if _, err := plan(t, adoptEnv(), domain.StorageOpRequest{Action: "release_disk", Kind: "disk", Devices: []string{"/dev/sdp1"}}); err == nil || !strings.Contains(err.Error(), "not in use") {
		t.Errorf("an unmounted disk was released: %v", err)
	}
}

// keepReq is a SnapRAID array over the two disks in use, kept, with a blank
// 2 TB parity disk... made 4 TB here so parity covers them.
func keepReq(keep ...string) domain.StorageOpRequest {
	return domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdk1x", "/dev/sdk2x"}, Keep: keep, ParityDevices: []string{"/dev/sdz"}}
}

func keepEnv() *fakeEnv {
	e := adoptEnv()
	z := e.disks["sdz"]
	z.Size, z.Model, z.Serial = 4*tb, "Seagate IronWolf", "ZPARITY1"
	e.disks["sdz"] = z
	return e
}

func TestSnapRAIDKeepsAdoptedDisks(t *testing.T) {
	p := mustPlan(t, keepEnv(), keepReq("/dev/sdk1x", "/dev/sdk2x"))
	s := script(p)
	for _, bad := range []string{"/dev/sdk1x", "/dev/sdk2x", "ata-OLD_sdk"} {
		if strings.Contains(s, bad) {
			t.Errorf("a kept disk is touched (%s):\n%s", bad, s)
		}
	}
	for _, want := range []string{
		"mkfs.ext4 -q -U 11111111-1111-4111-8111-111111111111 -m 0 -T largefile4 /dev/disk/by-id/ata-BIG_sdz",
		"data disk5 /mnt/disk5/\ndata disk6 /mnt/disk6/",
		"content /var/snapraid/snapraid.content\ncontent /mnt/disk5/snapraid.content\ncontent /mnt/disk6/snapraid.content",
		"/mnt/disk5:/mnt/disk6 /srv/array fuse.mergerfs",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("plan lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "snapraid sync") {
		t.Errorf("the first sync is the person's to start:\n%s", s)
	}
	fates := []string{}
	for _, d := range p.Disks {
		fates = append(fates, d.Role+":"+d.Fate)
	}
	if !slices.Equal(fates, []string{"data:kept", "data:kept", "parity:erased"}) || !p.Destructive {
		t.Errorf("disks: %v destructive %v", fates, p.Destructive)
	}
	warn := strings.Join(p.Warnings, "\n")
	for _, w := range []string{
		"Kept as is, data disk at /mnt/disk5: WD Red Plus, 4.0 TB, serial SER-sdk1x",
		"ERASED, parity disk: Seagate IronWolf, 4.0 TB, serial ZPARITY1 (/dev/disk/by-id/ata-BIG_sdz)",
	} {
		if !strings.Contains(warn, w) {
			t.Errorf("warnings lack %q:\n%s", w, warn)
		}
	}

	// Already joined by their own mergerfs pool: no second pool.
	e := keepEnv()
	e.mergerfs = []mergerFSMount{{Name: "user", Mountpoint: "/mnt/user", Branches: []string{"/mnt/disk5", "/mnt/disk6"}, Mounted: true}}
	p = mustPlan(t, e, keepReq("/dev/sdk1x", "/dev/sdk2x"))
	if strings.Contains(script(p), "fuse.mergerfs") || !strings.Contains(p.Summary, "mergerfs pool user already joins them at /mnt/user") {
		t.Errorf("joined disks got a second pool: %s\n%s", p.Summary, script(p))
	}
	e.mergerfs[0].Branches = []string{"/mnt/disk5"}
	if _, err := plan(t, e, keepReq("/dev/sdk1x", "/dev/sdk2x")); err == nil || !strings.Contains(err.Error(), "add it to the pool first") {
		t.Errorf("half-joined disks: %v", err)
	}
}

func TestSnapRAIDNeverFormatsADiskWithFiles(t *testing.T) {
	for _, c := range []struct {
		name string
		env  func() *fakeEnv
		req  domain.StorageOpRequest
		want string
	}{
		{"a data disk with files that is not kept", keepEnv, keepReq("/dev/sdk1x"), "/dev/sdk2x holds files (XFS disk6): it can only be kept as it is, never formatted"},
		{"an unmounted disk with files", keepEnv, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdp"}, ParityDevices: []string{"/dev/sdz"}}, "/dev/sdp holds files (Btrfs disk1)"},
		{"a parity disk with files", keepEnv, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdk1x"}, Keep: []string{"/dev/sdk1x"}, ParityDevices: []string{"/dev/sdq"}}, "/dev/sdq holds files (XFS disk2): a parity disk is formatted"},
		{"a kept disk still read-only", keepEnv, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdr"}, Keep: []string{"/dev/sdr"}, ParityDevices: []string{"/dev/sdz"}}, "mounted read-only at /mnt/disk3: start using it first"},
		{"a kept disk that is not mounted", keepEnv, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdp"}, Keep: []string{"/dev/sdp"}, ParityDevices: []string{"/dev/sdz"}}, "must be mounted once"},
		{"a kept disk fstab does not mount", func() *fakeEnv {
			e := keepEnv()
			e.files[fstabPath] = ""
			return e
		}, keepReq("/dev/sdk1x", "/dev/sdk2x"), "/etc/fstab does not mount it there"},
		{"a kept disk with an old content file", func() *fakeEnv {
			e := keepEnv()
			e.dirs["/mnt/disk5/snapraid.content"] = dirState{Exists: true, NonemptyFile: true}
			return e
		}, keepReq("/dev/sdk1x", "/dev/sdk2x"), "left from an old SnapRAID array"},
		{"a kept Btrfs filesystem across disks", func() *fakeEnv {
			e := keepEnv()
			e.btrfsUUID[uuidKeep1] = btrfsInfo{UUID: uuidKeep1, Devices: []string{"/dev/sdk1x1", "/dev/sdc"}}
			return e
		}, keepReq("/dev/sdk1x", "/dev/sdk2x"), "must be on this disk alone"},
		{"a kept blank disk", keepEnv, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdb"}, Keep: []string{"/dev/sdb"}, ParityDevices: []string{"/dev/sdz"}}, "must hold exactly one filesystem"},
		{"keep of a device that is not a data disk", keepEnv, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdb"}, Keep: []string{"/dev/sdz"}, ParityDevices: []string{"/dev/sdz"}}, "not one of the data devices"},
	} {
		_, err := plan(t, c.env(), c.req)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

// A plan made while a disk was blank is refused when, by the time it runs,
// the disk holds files: the plan is built again from the disks as they are.
func TestStaleSnapRAIDPlanIsRefusedWhenADiskGotFiles(t *testing.T) {
	e := keepEnv()
	plans := newStoragePlans()
	req := domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdk1x", "/dev/sdb"}, Keep: []string{"/dev/sdk1x"}, ParityDevices: []string{"/dev/sdz"}}
	p, err := plans.make(e, req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script(p), "mkfs.ext4 -q -U") || p.Disks[1].Fate != "erased" {
		t.Fatalf("the blank disk is not formatted: %+v", p.Disks)
	}
	sdb := e.disks["sdb"]
	sdb.FSType, sdb.Label, sdb.UUID = "xfs", "photos", "abcdabcd-0000-4000-8000-abcdabcdabcd"
	e.disks["sdb"] = sdb
	_, err = plans.take(e, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase})
	if err == nil || !strings.Contains(err.Error(), "no longer safe to run") || !strings.Contains(err.Error(), "/dev/sdb holds files (XFS photos)") {
		t.Fatalf("a stale plan ran: %v", err)
	}
	// A plan is only ever run by its id, as it was made: there is no way to
	// hand diskyardd steps of one's own.
	if _, err := plans.take(e, domain.ExecutePlanRequest{PlanID: "forged", ConfirmPhrase: "create array"}); err == nil {
		t.Fatal("a plan nobody made ran")
	}
}

// The executor checks the device itself before any mkfs: even a plan that
// names a disk with files is stopped before it formats.
func TestMkfsRefusesADeviceWithASignature(t *testing.T) {
	old := mkfsTargetBlank
	defer func() { mkfsTargetBlank = old }()
	var checked []string
	mkfsTargetBlank = func(_ context.Context, dev string) error {
		checked = append(checked, dev)
		return errors.New("refusing to format " + dev + ": it holds a xfs signature now; nothing was formatted")
	}
	err := runStorageStep(context.Background(), domain.StorageStep{Program: "mkfs.ext4", Args: []string{"-q", "-U", "x", "/dev/disk/by-id/ata-OLD_sdq"}}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "nothing was formatted") || !slices.Equal(checked, []string{"/dev/disk/by-id/ata-OLD_sdq"}) {
		t.Fatalf("mkfs ran on a disk with files: %v %v", err, checked)
	}

	for _, c := range []struct {
		out  string
		code int
		want string
		err  bool
	}{
		{"", 2, "", false},
		{"DEVNAME=/dev/sdq\nUUID=x\nTYPE=xfs\n", 0, "xfs", false},
		{"DEVNAME=/dev/sdq\nPTUUID=x\nPTTYPE=gpt\n", 0, "", false},
		{"", 4, "", true},
	} {
		got, err := blkidSignature(c.out, c.code)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("blkid %q exit %d: %q %v", c.out, c.code, got, err)
		}
	}
}

// mdadm --run and zpool -f do not look at the disks, so the executor does.
func TestPoolDisksAreCheckedBeforeTheToolRuns(t *testing.T) {
	old := mkfsTargetBlank
	defer func() { mkfsTargetBlank = old }()
	disks := []string{"/dev/sdb", "/dev/sdz"}
	e := newFakeEnv()
	e.zfs["twos"] = zfsPoolInfo{Vdevs: []string{"mirror-0"}, Members: make([]domain.PoolMember, 2)}
	for _, req := range []domain.StorageOpRequest{
		{Action: "create_pool", Kind: "mdadm", Pool: "md100", Layout: "raid1", Devices: disks},
		{Action: "create_pool", Kind: "zfs", Pool: "a", Layout: "mirror", Devices: disks},
		{Action: "add_disk", Kind: "zfs", Pool: "twos", Layout: "mirror", Devices: disks},
	} {
		step := mustPlan(t, e, req).Steps[0]
		want := step.Args[len(step.Args)-2:]
		if got := mustBeBlank(step); !slices.Equal(got, want) {
			t.Errorf("%s %v: checks %q, want %q", step.Program, step.Args, got, want)
		}
		refusal := errors.New("it holds a xfs signature now")
		mkfsTargetBlank = func(_ context.Context, dev string) error {
			if dev == want[1] {
				return refusal
			}
			return nil
		}
		if err := runStorageStep(context.Background(), step, &strings.Builder{}); !errors.Is(err, refusal) {
			t.Errorf("%s %v ran on a disk with files: %v", step.Program, step.Args, err)
		}
	}
	for _, cmd := range []string{
		"zpool replace a /dev/sdb /dev/sdc", "zpool attach a /dev/sdb /dev/sdc", "zpool import -d /dev/disk/by-id a",
		"mdadm /dev/md0 --add /dev/sdb", "mdadm /dev/md0 --re-add /dev/sdb", "wipefs -a /dev/sdb",
	} {
		f := strings.Fields(cmd)
		if got := mustBeBlank(domain.StorageStep{Program: f[0], Args: f[1:]}); got != nil {
			t.Errorf("%s: checks %q", cmd, got)
		}
	}
}

func TestMergerFSRefusesAReadOnlyLook(t *testing.T) {
	e := adoptEnv()
	e.files[fstabPath] += "UUID=" + uuidExtRO + " /mnt/disk3 ext4 defaults,nofail 0 2\n"
	_, err := plan(t, e, domain.StorageOpRequest{Action: "create_pool", Kind: "mergerfs", Pool: "user", Branches: []string{"/mnt/disk3"}, Mountpoint: "/mnt/user"})
	if err == nil || !strings.Contains(err.Error(), "/mnt/disk3 is mounted read-only, to look at its files: start using it first") {
		t.Fatalf("a read-only look joined a pool: %v", err)
	}
}

func TestInventoryReportsDisksWithFiles(t *testing.T) {
	e := adoptEnv()
	tree, _ := e.BlockTree()
	disks := disksFromTree(tree, nil)
	assignDiskUsage(disks, tree, nil, usageEnv{})
	assignDiskFilesystems(disks, tree, e.mounts, e.files[fstabPath])
	by := map[string]domain.Disk{}
	for _, d := range disks {
		by[d.Name] = d
	}
	p := by["sdp"]
	if !p.HasFiles || p.Available || len(p.Filesystems) != 1 {
		t.Fatalf("sdp: %+v", p)
	}
	if f := p.Filesystems[0]; f.Device != "/dev/sdp1" || f.FSType != "btrfs" || f.Label != "disk1" || f.UUID != uuidBtrfs || f.SizeBytes != 4*tb || f.Mountpoint != "" || !f.Adoptable {
		t.Errorf("sdp1: %+v", f)
	}
	if f := by["sdq"].Filesystems; len(f) != 1 || f[0].Device != "/dev/sdq" || f[0].FSType != "xfs" {
		t.Errorf("a filesystem on the whole disk: %+v", f)
	}
	if f := by["sdr"].Filesystems[0]; f.Mountpoint != "/mnt/disk3" || !f.ReadOnly || f.InFstab {
		t.Errorf("a read-only look: %+v", f)
	}
	if f := by["sdk2x"].Filesystems[0]; f.Mountpoint != "/mnt/disk6" || f.ReadOnly || !f.InFstab {
		t.Errorf("a disk in use: %+v", f)
	}
	if f := by["sds"].Filesystems[0]; f.Adoptable {
		t.Errorf("ntfs is offered for taking over: %+v", f)
	}
	if by["sda"].HasFiles || by["sdb"].HasFiles || !by["sdb"].Available {
		t.Errorf("system or blank disk: %+v %+v", by["sda"], by["sdb"])
	}
	// The other disk of a mounted multi-device Btrfs shows it mounted.
	e.disks["sdt1"] = blockDev{Path: "/dev/sdt1", Name: "sdt1", Type: "part", FSType: "btrfs", UUID: uuidMulti, Mountpoints: []string{"/mnt/cache"}}
	sdt := e.disks["sdt"]
	sdt.Children = []blockDev{e.disks["sdt1"]}
	e.disks["sdt"] = sdt
	tree, _ = e.BlockTree()
	disks = disksFromTree(tree, nil)
	assignDiskFilesystems(disks, tree, nil, "")
	for _, d := range disks {
		if d.Name == "sdu" && d.Filesystems[0].Mountpoint != "/mnt/cache" {
			t.Errorf("sdu: %+v", d.Filesystems)
		}
	}
}

// The demo machine walks the whole way: a disk with files is looked at
// read-only, put to use, joined in a pool, and kept as a SnapRAID data
// disk; Wipe and a format are refused all along.
func TestMockAdoptFlow(t *testing.T) {
	ctx := context.Background()
	m := NewMock()
	m.ensureStorage().opTime = time.Millisecond
	// A machine with no SnapRAID array yet.
	m.ensureStorage().files[snapRAIDConfPath] = ""
	disk := func() domain.Disk {
		rep, _ := m.InspectStorage(ctx)
		return reportDisk(t, rep, "sdh")
	}
	d := disk()
	if !d.HasFiles || d.Available || len(d.Filesystems) != 1 || d.Filesystems[0].Mountpoint != "" || !d.Filesystems[0].Adoptable {
		t.Fatalf("the disk with files: %+v", d)
	}
	if _, err := m.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "x", Devices: []string{"/dev/sdh"}, ParityDevices: []string{"/dev/sdc"}}); err == nil || !strings.Contains(err.Error(), "never formatted") {
		t.Fatalf("a disk with files was planned for formatting: %v", err)
	}
	execMockPlan(t, m, adoptReq("/dev/sdh", "readonly", "/mnt/disk3"))
	if f := disk().Filesystems[0]; f.Mountpoint != "/mnt/disk3" || !f.ReadOnly || f.InFstab {
		t.Fatalf("after the look: %+v", f)
	}
	if _, err := m.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "create_pool", Kind: "mergerfs", Pool: "user", Branches: []string{"/mnt/disk3"}, Mountpoint: "/srv/user"}); err == nil || !strings.Contains(err.Error(), "mounted read-only") {
		t.Fatalf("a read-only look joined a pool: %v", err)
	}
	execMockPlan(t, m, domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdh"}, Layout: "readwrite", Compression: "zstd:3"})
	if f := disk().Filesystems[0]; f.Mountpoint != "/mnt/disk3" || f.ReadOnly || !f.InFstab {
		t.Fatalf("in use: %+v", f)
	}
	execMockPlan(t, m, domain.StorageOpRequest{Action: "release_disk", Kind: "disk", Devices: []string{"/dev/sdh"}})
	if f := disk().Filesystems[0]; f.Mountpoint != "" || f.InFstab {
		t.Fatalf("released: %+v", f)
	}
	// And again at the same, now empty, folder.
	execMockPlan(t, m, adoptReq("/dev/sdh", "readonly", "/mnt/disk3"))
	execMockPlan(t, m, adoptReq("/dev/sdh", "readwrite", ""))
	p := execMockPlan(t, m, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "x", Devices: []string{"/dev/sdh", "/dev/sdd"}, Keep: []string{"/dev/sdh"}, ParityDevices: []string{"/dev/sdc"}})
	var fates []string
	for _, pd := range p.Disks {
		fates = append(fates, pd.Fate)
	}
	if !slices.Equal(fates, []string{"kept", "erased", "erased"}) {
		t.Fatalf("fates %v", fates)
	}
	if f := disk().Filesystems; len(f) != 1 || f[0].FSType != "btrfs" || f[0].Label != "disk3" || f[0].Mountpoint != "/mnt/disk3" {
		t.Fatalf("the kept disk changed: %+v", f)
	}
}
