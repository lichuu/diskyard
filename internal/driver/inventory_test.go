package driver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// lsblkQEMU is `lsblk -J -b -o NAME,PATH,TYPE,SIZE,MODEL,SERIAL,ROTA,RO,TRAN,FSTYPE,LABEL,MOUNTPOINTS`
// as a Debian VM with root on LVM, a zram swap, a CD drive, an emulated NVMe
// disk in a ZFS pool and two empty SCSI disks prints it.
const lsblkQEMU = `{
   "blockdevices": [
      {"name":"sda", "path":"/dev/sda", "type":"disk", "size":34359738368, "model":"QEMU HARDDISK", "serial":"drive-scsi0", "rota":true, "ro":false, "tran":null, "fstype":null, "label":null, "mountpoints":[null],
         "children": [
            {"name":"sda1", "path":"/dev/sda1", "type":"part", "size":536870912, "model":null, "serial":null, "rota":true, "ro":false, "tran":null, "fstype":"vfat", "label":null, "mountpoints":["/boot/efi"]},
            {"name":"sda2", "path":"/dev/sda2", "type":"part", "size":33821769728, "model":null, "serial":null, "rota":true, "ro":false, "tran":null, "fstype":"LVM2_member", "label":null, "mountpoints":[null],
               "children": [
                  {"name":"vg0-root", "path":"/dev/mapper/vg0-root", "type":"lvm", "size":30000000000, "model":null, "serial":null, "rota":true, "ro":false, "tran":null, "fstype":"ext4", "label":null, "mountpoints":["/"]}
               ]
            }
         ]
      },
      {"name":"sdb", "path":"/dev/sdb", "type":"disk", "size":8589934592, "model":"QEMU HARDDISK", "serial":"drive-scsi1", "rota":true, "ro":false, "tran":null, "fstype":null, "label":null, "mountpoints":[null]},
      {"name":"sdc", "path":"/dev/sdc", "type":"disk", "size":8589934592, "model":"QEMU HARDDISK", "serial":"drive-scsi2", "rota":true, "ro":false, "tran":null, "fstype":null, "label":null, "mountpoints":[null]},
      {"name":"sr0", "path":"/dev/sr0", "type":"rom", "size":1073741312, "model":"QEMU DVD-ROM", "serial":"QM00003", "rota":true, "ro":false, "tran":"sata", "fstype":"iso9660", "label":"cidata", "mountpoints":[null]},
      {"name":"zram0", "path":"/dev/zram0", "type":"disk", "size":4294967296, "model":null, "serial":null, "rota":false, "ro":false, "tran":null, "fstype":"swap", "label":null, "mountpoints":["[SWAP]"]},
      {"name":"loop0", "path":"/dev/loop0", "type":"loop", "size":67108864, "model":null, "serial":null, "rota":false, "ro":true, "tran":null, "fstype":"squashfs", "label":null, "mountpoints":["/snap/core/1"]},
      {"name":"nvme0n1", "path":"/dev/nvme0n1", "type":"disk", "size":17179869184, "model":"QEMU NVMe Ctrl", "serial":"nvme0", "rota":false, "ro":false, "tran":"nvme", "fstype":null, "label":null, "mountpoints":[null],
         "children": [
            {"name":"nvme0n1p1", "path":"/dev/nvme0n1p1", "type":"part", "size":17170000000, "model":null, "serial":null, "rota":false, "ro":false, "tran":"nvme", "fstype":"zfs_member", "label":"fast", "mountpoints":[null]},
            {"name":"nvme0n1p9", "path":"/dev/nvme0n1p9", "type":"part", "size":8388608, "model":null, "serial":null, "rota":false, "ro":false, "tran":"nvme", "fstype":null, "label":null, "mountpoints":[null]}
         ]
      }
   ]
}`

var qemuLinks = map[string]string{
	"/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi0":       "/dev/sda",
	"/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi0-part1": "/dev/sda1",
	"/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1":       "/dev/sdb",
	"/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi2":       "/dev/sdc",
	"/dev/disk/by-id/ata-QEMU_DVD-ROM_QM00003":                   "/dev/sr0",
	"/dev/disk/by-id/nvme-eui.0000000000000001":                  "/dev/nvme0n1",
	"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_nvme0":                  "/dev/nvme0n1",
	"/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_nvme0-part1":            "/dev/nvme0n1p1",
	"/dev/disk/by-id/dm-name-vg0-root":                           "/dev/dm-0",
}

