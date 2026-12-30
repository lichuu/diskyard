package driver

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// fakeEnv is a machine for planning tests: blank 1 TB disks sdb..sdf (and a
// 2 TB sdz), a system disk sda, and disks in various kinds of use.
type fakeEnv struct {
	unreadable map[string]bool // devices lsblk says nothing about
	disks      map[string]blockDev
	zfsMem     map[string]string
	zfs        map[string]zfsPoolInfo
	md         map[string]mdArrayInfo
	btrfs      map[string]btrfsInfo
	vgs        map[string]vgInfo
	mergerfs   []mergerFSMount
	files      map[string]string
	dirs       map[string]dirState
	missing    map[string]bool // tools that are not installed
	exported   []string
	examine    map[string]string
	busy       map[string]*domain.PoolActivity // kind:pool
	// Placement activation fixtures: what sits under a directory, the
	// machine's root disk, the mergerfs version, and whether systemd runs.
	observed  map[string]domain.ObservedAssignment
	rootDev   uint64
	version   string
	noSystemd bool
	// Adoption fixtures: /proc/mounts, and Btrfs filesystems by UUID.
	mounts    []procMount
	btrfsUUID map[string]btrfsInfo
	// Other mergerfs pools over placement directories.
	pools []placementPool
	// The machine runs NixOS, which makes /etc/fstab and the like itself.
	nixos bool
}

const tb = int64(1_000_204_886_016)

func newFakeEnv() *fakeEnv {
	e := &fakeEnv{
		disks: map[string]blockDev{}, zfsMem: map[string]string{}, zfs: map[string]zfsPoolInfo{},
		md: map[string]mdArrayInfo{}, btrfs: map[string]btrfsInfo{}, vgs: map[string]vgInfo{},
		files: map[string]string{}, dirs: map[string]dirState{}, missing: map[string]bool{}, examine: map[string]string{},
	}
	for _, n := range []string{"sdb", "sdc", "sdd", "sde", "sdf"} {
		e.disks[n] = blockDev{Path: "/dev/" + n, Name: n, Type: "disk", Size: tb, ByID: "/dev/disk/by-id/ata-NEW_" + n}
	}
	e.disks["sdz"] = blockDev{Path: "/dev/sdz", Name: "sdz", Type: "disk", Size: 2 * tb, ByID: "/dev/disk/by-id/ata-BIG_sdz"}
	e.disks["sda"] = blockDev{Path: "/dev/sda", Name: "sda", Type: "disk", Size: tb, Children: []blockDev{
		{Path: "/dev/sda1", Name: "sda1", Type: "part", FSType: "vfat", Mountpoints: []string{"/boot/efi"}},
		{Path: "/dev/sda2", Name: "sda2", Type: "part", FSType: "ext4", Mountpoints: []string{"/"}},
		{Path: "/dev/sda3", Name: "sda3", Type: "part", FSType: "swap", Mountpoints: []string{"[SWAP]"}},
	}}
	e.disks["sdg"] = blockDev{Path: "/dev/sdg", Name: "sdg", Type: "disk", Size: tb, FSType: "ext4"}
	e.disks["sdh"] = blockDev{Path: "/dev/sdh", Name: "sdh", Type: "disk", Size: tb, Children: []blockDev{{Path: "/dev/sdh1", Name: "sdh1", Type: "part", FSType: "zfs_member"}}}
	e.zfsMem["sdh1"] = "tank"
	e.disks["sdi"] = blockDev{Path: "/dev/sdi", Name: "sdi", Type: "disk", Size: tb, FSType: "ext4", Mountpoints: []string{"/mnt/usb"}}
	e.disks["sdk"] = blockDev{Path: "/dev/sdk", Name: "sdk", Type: "disk", Size: tb, FSType: "linux_raid_member", Children: []blockDev{{Path: "/dev/md0", Name: "md0", Type: "raid1"}}}
	e.disks["sdm"] = blockDev{Path: "/dev/sdm", Name: "sdm", Type: "disk", Size: tb, Children: []blockDev{{Path: "/dev/sdm1", Name: "sdm1", Type: "part", FSType: "linux_raid_member"}}}
	e.disks["sdm1"] = blockDev{Path: "/dev/sdm1", Name: "sdm1", Type: "part", Size: tb, FSType: "linux_raid_member"}
	e.disks["zram0"] = blockDev{Path: "/dev/zram0", Name: "zram0", Type: "disk", Size: tb}
	e.disks["sdb1"] = blockDev{Path: "/dev/sdb1", Name: "sdb1", Type: "part", Size: tb}
	return e
}

func (e *fakeEnv) Disk(path string) (blockDev, error) {
	if e.unreadable[path] {
		return blockDev{}, errors.New("lsblk: it gave no answer")
	}
	for _, d := range e.disks {
		if d.Path == path || (d.ByID != "" && d.ByID == path) {
			return d, nil
		}
	}
	return blockDev{}, errNoDevice
}
func (e *fakeEnv) ZFSMembers() map[string]string { return e.zfsMem }

// BlockTree is every whole disk of the fake machine, in name order.
func (e *fakeEnv) BlockTree() ([]blockDev, error) {
	var out []blockDev
	for _, d := range e.disks {
		if d.Type != "part" {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b blockDev) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
func (e *fakeEnv) Mounts() []procMount { return e.mounts }
func (e *fakeEnv) BtrfsUUID(u string) (btrfsInfo, bool) {
	b, ok := e.btrfsUUID[u]
	return b, ok
}
func (e *fakeEnv) ZFSPool(n string) (zfsPoolInfo, bool) {
	p, ok := e.zfs[n]
	return p, ok
}
func (e *fakeEnv) ZFSImportable() []string { return e.exported }
func (e *fakeEnv) MDArray(n string) (mdArrayInfo, bool) {
	a, ok := e.md[n]
	return a, ok
}
func (e *fakeEnv) MDExamineUUID(dev string) string { return e.examine[dev] }
func (e *fakeEnv) Btrfs(n string) (btrfsInfo, bool) {
	b, ok := e.btrfs[n]
	return b, ok
}
func (e *fakeEnv) VG(n string) (vgInfo, bool) {
	v, ok := e.vgs[n]
	return v, ok
}
func (e *fakeEnv) MergerFS() []mergerFSMount { return e.mergerfs }
func (e *fakeEnv) ReadFile(p string) string  { return e.files[p] }
func (e *fakeEnv) Dir(p string) dirState     { return e.dirs[p] }
func (e *fakeEnv) HasTool(t string) bool     { return !e.missing[t] }
func (e *fakeEnv) Systemd() bool             { return !e.noSystemd }
func (e *fakeEnv) MdadmConfPath() string     { return "/etc/mdadm/mdadm.conf" }
func (e *fakeEnv) NixOS() bool               { return e.nixos }
func (e *fakeEnv) CheckWrite(path string) error {
	if e.nixos && nixosFiles[path] != "" {
		return errors.New(path + " is made by the NixOS configuration")
	}
	return nil
}
func (e *fakeEnv) SnapRAIDSyncReady() error { return nil }
func (e *fakeEnv) Activity(kind, pool string) *domain.PoolActivity {
	return e.busy[kind+":"+pool]
}

func plan(t *testing.T, env storageEnv, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	t.Helper()
	if err := req.Validate(); err != nil {
		return domain.StoragePlan{}, err
	}
	return buildStoragePlan(env, req, &planIDs{replay: []string{
		"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444",
		"55555555-5555-4555-8555-555555555555", "66666666-6666-4666-8666-666666666666",
	}})
}

// script renders a plan the way the preview shows it, one line a step.
func script(p domain.StoragePlan) string {
	var out []string
	for _, s := range p.Steps {
		switch s.Op {
		case "":
			out = append(out, s.Program+" "+strings.Join(s.Args, " "))
		case "replace":
			out = append(out, fmt.Sprintf("%s %s: %s => %s", s.Op, s.File, s.Text, s.NewText))
		case "await", "result":
			out = append(out, fmt.Sprintf("%s %s %s %s", s.Op, s.Program, strings.Join(s.Args, " "), s.Text+s.File))
		default:
			out = append(out, fmt.Sprintf("%s %s: %s", s.Op, s.File, s.Text))
		}
	}
	for i := range out {
		out[i] = strings.TrimSpace(out[i])
	}
	return strings.Join(out, "\n")
}

func mustPlan(t *testing.T, env storageEnv, req domain.StorageOpRequest) domain.StoragePlan {
	t.Helper()
	p, err := plan(t, env, req)
	if err != nil {
		t.Fatalf("%+v: %v", req, err)
	}
	return p
}

func wantScript(t *testing.T, p domain.StoragePlan, want string) {
	t.Helper()
	if got := script(p); got != strings.TrimSpace(want) {
		t.Errorf("plan:\n%s\n\nwant:\n%s", got, strings.TrimSpace(want))
	}
}

func TestStoragePlanRefusesUnsafeDisks(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	cases := []struct {
		dev, why string
	}{
		{"/dev/sda", "running system"},
		{"/dev/sdh", "ZFS pool tank"},
		{"/dev/sdi", "mounted at /mnt/usb"},
		{"/dev/sdk", "in use by /dev/md0"},
		{"/dev/sdb1", "not a whole physical disk"},
		{"/dev/zram0", "not a whole physical disk"},
		{"/dev/sdx", "no such device"},
	}
	for _, c := range cases {
		for _, req := range []domain.StorageOpRequest{
			{Action: "wipe_disk", Kind: "disk", Devices: []string{c.dev}},
			{Action: "create_pool", Kind: "btrfs", Pool: "new", Layout: "single", Devices: []string{c.dev}},
			{Action: "create_pool", Kind: "mdadm", Pool: "md9", Devices: []string{"/dev/sdc", c.dev}},
			{Action: "create_pool", Kind: "lvm", Pool: "vg9", Devices: []string{c.dev}},
		} {
			_, err := plan(t, env, req)
			if err == nil || !strings.Contains(err.Error(), c.why) {
				t.Errorf("%s %s on %s: err = %v, want %q", req.Action, req.Kind, c.dev, err, c.why)
			}
		}
	}
	// A disk with old signatures is wiped first, never forced.
	for _, dev := range []string{"/dev/sdg", "/dev/sdm"} {
		_, err := plan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "zfs", Pool: "z", Layout: "single", Devices: []string{dev}})
		if err == nil || !strings.Contains(err.Error(), "wipe it first") {
			t.Errorf("create on %s: err = %v", dev, err)
		}
		if _, err := plan(t, env, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{dev}}); err != nil {
			t.Errorf("an unused disk with old signatures must be wipeable: %v", err)
		}
	}
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "zfs", Pool: "z", Devices: []string{"/dev/sdb", "/dev/disk/by-id/ata-NEW_sdb"}}); err == nil {
		t.Error("one disk named twice accepted")
	}
}

