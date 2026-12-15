package driver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func reportDisk(t *testing.T, rep domain.StorageReport, name string) domain.Disk {
	t.Helper()
	for _, d := range rep.Disks {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("disk %q not found in storage report", name)
	return domain.Disk{}
}

func execMockPlan(t *testing.T, m *MockHost, req domain.StorageOpRequest) domain.StoragePlan {
	t.Helper()
	ctx := context.Background()
	p, err := m.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatalf("PlanStorageOp(%+v): %v", req, err)
	}
	var log strings.Builder
	if err := m.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}, &log); err != nil {
		t.Fatalf("ExecuteStoragePlan(%s): %v\n%s", p.Summary, err, log.String())
	}
	return p
}

func TestMockHostStorageTreeTransitions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := NewMock()

	// Initial inventory: only sdc and sdd are blank and available.
	rep, err := m.InspectStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, avail := range []string{"sdc", "sdd"} {
		d := reportDisk(t, rep, avail)
		if !d.Available || d.InUseBy != "" {
			t.Errorf("initial %s: Available=%v InUseBy=%q, want true / empty", avail, d.Available, d.InUseBy)
		}
	}
	for _, busy := range []string{"nvme0n1", "sda", "sdb", "sde", "sdf", "sdg"} {
		d := reportDisk(t, rep, busy)
		if d.Available || d.InUseBy == "" {
			t.Errorf("initial %s: Available=%v InUseBy=%q, want false / non-empty", busy, d.Available, d.InUseBy)
		}
	}

	// Unsafe and missing disks are rejected against the tree-based inventory.
	for _, c := range []struct {
		dev, want string
	}{
		{"/dev/nvme0n1", "running system"},
		{"/dev/sda", "ZFS pool tank"},
		{"/dev/sde", "mounted at /mnt/disk1"},
		{"/dev/sr0", "not a whole physical disk"},
		{"/dev/zram0", "not a whole physical disk"},
		{"/dev/sdz", "no such device"},
	} {
		if _, err := m.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{c.dev}}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("wipe_disk %s: err = %v, want %q", c.dev, err, c.want)
		}
	}

	// Btrfs create -> disks become unavailable -> destroy -> disks become available again.
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "raid1",
		Devices: []string{"/dev/sdc", "/dev/sdd"}, Mountpoint: "/srv/films",
	})
	rep, _ = m.InspectStorage(ctx)
	for _, name := range []string{"sdc", "sdd"} {
		d := reportDisk(t, rep, name)
		if d.Available || !strings.Contains(d.InUseBy, "media") {
			t.Errorf("after btrfs create %s: Available=%v InUseBy=%q", name, d.Available, d.InUseBy)
		}
	}
	if _, err := m.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sdc"}}); err == nil {
		t.Error("wipe_disk on mounted btrfs disk accepted")
	}
	execMockPlan(t, m, domain.StorageOpRequest{Action: "destroy_pool", Kind: "btrfs", Pool: "media"})
	rep, _ = m.InspectStorage(ctx)
	for _, name := range []string{"sdc", "sdd"} {
		d := reportDisk(t, rep, name)
		if !d.Available || d.InUseBy != "" {
			t.Errorf("after btrfs destroy %s: Available=%v InUseBy=%q", name, d.Available, d.InUseBy)
		}
	}

	// ZFS create (single) -> attach -> export -> import -> export -> wipe -> available again.
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "create_pool", Kind: "zfs", Pool: "archive", Layout: "single",
		Devices: []string{"/dev/sdc"}, Mountpoint: "/mnt/archive",
	})
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "attach_disk", Kind: "zfs", Pool: "archive",
		TargetMember: "sdc", Devices: []string{"/dev/sdd"},
	})
	rep, _ = m.InspectStorage(ctx)
	for _, name := range []string{"sdc", "sdd"} {
		d := reportDisk(t, rep, name)
		if d.Available || !strings.Contains(d.InUseBy, "archive") {
			t.Errorf("after zfs attach %s: Available=%v InUseBy=%q", name, d.Available, d.InUseBy)
		}
	}
	execMockPlan(t, m, domain.StorageOpRequest{Action: "export_pool", Kind: "zfs", Pool: "archive"})
	rep, _ = m.InspectStorage(ctx)
	for _, name := range []string{"sdc", "sdd"} {
		d := reportDisk(t, rep, name)
		if d.Available {
			t.Errorf("exported pool disk %s must not be available until wiped", name)
		}
	}
	if _, err := m.PlanStorageOp(ctx, domain.StorageOpRequest{
		Action: "create_pool", Kind: "btrfs", Pool: "reused", Layout: "single", Devices: []string{"/dev/sdc"},
	}); err == nil || !strings.Contains(err.Error(), "wipe it first") {
		t.Errorf("create on exported ZFS disk: err = %v", err)
	}
	execMockPlan(t, m, domain.StorageOpRequest{Action: "import_pool", Kind: "zfs", Pool: "archive"})
	execMockPlan(t, m, domain.StorageOpRequest{Action: "export_pool", Kind: "zfs", Pool: "archive"})
	execMockPlan(t, m, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sdc"}})
	execMockPlan(t, m, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sdd"}})
	rep, _ = m.InspectStorage(ctx)
	for _, name := range []string{"sdc", "sdd"} {
		d := reportDisk(t, rep, name)
		if !d.Available || d.InUseBy != "" {
			t.Errorf("after wipe %s: Available=%v InUseBy=%q", name, d.Available, d.InUseBy)
		}
	}

	// mdadm create -> destroy -> available again.
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "create_pool", Kind: "mdadm", Pool: "md100", Layout: "raid1",
		Devices: []string{"/dev/sdc", "/dev/sdd"}, Mountpoint: "/mnt/md100",
	})
	rep, _ = m.InspectStorage(ctx)
	if d := reportDisk(t, rep, "sdc"); d.Available {
		t.Errorf("mdadm member sdc marked available")
	}
	execMockPlan(t, m, domain.StorageOpRequest{Action: "destroy_pool", Kind: "mdadm", Pool: "md100"})
	rep, _ = m.InspectStorage(ctx)
	if d := reportDisk(t, rep, "sdc"); !d.Available || d.InUseBy != "" {
		t.Errorf("after mdadm destroy sdc: Available=%v InUseBy=%q", d.Available, d.InUseBy)
	}

	// LVM create -> add_disk -> destroy -> available again.
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "create_pool", Kind: "lvm", Pool: "vg1",
		Devices: []string{"/dev/sdc"}, Mountpoint: "/mnt/vg1",
	})
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "add_disk", Kind: "lvm", Pool: "vg1", Devices: []string{"/dev/sdd"},
	})
	rep, _ = m.InspectStorage(ctx)
	if d := reportDisk(t, rep, "sdd"); d.Available {
		t.Errorf("lvm member sdd marked available")
	}
	execMockPlan(t, m, domain.StorageOpRequest{Action: "destroy_pool", Kind: "lvm", Pool: "vg1"})
	rep, _ = m.InspectStorage(ctx)
	if d := reportDisk(t, rep, "sdd"); !d.Available || d.InUseBy != "" {
		t.Errorf("after lvm destroy sdd: Available=%v InUseBy=%q", d.Available, d.InUseBy)
	}

	// Revalidation on MockHost: if another plan consumes sdc before execution,
	// the stale plan is refused.
	stale, err := m.PlanStorageOp(ctx, domain.StorageOpRequest{
		Action: "create_pool", Kind: "btrfs", Pool: "p1", Layout: "single",
		Devices: []string{"/dev/sdc"}, Mountpoint: "/mnt/p1",
	})
	if err != nil {
		t.Fatal(err)
	}
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "create_pool", Kind: "btrfs", Pool: "p2", Layout: "single",
		Devices: []string{"/dev/sdc"}, Mountpoint: "/mnt/p2",
	})
	if err := m.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: stale.PlanID, ConfirmPhrase: stale.ConfirmPhrase}, nil); err == nil || !strings.Contains(err.Error(), "no longer safe") {
		t.Errorf("stale plan after disk was taken: err = %v, want 'no longer safe'", err)
	}
}