func diskByName(t *testing.T, disks []domain.Disk, name string) domain.Disk {
	t.Helper()
	for _, d := range disks {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("disk %s not listed: %+v", name, disks)
	return domain.Disk{}
}

func TestDisksFromTreeListsOnlyPhysicalDisksWithByID(t *testing.T) {
	t.Parallel()
	tree, err := parseLsblkTree(lsblkQEMU)
	if err != nil {
		t.Fatal(err)
	}
	disks := disksFromTree(tree, qemuLinks)
	var names []string
	for _, d := range disks {
		names = append(names, d.Name)
	}
	if got := strings.Join(names, ","); got != "sda,sdb,sdc,nvme0n1" {
		t.Fatalf("physical disks = %s, want sda,sdb,sdc,nvme0n1 (no sr0, zram0 or loop0)", got)
	}
	nv := diskByName(t, disks, "nvme0n1")
	if nv.ByID != "/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_nvme0" || nv.Transport != "nvme" || nv.Rotational || nv.Serial != "nvme0" || nv.SizeBytes != 17179869184 {
		t.Fatalf("nvme0n1 identity wrong: %+v", nv)
	}
	if b := diskByName(t, disks, "sdb").ByID; b != "/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_drive-scsi1" {
		t.Fatalf("sdb by-id = %q", b)
	}
}

func TestParseLsblkTreeOldStringValues(t *testing.T) {
	t.Parallel()
	// util-linux before 2.37: every value a string, MOUNTPOINT singular.
	out := `{"blockdevices":[{"name":"sda","path":"/dev/sda","type":"disk","size":"1000","rota":"1","ro":"0","mountpoint":null,
		"children":[{"name":"sda1","path":"/dev/sda1","type":"part","size":"900","rota":"1","ro":"0","fstype":"ext4","mountpoint":"/srv"}]}]}`
	tree, err := parseLsblkTree(out)
	if err != nil {
		t.Fatal(err)
	}
	if tree[0].Size != 1000 || !tree[0].Rota || tree[0].Children[0].Mountpoints[0] != "/srv" {
		t.Fatalf("old lsblk output misread: %+v", tree)
	}
}

func TestAssignDiskUsage(t *testing.T) {
	t.Parallel()
	tree, err := parseLsblkTree(lsblkQEMU)
	if err != nil {
		t.Fatal(err)
	}
	disks := disksFromTree(tree, qemuLinks)
	pools := []domain.Pool{
		{Kind: "zfs", Name: "fast", Members: []domain.PoolMember{{Name: "nvme-QEMU_NVMe_Ctrl_nvme0-part1", Path: "/dev/disk/by-id/nvme-QEMU_NVMe_Ctrl_nvme0-part1"}}},
		{Kind: "lvm", Name: "vg0", Members: []domain.PoolMember{{Name: "sda2", Path: "/dev/sda2"}}},
	}
	assignDiskUsage(disks, tree, pools, usageEnv{links: qemuLinks})

	os := diskByName(t, disks, "sda")
	if os.Available || os.InUseBy != "the operating system, LVM volume group vg0" {
		t.Fatalf("OS disk: available=%v inUseBy=%q", os.Available, os.InUseBy)
	}
	nv := diskByName(t, disks, "nvme0n1")
	if nv.Available || nv.InUseBy != "ZFS pool fast" {
		t.Fatalf("ZFS member: available=%v inUseBy=%q", nv.Available, nv.InUseBy)
	}
	for _, n := range []string{"sdb", "sdc"} {
		if d := diskByName(t, disks, n); !d.Available || d.InUseBy != "" {
			t.Fatalf("empty disk %s: available=%v inUseBy=%q", n, d.Available, d.InUseBy)
		}
	}
}

func TestDiskUsageCases(t *testing.T) {
	t.Parallel()
	disk := func(kids ...blockDev) blockDev {
		return blockDev{Name: "sdx", Path: "/dev/sdx", Type: "disk", Size: 1 << 30, Children: kids}
	}
	part := func(fstype, label string, mps ...string) blockDev {
		return blockDev{Name: "sdx1", Path: "/dev/sdx1", Type: "part", FSType: fstype, Label: label, Mountpoints: mps}
	}
	cases := []struct {
		name      string
		node      blockDev
		pools     []domain.Pool
		rootPool  string
		health    string
		wantUse   string
		wantAvail bool
	}{
		{name: "empty", node: disk(), wantAvail: true},
		{name: "empty but failing", node: disk(), health: "failing", wantAvail: false},
		{name: "read-only", node: blockDev{Name: "sdx", Path: "/dev/sdx", Type: "disk", Size: 1, RO: true}, wantAvail: false},
		{name: "unmounted ext4 on the whole disk", node: blockDev{Name: "sdx", Path: "/dev/sdx", Type: "disk", Size: 1, FSType: "ext4"}, wantUse: "ext4 filesystem"},
		{name: "mounted data partition", node: disk(part("xfs", "", "/srv/backup")), wantUse: "mounted at /srv/backup"},
		{name: "swap partition", node: disk(part("swap", "", "[SWAP]")), wantUse: "swap"},
		{name: "unknown partition", node: disk(part("", "")), wantUse: "has partitions"},
		{name: "LUKS", node: disk(part("crypto_LUKS", "")), wantUse: "encrypted volume (LUKS)"},
		{name: "exported ZFS pool not imported", node: disk(part("zfs_member", "old")), wantUse: "ZFS pool old"},
		{name: "md member", node: disk(blockDev{Name: "sdx1", Path: "/dev/sdx1", Type: "part", FSType: "linux_raid_member", Children: []blockDev{{Name: "md0", Path: "/dev/md0", Type: "raid1", FSType: "ext4", Mountpoints: []string{"/srv/data"}}}}),
			pools:   []domain.Pool{{Kind: "mdadm", Name: "md0", Mountpoint: "/srv/data", Members: []domain.PoolMember{{Name: "sdx1", Path: "/dev/sdx1"}}}},
			wantUse: "mdadm array md0"},
		{name: "root on ZFS", node: disk(part("zfs_member", "rpool")), rootPool: "rpool",
			pools:   []domain.Pool{{Kind: "zfs", Name: "rpool", Members: []domain.PoolMember{{Name: "sdx1", Path: "/dev/sdx1"}}}},
			wantUse: "the operating system, ZFS pool rpool"},
		{name: "SnapRAID and mergerfs data disk", node: disk(part("ext4", "d1", "/mnt/disk1")),
			pools: []domain.Pool{
				{Kind: "snapraid", Name: "snapraid", Members: []domain.PoolMember{{Name: "d1", Path: "/mnt/disk1"}}},
				{Kind: "mergerfs", Name: "storage", Mountpoint: "/srv/storage", Members: []domain.PoolMember{{Name: "disk1", Path: "/mnt/disk1"}}},
			},
			wantUse: "SnapRAID array, mergerfs pool storage, mounted at /mnt/disk1"},
		{name: "Btrfs member by device path", node: disk(part("btrfs", "data")),
			pools:   []domain.Pool{{Kind: "btrfs", Name: "data", Members: []domain.PoolMember{{Name: "sdx1", Path: "/dev/sdx1"}}}},
			wantUse: "Btrfs filesystem data"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			health := tc.health
			if health == "" {
				health = "ok"
			}
			disks := []domain.Disk{{Name: tc.node.Name, Path: tc.node.Path, Health: health}}
			assignDiskUsage(disks, []blockDev{tc.node}, tc.pools, usageEnv{rootPool: tc.rootPool})
			if disks[0].InUseBy != tc.wantUse || disks[0].Available != tc.wantAvail {
				t.Fatalf("inUseBy=%q available=%v, want %q %v", disks[0].InUseBy, disks[0].Available, tc.wantUse, tc.wantAvail)
			}
		})
	}
}