func TestStorageRequestFieldsAreAllowListed(t *testing.T) {
	t.Parallel()
	bad := []domain.StorageOpRequest{
		{Action: "add_disk", Kind: "zfs", Pool: "tank", Layout: "-f", Devices: []string{"/dev/sdc"}},
		{Action: "create_pool", Kind: "btrfs", Pool: "data", Layout: "mirror", Devices: []string{"/dev/sdc", "/dev/sdd"}},
		{Action: "create_pool", Kind: "btrfs", Pool: "data", Layout: "raidz1", Devices: []string{"/dev/sdc", "/dev/sdd"}},
		{Action: "create_pool", Kind: "mdadm", Pool: "data", Layout: "raid1", Devices: []string{"/dev/sdc", "/dev/sdd"}},
		{Action: "create_pool", Kind: "zfs", Pool: "mirror", Devices: []string{"/dev/sdc", "/dev/sdd"}},
		{Action: "create_pool", Kind: "mdadm", Pool: "md1", Filesystem: "-O", Devices: []string{"/dev/sdc", "/dev/sdd"}},
		{Action: "scrub_pool", Kind: "zfs", Pool: "tank", Layout: "single"},
		{Action: "wipe_disk", Kind: "disk", Pool: "x", Devices: []string{"/dev/sdc"}},
		{Action: "create_pool", Kind: "btrfs", Pool: "d", Devices: []string{"/dev/sdc"}, Mountpoint: "/srv/a b"},
		{Action: "create_pool", Kind: "snapraid", Pool: "pool", Devices: []string{"/dev/sdc"}},
		{Action: "fix_array", Kind: "snapraid", Pool: "snapraid", TargetMember: "-d"},
		{Action: "attach_disk", Kind: "btrfs", Pool: "d", TargetMember: "/dev/sdb", Devices: []string{"/dev/sdc"}},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("accepted %+v", r)
		}
	}
}

func TestCreatePoolsAreUsableAndPersistent(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "zfs", Pool: "tank2", Layout: "mirror", Devices: []string{"/dev/sdb", "/dev/sdc"}}), `
zpool create -o ashift=12 -O compression=lz4 -O acltype=posixacl -O xattr=sa -m /mnt/tank2 tank2 mirror /dev/disk/by-id/ata-NEW_sdb /dev/disk/by-id/ata-NEW_sdc`)

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "raid1", Devices: []string{"/dev/sdb", "/dev/sdc"}, Mountpoint: "/srv/media"}), `
mkfs.btrfs -L media -U 11111111-1111-4111-8111-111111111111 -d raid1 -m raid1 /dev/disk/by-id/ata-NEW_sdb /dev/disk/by-id/ata-NEW_sdc
udevadm trigger --action=change --settle /dev/disk/by-id/ata-NEW_sdb /dev/disk/by-id/ata-NEW_sdc
mkdir /srv/media:
append /etc/fstab: UUID=11111111-1111-4111-8111-111111111111 /srv/media btrfs defaults,nofail 0 0
systemctl daemon-reload
systemctl start srv-media.mount`)

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "mdadm", Pool: "md100", Layout: "raid1", Devices: []string{"/dev/sdb", "/dev/sdc"}}), `
mdadm --create /dev/md100 --metadata=1.2 --bitmap=internal --level=1 --raid-devices=2 --uuid=11111111:11114111:81111111:11111111 /dev/disk/by-id/ata-NEW_sdb /dev/disk/by-id/ata-NEW_sdc
wipefs -a /dev/md100
mkfs.ext4 -q -U 22222222-2222-4222-8222-222222222222 /dev/md100
udevadm trigger --action=change --settle /dev/md100
append /etc/mdadm/mdadm.conf: ARRAY /dev/md100 metadata=1.2 UUID=11111111:11114111:81111111:11111111
update-initramfs -u
mkdir /mnt/md100:
append /etc/fstab: UUID=22222222-2222-4222-8222-222222222222 /mnt/md100 ext4 defaults,nofail 0 2
systemctl daemon-reload
systemctl start mnt-md100.mount`)

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "lvm", Pool: "vg1", Filesystem: "xfs", Devices: []string{"/dev/sdb"}}), `
pvcreate /dev/disk/by-id/ata-NEW_sdb
vgcreate vg1 /dev/disk/by-id/ata-NEW_sdb
lvcreate --wipesignatures n -l 100%FREE -n data vg1
wipefs -a /dev/vg1/data
mkfs.xfs -q -m uuid=11111111-1111-4111-8111-111111111111 /dev/vg1/data
udevadm trigger --action=change --settle /dev/vg1/data
mkdir /mnt/vg1:
append /etc/fstab: UUID=11111111-1111-4111-8111-111111111111 /mnt/vg1 xfs defaults,nofail 0 2
systemctl daemon-reload
systemctl start mnt-vg1.mount`)

	// None of them forces a tool past its own checks.
	for _, req := range []domain.StorageOpRequest{
		{Action: "create_pool", Kind: "zfs", Pool: "z", Layout: "single", Devices: []string{"/dev/sdb"}},
		{Action: "create_pool", Kind: "btrfs", Pool: "b", Layout: "single", Devices: []string{"/dev/sdb"}},
		{Action: "create_pool", Kind: "lvm", Pool: "v", Devices: []string{"/dev/sdb"}},
	} {
		for _, s := range mustPlan(t, env, req).Steps {
			for _, a := range s.Args {
				if a == "-f" || a == "-ff" || a == "-y" || a == "--force" || a == "--run" {
					t.Errorf("%s %s: step %s %v forces", req.Action, req.Kind, s.Program, s.Args)
				}
			}
		}
	}
}

