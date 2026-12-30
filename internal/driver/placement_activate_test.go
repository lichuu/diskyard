package driver

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// The activation fixtures sit on the machine placement_view_test.go draws: an
// SSD at /mnt/fast and an array at /mnt/array, each one ext4 on a disk with a
// serial, plus the machine's own root disk (device 99) that nothing may be
// built on.
func activationObs(dir, mountPoint, dev string, device uint64) domain.ObservedAssignment {
	name := strings.TrimPrefix(dev, "/dev/")
	return domain.ObservedAssignment{
		ApprovedAssignment: domain.ApprovedAssignment{
			DirPath: dir, MountPoint: mountPoint, MountSource: dev,
			FSType: "ext4", FSUUID: fmt.Sprintf("aaaa1111-2222-4333-8444-%012x", len(dir)),
			PoolKind: "single",
			Members: []domain.AssignmentMember{{
				KernelName: name, DevicePath: dev,
				ByID: "/dev/disk/by-id/ata-TEST_" + name, Serial: "SER" + name, SizeBytes: tb,
			}},
			DirDevice: device, DirInode: 100 + device,
		},
		Found: true, OwnMount: dir == mountPoint,
	}
}

func activationEnv() *fakeEnv {
	env := newFakeEnv()
	env.files["/proc/mounts"] = placementTestMounts
	env.version = "mergerfs v2.40.2"
	env.rootDev = 99
	env.observed = map[string]domain.ObservedAssignment{
		"/mnt/fast/imports":  activationObs("/mnt/fast/imports", "/mnt/fast", "/dev/nvme0n1", 7),
		"/mnt/array/imports": activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8),
	}
	return env
}

func activateReq() domain.StorageOpRequest {
	rule := placementTestRule()
	return domain.StorageOpRequest{Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{Proposed: &rule, RuleID: "01RULE", Revision: 1}}
}

// The methods that make a machine activatable; the fixtures answer from the
// fields activationEnv sets.
func (e *fakeEnv) observePlacementDir(dirPath string) (domain.ObservedAssignment, error) {
	dir := filepath.Clean(dirPath)
	if o, ok := e.observed[dir]; ok {
		return o, nil
	}
	return domain.ObservedAssignment{ApprovedAssignment: domain.ApprovedAssignment{DirPath: dir}}, nil
}

func (e *fakeEnv) placementMountTable() string { return e.files["/proc/mounts"] }

func (e *fakeEnv) placementMergerFSVersion() string { return e.version }

func (e *fakeEnv) placementRootDevice() (uint64, error) { return e.rootDev, nil }

func (e *fakeEnv) placementPools([]string, string, string) ([]placementPool, error) {
	return e.pools, nil
}

// plainEnv hides the activation methods: a machine that cannot read the
// storage under a directory must refuse, not plan blind.
type plainEnv struct{ storageEnv }