func TestZFSRootPool(t *testing.T) {
	t.Parallel()
	if got := zfsRootPool("rpool/ROOT/pve-1 / zfs rw 0 0\nproc /proc proc rw 0 0\n"); got != "rpool" {
		t.Fatalf("root pool = %q", got)
	}
	if got := zfsRootPool("/dev/sda2 / ext4 rw 0 0\n"); got != "" {
		t.Fatalf("root pool = %q, want none", got)
	}
}

func TestParseSmartctlEarlyWarnings(t *testing.T) {
	t.Parallel()
	ataTable := func(realloc, pending, unc int) string {
		return fmt.Sprintf(`"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":%d}},{"id":9,"raw":{"value":100}},{"id":197,"raw":{"value":%d}},{"id":198,"raw":{"value":%d}}]}`, realloc, pending, unc)
	}
	cases := []struct {
		name, out, stderr string
		code              int
		wantHealth        string
		wantNote          string
		check             func(t *testing.T, d domain.Disk)
	}{
		{
			name:       "passed with no warning signs is ok",
			out:        `{"smart_support":{"available":true},"smart_status":{"passed":true},"temperature":{"current":34},"power_on_time":{"hours":12000},` + ataTable(0, 0, 0) + `}`,
			wantHealth: "ok",
			check: func(t *testing.T, d domain.Disk) {
				if *d.ReallocatedSectors != 0 || *d.PendingSectors != 0 || *d.OfflineUncorrectable != 0 || *d.PowerHours != 12000 || *d.TempC != 34 {
					t.Fatalf("counters: %+v", d)
				}
			},
		},
		{
			name:       "old lifetime errors and peak temperature are read but change no verdict",
			out:        `{"smart_status":{"passed":true},"temperature":{"current":48,"lifetime_max":94},"ata_smart_attributes":{"table":[{"id":187,"raw":{"value":214}},{"id":199,"raw":{"value":1}}]}}`,
			wantHealth: "ok",
			check: func(t *testing.T, d domain.Disk) {
				if *d.UncorrectableErrors != 214 || *d.LinkErrors != 1 || *d.MaxTempC != 94 {
					t.Fatalf("lifetime values: %+v", d)
				}
			},
		},
		{
			name:       "uncorrectable errors in raw48 are read from smartctl's string",
			out:        `{"smart_status":{"passed":true},"ata_smart_attributes":{"table":[{"id":187,"raw":{"value":214,"string":"214"}}]}}`,
			wantHealth: "ok",
			check: func(t *testing.T, d domain.Disk) {
				if d.UncorrectableErrors == nil || *d.UncorrectableErrors != 214 {
					t.Fatalf("uncorrectable errors: %v", d.UncorrectableErrors)
				}
			},
		},
		{
			// raw16(raw16): the low word is the count, the others follow in brackets.
			name:       "uncorrectable errors with packed fields count only the first",
			out:        `{"smart_status":{"passed":true},"ata_smart_attributes":{"table":[{"id":187,"raw":{"value":327686,"string":"6 (0 5)"}}]}}`,
			wantHealth: "ok",
			check: func(t *testing.T, d domain.Disk) {
				if d.UncorrectableErrors == nil || *d.UncorrectableErrors != 6 {
					t.Fatalf("uncorrectable errors: %v", d.UncorrectableErrors)
				}
			},
		},
		{
			name:       "uncorrectable errors in a format that does not start with the count are not read",
			out:        `{"smart_status":{"passed":true},"ata_smart_attributes":{"table":[{"id":187,"raw":{"value":4295032833,"string":"1 1 1"}},{"id":199,"raw":{"value":0,"string":"0"}}]}}`,
			wantHealth: "ok",
			check: func(t *testing.T, d domain.Disk) {
				if d.UncorrectableErrors != nil {
					t.Fatalf("uncorrectable errors: %d, want not reported", *d.UncorrectableErrors)
				}
			},
		},
		{
			name:       "reallocated and pending sectors are a warning although SMART passes",
			out:        `{"smart_support":{"available":true},"smart_status":{"passed":true},` + ataTable(500, 40, 0) + `}`,
			wantHealth: "warning", wantNote: "500 reallocated sectors; 40 pending sectors",
		},
		{
			name:       "offline uncorrectable alone is a warning",
			out:        `{"smart_status":{"passed":true},` + ataTable(0, 0, 1) + `}`,
			wantHealth: "warning", wantNote: "1 uncorrectable sector",
		},
		{
			name:       "failed last self-test is a warning",
			out:        `{"smart_status":{"passed":true},"ata_smart_self_test_log":{"standard":{"table":[{"status":{"value":121,"string":"Completed: read failure","passed":false}},{"status":{"value":0,"string":"Completed without error","passed":true}}]}}}`,
			wantHealth: "warning", wantNote: "Last self-test failed (Completed: read failure)",
			check: func(t *testing.T, d domain.Disk) {
				if d.LastSelfTest != "Completed: read failure" || d.LastSelfTestPassed == nil || *d.LastSelfTestPassed {
					t.Fatalf("self-test: %q %v", d.LastSelfTest, d.LastSelfTestPassed)
				}
			},
		},
		{
			name:       "prefail attribute now (exit bit 4) is failing",
			out:        `{"smart_status":{"passed":true}}`,
			code:       16,
			wantHealth: "failing",
		},
		{
			name: "NVMe fields as QEMU emulates them",
			out: `{"smart_support":{"available":true},"smart_status":{"passed":true,"nvme":{"value":0}},"temperature":{"current":50},"power_on_time":{"hours":3},
				"nvme_smart_health_information_log":{"critical_warning":0,"temperature":50,"available_spare":0,"available_spare_threshold":0,"percentage_used":0,"media_errors":0,"power_on_hours":3}}`,
			wantHealth: "ok",
			check: func(t *testing.T, d domain.Disk) {
				if d.PercentageUsed == nil || *d.PercentageUsed != 0 || d.MediaErrors == nil || *d.MediaErrors != 0 || d.AvailableSpare == nil || d.PowerHours == nil || *d.PowerHours != 3 || *d.TempC != 50 {
					t.Fatalf("NVMe fields: %+v", d)
				}
			},
		},
		{
			name:       "an NVMe drive's own temperature limits, as smartctl 7.5 prints them with -c",
			out:        `{"smart_status":{"passed":true},"temperature":{"op_limit_max":84,"critical_limit_max":88,"current":70},"nvme_smart_health_information_log":{"temperature":70}}`,
			wantHealth: "ok",
			check: func(t *testing.T, d domain.Disk) {
				if *d.TempC != 70 || d.TempWarnC == nil || *d.TempWarnC != 84 || d.TempCriticalC == nil || *d.TempCriticalC != 88 {
					t.Fatalf("temperature limits: %+v", d)
				}
			},
		},
		{
			name:       "a SATA drive's operating limit is not an alert limit",
			out:        `{"smart_status":{"passed":true},"temperature":{"current":44,"op_limit_max":70}}`,
			wantHealth: "ok",
			check: func(t *testing.T, d domain.Disk) {
				if d.TempWarnC != nil || d.TempCriticalC != nil {
					t.Fatalf("temperature limits: %+v", d)
				}
			},
		},
		{
			name:       "NVMe media errors and worn flash are warnings",
			out:        `{"smart_status":{"passed":true},"nvme_smart_health_information_log":{"available_spare":100,"available_spare_threshold":10,"percentage_used":95,"media_errors":3}}`,
			wantHealth: "warning", wantNote: "3 media errors; 95% of its rated write endurance used",
		},
		{
			name:       "NVMe spare below threshold is failing",
			out:        `{"smart_status":{"passed":true},"nvme_smart_health_information_log":{"available_spare":5,"available_spare_threshold":10,"percentage_used":20,"media_errors":0}}`,
			wantHealth: "failing",
		},
		{
			name:       "in standby",
			out:        `{"smartctl":{"messages":[{"string":"Device is in STANDBY mode, exit(2)","severity":"information"}],"exit_status":2}}`,
			code:       2,
			wantHealth: "asleep",
		},
		{
			name:       "cannot open (USB bridge, permissions) is unknown, not asleep",
			out:        `{"smartctl":{"messages":[{"string":"Smartctl open device: /dev/sdh failed: No such device","severity":"error"}],"exit_status":2}}`,
			code:       2,
			wantHealth: "unknown", wantNote: "smartctl couldn't open the disk: Smartctl open device: /dev/sdh failed: No such device",
		},
		{
			name:       "no SMART at all is unknown",
			out:        `{"smart_support":{"available":false},"smart_status":{"passed":true},"temperature":{"current":0}}`,
			wantHealth: "unknown",
			check: func(t *testing.T, d domain.Disk) {
				if d.TempC != nil {
					t.Fatalf("temperature of a disk without SMART: %v", *d.TempC)
				}
			},
		},
		{
			name:       "no verdict stays unknown",
			out:        `{"temperature":{"current":31}}`,
			wantHealth: "unknown",
		},
		{name: "not JSON", out: `smartctl: cannot open device`, code: 1, wantHealth: "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := domain.Disk{Name: "sdx", Path: "/dev/sdx", Health: "unknown"}
			parseSmartctl(&d, tc.out, tc.stderr, tc.code)
			if d.Health != tc.wantHealth {
				t.Fatalf("health = %q (%s), want %q", d.Health, d.HealthNote, tc.wantHealth)
			}
			if tc.wantNote != "" && d.HealthNote != tc.wantNote {
				t.Fatalf("note = %q, want %q", d.HealthNote, tc.wantNote)
			}
			if tc.check != nil {
				tc.check(t, d)
			}
		})
	}
}