func TestLinuxStoragePlanRejectsMissingAndUnsafeDisks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := NewLinux()

	// Missing device on Linux must be rejected for every disk-taking action.
	missing := "/dev/diskyard_nonexistent_test_disk"
	for _, req := range []domain.StorageOpRequest{
		{Action: "wipe_disk", Kind: "disk", Devices: []string{missing}},
		{Action: "create_pool", Kind: "zfs", Pool: "ztest", Layout: "single", Devices: []string{missing}},
		{Action: "create_pool", Kind: "btrfs", Pool: "btest", Layout: "single", Devices: []string{missing}},
		{Action: "create_pool", Kind: "mdadm", Pool: "md99", Layout: "raid1", Devices: []string{missing, "/dev/diskyard_nonexistent_test_disk2"}},
		{Action: "create_pool", Kind: "lvm", Pool: "vgtest", Devices: []string{missing}},
	} {
		if _, err := h.PlanStorageOp(ctx, req); err == nil {
			t.Errorf("LinuxHost.PlanStorageOp(%s %s) accepted missing disk %s", req.Action, req.Kind, missing)
		}
	}

	// Non-disk device (/dev/null) and invalid paths must be rejected on Linux.
	for _, dev := range []string{"/dev/null", "/etc/passwd"} {
		if _, err := h.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{dev}}); err == nil {
			t.Errorf("LinuxHost.PlanStorageOp(wipe_disk) accepted %s", dev)
		}
	}

	// Read-only and zero-size disks are unsafe and must be rejected both at
	// planning time and upon revalidation.
	env := newFakeEnv()
	ro := env.disks["sdb"]
	ro.RO = true
	env.disks["sdb"] = ro
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sdb"}}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("read-only disk wipe: err = %v", err)
	}
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "ro", Layout: "single", Devices: []string{"/dev/sdb"}}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("read-only disk create: err = %v", err)
	}

	zero := env.disks["sdc"]
	zero.Size = 0
	env.disks["sdc"] = zero
	if _, err := plan(t, env, domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sdc"}}); err == nil || !strings.Contains(err.Error(), "size 0") {
		t.Errorf("zero-size disk wipe: err = %v", err)
	}

	// Revalidation must reject a disk that disappears or becomes read-only
	// between planning and execution.
	env = newFakeEnv()
	s := newStoragePlans()
	req := domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "reval", Layout: "single", Devices: []string{"/dev/sdb"}}
	p, err := s.make(env, req)
	if err != nil {
		t.Fatal(err)
	}
	delete(env.disks, "sdb")
	if _, err := s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err == nil || !strings.Contains(err.Error(), "no longer safe") || !strings.Contains(err.Error(), "no such device") {
		t.Errorf("revalidation on missing disk: err = %v", err)
	}

	env = newFakeEnv()
	p, err = s.make(env, req)
	if err != nil {
		t.Fatal(err)
	}
	ro = env.disks["sdb"]
	ro.RO = true
	env.disks["sdb"] = ro
	if _, err := s.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err == nil || !strings.Contains(err.Error(), "no longer safe") || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("revalidation on read-only disk: err = %v", err)
	}
}

