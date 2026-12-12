package driver

import (
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestParseZPoolStatus(t *testing.T) {
	t.Parallel()

	t.Run("degraded raidz1 with faulted member, errors, and hot spare", func(t *testing.T) {
		out := `  pool: tank
 state: DEGRADED
status: One or more devices could not be used because the label is missing or
	invalid.  Sufficient replicas exist for the pool to continue
	functioning in a degraded state.
  scan: scrub repaired 0B in 02:14:11 with 0 errors on Sun Dec  6 02:14:11 2026
config:

	NAME                                            STATE     READ WRITE CKSUM
	tank                                            DEGRADED     0     0     0
	  raidz1-0                                      DEGRADED     0     0     0
	    /dev/disk/by-id/ata-WDC_WD80EFBX_VDG101     ONLINE       0     0     0
	    /dev/disk/by-id/ata-WDC_WD80EFBX_VDG102     FAULTED      3     1    1.5K  too many errors
	    /dev/disk/by-id/ata-WDC_WD80EFBX_VDG103     ONLINE       0     0     0
	spares
	  /dev/disk/by-id/ata-WDC_WD80EFBX_VDG104       AVAIL

errors: 2 data errors, use '-v' for a list
`
		pool := domain.Pool{Kind: "zfs", Name: "tank", State: "online", Members: []domain.PoolMember{}}
		problems := parseZPoolStatus(&pool, out)

		if pool.State != "degraded" {
			t.Errorf("pool.State = %q, want degraded", pool.State)
		}
		if pool.Layout != "raidz1" {
			t.Errorf("pool.Layout = %q, want raidz1", pool.Layout)
		}
		if !strings.Contains(pool.LastScrub, "scrub repaired 0B") {
			t.Errorf("unexpected LastScrub: %q", pool.LastScrub)
		}
		if len(pool.Members) != 4 {
			t.Fatalf("expected 4 members (3 data + 1 spare), got %d: %+v", len(pool.Members), pool.Members)
		}
		faulted := pool.Members[1]
		if faulted.State != "faulted" || faulted.ReadErr != 3 || faulted.WriteErr != 1 || faulted.CksumErr != 1500 {
			t.Errorf("unexpected faulted member: %+v", faulted)
		}
		spare := pool.Members[3]
		if spare.State != "spare" || spare.Name != "ata-WDC_WD80EFBX_VDG104" {
			t.Errorf("unexpected spare member: %+v", spare)
		}
		if len(problems) != 2 {
			t.Fatalf("expected 2 problems (faulted member + pool errors), got %d: %v", len(problems), problems)
		}
	})

	t.Run("healthy mirror pool with checksum error escalates to degraded", func(t *testing.T) {
		out := `  pool: fast
 state: ONLINE
  scan: scrub repaired 4K in 00:08:10 with 0 errors on Fri Dec 11 03:00:00 2026
config:

	NAME          STATE     READ WRITE CKSUM
	fast          ONLINE       0     0     0
	  mirror-0    ONLINE       0     0     0
	    /dev/nvme0n1 ONLINE    0     0     2
	    /dev/nvme1n1 ONLINE    0     0     0

errors: No known data errors
`
		pool := domain.Pool{Kind: "zfs", Name: "fast", State: "online", Members: []domain.PoolMember{}}
		problems := parseZPoolStatus(&pool, out)

		if pool.State != "degraded" {
			t.Errorf("expected pool with member checksum errors to escalate to degraded, got %q", pool.State)
		}
		if pool.Layout != "mirror" {
			t.Errorf("pool.Layout = %q, want mirror", pool.Layout)
		}
		if len(problems) != 1 || !strings.Contains(problems[0], "C:2") {
			t.Errorf("expected checksum error problem, got %v", problems)
		}
	})
}

func TestParseBtrfsShow(t *testing.T) {
	t.Parallel()

	out := `Label: 'data'  uuid: 12345678-1234-1234-1234-123456789abc
	Total devices 2 FS bytes used 1.50TiB
	devid    1 size 3.64TiB used 1.51TiB path /dev/sda1
	devid    2 size 3.64TiB used 1.51TiB path /dev/sdb1

Label: none  uuid: abcdef12-1234-1234-1234-123456789def
	Total devices 2 FS bytes used 512.00GiB
	devid    1 size 1.82TiB used 513.00GiB path /dev/sdc1
	*** Some devices missing
`
	pools, problems := parseBtrfsShow(out)
	if len(pools) != 2 {
		t.Fatalf("expected 2 btrfs pools, got %d: %+v", len(pools), pools)
	}

	p0 := pools[0]
	if p0.Name != "data" || p0.State != "online" || p0.Layout != "multi-device (2)" {
		t.Errorf("unexpected healthy btrfs pool: %+v", p0)
	}
	if len(p0.Members) != 2 || p0.Members[0].Path != "/dev/sda1" || p0.Members[1].Path != "/dev/sdb1" {
		t.Errorf("unexpected p0 members: %+v", p0.Members)
	}
	if p0.UsedBytes == 0 || p0.SizeBytes == 0 || p0.FreeBytes == 0 {
		t.Errorf("expected non-zero size/used/free bytes: %+v", p0)
	}

	p1 := pools[1]
	if p1.Name != "btrfs-abcdef12" || p1.State != "degraded" {
		t.Errorf("unexpected degraded btrfs pool: %+v", p1)
	}
	if len(p1.Members) != 2 || p1.Members[0].State != "online" || p1.Members[1].State != "faulted" {
		t.Errorf("expected 1 online + 1 missing faulted member, got %+v", p1.Members)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "missing devices (1 of 2 present)") {
		t.Errorf("unexpected btrfs problems: %v", problems)
	}
}

func TestParseMDStat(t *testing.T) {
	t.Parallel()

	mdstat := `Personalities : [raid1] [raid5] [raid6]
md0 : active (auto-read-only) raid1 sdb1[1] sda1[0] sdc1[2](S)
      1953382400 blocks super 1.2 [2/2] [UU]

md1 : active raid5 sdd1[0] sde1[1] sdf1[3](F)
      7813529600 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/2] [UU_]
      [========>............]  recovery = 42.5% (1660374528/3906764800) finish=120.1min speed=311000K/sec

md2 : inactive sdg1[0](S) sdh1[1](S)
      3906764800 blocks super 1.2

unused devices: <none>
`
	pools, problems := parseMDStat(mdstat)
	if len(pools) != 3 {
		t.Fatalf("expected 3 mdadm pools, got %d: %+v", len(pools), pools)
	}

	// md0: healthy active (auto-read-only) raid1 with 1 spare
	md0 := pools[0]
	if md0.Name != "md0" || md0.State != "online" || md0.Layout != "raid1" {
		t.Errorf("unexpected md0: %+v", md0)
	}
	if md0.SizeBytes != 1953382400*1024 {
		t.Errorf("md0.SizeBytes = %d, want %d", md0.SizeBytes, 1953382400*1024)
	}
	if len(md0.Members) != 3 || md0.Members[2].State != "spare" {
		t.Errorf("unexpected md0 members: %+v", md0.Members)
	}

	// md1: degraded raid5 with faulted member and recovery progress
	md1 := pools[1]
	if md1.Name != "md1" || md1.State != "degraded" || md1.Layout != "raid5" {
		t.Errorf("unexpected md1: %+v", md1)
	}
	if md1.LastScrub != "recovery 42.5%" {
		t.Errorf("md1.LastScrub = %q, want 'recovery 42.5%%'", md1.LastScrub)
	}
	if len(md1.Members) != 3 || md1.Members[2].State != "faulted" {
		t.Errorf("unexpected md1 members: %+v", md1.Members)
	}

	// md2: inactive -> faulted
	md2 := pools[2]
	if md2.Name != "md2" || md2.State != "faulted" {
		t.Errorf("unexpected md2: %+v", md2)
	}
	if len(md2.Members) != 2 || md2.Members[0].State != "offline" {
		t.Errorf("unexpected md2 members: %+v", md2.Members)
	}

	if len(problems) != 2 {
		t.Fatalf("expected 2 mdadm problems (md1 degraded + md2 inactive), got %v", problems)
	}

	// Failed raid5 (2 missing disks exceeds raid5 tolerance of 1)
	failedMD := `md9 : active raid5 sda1[0]
      1000000 blocks super 1.2 [3/1] [U__]
`
	fPools, _ := parseMDStat(failedMD)
	if len(fPools) != 1 || fPools[0].State != "faulted" {
		t.Errorf("expected raid5 with 2 missing disks to be faulted, got %+v", fPools)
	}
}

func TestBuildStoragePlan(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		req         domain.StorageOpRequest
		wantProg    string
		wantSteps   int
		wantPhrase  string
		wantDestr   bool
		wantArgSubs []string
	}{
		{
			name: "create ZFS mirror",
			req: domain.StorageOpRequest{
				Action: "create_pool", Kind: "zfs", Pool: "tank", Layout: "mirror",
				Devices: []string{"/dev/sda", "/dev/sdb"}, Mountpoint: "/mnt/tank",
			},
			wantProg: "zpool", wantSteps: 1, wantPhrase: "create tank", wantDestr: true,
			wantArgSubs: []string{"create", "ashift=12", "acltype=posixacl", "/mnt/tank", "tank", "mirror", "/dev/sda", "/dev/sdb"},
		},
		{
			name: "create Btrfs raid1",
			req: domain.StorageOpRequest{
				Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "raid1",
				Devices: []string{"/dev/sdc", "/dev/sdd"},
			},
			wantProg: "mkfs.btrfs", wantSteps: 1, wantPhrase: "create media", wantDestr: true,
			wantArgSubs: []string{"-L", "media", "-d", "raid1", "/dev/sdc", "/dev/sdd"},
		},
		{
			name: "create mdadm raid5",
			req: domain.StorageOpRequest{
				Action: "create_pool", Kind: "mdadm", Pool: "md0", Layout: "raid5",
				Devices: []string{"/dev/sda", "/dev/sdb", "/dev/sdc"},
			},
			wantProg: "mdadm", wantSteps: 1, wantPhrase: "create md0", wantDestr: true,
			wantArgSubs: []string{"--create", "/dev/md0", "--level=5", "--raid-devices=3"},
		},
		{
			name: "create LVM volume group",
			req: domain.StorageOpRequest{
				Action: "create_pool", Kind: "lvm", Pool: "vgdata",
				Devices: []string{"/dev/sda", "/dev/sdb"},
			},
			wantProg: "pvcreate", wantSteps: 3, wantPhrase: "create vgdata", wantDestr: true,
			wantArgSubs: []string{"-ff", "-y", "/dev/sda"},
		},
		{
			name: "scrub SnapRAID",
			req: domain.StorageOpRequest{
				Action: "scrub_pool", Kind: "snapraid", Pool: "snapraid",
			},
			wantProg: "snapraid", wantSteps: 1, wantPhrase: "scrub snapraid", wantDestr: false,
			wantArgSubs: []string{"scrub", "-p", "10", "-o", "10"},
		},
		{
			name: "sync SnapRAID",
			req: domain.StorageOpRequest{
				Action: "sync_array", Kind: "snapraid", Pool: "snapraid",
			},
			wantProg: "snapraid", wantSteps: 1, wantPhrase: "sync snapraid", wantDestr: false,
			wantArgSubs: []string{"sync"},
		},
		{
			name: "wipe disk",
			req: domain.StorageOpRequest{
				Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sde"},
			},
			wantProg: "wipefs", wantSteps: 1, wantPhrase: "wipe sde", wantDestr: true,
			wantArgSubs: []string{"-a", "/dev/sde"},
		},
		{
			name: "replace mdadm member",
			req: domain.StorageOpRequest{
				Action: "replace_disk", Kind: "mdadm", Pool: "md0",
				TargetMember: "/dev/sdb1", Devices: []string{"/dev/sde1"},
			},
			wantProg: "mdadm", wantSteps: 3, wantPhrase: "replace /dev/sdb1", wantDestr: true,
			wantArgSubs: []string{"/dev/md0", "--fail", "/dev/sdb1"},
		},
		{
			name: "add disk to LVM",
			req: domain.StorageOpRequest{
				Action: "add_disk", Kind: "lvm", Pool: "vgdata", Devices: []string{"/dev/sdc"},
			},
			wantProg: "pvcreate", wantSteps: 2, wantPhrase: "add to vgdata", wantDestr: true,
			wantArgSubs: []string{"/dev/sdc"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.req.Validate(); err != nil {
				t.Fatalf("req.Validate() failed: %v", err)
			}
			plan, err := BuildStoragePlan(tc.req)
			if err != nil {
				t.Fatalf("BuildStoragePlan failed: %v", err)
			}
			if plan.PlanID == "" {
				t.Error("expected non-empty PlanID")
			}
			if plan.Destructive != tc.wantDestr {
				t.Errorf("Destructive = %v, want %v", plan.Destructive, tc.wantDestr)
			}
			if plan.ConfirmPhrase != tc.wantPhrase {
				t.Errorf("ConfirmPhrase = %q, want %q", plan.ConfirmPhrase, tc.wantPhrase)
			}
			if len(plan.Steps) != tc.wantSteps {
				t.Fatalf("len(Steps) = %d, want %d: %+v", len(plan.Steps), tc.wantSteps, plan.Steps)
			}
			if plan.Steps[0].Program != tc.wantProg {
				t.Errorf("Steps[0].Program = %q, want %q", plan.Steps[0].Program, tc.wantProg)
			}
			joinedArgs := strings.Join(plan.Steps[0].Args, " ")
			for _, sub := range tc.wantArgSubs {
				if !strings.Contains(joinedArgs, sub) {
					t.Errorf("Steps[0].Args %q missing %q", joinedArgs, sub)
				}
			}
		})
	}

	t.Run("unsupported operations return errors", func(t *testing.T) {
		if _, err := BuildStoragePlan(domain.StorageOpRequest{Action: "scrub_pool", Kind: "lvm", Pool: "vg0"}); err == nil {
			t.Error("expected error for scrub on lvm")
		}
		if _, err := BuildStoragePlan(domain.StorageOpRequest{Action: "replace_disk", Kind: "zfs", Pool: "tank"}); err == nil {
			t.Error("expected error for replace_disk without targetMember/device")
		}
		if _, err := BuildStoragePlan(domain.StorageOpRequest{Action: "unknown", Kind: "zfs", Pool: "tank"}); err == nil {
			t.Error("expected error for unknown action")
		}
	})
}