func TestParseLVMDetectsMissingPVsAndFullThinPools(t *testing.T) {
	t.Parallel()
	vgs := `{"report":[{"vg":[{"vg_name":"data","vg_size":"2000","vg_free":"500","vg_attr":"wz-pn-","vg_missing_pv_count":"1"},{"vg_name":"pve","vg_size":"1000","vg_free":"0","vg_attr":"wz--n-","vg_missing_pv_count":"0"}]}]}`
	pvs := `{"report":[{"pv":[{"pv_name":"/dev/sdb","vg_name":"data","pv_attr":"a--","pv_size":"1000"},{"pv_name":"[unknown]","vg_name":"data","pv_attr":"a-m","pv_size":"1000"},{"pv_name":"/dev/sda3","vg_name":"pve","pv_attr":"a--","pv_size":"1000"}]}]}`
	lvs := `{"report":[{"lv":[{"lv_name":"media","vg_name":"data","lv_attr":"rwi-aor-p-","segtype":"raid1","lv_health_status":"partial","data_percent":"","metadata_percent":""},{"lv_name":"data","vg_name":"pve","lv_attr":"twi-aotz--","segtype":"thin-pool","lv_health_status":"","data_percent":"93.10","metadata_percent":"12.00"}]}]}`
	pools, probs := parseLVM(vgs, pvs, lvs)
	if len(pools) != 2 {
		t.Fatalf("pools: %+v", pools)
	}
	data, pve := pools[0], pools[1]
	if data.State != "degraded" || len(data.Members) != 2 || data.Members[1].State != "faulted" || data.UsedBytes != 1500 {
		t.Fatalf("partial VG: %+v", data)
	}
	if pve.State != "online" || pve.Members[0].Path != "/dev/sda3" {
		t.Fatalf("healthy VG: %+v", pve)
	}
	joined := strings.Join(probs, "\n")
	for _, want := range []string{"data is missing 1 physical volume", "LVM volume data/media: partial", "thin pool pve/data is 93% full"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("problems %q lack %q", joined, want)
		}
	}
}