func TestParseStorageLsblkTreeModernAndLegacy(t *testing.T) {
	t.Parallel()
	modern := `{"blockdevices":[{"path":"/dev/sda","name":"sda","type":"disk","size":1000204886016,"ro":false,"fstype":null,"uuid":null,"mountpoints":[null],"serial":"S1","children":[{"path":"/dev/sda1","name":"sda1","type":"part","size":536870912,"ro":false,"fstype":"vfat","uuid":"ABCD","mountpoints":["/boot/efi"]}]}]}`
	devs, err := parseLsblkTree(modern)
	if err != nil || len(devs) != 1 {
		t.Fatalf("modern: %v %+v", err, devs)
	}
	if devs[0].Size != 1000204886016 || devs[0].RO || len(devs[0].Mountpoints) != 0 || len(devs[0].Children) != 1 || devs[0].Children[0].Mountpoints[0] != "/boot/efi" {
		t.Fatalf("modern parsed unexpectedly: %+v", devs[0])
	}

	legacy := `{"blockdevices":[{"path":"/dev/sdb","name":"sdb","type":"disk","size":"2000398934016","ro":"1","fstype":"ext4","uuid":"u-1","mountpoint":"/mnt/old","serial":"S2"}]}`
	devs, err = parseLsblkTree(legacy)
	if err != nil || len(devs) != 1 {
		t.Fatalf("legacy: %v %+v", err, devs)
	}
	if devs[0].Size != 2000398934016 || !devs[0].RO || devs[0].UUID != "u-1" || len(devs[0].Mountpoints) != 1 || devs[0].Mountpoints[0] != "/mnt/old" {
		t.Fatalf("legacy parsed unexpectedly: %+v", devs[0])
	}
}