func TestSecurityInputValidation(t *testing.T) {
	t.Parallel()

	// 1. SSH host validation blocks option injection (-oProxyCommand=...)
	for _, bad := range []string{
		"", "-oProxyCommand=id", "root@-oProxyCommand=id", "host;id",
		"host name", "user@host\nfoo", "a@b@c", "-v", "host/path",
	} {
		if err := ValidateSSHHost(bad); err == nil {
			t.Errorf("ValidateSSHHost(%q) should fail", bad)
		}
	}
	for _, good := range []string{
		"nas2.local", "root@nas2.example.com", "backup@192.0.2.10", "10.0.0.5", "backup@[2001:db8::1]",
	} {
		if err := ValidateSSHHost(good); err != nil {
			t.Errorf("ValidateSSHHost(%q) unexpected error: %v", good, err)
		}
	}

	// 2. ZFS dataset validation blocks flags and traversal
	for _, bad := range []string{"", "-F", "tank/../etc", "/tank/ds", "tank/ds@snap", "tank;id"} {
		if err := ValidateZFSDataset(bad); err == nil {
			t.Errorf("ValidateZFSDataset(%q) should fail", bad)
		}
	}
	for _, good := range []string{"tank/backups", "pool0/media/photos_2026", "rpool"} {
		if err := ValidateZFSDataset(good); err != nil {
			t.Errorf("ValidateZFSDataset(%q) unexpected error: %v", good, err)
		}
	}

	// 3. Mount options allowlist blocks credentials=/etc/shadow, suid, arbitrary flags
	for _, bad := range []string{
		"credentials=/etc/shadow", "suid", "dev", "ro,credentials=/root/.pw",
		"vers=1.0", "file_mode=07777", "foo=bar", "-o", "ro\nrw",
	} {
		if _, err := ValidateMountOptions("smb", bad); err == nil {
			t.Errorf("ValidateMountOptions(smb, %q) should fail", bad)
		}
	}
	if opts, err := ValidateMountOptions("smb", "ro,vers=3.11,uid=1000,gid=100,file_mode=0640,dir_mode=0750"); err != nil || len(opts) != 6 {
		t.Errorf("valid SMB mount options rejected: opts=%v err=%v", opts, err)
	}
	if opts, err := ValidateMountOptions("nfs", "ro,soft,noatime,vers=4.2,rsize=1048576"); err != nil || len(opts) != 5 {
		t.Errorf("valid NFS mount options rejected: opts=%v err=%v", opts, err)
	}

	// 4. Mount source validation
	if err := ValidateMountSource("smb", "//nas2.local/media"); err != nil {
		t.Errorf("valid SMB source rejected: %v", err)
	}
	if err := ValidateMountSource("smb", "-o"); err == nil {
		t.Error("expected flag-like SMB source to fail")
	}
	if err := ValidateMountSource("nfs", "192.0.2.50:/srv/archive"); err != nil {
		t.Errorf("valid NFS source rejected: %v", err)
	}
	if err := ValidateMountSource("nfs", "192.0.2.50:/srv/../etc"); err == nil {
		t.Error("expected path traversal NFS source to fail")
	}

	// 5. Cloud remote validation blocks disallowed providers and command-execution keys
	if err := ValidateCloudRemote(domain.CloudRemote{
		Name: "b2main", Provider: "b2", Options: map[string]string{"account": "12345"},
	}); err != nil {
		t.Errorf("valid B2 cloud remote rejected: %v", err)
	}
	if err := ValidateCloudRemote(domain.CloudRemote{
		Name: "evil", Provider: "sftp", Options: map[string]string{"ssh": "sh -c id"},
	}); err == nil {
		t.Error("expected disallowed rclone option 'ssh' to be rejected")
	}
	if err := ValidateCloudRemote(domain.CloudRemote{
		Name: "evil2", Provider: "alias",
	}); err == nil {
		t.Error("expected disallowed cloud provider 'alias' to be rejected")
	}
}