func TestPlacementActivatePlan(t *testing.T) {
	env := activationEnv()
	p, err := plan(t, env, activateReq())
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if p.ConfirmPhrase != "activate /srv/imports" {
		t.Errorf("confirm phrase: %q", p.ConfirmPhrase)
	}
	if p.Summary == "" || !strings.Contains(p.Summary, "/srv/imports") {
		t.Errorf("summary: %q", p.Summary)
	}
	fstabLine := "/mnt/fast/imports:/mnt/array/imports /srv/imports fuse.mergerfs " +
		"allow_other,category.create=ff,minfreespace=16777216,moveonenospc=false,fsname=placement-01RULE,nofail," +
		"x-systemd.requires-mounts-for=/mnt/fast,x-systemd.requires-mounts-for=/mnt/array 0 0"
	wantScript(t, p, fmt.Sprintf(`
mkdir /srv/imports:
append /etc/fstab: %s
systemctl daemon-reload
systemctl start srv-imports.mount
verifyview /srv/imports: placement-01RULE`, fstabLine))
	if got := script(domain.StoragePlan{Steps: p.Undo}); got != strings.TrimSpace(fmt.Sprintf(`
systemctl stop srv-imports.mount
remove /etc/fstab: %s
rmdir /srv/imports:`, fstabLine)) {
		t.Errorf("undo steps:\n%s", got)
	}
	if len(p.Mountpoints) != 1 || p.Mountpoints[0] != "/srv/imports" {
		t.Errorf("mountpoints: %v", p.Mountpoints)
	}
	// The plan records, per branch, the storage it read: this is what the
	// caller persists with the rule as the approved assignment.
	wantObs := []domain.ObservedAssignment{env.observed["/mnt/fast/imports"], env.observed["/mnt/array/imports"]}
	if len(p.ApprovedAssignments) != 2 {
		t.Fatalf("approved assignments: %+v", p.ApprovedAssignments)
	}
	for i, a := range p.ApprovedAssignments {
		w := wantObs[i].ApprovedAssignment
		if a.DirPath != w.DirPath || a.FSUUID != w.FSUUID || a.DirDevice != w.DirDevice || a.DirInode != w.DirInode || a.MountPoint != w.MountPoint {
			t.Errorf("assignment %d: %+v, want %+v", i, a, w)
		}
	}

	// Without systemd the machine mounts from the fstab line it just wrote,
	// and the undo unmounts the same way.
	env.noSystemd = true
	p, err = plan(t, env, activateReq())
	if err != nil {
		t.Fatalf("plan (no systemd): %v", err)
	}
	wantScript(t, p, fmt.Sprintf(`
mkdir /srv/imports:
append /etc/fstab: %s
mount /srv/imports
verifyview /srv/imports: placement-01RULE`, fstabLine))
	if got := script(domain.StoragePlan{Steps: p.Undo}); !strings.Contains(got, "umount /srv/imports") {
		t.Errorf("undo without systemd:\n%s", got)
	}
}

func TestPlacementActivateKeepsAFolderItDidNotMake(t *testing.T) {
	env := activationEnv()
	env.dirs["/srv/imports"] = dirState{Exists: true, IsDir: true, Empty: true}
	p, err := plan(t, env, activateReq())
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	for _, s := range p.Undo {
		if s.Op == "rmdir" {
			t.Errorf("undo would remove a folder the plan did not create: %+v", s)
		}
	}
}