func reportPool(t *testing.T, rep domain.StorageReport, kind, name string) domain.Pool {
	t.Helper()
	for _, p := range rep.Pools {
		if p.Kind == kind && p.Name == name {
			return p
		}
	}
	t.Fatalf("pool %s/%s not found in storage report", kind, name)
	return domain.Pool{}
}

func TestMockHostApplyStoragePlanEmptyDevicesSafe(t *testing.T) {
	t.Parallel()
	m := NewMock()
	// None of these should panic when Devices is empty.
	for _, tc := range []struct {
		req  domain.StorageOpRequest
		plan domain.StoragePlan
	}{
		{req: domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk"}},
		{req: domain.StorageOpRequest{Action: "add_disk", Kind: "snapraid", Pool: "snapraid"}},
		{req: domain.StorageOpRequest{Action: "add_disk", Kind: "mergerfs", Pool: "storage"}},
		{req: domain.StorageOpRequest{Action: "replace_disk", Kind: "snapraid", Pool: "snapraid"}, plan: domain.StoragePlan{Mountpoints: []string{"/mnt/disk1"}}},
		{req: domain.StorageOpRequest{Action: "replace_disk", Kind: "zfs", Pool: "tank", TargetMember: "sda"}},
	} {
		m.applyStoragePlan(tc.req, tc.plan)
	}
}

func TestMockHostSnapRAIDReplaceDiskSingleAndDual(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Single-disk replace_disk through PlanStorageOp + ExecuteStoragePlan.
	m := NewMock()
	m.SetStorageOpTime(time.Millisecond)
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "replace_disk", Kind: "snapraid", Pool: "snapraid",
		TargetMember: "d1", Devices: []string{"/dev/sdc"},
	})
	rep, err := m.InspectStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d := reportDisk(t, rep, "sde"); !d.Available || d.InUseBy != "" {
		t.Errorf("old d1 (sde): Available=%v InUseBy=%q, want available", d.Available, d.InUseBy)
	}
	if d := reportDisk(t, rep, "sdc"); d.Available || !strings.Contains(d.InUseBy, "/mnt/disk1") {
		t.Errorf("new d1 (sdc): Available=%v InUseBy=%q, want /mnt/disk1", d.Available, d.InUseBy)
	}
	if d := reportDisk(t, rep, "sdf"); d.Available || !strings.Contains(d.InUseBy, "/mnt/disk2") {
		t.Errorf("untouched d2 (sdf): Available=%v InUseBy=%q, want /mnt/disk2", d.Available, d.InUseBy)
	}

	// Dual-disk replace_disk: paired mountpoints and devices swap both disks.
	m2 := NewMock()
	m2.applyStoragePlan(
		domain.StorageOpRequest{
			Action: "replace_disk", Kind: "snapraid", Pool: "snapraid",
			Devices: []string{"/dev/sdc", "/dev/sdd"},
		},
		domain.StoragePlan{Mountpoints: []string{"/mnt/disk1", "/mnt/disk2"}},
	)
	rep, err = m2.InspectStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, freed := range []string{"sde", "sdf"} {
		if d := reportDisk(t, rep, freed); !d.Available || d.InUseBy != "" {
			t.Errorf("dual replace freed %s: Available=%v InUseBy=%q, want available", freed, d.Available, d.InUseBy)
		}
	}
	if d := reportDisk(t, rep, "sdc"); d.Available || !strings.Contains(d.InUseBy, "/mnt/disk1") {
		t.Errorf("dual replace new d1 (sdc): Available=%v InUseBy=%q, want /mnt/disk1", d.Available, d.InUseBy)
	}
	if d := reportDisk(t, rep, "sdd"); d.Available || !strings.Contains(d.InUseBy, "/mnt/disk2") {
		t.Errorf("dual replace new d2 (sdd): Available=%v InUseBy=%q, want /mnt/disk2", d.Available, d.InUseBy)
	}
}