func TestFindLatestCommonSnapshot(t *testing.T) {
	t.Parallel()

	local := []string{"repl-1", "repl-2", "repl-3", "repl-4"}
	remote := []string{"repl-1", "repl-2"}
	if got := findLatestCommonSnapshot(local, remote, "repl-4"); got != "repl-2" {
		t.Fatalf("got %q, want repl-2", got)
	}
	if got := findLatestCommonSnapshot(local, []string{"other"}, "repl-4"); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestParseSmartctl(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		out        string
		code       int
		wantHealth string
		wantTemp   int
		wantHours  int
	}{
		{
			name:       "NVMe drive that passed",
			out:        `{"smart_support":{"available":true,"enabled":true},"smart_status":{"passed":true,"nvme":{"value":0}},"temperature":{"current":50},"power_on_time":{"hours":1234}}`,
			wantHealth: "ok", wantTemp: 50, wantHours: 1234,
		},
		{
			name:       "NVMe drive with a critical warning",
			out:        `{"smart_support":{"available":true,"enabled":true},"smart_status":{"passed":false,"nvme":{"value":1,"spare_below_threshold":true}},"temperature":{"current":50},"power_on_time":{"hours":0}}`,
			code:       8,
			wantHealth: "failing", wantTemp: 50,
		},
		{
			// What smartctl -j -i -H -A prints for a QEMU SCSI disk, exit 0.
			name:       "disk without SMART is unknown, not ok",
			out:        `{"device":{"name":"/dev/sdb","type":"scsi","protocol":"SCSI"},"smart_support":{"available":false},"temperature":{"current":0,"drive_trip":0}}`,
			wantHealth: "unknown",
		},
		{
			// Without -i smartctl claims "passed" for the same disk; an
			// explicit "no SMART" still wins.
			name:       "unsupported beats a passed status",
			out:        `{"smart_support":{"available":false},"smart_status":{"passed":true}}`,
			wantHealth: "unknown",
		},
		{
			name:       "no health status at all",
			out:        `{"device":{"name":"/dev/sdc","type":"scsi"},"temperature":{"current":31}}`,
			wantHealth: "unknown", wantTemp: 31,
		},
		{
			name:       "older smartctl without smart_support",
			out:        `{"smart_status":{"passed":true},"temperature":{"current":34},"power_on_time":{"hours":12000}}`,
			wantHealth: "ok", wantTemp: 34, wantHours: 12000,
		},
		{name: "asleep", out: `{"smartctl":{"messages":[{"string":"Device is in STANDBY mode, exit(2)"}]}}`, code: 2, wantHealth: "asleep"},
		{name: "not JSON", out: `smartctl: cannot open device`, code: 1, wantHealth: "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := domain.Disk{Name: "sdx", Path: "/dev/sdx"}
			parseSmartctl(&d, tc.out, "", tc.code)
			health, temp, hours := d.Health, d.TempC, d.PowerHours
			if health != tc.wantHealth {
				t.Errorf("health = %q, want %q", health, tc.wantHealth)
			}
			if got := derefInt(temp); got != tc.wantTemp {
				t.Errorf("temperature = %d, want %d", got, tc.wantTemp)
			}
			if got := derefInt(hours); got != tc.wantHours {
				t.Errorf("power-on hours = %d, want %d", got, tc.wantHours)
			}
		})
	}
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func TestParseZFSSnapshotListIsNewestFirst(t *testing.T) {
	t.Parallel()
	// zfs list -s createtxg: oldest first, two taken in the same second.
	out := "tank/docs@t1\t1797042251\t57344\n" +
		"tank/docs@auto-1\t1797042255\t0\n" +
		"tank/docs@auto-2\t1797042255\t0\n" +
		"malformed line\n"
	snaps := parseZFSSnapshotList(out, "docs", "tank/docs")
	var names []string
	for _, s := range snaps {
		names = append(names, s.Name)
	}
	if got := strings.Join(names, ","); got != "auto-2,auto-1,t1" {
		t.Fatalf("order = %s, want auto-2,auto-1,t1", got)
	}
	if snaps[2].UsedBytes != 57344 || snaps[2].CreatedAt != "2026-12-12T02:24:11Z" || snaps[2].Dataset != "tank/docs" || snaps[2].Backend != "zfs" {
		t.Fatalf("unexpected snapshot %+v", snaps[2])
	}
	if got := parseZFSSnapshotList("", "docs", "tank/docs"); got == nil || len(got) != 0 {
		t.Fatalf("no snapshots should be an empty list, got %#v", got)
	}
}