func TestCreatePoolRefusesTakenNamesAndMountpoints(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	env.dirs["/srv/full"] = dirState{Exists: true, IsDir: true}
	env.files[fstabPath] = "UUID=x /srv/taken ext4 defaults 0 2\n"
	env.btrfs["media"] = btrfsInfo{}
	env.files["/etc/mdadm/mdadm.conf"] = "ARRAY /dev/md5 metadata=1.2 UUID=a:b:c:d\n"
	for _, c := range []struct {
		req  domain.StorageOpRequest
		want string
	}{
		{domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "x", Layout: "single", Devices: []string{"/dev/sdb"}, Mountpoint: "/srv/full"}, "not empty"},
		{domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "x", Layout: "single", Devices: []string{"/dev/sdb"}, Mountpoint: "/srv/taken"}, "already mounts"},
		{domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "single", Devices: []string{"/dev/sdb"}}, "already exists"},
		{domain.StorageOpRequest{Action: "create_pool", Kind: "mdadm", Pool: "md5", Devices: []string{"/dev/sdb", "/dev/sdc"}}, "already names"},
		{domain.StorageOpRequest{Action: "create_pool", Kind: "mdadm", Pool: "md6", Layout: "raid5", Devices: []string{"/dev/sdb", "/dev/sdc"}}, "at least 3"},
		{domain.StorageOpRequest{Action: "create_pool", Kind: "zfs", Pool: "z", Layout: "single", Devices: []string{"/dev/sdb", "/dev/sdc"}}, "exactly one"},
	} {
		if _, err := plan(t, env, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: err = %v, want %q", c.req, err, c.want)
		}
	}
	env.missing["mkfs.btrfs"] = true
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "y", Layout: "single", Devices: []string{"/dev/sdb"}}); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("missing tool: %v", err)
	}
}

func TestStoragePlansExpireAndAreCheckedAgain(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	s := newStoragePlans()
	now := time.Now()
	s.now = func() time.Time { return now }
	req := domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "single", Devices: []string{"/dev/sdb"}}

	p, err := s.make(env, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: "nope"}); err == nil {
		t.Fatal("wrong phrase accepted")
	}
	if got, err := s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err != nil || script(got) != script(p) {
		t.Fatalf("an unchanged machine must run the plan as shown: %v", err)
	}
	if _, err := s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err == nil {
		t.Fatal("a plan ran twice")
	}

	p, _ = s.make(env, req)
	now = now.Add(storagePlanTTL + time.Second)
	if _, err := s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired plan: %v", err)
	}

	// The disk was mounted after the plan was made.
	p, _ = s.make(env, req)
	d := env.disks["sdb"]
	d.FSType, d.Mountpoints = "ext4", []string{"/mnt/other"}
	env.disks["sdb"] = d
	if _, err := s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err == nil || !strings.Contains(err.Error(), "no longer safe") {
		t.Fatalf("plan on a disk mounted since: %v", err)
	}

	// The kernel name now points at another disk.
	env = newFakeEnv()
	p, _ = s.make(env, req)
	d = env.disks["sdb"]
	d.ByID = "/dev/disk/by-id/ata-OTHER"
	env.disks["sdb"] = d
	if _, err := s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("plan on a disk swapped since: %v", err)
	}
}

// A disk without a /dev/disk/by-id name is known by its kernel name only, which
// another disk may have by the time the plan is confirmed.
func TestAPlanDoesNotRunOnAnotherDiskWithTheSameName(t *testing.T) {
	t.Parallel()
	old := blockDev{Path: "/dev/sdx", Name: "sdx", Type: "disk", Size: 2 * tb, Serial: "OLD", FSType: "ext4", UUID: "u-old"}
	part := func(d blockDev, uuid string) blockDev {
		d.FSType, d.UUID = "", ""
		d.Children = []blockDev{{Path: "/dev/sdx1", Name: "sdx1", Type: "part", Size: tb, FSType: "ext4", UUID: uuid}}
		return d
	}
	blank := blockDev{Path: "/dev/sdx", Name: "sdx", Type: "disk", Size: 2 * tb, Serial: "OLD"}
	wipe := domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sdx"}}
	create := domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "single", Devices: []string{"/dev/sdx"}}
	for _, tc := range []struct {
		name   string
		req    domain.StorageOpRequest
		before blockDev
		change func(*blockDev)
		runs   bool
	}{
		{"the same disk", wipe, old, func(*blockDev) {}, true},
		{"another serial number", wipe, old, func(d *blockDev) { d.Serial = "NEW" }, false},
		{"another size", wipe, old, func(d *blockDev) { d.Size = 8 * tb }, false},
		{"another filesystem", wipe, old, func(d *blockDev) { d.UUID = "u-new" }, false},
		{"another partition", wipe, part(old, "u-old"), func(d *blockDev) { *d = part(*d, "u-new") }, false},
		{"blank, the same", create, blank, func(*blockDev) {}, true},
		{"blank, another serial number", create, blank, func(d *blockDev) { d.Serial = "NEW" }, false},
	} {
		env := newFakeEnv()
		env.disks["sdx"] = tc.before
		s := newStoragePlans()
		p, err := s.make(env, tc.req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		now := tc.before
		tc.change(&now)
		env.disks["sdx"] = now
		_, err = s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase})
		if tc.runs && err != nil || !tc.runs && (err == nil || !strings.Contains(err.Error(), "plan it again") && !strings.Contains(err.Error(), "no longer safe")) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestWipeDiskAlsoWipesPartitions(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	env.disks["sdm"] = blockDev{Path: "/dev/sdm", Name: "sdm", Type: "disk", Size: tb, ByID: "/dev/disk/by-id/ata-OLD", Children: []blockDev{
		{Path: "/dev/sdm1", Name: "sdm1", Type: "part", FSType: "zfs_member"}, {Path: "/dev/sdm9", Name: "sdm9", Type: "part"}}}
	p := mustPlan(t, env, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sdm"}})
	wantScript(t, p, `
wipefs -a /dev/sdm1 /dev/sdm9
wipefs -a /dev/disk/by-id/ata-OLD`)
	if p.ConfirmPhrase != "wipe sdm" || !p.Destructive {
		t.Errorf("plan = %+v", p)
	}
}

func TestAddAttachReplaceActions(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	env.zfs["tank"] = zfsPoolInfo{Mountpoint: "/mnt/tank", Members: []domain.PoolMember{{Name: "ata-OLD-part1", Path: "/dev/disk/by-id/ata-OLD-part1", State: "online"}}}
	env.md["md0"] = mdArrayInfo{Dev: "/dev/md0", Level: "raid5", RaidDisks: 3, ComponentSize: tb / 2, UUID: "aa:bb:cc:dd",
		Members: []mdMember{{Dev: "/dev/sdq", State: "in_sync"}, {Dev: "/dev/sdr", State: "in_sync"}, {Dev: "/dev/sds", State: "faulty"}}}
	env.disks["md0"] = blockDev{Path: "/dev/md0", Name: "md0", Type: "raid5", FSType: "ext4", Mountpoints: []string{"/srv/md"}}

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "attach_disk", Kind: "zfs", Pool: "tank", TargetMember: "ata-OLD-part1", Devices: []string{"/dev/sdb"}}),
		`zpool attach tank /dev/disk/by-id/ata-OLD-part1 /dev/disk/by-id/ata-NEW_sdb`)
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "attach_disk", Kind: "zfs", Pool: "tank", TargetMember: "sdq", Devices: []string{"/dev/sdb"}}); err == nil {
		t.Error("attach to a device outside the pool accepted")
	}

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "add_disk", Kind: "mdadm", Pool: "md0", Devices: []string{"/dev/sdb"}}), `
mdadm /dev/md0 --add /dev/disk/by-id/ata-NEW_sdb
mdadm --grow /dev/md0 --raid-devices=4
await mdadm reshape md0
resize2fs /dev/md0`)
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "add_disk", Kind: "mdadm", Pool: "md0", Layout: "spare", Devices: []string{"/dev/sdb"}}),
		`mdadm /dev/md0 --add /dev/disk/by-id/ata-NEW_sdb`)
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "replace_disk", Kind: "mdadm", Pool: "md0", TargetMember: "/dev/sds", Devices: []string{"/dev/sdb"}}), `
mdadm /dev/md0 --remove /dev/sds
mdadm /dev/md0 --add /dev/disk/by-id/ata-NEW_sdb`)

	// After a reboot a dead member is gone from the array: adding a disk
	// rebuilds onto it, and a member that came back can be re-added.
	deg := env.md["md0"]
	deg.Degraded, deg.Members = 1, deg.Members[:2]
	env.md["md0"] = deg
	p := mustPlan(t, env, domain.StorageOpRequest{Action: "add_disk", Kind: "mdadm", Pool: "md0", Devices: []string{"/dev/sdb"}})
	wantScript(t, p, `mdadm /dev/md0 --add /dev/disk/by-id/ata-NEW_sdb`)
	if !strings.Contains(p.Summary, "Rebuild") {
		t.Errorf("summary = %q", p.Summary)
	}
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "replace_disk", Kind: "mdadm", Pool: "md0", TargetMember: "/dev/sds", Devices: []string{"/dev/sdb"}}),
		`mdadm /dev/md0 --add /dev/disk/by-id/ata-NEW_sdb`)
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "readd_disk", Kind: "mdadm", Pool: "md0", Devices: []string{"/dev/sdm1"}}); err == nil {
		t.Error("re-add of a member of another array accepted")
	}
	env.examine["/dev/sdm1"] = "aa:bb:cc:dd"
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "readd_disk", Kind: "mdadm", Pool: "md0", Devices: []string{"/dev/sdm1"}}),
		`mdadm /dev/md0 --re-add /dev/sdm1`)
	// Neither UUID could be read: that says nothing about the member.
	deg.UUID, env.examine["/dev/sdm1"] = "", ""
	env.md["md0"] = deg
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "readd_disk", Kind: "mdadm", Pool: "md0", Devices: []string{"/dev/sdm1"}}); err == nil {
		t.Error("re-add of a member of an unknown array accepted")
	}
	deg.UUID = "aa:bb:cc:dd"
	env.md["md0"] = deg

	small := env.disks["sdb"]
	small.Size = tb / 4
	env.disks["sdb"] = small
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "add_disk", Kind: "mdadm", Pool: "md0", Devices: []string{"/dev/sdb"}}); err == nil || !strings.Contains(err.Error(), "smaller") {
		t.Errorf("a too small disk: %v", err)
	}
}