func TestPlacementActivateRefusals(t *testing.T) {
	type mutate func(*fakeEnv)
	cases := []struct {
		name   string
		change mutate
		want   string
	}{
		{name: "not saved yet", change: nil, want: "rule id"},
		{name: "invalid rule", change: nil, want: "direction"},
		{name: "branch is not there", change: func(e *fakeEnv) { delete(e.observed, "/mnt/array/imports") }, want: "not a folder that is there"},
		{name: "branch on a network mount", change: func(e *fakeEnv) {
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.Problem = "the filesystem at /mnt/array is not on a block device this machine can name"
			e.observed["/mnt/array/imports"] = o
		}, want: "not on a block device"},
		{name: "branch read-only", change: func(e *fakeEnv) {
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.ReadOnly = true
			e.observed["/mnt/array/imports"] = o
		}, want: "read-only"},
		{name: "branch pool degraded", change: func(e *fakeEnv) {
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.PoolDegraded = true
			e.observed["/mnt/array/imports"] = o
		}, want: "devices gone"},
		{name: "branch member gone", change: func(e *fakeEnv) {
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.Members[0].Absent = true
			e.observed["/mnt/array/imports"] = o
		}, want: "missing a device"},
		{name: "branch uuid on two devices", change: func(e *fakeEnv) {
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.Clones = []string{"/dev/sdb1"}
			e.observed["/mnt/array/imports"] = o
		}, want: "cannot be told"},
		{name: "branch filesystem without an id", change: func(e *fakeEnv) {
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.FSUUID = ""
			e.observed["/mnt/array/imports"] = o
		}, want: "no id of its own"},
		{name: "branch on the machine's own disk", change: func(e *fakeEnv) {
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.DirDevice = 99
			e.observed["/mnt/array/imports"] = o
		}, want: "own disk"},
		{name: "both branches the same storage", change: func(e *fakeEnv) {
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.DirDevice = 7
			e.observed["/mnt/array/imports"] = o
		}, want: "same storage"},
		{name: "branches on one filesystem's two subvolumes", change: func(e *fakeEnv) {
			// Btrfs subvolumes of one filesystem are separate devices carrying
			// one filesystem UUID: the device number alone misses them.
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.FSUUID = e.observed["/mnt/fast/imports"].FSUUID
			e.observed["/mnt/array/imports"] = o
		}, want: "same storage"},
		{name: "branches on two datasets of one pool", change: func(e *fakeEnv) {
			// ZFS datasets of one pool have their own GUIDs but sit on one pool.
			f := e.observed["/mnt/fast/imports"]
			f.PoolKind, f.PoolID = "zfs", "zfs-pool-guid-1"
			e.observed["/mnt/fast/imports"] = f
			o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
			o.PoolKind, o.PoolID = "zfs", "zfs-pool-guid-1"
			e.observed["/mnt/array/imports"] = o
		}, want: "same storage"},
		{name: "client path is not empty", change: func(e *fakeEnv) {
			e.dirs["/srv/imports"] = dirState{Exists: true, IsDir: true}
		}, want: "not empty"},
		{name: "client path is a file", change: func(e *fakeEnv) {
			e.dirs["/srv/imports"] = dirState{Exists: true}
		}, want: "not a folder"},
		{name: "client path is mounted", change: func(e *fakeEnv) {
			e.dirs["/srv/imports"] = dirState{Exists: true, IsDir: true, Mounted: true}
		}, want: "already mounted"},
		{name: "client path is in fstab", change: func(e *fakeEnv) {
			e.files["/etc/fstab"] = "none /srv/imports tmpfs defaults 0 0\n"
		}, want: "already mounts something"},
		{name: "branch inside another merged view", change: func(e *fakeEnv) {
			e.files["/proc/mounts"] = strings.Replace(placementTestMounts,
				"/dev/nvme0n1 /mnt/fast ext4", "view /mnt/fast fuse.mergerfs", 1)
			delete(e.observed, "/mnt/fast/imports")
			delete(e.observed, "/mnt/fast/imports")
			e.observed["/mnt/fast/imports"] = activationObs("/mnt/fast/imports", "/mnt/fast", "/dev/nvme0n1", 7)
		}, want: "cannot be built on another view"},
		{name: "per-tier floors with an unknown mergerfs", change: func(e *fakeEnv) {
			e.version = "mergerfs vunknown"
		}, want: "cannot read a mergerfs version"},
		{name: "per-tier floors on an old mergerfs", change: func(e *fakeEnv) {
			e.version = "mergerfs v2.30.0"
		}, want: "cannot hold a different free-space floor"},
		{name: "machine cannot observe storage", change: nil, want: "cannot read the storage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := activationEnv()
			if tc.change != nil {
				tc.change(env)
			}
			req := activateReq()
			if tc.name == "not saved yet" {
				req.Placement.RuleID, req.Placement.Revision = "", 0
			}
			if tc.name == "invalid rule" {
				r := *req.Placement.Proposed
				r.Direction = ""
				req.Placement.Proposed = &r
			}
			if tc.name == "per-tier floors with an unknown mergerfs" || tc.name == "per-tier floors on an old mergerfs" {
				r := *req.Placement.Proposed
				r.Secondary.ReserveBytes = 8 << 20 // different floors need a per-branch floor
				req.Placement.Proposed = &r
			}
			var err error
			if tc.name == "machine cannot observe storage" {
				_, err = plan(t, plainEnv{env}, req)
			} else {
				_, err = plan(t, env, req)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// One tier is one ordered list of directories on one logical pool: branches
// of the same tier may sit on the same storage, while two tiers never may.
func TestPlacementActivateSameStorageWithinOneTier(t *testing.T) {
	activate := func(env *fakeEnv, dirs ...string) (domain.StoragePlan, error) {
		r := placementTestRule()
		r.Secondary = nil
		r.Direction = "off"
		r.Primary.Directories = dirs
		req := domain.StorageOpRequest{Kind: "placement", Action: "activate",
			Placement: &domain.PlacementRequest{Proposed: &r, RuleID: "01RULE", Revision: 1}}
		return plan(t, env, req)
	}

	// Two folders of one mount: the tier is one pool, so they are one storage.
	env := activationEnv()
	env.observed["/mnt/fast/other"] = activationObs("/mnt/fast/other", "/mnt/fast", "/dev/nvme0n1", 7)
	if p, err := activate(env, "/mnt/fast/imports", "/mnt/fast/other"); err != nil {
		t.Fatalf("two branches of one tier on one mount: %v", err)
	} else if len(p.ApprovedAssignments) != 2 {
		t.Fatalf("approved assignments: %+v", p.ApprovedAssignments)
	}

	// Two mounts of one filesystem inside one tier: same filesystem UUID,
	// separate device numbers — still one tier, still one pool.
	env2 := activationEnv()
	env2.files["/proc/mounts"] = placementTestMounts + "/dev/sdb1 /mnt/tank ext4 rw,noatime 0 2\n"
	other := activationObs("/mnt/tank/imports", "/mnt/tank", "/dev/sdb1", 9)
	other.FSUUID = env2.observed["/mnt/fast/imports"].FSUUID
	env2.observed["/mnt/tank/imports"] = other
	if _, err := activate(env2, "/mnt/fast/imports", "/mnt/tank/imports"); err != nil {
		t.Fatalf("two branches of one tier on two mounts of one filesystem: %v", err)
	}

	// The same two storages split across two tiers are still refused: that is
	// the case the check exists for.
	env3 := activationEnv()
	env3.observed["/mnt/fast/other"] = activationObs("/mnt/fast/other", "/mnt/fast", "/dev/nvme0n1", 7)
	env3.files["/proc/mounts"] = placementTestMounts + "/dev/sdb1 /mnt/tank ext4 rw,noatime 0 2\n"
	same := activationObs("/mnt/tank/imports", "/mnt/tank", "/dev/sdb1", 9)
	same.FSUUID = env3.observed["/mnt/fast/imports"].FSUUID
	env3.observed["/mnt/tank/imports"] = same
	r := placementTestRule()
	r.Primary.Directories = []string{"/mnt/fast/imports", "/mnt/fast/other"}
	r.Secondary = &domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20}
	req := domain.StorageOpRequest{Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{Proposed: &r, RuleID: "01RULE", Revision: 1}}
	if _, err := plan(t, env3, req); err == nil || !strings.Contains(err.Error(), "same storage") {
		t.Fatalf("cross-tier branches on one filesystem: %v", err)
	}
}

// Between plan and run the machine is read again; a branch whose storage went
// read-only or away makes the plan no longer safe to run.
func TestPlacementActivateRevalidatesBeforeRun(t *testing.T) {
	env := activationEnv()
	sp := newStoragePlans()
	p, err := sp.make(env, activateReq())
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	if _, err := sp.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err != nil {
		t.Fatalf("take unchanged: %v", err)
	}
	// Plan again (the previous take consumed the plan) and swap a branch out.
	p, err = sp.make(env, activateReq())
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	o := activationObs("/mnt/array/imports", "/mnt/array", "/dev/sda1", 8)
	o.ReadOnly = true
	env.observed["/mnt/array/imports"] = o
	if _, err := sp.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err == nil ||
		!strings.Contains(err.Error(), "read-only") {
		t.Fatalf("take after the branch changed: %v", err)
	}
}

// The steps of an activation name folders only. Another disk mounted at the
// same folder between plan and run must stop it, or the console would record
// a disk as approved that is no longer there.
func TestPlacementActivateNoticesASwappedDisk(t *testing.T) {
	const dir = "/mnt/array/imports"
	for name, c := range map[string]struct {
		change func(*domain.ObservedAssignment)
		same   bool
	}{
		"another disk": {func(o *domain.ObservedAssignment) {
			o.FSUUID = "bbbb1111-2222-4333-8444-000000000001"
			o.Members[0].ByID, o.Members[0].Serial = "/dev/disk/by-id/ata-OTHER", "OTHER"
		}, false},
		"the filesystem copied to another disk": {func(o *domain.ObservedAssignment) {
			o.Members[0].ByID, o.Members[0].Serial = "/dev/disk/by-id/ata-OTHER", "OTHER"
		}, false},
		"another folder in its place": {func(o *domain.ObservedAssignment) { o.DirInode++ }, false},
		"mounted again, under another kernel name": {func(o *domain.ObservedAssignment) {
			o.DirDevice += 40
			o.MountSource, o.Members[0].KernelName, o.Members[0].DevicePath = "/dev/sdq1", "sdq1", "/dev/sdq1"
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			env := activationEnv()
			sp := newStoragePlans()
			p, err := sp.make(env, activateReq())
			if err != nil {
				t.Fatalf("make: %v", err)
			}
			o := activationObs(dir, "/mnt/array", "/dev/sda1", 8)
			c.change(&o)
			env.observed[dir] = o
			_, err = sp.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase})
			if c.same && err != nil {
				t.Errorf("the same disk was refused: %v", err)
			}
			if !c.same && (err == nil || !strings.Contains(err.Error(), "changed since this plan was made")) {
				t.Errorf("take = %v, want a refusal", err)
			}
		})
	}
}

// A disk that reports no serial number can be activated, so its plan must run.
func TestPlacementActivateRunsWithADiskThatReportsNoSerial(t *testing.T) {
	const dir = "/mnt/array/imports"
	env := activationEnv()
	o := activationObs(dir, "/mnt/array", "/dev/sda1", 8)
	o.Members[0].ByID, o.Members[0].Serial = "", ""
	env.observed[dir] = o
	sp := newStoragePlans()
	p, err := sp.make(env, activateReq())
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	if _, err := sp.take(env, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}); err != nil {
		t.Fatalf("take: %v", err)
	}
}