func TestBtrfsDeviceStatsScrubAndProfile(t *testing.T) {
	t.Parallel()
	p := domain.Pool{Kind: "btrfs", Name: "data", State: "online", Members: []domain.PoolMember{{Name: "sdb", Path: "/dev/sdb"}, {Name: "sdc", Path: "/dev/sdc"}}}
	stats := `[/dev/sdb].write_io_errs    0
[/dev/sdb].read_io_errs     0
[/dev/sdb].flush_io_errs    0
[/dev/sdb].corruption_errs  0
[/dev/sdb].generation_errs  0
[/dev/sdc].write_io_errs    2
[/dev/sdc].read_io_errs     5
[/dev/sdc].flush_io_errs    1
[/dev/sdc].corruption_errs  7
[/dev/sdc].generation_errs  0
`
	probs := applyBtrfsDeviceStats(&p, stats)
	if m := p.Members[1]; m.ReadErr != 5 || m.WriteErr != 3 || m.CksumErr != 7 {
		t.Fatalf("sdc counters: %+v", m)
	}
	if len(probs) != 1 || !strings.Contains(probs[0], "/dev/sdc has errors") {
		t.Fatalf("problems: %q", probs)
	}

	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.Local)
	scrub := `UUID:             0b4f6f31-0f5c-4c5b-9a1b-2c3d4e5f6a7b
Scrub started:    Sun Mar  1 03:00:01 2026
Status:           finished
Duration:         0:12:04
Total to scrub:   1.20TiB
Rate:             1.70GiB/s
Error summary:    no errors found
`
	if probs := applyBtrfsScrubStatus(&p, scrub, now); len(probs) != 0 || !strings.HasPrefix(p.LastScrub, "2026-03-01T") || !strings.Contains(p.LastScrub, "finished, no errors found") {
		t.Fatalf("scrub: %q %q", p.LastScrub, probs)
	}
	old := strings.Replace(scrub, "Mar  1", "Jan  1", 1)
	if probs := applyBtrfsScrubStatus(&p, old, now); len(probs) != 1 || !strings.Contains(probs[0], "last scrubbed 68 days ago") {
		t.Fatalf("old scrub problems: %q", probs)
	}
	bad := strings.Replace(scrub, "no errors found", "csum=3\n  Corrected:      0\n  Uncorrectable:  3\n  Unverified:     0", 1)
	if probs := applyBtrfsScrubStatus(&p, bad, now); len(probs) != 1 || p.State != "degraded" {
		t.Fatalf("scrub with uncorrectable errors: state=%s %q", p.State, probs)
	}
	never := domain.Pool{Name: "new"}
	if probs := applyBtrfsScrubStatus(&never, "UUID: x\n\tno stats available\n", now); len(probs) != 1 || !strings.Contains(probs[0], "never been scrubbed") {
		t.Fatalf("never scrubbed: %q", probs)
	}

	df := "Data, RAID1: total=1.00GiB, used=512.00MiB\nSystem, RAID1: total=8.00MiB, used=16.00KiB\nMetadata, RAID1C3: total=256.00MiB, used=1.00MiB\nGlobalReserve, single: total=3.25MiB, used=0.00B\n"
	if got := btrfsProfile(df); got != "raid1 data, raid1c3 metadata" {
		t.Fatalf("profile = %q", got)
	}
}