func TestMixedDiskArray(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	env.dirs["/mnt/disk1"] = dirState{Exists: true, IsDir: true, Mounted: true}
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "pool", Devices: []string{"/dev/sdb", "/dev/sdz"}, ParityDevices: []string{"/dev/sdc"}}); err == nil || !strings.Contains(err.Error(), "smaller than the largest data disk") {
		t.Errorf("parity smaller than data: %v", err)
	}
	p := mustPlan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "pool", Devices: []string{"/dev/sdb", "/dev/sdc"}, ParityDevices: []string{"/dev/sdz"}})
	wantScript(t, p, `
mkfs.ext4 -q -U 11111111-1111-4111-8111-111111111111 /dev/disk/by-id/ata-NEW_sdb
udevadm trigger --action=change --settle /dev/disk/by-id/ata-NEW_sdb
mkfs.ext4 -q -U 22222222-2222-4222-8222-222222222222 /dev/disk/by-id/ata-NEW_sdc
udevadm trigger --action=change --settle /dev/disk/by-id/ata-NEW_sdc
mkfs.ext4 -q -U 33333333-3333-4333-8333-333333333333 -m 0 -T largefile4 /dev/disk/by-id/ata-BIG_sdz
udevadm trigger --action=change --settle /dev/disk/by-id/ata-BIG_sdz
mkdir /mnt/disk2:
mkdir /mnt/disk3:
mkdir /mnt/parity1:
append /etc/fstab: UUID=11111111-1111-4111-8111-111111111111 /mnt/disk2 ext4 defaults,nofail 0 2
UUID=22222222-2222-4222-8222-222222222222 /mnt/disk3 ext4 defaults,nofail 0 2
UUID=33333333-3333-4333-8333-333333333333 /mnt/parity1 ext4 defaults,nofail 0 2
systemctl daemon-reload
systemctl start mnt-disk2.mount
systemctl start mnt-disk3.mount
systemctl start mnt-parity1.mount
mkdir /var/snapraid:
append /etc/snapraid.conf: # SnapRAID array made by Diskyard
parity /mnt/parity1/snapraid.parity
content /var/snapraid/snapraid.content
content /mnt/disk2/snapraid.content
content /mnt/disk3/snapraid.content
data d2 /mnt/disk2/
data d3 /mnt/disk3/
exclude *.unrecoverable
exclude /lost+found/
exclude /tmp/
mkdir /srv/pool:
append /etc/fstab: /mnt/disk2:/mnt/disk3 /srv/pool fuse.mergerfs allow_other,cache.files=off,category.create=mfs,moveonenospc=true,minfreespace=20G,fsname=pool,nofail,x-systemd.requires-mounts-for=/mnt/disk2,x-systemd.requires-mounts-for=/mnt/disk3 0 0
systemctl daemon-reload
systemctl start srv-pool.mount`)

	// The array as created above, now on the machine.
	env.files[snapRAIDConfPath] = "parity /mnt/parity1/snapraid.parity\ncontent /var/snapraid/snapraid.content\ncontent /mnt/disk2/snapraid.content\ncontent /mnt/disk3/snapraid.content\ndata d2 /mnt/disk2/\ndata d3 /mnt/disk3/\n"
	fst := "UUID=0ld0d2 /mnt/disk2 ext4 defaults,nofail 0 2\n" +
		"/mnt/disk2:/mnt/disk3 /srv/pool fuse.mergerfs allow_other,fsname=pool,nofail,x-systemd.requires-mounts-for=/mnt/disk2,x-systemd.requires-mounts-for=/mnt/disk3 0 0\n"
	env.files[fstabPath] = fst
	env.mergerfs = []mergerFSMount{{Name: "pool", Mountpoint: "/srv/pool", Branches: []string{"/mnt/disk2", "/mnt/disk3"}, Mounted: true}}
	for _, d := range []string{"/mnt/disk2", "/mnt/disk3", "/mnt/parity1"} {
		env.dirs[d] = dirState{Exists: true, IsDir: true, Mounted: true}
	}
	env.disks["sdb"] = blockDev{Path: "/dev/sdb", Name: "sdb", Type: "disk", Size: tb, FSType: "ext4", Mountpoints: []string{"/mnt/disk2"}}

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "add_disk", Kind: "snapraid", Pool: "snapraid", Devices: []string{"/dev/sdd"}}), `
mkfs.ext4 -q -U 11111111-1111-4111-8111-111111111111 /dev/disk/by-id/ata-NEW_sdd
udevadm trigger --action=change --settle /dev/disk/by-id/ata-NEW_sdd
mkdir /mnt/disk4:
append /etc/fstab: UUID=11111111-1111-4111-8111-111111111111 /mnt/disk4 ext4 defaults,nofail 0 2
systemctl daemon-reload
systemctl start mnt-disk4.mount
append /mnt/disk4/.snapraid-disk: SnapRAID data disk d4
append /etc/snapraid.conf: data d4 /mnt/disk4/
branches /srv/pool: +>/mnt/disk4
replace /etc/fstab: /mnt/disk2:/mnt/disk3 /srv/pool fuse.mergerfs allow_other,fsname=pool,nofail,x-systemd.requires-mounts-for=/mnt/disk2,x-systemd.requires-mounts-for=/mnt/disk3 0 0 => /mnt/disk2:/mnt/disk3:/mnt/disk4 /srv/pool fuse.mergerfs allow_other,fsname=pool,nofail,x-systemd.requires-mounts-for=/mnt/disk2,x-systemd.requires-mounts-for=/mnt/disk3,x-systemd.requires-mounts-for=/mnt/disk4 0 0`)

	// The second file of a split parity keeps its folder from being taken.
	conf := env.files[snapRAIDConfPath]
	env.files[snapRAIDConfPath] = strings.Replace(conf, "snapraid.parity\n", "snapraid.parity,/mnt/disk4/snapraid.parity\n", 1)
	if got := script(mustPlan(t, env, domain.StorageOpRequest{Action: "add_disk", Kind: "snapraid", Pool: "snapraid", Devices: []string{"/dev/sdd"}})); !strings.Contains(got, "mkdir /mnt/disk5:") {
		t.Errorf("the new disk went to another folder:\n%s", got)
	}
	env.files[snapRAIDConfPath] = conf

	env.dirs["/mnt/parity1/snapraid.parity"] = dirState{Exists: true, NonemptyFile: true}
	env.dirs["/var/snapraid/snapraid.content"] = dirState{Exists: true, NonemptyFile: true}
	// d2 failed: its disk is gone, the folder is an empty, unmounted mount point.
	env.dirs["/mnt/disk2"] = dirState{Exists: true, IsDir: true, Empty: true}
	p = mustPlan(t, env, domain.StorageOpRequest{Action: "replace_disk", Kind: "snapraid", Pool: "snapraid", TargetMember: "d2", Devices: []string{"/dev/sde"}})
	wantScript(t, p, `
mkfs.ext4 -q -U 11111111-1111-4111-8111-111111111111 /dev/disk/by-id/ata-NEW_sde
udevadm trigger --action=change --settle /dev/disk/by-id/ata-NEW_sde
replace /etc/fstab: UUID=0ld0d2 /mnt/disk2 ext4 defaults,nofail 0 2 => UUID=11111111-1111-4111-8111-111111111111 /mnt/disk2 ext4 defaults,nofail 0 2
systemctl daemon-reload
systemctl start mnt-disk2.mount
snapraid fix -d d2
snapraid check -d d2
copy /mnt/disk2/snapraid.content: /var/snapraid/snapraid.content`)
	if p.ConfirmPhrase != "replace d2" {
		t.Errorf("phrase = %q", p.ConfirmPhrase)
	}

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "remove_disk", Kind: "mergerfs", Pool: "pool", TargetMember: "/mnt/disk3"}), `
branches /srv/pool: -/mnt/disk3
replace /etc/fstab: /mnt/disk2:/mnt/disk3 /srv/pool fuse.mergerfs allow_other,fsname=pool,nofail,x-systemd.requires-mounts-for=/mnt/disk2,x-systemd.requires-mounts-for=/mnt/disk3 0 0 => /mnt/disk2 /srv/pool fuse.mergerfs allow_other,fsname=pool,nofail,x-systemd.requires-mounts-for=/mnt/disk2 0 0`)

	// A line written by hand may give its branches modes and trailing slashes.
	env.files[fstabPath] = "/mnt/disk2=NC,10G:/mnt/disk3/=RW /srv/pool fuse.mergerfs allow_other,fsname=pool,x-systemd.requires-mounts-for=/mnt/disk3 0 0\n"
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "remove_disk", Kind: "mergerfs", Pool: "pool", TargetMember: "/mnt/disk3"}), `
branches /srv/pool: -/mnt/disk3
replace /etc/fstab: /mnt/disk2=NC,10G:/mnt/disk3/=RW /srv/pool fuse.mergerfs allow_other,fsname=pool,x-systemd.requires-mounts-for=/mnt/disk3 0 0 => /mnt/disk2=NC,10G /srv/pool fuse.mergerfs allow_other,fsname=pool 0 0`)
	env.files[fstabPath] = fst

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "fix_array", Kind: "snapraid", Pool: "snapraid", TargetMember: "d3"}), `
snapraid fix -d d3
snapraid check -d d3`)

	if _, err := plan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "pool2", Devices: []string{"/dev/sdd"}, ParityDevices: []string{"/dev/sdz"}}); err == nil {
		t.Error("a second SnapRAID array accepted")
	}

	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "destroy_pool", Kind: "mergerfs", Pool: "pool"}), `
systemctl stop srv-pool.mount
remove /etc/fstab: /mnt/disk2:/mnt/disk3 /srv/pool fuse.mergerfs allow_other,fsname=pool,nofail,x-systemd.requires-mounts-for=/mnt/disk2,x-systemd.requires-mounts-for=/mnt/disk3 0 0
systemctl daemon-reload`)
}