func TestMockHostMergerFSBranchesAndSingleDevice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// create_pool mergerfs with existing mounts (zero devices).
	m := NewMock()
	execMockPlan(t, m, domain.StorageOpRequest{Action: "destroy_pool", Kind: "mergerfs", Pool: "storage"})
	execMockPlan(t, m, domain.StorageOpRequest{Action: "create_pool", Kind: "mergerfs", Pool: "media", Mountpoint: "/srv/media-union", Branches: []string{"/mnt/disk1"}})
	execMockPlan(t, m, domain.StorageOpRequest{Action: "add_disk", Kind: "mergerfs", Pool: "media", Branches: []string{"/mnt/disk2"}})
	rep, err := m.InspectStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := reportPool(t, rep, "mergerfs", "media")
	if p.Mountpoint != "/srv/media-union" || p.Layout != "union (2 branches)" || p.CanScrub || !p.CanModify {
		t.Errorf("created mergerfs pool: %+v", p)
	}
	if len(p.Members) != 2 || p.Members[0].Path != "/mnt/disk1" || p.Members[1].Path != "/mnt/disk2" {
		t.Errorf("created mergerfs members: %+v", p.Members)
	}
	if want := int64(2 * 4_000_787_030_016); p.SizeBytes != want || p.FreeBytes != want {
		t.Errorf("created mergerfs size/free = %d/%d, want %d", p.SizeBytes, p.FreeBytes, want)
	}
	// Existing mounts and blank disks stay untouched.
	if d := reportDisk(t, rep, "sde"); d.Available || !strings.Contains(d.InUseBy, "/mnt/disk1") {
		t.Errorf("existing mount sde disturbed: Available=%v InUseBy=%q", d.Available, d.InUseBy)
	}
	if d := reportDisk(t, rep, "sdc"); !d.Available {
		t.Errorf("blank disk sdc unexpectedly consumed")
	}

	// Single-device mergerfs add_disk path still works end-to-end.
	m3 := NewMock()
	execMockPlan(t, m3, domain.StorageOpRequest{
		Action: "add_disk", Kind: "mergerfs", Pool: "storage", Devices: []string{"/dev/sdc"},
	})
	rep, _ = m3.InspectStorage(ctx)
	st3 := reportPool(t, rep, "mergerfs", "storage")
	if st3.Layout != "union (3 branches)" || len(st3.Members) != 3 {
		t.Errorf("after single-device mergerfs add_disk: %+v", st3)
	}
	if d := reportDisk(t, rep, "sdc"); d.Available {
		t.Errorf("single-device mergerfs add_disk left sdc available")
	}
}

// A balance on the demo machine: it shows as the pool's activity, holds the
// pool as a scrub does, and frees unallocated space when it ends.
func TestMockBtrfsBalance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := NewMock()
	execMockPlan(t, m, domain.StorageOpRequest{
		Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "raid1",
		Devices: []string{"/dev/sdc", "/dev/sdd"}, Mountpoint: "/srv/films",
	})
	pool := func() domain.Pool {
		t.Helper()
		rep, _ := m.InspectStorage(ctx)
		for _, p := range rep.Pools {
			if p.Kind == "btrfs" && p.Name == "media" {
				return p
			}
		}
		t.Fatal("no pool media")
		return domain.Pool{}
	}
	before := pool().Allocation
	if before == nil || before.MetadataProfile != "raid1" || before.UnallocatedBytes <= 0 || before.MetadataAllocatableBytes <= 0 {
		t.Fatalf("a new Btrfs pool's allocation: %+v", before)
	}

	m.SetStorageOpTime(time.Minute)
	balance := domain.StorageOpRequest{Action: "balance_pool", Kind: "btrfs", Pool: "media"}
	p, err := m.PlanStorageOp(ctx, balance)
	if err != nil {
		t.Fatal(err)
	}
	op, err := m.StartStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for pool().Activity == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if a := pool().Activity; a == nil || a.What != "balance" {
		t.Fatalf("activity while balancing: %+v", a)
	}
	for _, req := range []domain.StorageOpRequest{balance, {Action: "scrub_pool", Kind: "btrfs", Pool: "media"}} {
		if _, err := m.PlanStorageOp(ctx, req); !errors.Is(err, domain.ErrStorageBusy) {
			t.Errorf("%s while balancing: %v", req.Action, err)
		}
	}
	if _, err := m.StopStorageOperation(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	m.SetStorageOpTime(time.Millisecond)
	execMockPlan(t, m, balance)
	if after := pool().Allocation; after.UnallocatedBytes <= before.UnallocatedBytes {
		t.Fatalf("unallocated after a balance: %d, before %d", after.UnallocatedBytes, before.UnallocatedBytes)
	}
}