func TestParseBtrfsCreationTime(t *testing.T) {
	t.Parallel()
	out := "snapshare/.snapshots/t1\n\tName: \t\t\tt1\n\tUUID: \t\t\t0a1b\n\tCreation time: \t\t2026-12-12 02:24:11 +0100\n\tFlags: \t\t\treadonly\n"
	got, ok := parseBtrfsCreationTime(out)
	if !ok || got.UTC().Format("2006-01-02T15:04:05Z") != "2026-12-12T01:24:11Z" {
		t.Fatalf("got %v %v", got, ok)
	}
	if _, ok := parseBtrfsCreationTime("Name: t1\n"); ok {
		t.Fatal("expected no creation time")
	}
}

func TestWipeDiskAlsoWipesPartitions(t *testing.T) {
	t.Parallel()
	// lsblk -lnpo PATH,TYPE /dev/sde, after a ZFS pool used the disk.
	parts := lsblkPartitions("/dev/sde  disk\n/dev/sde1 part\n/dev/sde9 part\n/dev/mapper/x lvm\n")
	if strings.Join(parts, " ") != "/dev/sde1 /dev/sde9" {
		t.Fatalf("partitions = %v", parts)
	}
	disk := []domain.StorageStep{{Description: "Erase filesystem and partition signatures", Program: "wipefs", Args: []string{"-a", "/dev/sde"}}}
	steps := withPartitionWipe(disk, parts)
	if len(steps) != 2 || steps[0].Program != "wipefs" || strings.Join(steps[0].Args, " ") != "-a /dev/sde1 /dev/sde9" || strings.Join(steps[1].Args, " ") != "-a /dev/sde" {
		t.Fatalf("steps = %+v", steps)
	}
	if got := withPartitionWipe(disk, lsblkPartitions("/dev/sde disk\n")); len(got) != 1 {
		t.Fatalf("a disk without partitions needs no extra step, got %+v", got)
	}
}