func TestScrubWaitsAndUsesTheRealMountpoint(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	env.btrfs["data"] = btrfsInfo{UUID: "u", Devices: []string{"/dev/sdb"}, Mountpoint: "/srv/data"}
	env.zfs["tank"] = zfsPoolInfo{}
	env.md["md0"] = mdArrayInfo{Dev: "/dev/md0", Level: "raid1"}
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "scrub_pool", Kind: "btrfs", Pool: "data"}), `
btrfs scrub start -B /srv/data
result btrfs  /srv/data`)
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "scrub_pool", Kind: "btrfs", Pool: "data", Mountpoint: "/mnt/data"}), `
btrfs scrub start -B /srv/data
result btrfs  /srv/data`)
	p := mustPlan(t, env, domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "tank"})
	wantScript(t, p, `
zpool scrub tank
await zpool scrub tank`)
	if strings.Join(p.Steps[1].Cancel, " ") != "zpool scrub -s tank" {
		t.Errorf("a ZFS scrub must be stoppable: %+v", p.Steps[1])
	}
	p = mustPlan(t, env, domain.StorageOpRequest{Action: "scrub_pool", Kind: "mdadm", Pool: "md0"})
	wantScript(t, p, `
mdadm --action=check /dev/md0
await mdadm check md0`)
	if strings.Join(p.Steps[1].Cancel, " ") != "mdadm --action=idle /dev/md0" {
		t.Errorf("an md check must be stoppable: %+v", p.Steps[1])
	}
	env.btrfs["data"] = btrfsInfo{UUID: "u", Devices: []string{"/dev/sdb"}}
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "scrub_pool", Kind: "btrfs", Pool: "data"}); err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Errorf("scrub of an unmounted filesystem: %v", err)
	}
}