func TestParseZFSRootDatasets(t *testing.T) {
	t.Parallel()
	got := parseZFSRootDatasets("tank\t3000\t5000\t/mnt/tank\nrpool\t10\t20\t/rpool\nbackup\t1\t2\tnone\n")
	if got["tank"] != (zfsRootDataset{used: 3000, avail: 5000, mountpoint: "/mnt/tank"}) || got["backup"].mountpoint != "" {
		t.Fatalf("datasets: %+v", got)
	}
}

func TestMDLastCheck(t *testing.T) {
	t.Parallel()
	if got := mdLastCheck("check\n", "0\n"); got != "last check found 0 mismatched sectors" {
		t.Fatalf("got %q", got)
	}
	if got := mdLastCheck("resync\n", "0\n"); got != "" {
		t.Fatalf("a resync is not a check: %q", got)
	}
}

// fakeProbe replays recorded command output and records each command run.
type fakeProbe struct {
	mu     sync.Mutex
	ran    []string
	tools  map[string]bool
	output map[string]string // "tool arg..." -> stdout; a prefix "exit=N " sets the exit status
	files  map[string]string
}

func (f *fakeProbe) probe() storageProbe {
	return storageProbe{
		has: func(tool string) bool { return f.tools[tool] },
		run: func(_ context.Context, tool string, args ...string) (string, string, int, error) {
			cmd := strings.TrimSpace(tool + " " + strings.Join(args, " "))
			f.mu.Lock()
			f.ran = append(f.ran, cmd)
			f.mu.Unlock()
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
		statfs: func(string) (int64, int64, int64, error) { return 0, 0, 0, errors.New("not mounted") },
		byID:   func() map[string]string { return qemuLinks },
		now:    func() time.Time { return time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC) },
	}
}