func TestZFSReceiveArgs(t *testing.T) {
	t.Parallel()
	if got := strings.Join(zfsReceiveArgs("tank/copy", true), " "); got != "receive -F tank/copy" {
		t.Errorf("incremental = %q; the copy must be rolled back to the common snapshot", got)
	}
	if got := strings.Join(zfsReceiveArgs("tank/copy", false), " "); got != "receive tank/copy" {
		t.Errorf("full = %q; a full stream must never overwrite an existing dataset", got)
	}
}

func TestParseBtrfsShowMissingDevidIsReplaceTarget(t *testing.T) {
	t.Parallel()
	out := `Label: 'data'  uuid: 12345678-1234-1234-1234-123456789abc
	Total devices 3 FS bytes used 1.50TiB
	devid    1 size 3.64TiB used 1.51TiB path /dev/sda1
	devid    2 size 0 used 0 path <missing disk> MISSING
	devid    3 size 3.64TiB used 1.51TiB path /dev/sdc1 MISSING
`
	pools, problems := parseBtrfsShow(out)
	if len(pools) != 1 {
		t.Fatalf("pools = %+v", pools)
	}
	p := pools[0]
	if p.State != "degraded" || len(p.Members) != 3 {
		t.Fatalf("want degraded pool with 3 members (no extra placeholder), got %+v", p)
	}
	if p.Members[1].Path != "2" || p.Members[1].State != "faulted" {
		t.Errorf("missing devid 2 must be addressable by devid: %+v", p.Members[1])
	}
	if p.Members[2].Path != "3" || p.Members[2].State != "faulted" {
		t.Errorf("'/dev/sdc1 MISSING' must be faulted and addressed by devid: %+v", p.Members[2])
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "1 of 3 present") {
		t.Errorf("problems = %v", problems)
	}
	// The member id the UI sends must produce a valid replace plan.
	req := domain.StorageOpRequest{Action: "replace_disk", Kind: "btrfs", Pool: "data", TargetMember: p.Members[1].Path, Devices: []string{"/dev/sdd"}, Mountpoint: "/srv/data"}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	plan, err := BuildStoragePlan(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(plan.Steps[0].Args, " "); got != "replace start -B -f 2 /dev/sdd /srv/data" {
		t.Errorf("args = %q", got)
	}
}

func TestReplaceDiskTargetMemberValidation(t *testing.T) {
	t.Parallel()
	base := domain.StorageOpRequest{Action: "replace_disk", Kind: "zfs", Pool: "tank", Devices: []string{"/dev/sde"}}
	for _, bad := range []string{"", "-f", "--zero-superblock", "/dev/../etc/shadow", "/etc/passwd", "sdb;rm", "sdb c"} {
		r := base
		r.TargetMember = bad
		if err := r.Validate(); err == nil {
			t.Errorf("targetMember %q accepted", bad)
		}
	}
	for _, good := range []string{"sdb", "/dev/disk/by-id/ata-WDC_WD80EFBX_VDG101", "1234567890123456789", "ata-ST4000:part1"} {
		r := base
		r.TargetMember = good
		if err := r.Validate(); err != nil {
			t.Errorf("targetMember %q rejected: %v", good, err)
		}
	}
	scrub := domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "tank", TargetMember: "-x"}
	if err := scrub.Validate(); err == nil {
		t.Error("targetMember on non-replace action accepted")
	}
	if _, err := BuildStoragePlan(domain.StorageOpRequest{Action: "replace_disk", Kind: "btrfs", Pool: "data", TargetMember: "missing", Devices: []string{"/dev/sdd"}}); err == nil {
		t.Error("btrfs replace with a non-devid, non-path target accepted")
	}
	if _, err := BuildStoragePlan(domain.StorageOpRequest{Action: "replace_disk", Kind: "mdadm", Pool: "md0", TargetMember: "sdb1", Devices: []string{"/dev/sdd"}}); err == nil {
		t.Error("mdadm replace with a bare member name accepted")
	}
}