// A balance moves the data of mostly empty data chunks only, never metadata,
// emptiest first; it is confirmed like a scrub, can be stopped, and waits for
// any other work on the pool. It takes no arguments of its own.
func TestBalancePlan(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	env.btrfs["data"] = btrfsInfo{UUID: "u", Devices: []string{"/dev/sdb", "/dev/sdc"}, Mountpoint: "/srv/data"}
	p := mustPlan(t, env, domain.StorageOpRequest{Action: "balance_pool", Kind: "btrfs", Pool: "data"})
	wantScript(t, p, `
btrfs balance start -dusage=0 /srv/data
btrfs balance start -dusage=10 /srv/data
btrfs balance start -dusage=25 /srv/data`)
	if p.ConfirmPhrase != "balance data" || p.Destructive {
		t.Errorf("confirmation: %q destructive=%v", p.ConfirmPhrase, p.Destructive)
	}
	for _, st := range p.Steps {
		if strings.Join(st.Cancel, " ") != "btrfs balance cancel /srv/data" {
			t.Errorf("a balance must be stoppable: %+v", st)
		}
	}

	env.busy = map[string]*domain.PoolActivity{}
	for _, what := range []string{"balance", "replace", "scrub"} {
		env.busy["btrfs:data"] = &domain.PoolActivity{What: what}
		if _, err := plan(t, env, domain.StorageOpRequest{Action: "balance_pool", Kind: "btrfs", Pool: "data"}); !errors.Is(err, domain.ErrStorageBusy) {
			t.Errorf("balance during a %s: %v", what, err)
		}
	}
	delete(env.busy, "btrfs:data")

	env.btrfs["data"] = btrfsInfo{UUID: "u", Devices: []string{"/dev/sdb"}}
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "balance_pool", Kind: "btrfs", Pool: "data"}); err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Errorf("balance of an unmounted filesystem: %v", err)
	}
	env.btrfs["data"] = btrfsInfo{UUID: "u", Devices: []string{"/dev/sdb"}, Mountpoint: "/srv/data", Incomplete: true}
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "balance_pool", Kind: "btrfs", Pool: "data"}); err == nil || !strings.Contains(err.Error(), "missing devices") {
		t.Errorf("balance with a missing device: %v", err)
	}
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "balance_pool", Kind: "btrfs", Pool: "nosuch"}); err == nil {
		t.Error("balance of a pool that is not there")
	}

	// Nothing a caller sends can reach btrfs as a filter or an option.
	for _, req := range []domain.StorageOpRequest{
		{Action: "balance_pool", Kind: "zfs", Pool: "tank"},
		{Action: "balance_pool", Kind: "btrfs", Pool: "data", Layout: "-musage=50"},
		{Action: "balance_pool", Kind: "btrfs", Pool: "data", TargetMember: "-m"},
		{Action: "balance_pool", Kind: "btrfs", Pool: "data", Devices: []string{"/dev/sdb"}},
		{Action: "balance_pool", Kind: "btrfs", Pool: "data", Mountpoint: "/srv/data"},
		{Action: "balance_pool", Kind: "btrfs", Pool: "-dusage=100"},
	} {
		if err := req.Validate(); err == nil {
			t.Errorf("accepted %+v", req)
		}
	}
}

func TestDestroyExportImport(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	env.files[fstabPath] = "UUID=f1 /srv/md ext4 defaults,nofail 0 2\nUUID=f2 /srv/data btrfs defaults,nofail 0 0\n"
	env.files["/etc/mdadm/mdadm.conf"] = "HOMEHOST <system>\nARRAY /dev/md0 metadata=1.2 UUID=aa:bb:cc:dd\n"
	env.md["md0"] = mdArrayInfo{Dev: "/dev/md0", Level: "raid1", UUID: "aa:bb:cc:dd", Members: []mdMember{{Dev: "/dev/sdq", State: "in_sync"}, {Dev: "/dev/sdr", State: "in_sync"}}}
	env.disks["md0"] = blockDev{Path: "/dev/md0", Name: "md0", Type: "raid1", FSType: "ext4", UUID: "f1", Mountpoints: []string{"/srv/md"}}
	p := mustPlan(t, env, domain.StorageOpRequest{Action: "destroy_pool", Kind: "mdadm", Pool: "md0"})
	wantScript(t, p, `
systemctl stop srv-md.mount
remove /etc/fstab: UUID=f1 /srv/md ext4 defaults,nofail 0 2
systemctl daemon-reload
mdadm --stop /dev/md0
remove /etc/mdadm/mdadm.conf: ARRAY /dev/md0 metadata=1.2 UUID=aa:bb:cc:dd
update-initramfs -u
wipefs -a /dev/sdq /dev/sdr`)
	if strings.Join(p.Mountpoints, ",") != "/srv/md" || p.ConfirmPhrase != "destroy md0" {
		t.Errorf("plan = %+v", p)
	}

	env.btrfs["data"] = btrfsInfo{UUID: "f2", Devices: []string{"/dev/sdb"}}
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "destroy_pool", Kind: "btrfs", Pool: "data"}), `
remove /etc/fstab: UUID=f2 /srv/data btrfs defaults,nofail 0 0
systemctl daemon-reload
wipefs -a /dev/sdb`)

	env.zfs["tank"] = zfsPoolInfo{Mountpoint: "/mnt/tank"}
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "export_pool", Kind: "zfs", Pool: "tank"}), `zpool export tank`)
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "import_pool", Kind: "zfs", Pool: "gone"}); err == nil {
		t.Error("import of a pool that is not there accepted")
	}
	env.exported = []string{"gone"}
	wantScript(t, mustPlan(t, env, domain.StorageOpRequest{Action: "import_pool", Kind: "zfs", Pool: "gone"}), `zpool import gone`)

	// A share on the pool stops the plan.
	shares := []domain.Share{{Name: "docs", Path: "/srv/md/docs"}}
	if err := domain.CheckStoragePlanAgainstShares(p, []string{"/srv"}, shares); err == nil || !strings.Contains(err.Error(), "docs") {
		t.Errorf("destroy under a share: %v", err)
	}
	create := mustPlan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "x", Layout: "single", Devices: []string{"/dev/sdc"}, Mountpoint: "/opt/x"})
	if err := domain.CheckStoragePlanAgainstShares(create, []string{"/srv", "/mnt"}, nil); err == nil {
		t.Error("a pool mounted outside the share roots accepted")
	}
}

func TestEditTextIsIdempotent(t *testing.T) {
	t.Parallel()
	add := domain.StorageStep{Op: "append", File: "/etc/fstab", Text: "a 1\nb 2"}
	once, err := editText("# head\n", add)
	if err != nil {
		t.Fatal(err)
	}
	twice, _ := editText(once, add)
	if once != "# head\na 1\nb 2\n" || twice != once {
		t.Fatalf("once %q twice %q", once, twice)
	}
	if got, _ := editText(once, domain.StorageStep{Op: "remove", Text: "a 1"}); got != "# head\nb 2\n" {
		t.Errorf("remove: %q", got)
	}
	if got, _ := editText("x\n", domain.StorageStep{Op: "remove", Text: "x"}); got != "" {
		t.Errorf("remove last: %q", got)
	}
	rep := domain.StorageStep{Op: "replace", File: "/etc/fstab", Text: "b 2", NewText: "b 3"}
	got, err := editText(once, rep)
	if err != nil || got != "# head\na 1\nb 3\n" {
		t.Fatalf("replace: %q %v", got, err)
	}
	if again, err := editText(got, rep); err != nil || again != got {
		t.Errorf("replace again: %q %v", again, err)
	}
	if _, err := editText("# head\n", rep); err == nil {
		t.Error("replacing a line that is gone must fail")
	}
}