// --- the verification step ---

const activationMountinfo = `22 1 8:1 / /mnt/fast rw,relatime shared:5 - ext4 /dev/nvme0n1 rw,relatime
23 1 8:17 / /mnt/array rw,relatime shared:6 - ext4 /dev/sda1 rw,relatime
61 22 0:44 / /srv/imports rw,relatime shared:30 - fuse.mergerfs placement-01RULE rw,allow_other
`

func TestPlacementViewMountProblem(t *testing.T) {
	if err := placementViewMountProblem(activationMountinfo, "/srv/imports", "placement-01RULE"); err != nil {
		t.Errorf("the mounted view was refused: %v", err)
	}
	if err := placementViewMountProblem(activationMountinfo, "/srv/other-view", "placement-02RULE"); err == nil ||
		!strings.Contains(err.Error(), "not mounted") {
		t.Errorf("missing mount: %v", err)
	}
	if err := placementViewMountProblem(activationMountinfo, "/mnt/fast", "placement-01RULE"); err == nil ||
		!strings.Contains(err.Error(), "as ext4") {
		t.Errorf("wrong fs type: %v", err)
	}
	if err := placementViewMountProblem(activationMountinfo, "/srv/imports", "placement-02RULE"); err == nil ||
		!strings.Contains(err.Error(), "placement-02RULE") {
		t.Errorf("wrong fsname: %v", err)
	}
}