func TestAssignBtrfsMountpoints(t *testing.T) {
	t.Parallel()
	pools := []domain.Pool{
		{Kind: "btrfs", Name: "data", Members: []domain.PoolMember{{Name: "missing (devid 1)", Path: "1", State: "faulted"}, {Name: "sdb", Path: "/dev/sdb"}}},
		{Kind: "btrfs", Name: "btrfs-abcdef12", Members: []domain.PoolMember{{Name: "sdc", Path: "/dev/sdc"}}},
		{Kind: "zfs", Name: "tank", Members: []domain.PoolMember{{Name: "sdb", Path: "/dev/sdb"}}},
	}
	out := "/dev/sdb[/@media] /srv/my\\x20media/sub\n/dev/sdb /srv/my\\x20media\n/dev/sdd /mnt/other\n"
	assignBtrfsMountpoints(pools, out)
	if pools[0].Mountpoint != "/srv/my media" {
		t.Errorf("data mountpoint = %q", pools[0].Mountpoint)
	}
	if pools[1].Mountpoint != "" {
		t.Errorf("unmounted pool got mountpoint %q", pools[1].Mountpoint)
	}
	if pools[2].Mountpoint != "" {
		t.Errorf("non-btrfs pool touched: %q", pools[2].Mountpoint)
	}
}