func TestScrubResults(t *testing.T) {
	t.Parallel()
	var log strings.Builder
	if done, err := zpoolScanResult("  scan: scrub in progress since Sun\n", &log); done || err != nil {
		t.Errorf("in progress: %v %v", done, err)
	}
	if done, err := zpoolScanResult("  scan: scrub repaired 0B in 00:00:01 with 0 errors on Sun Dec 13 2026\n", &log); !done || err != nil {
		t.Errorf("clean: %v %v", done, err)
	}
	if done, err := zpoolScanResult("  scan: scrub repaired 0B in 1 days 02:03:04 with 0 errors on Sun Dec 13 2026\n", &log); !done || err != nil {
		t.Fatalf("a scrub of more than a day: %v %v", done, err)
	}
	if _, err := zpoolScanResult("  scan: scrub repaired 128K in 00:00:01 with 0 errors on Sun\n", &log); err == nil {
		t.Error("a scrub that repaired data must fail the job")
	}
	if _, err := zpoolScanResult("  scan: scrub repaired 0B in 00:00:01 with 3 errors on Sun\n", &log); err == nil || !strings.Contains(err.Error(), "3 errors") {
		t.Errorf("errors: %v", err)
	}
	if _, err := zpoolScanResult("  scan: scrub canceled on Sun\n", &log); err == nil {
		t.Error("a cancelled scrub is no success")
	}
	if !strings.Contains(log.String(), "Result: scrub repaired 0B with 0 errors") {
		t.Errorf("log = %q", log.String())
	}

	clean := "UUID: x\n\tdata_extents_scrubbed: 10\n\tread_errors: 0\n\tcsum_errors: 0\n\tverify_errors: 0\n\tsuper_errors: 0\n\tuncorrectable_errors: 0\n\tcorrected_errors: 0\n"
	if err := btrfsScrubResult(clean, &log); err != nil {
		t.Errorf("clean btrfs: %v", err)
	}
	if err := btrfsScrubResult(strings.Replace(strings.Replace(clean, "csum_errors: 0", "csum_errors: 2", 1), "corrected_errors: 0", "corrected_errors: 2", 1), &log); err == nil {
		t.Error("corrected errors must fail the job")
	}
	if err := btrfsScrubResult(strings.Replace(clean, "uncorrectable_errors: 0", "uncorrectable_errors: 1", 1), &log); err == nil || !strings.Contains(err.Error(), "could not correct") {
		t.Errorf("uncorrectable: %v", err)
	}

	dir := t.TempDir()
	write := func(name, v string) {
		t.Helper()
		if err := writeAtomic(dir+"/"+name, []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sync_action", "check")
	if done, _ := mdSyncResult(dir, "check", &log); done {
		t.Error("a running check is not done")
	}
	write("sync_action", "idle")
	write("last_sync_action", "check")
	write("mismatch_cnt", "0")
	if done, err := mdSyncResult(dir, "check", &log); !done || err != nil {
		t.Errorf("clean check: %v %v", done, err)
	}
	write("mismatch_cnt", "256")
	if _, err := mdSyncResult(dir, "check", &log); err == nil || !strings.Contains(err.Error(), "256") {
		t.Errorf("mismatches: %v", err)
	}
}

func TestSystemdUnitPath(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"/srv/media": "srv-media", "/mnt/my-disk": `mnt-my\x2ddisk`, "/mnt/.hidden": `mnt-\x2ehidden`, "/srv/a_b.c": "srv-a_b.c"} {
		if got := systemdUnitPath(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestSnapRAIDRecoverTogether(t *testing.T) {
	t.Parallel()
	e := newFakeEnv()
	e.files[snapRAIDConfPath] = "parity /mnt/p1/p\n2-parity /mnt/p2/p\ncontent /mnt/d1/c\ncontent /mnt/d2/c\ncontent /mnt/d3/c\ndata d1 /mnt/d1/\ndata d2 /mnt/d2/\ndata d3 /mnt/d3/\n"
	for _, mp := range []string{"/mnt/p1", "/mnt/p2", "/mnt/d3"} {
		e.dirs[mp] = dirState{Exists: true, IsDir: true, Mounted: true}
	}
	for _, file := range []string{"/mnt/d3/c", "/mnt/p1/p", "/mnt/p2/p"} {
		e.dirs[file] = dirState{Exists: true, NonemptyFile: true}
	}
	r := domain.StorageOpRequest{Action: "replace_disk", Kind: "snapraid", Pool: "snapraid", TargetMembers: []string{"d2", "d1"}, Devices: []string{"/dev/sdc", "/dev/sdb"}}
	p := mustPlan(t, e, r)
	steps := script(p)
	if strings.Join(p.Mountpoints, ",") != "/mnt/d2,/mnt/d1" || strings.Count(steps, "snapraid fix") != 1 || !strings.Contains(steps, "snapraid fix -d d2 -d d1\nsnapraid check -d d2 -d d1") || strings.Count(steps, ": /mnt/d3/c") != 2 || strings.Contains(steps, "snapraid sync") {
		t.Fatal(steps)
	}
	single := r
	single.TargetMember = "d2"
	single.Devices = single.Devices[:1]
	single.TargetMembers = nil
	if _, err := plan(t, e, single); err == nil {
		t.Fatal("ignored missing d1")
	}
	for _, bad := range [][]string{{"d1", "d1"}, {"d2", "parity"}, {"d1", "d2", "d3"}, {"d1"}} {
		x := r
		x.TargetMembers = bad
		if _, err := plan(t, e, x); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	plans := newStoragePlans()
	preview, err := plans.make(e, r)
	if err != nil {
		t.Fatal(err)
	}
	delete(e.dirs, "/mnt/p2")
	if _, err := plans.takeStored(e, domain.ExecutePlanRequest{PlanID: preview.PlanID, ConfirmPhrase: preview.ConfirmPhrase}); err == nil {
		t.Fatal("accepted loss of parity after preview")
	}
}

// A healthy data disk can be swapped for a smaller one only if its files fit.
func TestSnapRAIDReplaceNeedsRoomForTheFiles(t *testing.T) {
	t.Parallel()
	e := newFakeEnv()
	e.files[snapRAIDConfPath] = "parity /mnt/p1/p\ncontent /mnt/d1/c\ncontent /mnt/d2/c\ndata d1 /mnt/d1/\ndata d2 /mnt/d2/\n"
	for _, mp := range []string{"/mnt/p1", "/mnt/d2"} {
		e.dirs[mp] = dirState{Exists: true, IsDir: true, Mounted: true}
	}
	for _, file := range []string{"/mnt/d2/c", "/mnt/p1/p"} {
		e.dirs[file] = dirState{Exists: true, NonemptyFile: true}
	}
	d, err := e.Disk("/dev/sdb")
	if err != nil {
		t.Fatal(err)
	}
	r := domain.StorageOpRequest{Action: "replace_disk", Kind: "snapraid", Pool: "snapraid", TargetMember: "d1", Devices: []string{"/dev/sdb"}}
	old := dirState{Exists: true, IsDir: true, Mounted: true, Capacity: 4 * d.Size, Used: d.Size / 2}
	e.dirs["/mnt/d1"] = old
	mustPlan(t, e, r)
	for _, used := range []int64{d.Size, d.Size / 1000 * 985, 2 * d.Size} {
		old.Used = used
		e.dirs["/mnt/d1"] = old
		if _, err := plan(t, e, r); err == nil || !strings.Contains(err.Error(), "too small") {
			t.Errorf("%d bytes of files on a disk of %d: %v", used, d.Size, err)
		}
	}
}

func TestMergerFSExistingMounts(t *testing.T) {
	t.Parallel()
	e := newFakeEnv()
	e.files[fstabPath] = "UUID=a /mnt/a ext4 defaults 0 2\nUUID=b /mnt/b ext4 defaults 0 2\n"
	for _, mp := range []string{"/mnt/a", "/mnt/b"} {
		e.dirs[mp] = dirState{Exists: true, IsDir: true, Mounted: true, Capacity: tb}
	}
	r := domain.StorageOpRequest{Action: "create_pool", Kind: "mergerfs", Pool: "media", Mountpoint: "/srv/media", Branches: []string{"/mnt/a", "/mnt/b"}}
	p := mustPlan(t, e, r)
	if p.Destructive || strings.Contains(script(p), "mkfs") || !strings.Contains(script(p), "/mnt/a:/mnt/b /srv/media fuse.mergerfs") {
		t.Fatal(script(p))
	}
	for _, br := range []string{"/", "/mnt/a", "/mnt/missing", "/mnt/a/child", "/srv/media", "/mnt/*", "/mnt/a:foo", "/mnt/../etc"} {
		x := r
		x.Branches = []string{"/mnt/a", br}
		if _, err := plan(t, e, x); err == nil {
			t.Errorf("accepted %s", br)
		}
	}
	r.Devices = []string{"/dev/sdc"}
	if _, err := plan(t, e, r); err == nil {
		t.Fatal("accepted existing branches with a device")
	}
}

// A balance that ran out of room says so; one stopped from elsewhere is not
// reported as done, though btrfs exits 0.
func TestBtrfsBalanceOutcome(t *testing.T) {
	t.Parallel()
	if err := btrfsBalanceOutcome("ERROR: error during balancing '/srv/data': No space left on device\nThere may be more info in syslog - try dmesg | tail\n", 1); err == nil || !strings.Contains(err.Error(), "ran out of space") {
		t.Fatalf("no space: %v", err)
	}
	if err := btrfsBalanceOutcome("balance canceled by user\n", 0); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("cancelled elsewhere: %v", err)
	}
	if err := btrfsBalanceOutcome("", 0); err != nil {
		t.Fatalf("done: %v", err)
	}
	if err := btrfsBalanceOutcome("ERROR: unable to start balance, another exclusive operation 'device replace' in progress\n", 1); err != nil {
		t.Fatalf("other failures are left to the exit status: %v", err)
	}
	if !isBtrfsBalance(domain.StorageStep{Program: "btrfs", Args: []string{"balance", "start", "-dusage=0", "/srv/data"}}) ||
		isBtrfsBalance(domain.StorageStep{Program: "btrfs", Args: []string{"scrub", "start", "-B", "/srv/data"}}) {
		t.Fatal("isBtrfsBalance")
	}
}

// How much a mounted folder holds is also known when no pool may use it.
func TestDirOfAnUnsafeBranchHasItsSize(t *testing.T) {
	d := linuxStorageEnv{}.Dir("/")
	if !d.Mounted {
		t.Skip("/ is not in the mount table")
	}
	if !d.UnsafeBranch || d.Capacity == 0 || d.Used == 0 {
		t.Errorf("%+v", d)
	}
}

// Failing a working disk of an array that has nothing left to lose stops the
// array for good.
func TestReplaceMDKeepsTheLastCopy(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		level           string
		disks, degraded int
		state           string
		refused         bool
	}{
		{"raid1", 2, 0, "in_sync", false},
		{"raid1", 2, 1, "in_sync", true},
		{"raid1", 3, 1, "in_sync,write_mostly", false},
		{"raid1", 3, 2, "in_sync,write_mostly", true},
		{"raid5", 3, 0, "in_sync", false},
		{"raid5", 3, 1, "in_sync", true},
		{"raid5", 3, 1, "spare", false}, // the disk that is being rebuilt
		{"raid5", 3, 1, "faulty", false},
		{"raid6", 5, 1, "in_sync", false},
		{"raid6", 5, 2, "in_sync", true},
		{"raid10", 4, 1, "in_sync", false},
	} {
		env := newFakeEnv()
		env.md["md0"] = mdArrayInfo{Dev: "/dev/md0", Level: c.level, RaidDisks: c.disks, Degraded: c.degraded, Members: []mdMember{{Dev: "/dev/sdq", State: c.state}, {Dev: "/dev/sdr", State: "in_sync"}}}
		_, err := buildStoragePlan(env, domain.StorageOpRequest{Action: "replace_disk", Kind: "mdadm", Pool: "md0", TargetMember: "/dev/sdq", Devices: []string{"/dev/sdd"}}, &planIDs{})
		if refused := err != nil && strings.Contains(err.Error(), "would lose its data without /dev/sdq"); refused != c.refused || (err != nil && !refused) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestDestroyNeedsToKnowWhatUsesTheDevice(t *testing.T) {
	env := newFakeEnv()
	env.btrfs["md9"] = btrfsInfo{Devices: []string{"/dev/sdb", "/dev/sdc"}}
	env.vgs["md9"] = vgInfo{LVs: []lvInfo{{Name: "files", Path: "/dev/md9/files"}}}
	env.md["md9"] = mdArrayInfo{Dev: "/dev/md9"}
	kinds := map[string]string{"btrfs": "/dev/sdc", "lvm": "/dev/md9/files", "mdadm": "/dev/md9"}
	for kind, dev := range kinds {
		env.unreadable = map[string]bool{dev: true}
		p, err := plan(t, env, domain.StorageOpRequest{Action: "destroy_pool", Kind: kind, Pool: "md9"})
		if err == nil || !strings.Contains(err.Error(), dev) {
			t.Errorf("%s with an unreadable device: %v\n%s", kind, err, script(p))
		}
	}
	// A volume that is not active has no device, and nothing can use it.
	env.unreadable = nil
	p, err := plan(t, env, domain.StorageOpRequest{Action: "destroy_pool", Kind: "lvm", Pool: "md9"})
	if err != nil || !strings.Contains(script(p), "vgremove --yes md9") {
		t.Errorf("a group with an inactive volume: %v\n%s", err, script(p))
	}
}

// mdadm and ZFS take disks of different sizes only when told to: mdadm asks,
// and nobody is there to answer.
func TestPoolsOfUnequalDisks(t *testing.T) {
	t.Parallel()
	env := newFakeEnv()
	env.disks["sdy"] = blockDev{Path: "/dev/sdy", Name: "sdy", Type: "disk", Size: tb - tb/1000}
	env.zfs["twos"] = zfsPoolInfo{Vdevs: []string{"mirror-0", "mirror-1"}, Members: make([]domain.PoolMember, 4)}
	env.zfs["extra"] = zfsPoolInfo{Vdevs: []string{"mirror-0"}, Members: make([]domain.PoolMember, 3)}
	env.zfs["fives"] = zfsPoolInfo{Vdevs: []string{"raidz1-0"}, Members: make([]domain.PoolMember, 2)}
	const forced = "uses only 931.5 GiB of each"
	for _, tc := range []struct {
		action, kind, pool, layout string
		devices                    []string
		want                       string // the start of the command
		warning                    string
	}{
		{"create_pool", "zfs", "a", "mirror", []string{"/dev/sdz", "/dev/sdb"}, "zpool create -f -o", forced},
		{"create_pool", "zfs", "a", "raidz1", []string{"/dev/sdb", "/dev/sdc", "/dev/sdy"}, "zpool create -f -o", "uses only 930.6 GiB of each"},
		{"create_pool", "zfs", "a", "mirror", []string{"/dev/sdb", "/dev/sdc"}, "zpool create -o", ""},
		{"add_disk", "zfs", "twos", "single", []string{"/dev/sdb", "/dev/sdz"}, "zpool add twos", ""},
		{"add_disk", "zfs", "twos", "mirror", []string{"/dev/sdb", "/dev/sdz"}, "zpool add -f twos", forced},
		{"add_disk", "zfs", "twos", "mirror", []string{"/dev/sdb", "/dev/sdc"}, "zpool add twos", ""},
		// ZFS still has a say where the pool is not all alike.
		{"add_disk", "zfs", "twos", "mirror", []string{"/dev/sdb", "/dev/sdc", "/dev/sdz"}, "zpool add twos", ""},
		{"add_disk", "zfs", "extra", "mirror", []string{"/dev/sdb", "/dev/sdz"}, "zpool add extra", ""},
		{"add_disk", "zfs", "fives", "mirror", []string{"/dev/sdb", "/dev/sdz"}, "zpool add fives", ""},
		{"create_pool", "mdadm", "md100", "raid1", []string{"/dev/sdb", "/dev/sdz"}, "mdadm --create", forced},
		{"create_pool", "mdadm", "md100", "raid1", []string{"/dev/sdb", "/dev/sdy"}, "mdadm --create", ""},
	} {
		p := mustPlan(t, env, domain.StorageOpRequest{Action: tc.action, Kind: tc.kind, Pool: tc.pool, Layout: tc.layout, Devices: tc.devices})
		first, _, _ := strings.Cut(strings.TrimSpace(script(p)), "\n")
		if !strings.HasPrefix(first, tc.want) || strings.Contains(first, " --run ") != (tc.kind == "mdadm" && tc.warning != "") {
			t.Errorf("%s %s with %v: %s", tc.action, tc.pool, tc.devices, first)
		}
		if got := strings.Join(p.Warnings, " "); strings.Contains(got, "differ in size") != (tc.warning != "") || !strings.Contains(got, tc.warning) {
			t.Errorf("%s %s with %v: warnings %q", tc.action, tc.pool, tc.devices, got)
		}
	}
}