func (f *fakeProbe) ranAny(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.ran {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

const smartWarnSDB = `{"smart_support":{"available":true},"smart_status":{"passed":true},"power_on_time":{"hours":900},"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":8}},{"id":197,"raw":{"value":2}}]}}`
const smartStandby = `exit=2 {"smartctl":{"messages":[{"string":"Device is in STANDBY mode, exit(2)"}]}}`

func TestInspectDoesNotWakeSleepingDisks(t *testing.T) {
	t.Parallel()
	vgArgs := "vgs " + strings.Join(lvmVGArgs, " ")
	f := &fakeProbe{
		tools: map[string]bool{"lsblk": true, "smartctl": true, "vgs": true, "pvs": true, "lvs": true, "btrfs": true},
		output: map[string]string{
			"lsblk " + strings.Join(lsblkTreeArgs, " "):                   lsblkQEMU,
			"smartctl " + strings.Join(smartctlArgs("/dev/sda"), " "):     `{"smart_status":{"passed":true}}`,
			"smartctl " + strings.Join(smartctlArgs("/dev/sdb"), " "):     smartWarnSDB,
			"smartctl " + strings.Join(smartctlArgs("/dev/sdc"), " "):     `{"smart_status":{"passed":true}}`,
			"smartctl " + strings.Join(smartctlArgs("/dev/nvme0n1"), " "): `{"smart_status":{"passed":true}}`,
			vgArgs:                                `{"report":[{"vg":[{"vg_name":"vg0","vg_size":"100","vg_free":"0","vg_attr":"wz--n-","vg_missing_pv_count":"0"}]}]}`,
			"pvs " + strings.Join(lvmPVArgs, " "): `{"report":[{"pv":[{"pv_name":"/dev/sda2","vg_name":"vg0","pv_attr":"a--","pv_size":"100"}]}]}`,
			"btrfs filesystem show":               "",
		},
	}
	var c inventoryCache

	// Awake: LVM and a full Btrfs scan run, sdb's warning is read.
	rep := c.inspect(context.Background(), f.probe(), nil)
	if !f.ranAny(vgArgs) || !f.ranAny("btrfs filesystem show") {
		t.Fatalf("an awake scan must read LVM and Btrfs: %q", f.ran)
	}
	if d := diskByName(t, rep.Disks, "sdb"); d.Health != "warning" {
		t.Fatalf("sdb health = %q", d.Health)
	}
	if d := diskByName(t, rep.Disks, "sda"); d.Available || !strings.Contains(d.InUseBy, "the operating system") {
		t.Fatalf("OS disk: %+v", d)
	}

	// sdb goes to sleep: nothing that reads every disk may run, and the
	// last LVM result and sdb's last health stand in.
	f.mu.Lock()
	f.ran = nil
	f.output["smartctl "+strings.Join(smartctlArgs("/dev/sdb"), " ")] = smartStandby
	f.mu.Unlock()
	rep = c.inspect(context.Background(), f.probe(), func(_ context.Context, _ *domain.StorageReport, anyAsleep bool) {
		if !anyAsleep {
			t.Error("extra pools must be told a disk is asleep")
		}
	})
	if f.ranAny("vgs") || f.ranAny("pvs") || f.ranAny("lvs") {
		t.Fatalf("LVM was read while a disk slept: %q", f.ran)
	}
	for _, cmd := range f.ran {
		if cmd == "btrfs filesystem show" {
			t.Fatalf("unrestricted btrfs scan while a disk slept: %q", f.ran)
		}
	}
	if !f.ranAny("btrfs filesystem show --mounted") {
		t.Fatalf("mounted Btrfs filesystems should still be read: %q", f.ran)
	}
	sdb := diskByName(t, rep.Disks, "sdb")
	if sdb.Health != "asleep" || sdb.LastHealth != "warning" || sdb.ReallocatedSectors == nil || *sdb.ReallocatedSectors != 8 || sdb.PowerHours == nil {
		t.Fatalf("sleeping disk should keep its last health: %+v", sdb)
	}
	if len(rep.Pools) != 1 || rep.Pools[0].Name != "vg0" {
		t.Fatalf("last LVM result should stand in: %+v", rep.Pools)
	}
	if d := diskByName(t, rep.Disks, "sda"); d.InUseBy != "the operating system, LVM volume group vg0" {
		t.Fatalf("OS disk usage while asleep: %q", d.InUseBy)
	}
}

func TestSnapRAIDStatusCacheReadsInBackgroundAtMostEverySixHours(t *testing.T) {
	t.Parallel()
	var c snapRAIDStatusCache
	reads := 0
	read := func() (string, int, error) { reads++; return "status", 0, nil }
	t0 := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

	if _, _, have := c.status(t0, false, true, read, nil); have || reads != 0 {
		t.Fatal("must not read while a disk sleeps")
	}
	done := make(chan struct{})
	if _, _, have := c.status(t0, true, true, read, func() { close(done) }); have {
		t.Fatal("the first reading runs in the background")
	}
	<-done
	if out, _, have := c.status(t0.Add(time.Hour), true, true, read, nil); !have || out != "status" || reads != 1 {
		t.Fatalf("cached reading: have=%v out=%q reads=%d", have, out, reads)
	}
	done2 := make(chan struct{})
	c.status(t0.Add(7*time.Hour), true, true, read, func() { close(done2) })
	<-done2
	if reads != 2 {
		t.Fatalf("a stale reading is refreshed: reads=%d", reads)
	}

	// After a sync or scrub the old reading is not shown, and the next scan
	// reads again at once.
	c.invalidate()
	done3 := make(chan struct{})
	if _, _, have := c.status(t0.Add(7*time.Hour+time.Minute), true, true, read, func() { close(done3) }); have {
		t.Fatal("an invalidated reading must not be shown")
	}
	<-done3
	if reads != 3 {
		t.Fatalf("an invalidated reading is read again: reads=%d", reads)
	}
}

// When the machine starts, the first reading can come before the last disk is
// mounted. Its failure must not stay on the page for hours.
func TestSnapRAIDStatusFailureIsForgottenOnceTheDisksAreBack(t *testing.T) {
	t.Parallel()
	var c snapRAIDStatusCache
	code := 1
	read := func() (string, int, error) { return "status", code, nil }
	t0 := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	wait := func(at time.Time, whole bool) (int, bool) {
		done := make(chan struct{})
		_, got, have := c.status(at, true, whole, read, func() { close(done) })
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("did not read again")
		}
		return got, have
	}
	wait(t0, false)
	if _, got, have := c.status(t0.Add(time.Second), true, false, read, nil); !have || got != 1 {
		t.Fatalf("while a disk is missing the failure stands: %d %v", got, have)
	}
	if _, have := wait(t0.Add(2*time.Second), true); have {
		t.Fatal("the failure from before the disks were mounted is still shown")
	}
	// A failure with every disk there is shown, and tried again soon.
	if _, got, have := c.status(t0.Add(time.Minute), true, true, read, nil); !have || got != 1 {
		t.Fatalf("a failure with every disk there: %d %v", got, have)
	}
	code = 0
	wait(t0.Add(20*time.Minute), true)
	if _, got, have := c.status(t0.Add(21*time.Minute), true, true, read, nil); !have || got != 0 {
		t.Fatalf("after it works again: %d %v", got, have)
	}
}

func TestMockInventoryShowsOSDiskWarningDiskAndFreeDisks(t *testing.T) {
	t.Parallel()
	rep, err := NewMock().InspectStorage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range rep.Disks {
		if d.Name == "sr0" || d.Name == "zram0" {
			t.Fatalf("%s is not a physical disk", d.Name)
		}
		if d.ByID == "" {
			t.Fatalf("disk %s has no by-id path", d.Name)
		}
	}
	if d := diskByName(t, rep.Disks, "nvme0n1"); d.Available || !strings.HasPrefix(d.InUseBy, "the operating system") || d.ByID != "/dev/disk/by-id/nvme-Samsung_SSD_990_PRO_1TB_S6Z2001" {
		t.Fatalf("OS disk: %+v", d)
	}
	if d := diskByName(t, rep.Disks, "sdb"); d.Health != "warning" || d.InUseBy != "ZFS pool tank" {
		t.Fatalf("warning disk: %+v", d)
	}
	if d := diskByName(t, rep.Disks, "sde"); d.Available || !strings.Contains(d.InUseBy, "SnapRAID array") {
		t.Fatalf("SnapRAID data disk: %+v", d)
	}
	for _, n := range []string{"sdc", "sdd"} {
		if d := diskByName(t, rep.Disks, n); !d.Available || d.InUseBy != "" || d.Health != "ok" {
			t.Fatalf("free disk %s: %+v", n, d)
		}
	}
	if !strings.Contains(strings.Join(rep.Problems, "\n"), "sdb (serial VDG102) shows early signs of failure") {
		t.Fatalf("problems: %q", rep.Problems)
	}
}