func TestPlacementViewBranchesProblem(t *testing.T) {
	want := []string{"/mnt/fast/imports", "/mnt/array/imports"}
	if err := placementViewBranchesProblem("/srv/imports", want, want, nil); err != nil {
		t.Errorf("matching branches refused: %v", err)
	}
	if err := placementViewBranchesProblem("/srv/imports", want, []string{"/mnt/array/imports", "/mnt/fast/imports"}, nil); err == nil ||
		!strings.Contains(err.Error(), "shows branches") {
		t.Errorf("swapped order accepted: %v", err)
	}
	if err := placementViewBranchesProblem("/srv/imports", want, append(want, "/mnt/extra"), nil); err == nil {
		t.Error("an extra branch was accepted")
	}
	err := placementViewBranchesProblem("/srv/imports", want, nil, errors.New("no such device"))
	if err == nil || !strings.Contains(err.Error(), "control file") {
		t.Errorf("unreadable control file: %v", err)
	}
}

func TestRemoveEmptyDir(t *testing.T) {
	base := t.TempDir()
	empty := filepath.Join(base, "view")
	if err := removeEmptyDir(empty); err != nil {
		t.Fatalf("missing folder: %v", err)
	}
	full := filepath.Join(base, "full")
	if err := writeAtomic(filepath.Join(full, "file"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	err := removeEmptyDir(full)
	if err == nil || !strings.Contains(err.Error(), "left in place") {
		t.Fatalf("folder with files: %v", err)
	}
}

// --- after a restart ---

const activationMounts = `proc /proc proc rw 0 0
/dev/nvme0n1 /mnt/fast ext4 rw 0 2
placement-pl_1111 /srv/imports fuse.mergerfs rw,allow_other 0 0
some-pool /srv/media fuse.mergerfs rw 0 0
placement-pl_3333 /srv/ok fuse.mergerfs rw 0 0
`

func TestPlacementActivationFindings(t *testing.T) {
	rule := domain.PlacementRule{ClientPath: "/srv/imports", Direction: "off", Primary: domain.PlacementTier{Directories: []string{"/mnt/fast/x"}}}
	rules := []PlacementActivationRecord{
		{ID: "pl_1111", State: "draft", Rule: rule},
		{ID: "pl_2222", State: "active", Rule: domain.PlacementRule{ClientPath: "/srv/media", Direction: "off", Primary: domain.PlacementTier{Directories: []string{"/mnt/array/y"}}}},
		{ID: "pl_3333", State: "active", Rule: domain.PlacementRule{ClientPath: "/srv/ok", Direction: "off", Primary: domain.PlacementTier{Directories: []string{"/mnt/fast/z"}}}},
		{ID: "pl_4444", State: "draft", Rule: domain.PlacementRule{ClientPath: "/srv/clean", Direction: "off", Primary: domain.PlacementTier{Directories: []string{"/mnt/fast/w"}}}},
	}
	got := PlacementActivationFindings(rules, activationMounts)
	if len(got) != 2 {
		t.Fatalf("findings: %v", got)
	}
	if !strings.Contains(got[0], "pl_1111") || !strings.Contains(got[0], "interrupted") {
		t.Errorf("half-activated rule not reported: %q", got[0])
	}
	if !strings.Contains(got[1], "pl_2222") || !strings.Contains(got[1], "not serving") {
		t.Errorf("lost mount not reported: %q", got[1])
	}
}

// --- the version question ---

func TestMergerFSVersionForPlanning(t *testing.T) {
	type step struct {
		tool, out string
		code      int
	}
	run := func(steps map[string]step) toolRunner {
		return func(_ context.Context, tool string, _ []string, _ string) (string, string, int, error) {
			s, ok := steps[tool]
			if !ok {
				return "", tool + ": not found", 127, nil
			}
			return s.out, "", s.code, nil
		}
	}
	has := func(tool string) bool { return tool == "mergerfs" || tool == "dpkg-query" || tool == "pacman" }

	if got := mergerFSVersionForPlanning(context.Background(),
		run(map[string]step{"mergerfs": {out: "mergerfs v2.40.2"}}), has); got != "mergerfs v2.40.2" {
		t.Errorf("known version: %q", got)
	}
	if got := mergerFSVersionForPlanning(context.Background(),
		run(map[string]step{
			"mergerfs":   {out: "mergerfs vunknown"},
			"dpkg-query": {out: "2.40.2-5 mergerfs\n"},
		}), has); !strings.Contains(got, "2.40.2-5 mergerfs") {
		t.Errorf("dpkg fallback: %q", got)
	}
	if got := mergerFSVersionForPlanning(context.Background(),
		run(map[string]step{
			"mergerfs":   {out: "mergerfs vunknown"},
			"dpkg-query": {code: 1},
			"pacman":     {out: "mergerfs 2.40.2-1"},
		}), has); !strings.Contains(got, "2.40.2") {
		t.Errorf("pacman fallback: %q", got)
	}
	if got := mergerFSVersionForPlanning(context.Background(),
		run(map[string]step{"mergerfs": {out: "mergerfs vunknown"}}), has); got != "mergerfs vunknown" {
		t.Errorf("unknown stays unknown: %q", got)
	}
	// The machine without mergerfs at all says nothing but "".
	if got := mergerFSVersionForPlanning(context.Background(),
		run(map[string]step{}), func(string) bool { return false }); got != "" {
		t.Errorf("no mergerfs: %q", got)
	}
}

// --- the demo machine ---

func TestPlacementActivateOnTheDemoMachine(t *testing.T) {
	m := NewMock()
	ctx := context.Background()
	rule := domain.PlacementRule{
		ClientPath: "/srv/media-view",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/media"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/media"}, ReserveBytes: 16 << 20},
		Direction:  "off",
	}
	req := domain.StorageOpRequest{Kind: "placement", Action: "activate",
		Placement: &domain.PlacementRequest{Proposed: &rule, RuleID: "01RULE", Revision: 1}}
	p, err := m.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if p.ConfirmPhrase != "activate /srv/media-view" || len(p.Steps) == 0 {
		t.Fatalf("demo plan: %+v", p)
	}
	if len(p.ApprovedAssignments) != 2 {
		t.Fatalf("demo recorded no approved storage: %+v", p.ApprovedAssignments)
	}
	// /mnt/disk1 is a disk of the demo's pool at /srv/storage.
	if want := []string{
		"The pool at /srv/storage also shows /mnt/disk1/media. While files move, that folder is empty and read-only in the pool too.",
		"Because of that pool, scheduled moves have to close the folder.",
	}; !slices.Equal(p.Warnings[len(p.Warnings)-2:], want) {
		t.Errorf("demo warnings %q", p.Warnings)
	}
	preview := domain.StorageOpRequest{Kind: "placement", Action: "preview", Placement: &domain.PlacementRequest{Proposed: &rule}}
	if pv, err := m.PlanStorageOp(ctx, preview); err != nil || pv.Placement == nil ||
		!slices.Equal(pv.Placement.Warnings, []string{"The pool at /srv/storage also shows /mnt/disk1/media. While files move, that folder is empty and read-only in the pool too."}) {
		t.Errorf("demo preview: %v %+v", err, pv.Placement)
	}
	// Same refusals as the real machine: a branch inside the demo's merged
	// view is not storage of its own.
	inside := domain.StorageOpRequest{Kind: "placement", Action: "activate", Placement: &domain.PlacementRequest{RuleID: "02RULE", Revision: 1}}
	r2 := rule
	r2.ClientPath = "/srv/other-view"
	r2.Secondary = nil
	r2.Primary.Directories = []string{"/srv/storage/media"}
	inside.Placement.Proposed = &r2
	if _, err := m.PlanStorageOp(ctx, inside); err == nil || !strings.Contains(err.Error(), "not on a block device") {
		t.Errorf("branch inside the demo view: %v", err)
	}

	// Executing the real plan on the demo machine runs the whole plan and
	// then says honestly that it cannot verify a view it cannot mount — it
	// never reports an activation that only looks successful. The undo steps
	// take the fstab line and the folder back.
	var log strings.Builder
	err = m.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}, &log)
	if err == nil || !strings.Contains(err.Error(), "cannot be verified") {
		t.Fatalf("execute on the demo machine: %v\n%s", err, log.String())
	}
	if !strings.Contains(log.String(), "Taking back") {
		t.Errorf("no undo ran:\n%s", log.String())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.Contains(m.storage.files["/etc/fstab"], "media-view") {
		t.Errorf("the demo fstab kept the activation line: %s", m.storage.files["/etc/fstab"])
	}
	if _, kept := m.folders["/srv/media-view"]; kept {
		t.Error("the demo machine kept the folder the plan made")
	}
}
