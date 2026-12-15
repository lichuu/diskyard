package driver

import (
	"context"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// btrfsUsageRAID1Full is `btrfs filesystem usage -b` of a RAID1 filesystem on
// two unequal devices: everything on the 10 GiB one is allocated, the 20 GiB
// one has 10 GiB left, and metadata is nearly full. The layout follows the
// format strings of btrfs-progs 6.14 (cmds/filesystem-usage.c); the numbers
// are made up, not read from a mounted filesystem.
const btrfsUsageRAID1Full = `Overall:
    Device size:		       32212254720
    Device allocated:		       21474836480
    Device unallocated:		       10737418240
    Device missing:		                 0
    Device slack:		                 0
    Used:			       19305332736
    Free (estimated):		         538099712	(min: 538099712)
    Free (statfs, df):		         538099712
    Data ratio:			              2.00
    Metadata ratio:		              2.00
    Global reserve:		          16777216	(used: 0)
    Multiple profiles:		                no

Data,RAID1: Size:10192158720, Used:9663676416 (94.81%)
   /dev/sdb	10192158720
   /dev/sdc	10192158720

Metadata,RAID1: Size:536870912, Used:520093696 (96.87%)
   /dev/sdb	 536870912
   /dev/sdc	 536870912

System,RAID1: Size:8388608, Used:16384 (0.20%)
   /dev/sdb	   8388608
   /dev/sdc	   8388608

Unallocated:
   /dev/sdb	         0
   /dev/sdc	10737418240
`

func TestParseBtrfsUsage(t *testing.T) {
	t.Parallel()
	a := parseBtrfsUsage(btrfsUsageRAID1Full)
	if a == nil {
		t.Fatal("no allocation read")
	}
	want := domain.BtrfsAllocation{
		DeviceBytes: 32212254720, UnallocatedBytes: 10737418240, MetadataProfile: "raid1",
		MetadataTotalBytes: 536870912, MetadataUsedBytes: 520093696, GlobalReserveBytes: 16777216,
		// RAID1 needs room on two devices: 10 GiB on one alone holds nothing.
		MetadataAllocatableBytes: 0,
	}
	if *a != want {
		t.Fatalf("allocation:\n got %+v\nwant %+v", *a, want)
	}
	if !domain.BtrfsMetadataLow(*a, false) {
		t.Fatal("metadata nearly full with nothing to allocate must be low")
	}

	// The same disks with DUP metadata can still use the 10 GiB.
	dup := strings.ReplaceAll(btrfsUsageRAID1Full, "Metadata,RAID1", "Metadata,DUP")
	if a := parseBtrfsUsage(dup); a == nil || a.MetadataProfile != "dup" || a.MetadataAllocatableBytes < 4*1024*1024*1024 || domain.BtrfsMetadataLow(*a, false) {
		t.Fatalf("dup: %+v", a)
	}

	// A conversion stopped half way: the profile that can allocate less counts.
	two := strings.Replace(btrfsUsageRAID1Full, "System,RAID1", "Metadata,single: Size:268435456, Used:0 (0.00%)\n   /dev/sdc\t 268435456\n\nSystem,RAID1", 1)
	if a := parseBtrfsUsage(two); a == nil || a.MetadataProfile != "raid1+single" || a.MetadataAllocatableBytes != 0 || a.MetadataTotalBytes != 536870912+268435456 {
		t.Fatalf("two metadata profiles: %+v", a)
	}

	// A missing device has no room to give.
	missing := strings.Replace(btrfsUsageRAID1Full, "   /dev/sdb\t         0\n", "   /dev/sdb\t         0\n   missing\t5368709120\n", 1)
	if a := parseBtrfsUsage(missing); a == nil || a.MetadataAllocatableBytes != 0 {
		t.Fatalf("missing device: %+v", a)
	}

	// Without the per-device lines (not run as root) what can be allocated
	// is not known, and nothing is judged.
	noDevs := btrfsUsageRAID1Full[:strings.Index(btrfsUsageRAID1Full, "Unallocated:")]
	if a := parseBtrfsUsage(noDevs); a == nil || a.MetadataAllocatableBytes != -1 || a.MetadataProfile != "" || domain.BtrfsMetadataLow(*a, false) {
		t.Fatalf("without devices: %+v", a)
	}

	// Data and metadata in the same chunks (mixed block groups): not judged.
	mixed := "Overall:\n    Device size:\t\t        1073741824\n\nData+Metadata,single: Size:1073741824, Used:1069547520 (99.61%)\n   /dev/sdb\t1073741824\n\nUnallocated:\n   /dev/sdb\t         0\n"
	if a := parseBtrfsUsage(mixed); a == nil || a.MetadataProfile != "" || domain.BtrfsMetadataLow(*a, false) {
		t.Fatalf("mixed: %+v", a)
	}
	if parseBtrfsUsage("WARNING: something\n") != nil {
		t.Fatal("output without chunks must read as nothing")
	}
}

func TestInspectBtrfsAllocationWaitsWhileADiskSleeps(t *testing.T) {
	t.Parallel()
	usage := "btrfs filesystem usage -b /mnt/data"
	f := &fakeProbe{
		tools: map[string]bool{"lsblk": true, "smartctl": true, "btrfs": true, "findmnt": true},
		output: map[string]string{
			"lsblk " + strings.Join(lsblkTreeArgs, " "):                   lsblkQEMU,
			"smartctl " + strings.Join(smartctlArgs("/dev/sda"), " "):     `{"smart_status":{"passed":true}}`,
			"smartctl " + strings.Join(smartctlArgs("/dev/sdb"), " "):     `{"smart_status":{"passed":true}}`,
			"smartctl " + strings.Join(smartctlArgs("/dev/sdc"), " "):     `{"smart_status":{"passed":true}}`,
			"smartctl " + strings.Join(smartctlArgs("/dev/nvme0n1"), " "): `{"smart_status":{"passed":true}}`,
			"btrfs filesystem show":                                       "Label: 'data'  uuid: 2ac6a1d9-2b3d-4a2c-9f2e-6c3c1f0e9d11\n\tTotal devices 2 FS bytes used 18.00GiB\n\tdevid    1 size 10.00GiB used 10.00GiB path /dev/sdb\n\tdevid    2 size 20.00GiB used 10.00GiB path /dev/sdc\n",
			"findmnt -rn -t btrfs -o SOURCE,TARGET":                       "/dev/sdb /mnt/data\n",
			usage:                                                         btrfsUsageRAID1Full,
		},
	}
	f.output["btrfs filesystem show --mounted"] = f.output["btrfs filesystem show"]
	var c inventoryCache
	pool := func(rep domain.StorageReport) domain.Pool {
		t.Helper()
		for _, p := range rep.Pools {
			if p.Kind == "btrfs" && p.Name == "data" {
				return p
			}
		}
		t.Fatalf("no Btrfs pool data: %+v", rep.Pools)
		return domain.Pool{}
	}

	p := pool(c.inspect(context.Background(), f.probe(), nil))
	if p.Allocation == nil || p.Allocation.UnallocatedBytes != 10737418240 || p.Allocation.MetadataUsedBytes != 520093696 {
		t.Fatalf("awake: allocation %+v", p.Allocation)
	}

	// sdc sleeps: the chunk tree is not read; the last reading stands in.
	f.mu.Lock()
	f.ran = nil
	f.output["smartctl "+strings.Join(smartctlArgs("/dev/sdc"), " ")] = smartStandby
	f.mu.Unlock()
	p = pool(c.inspect(context.Background(), f.probe(), nil))
	if f.ranAny(usage) {
		t.Fatalf("btrfs filesystem usage ran while a disk slept: %q", f.ran)
	}
	if p.Allocation == nil || p.Allocation.UnallocatedBytes != 10737418240 {
		t.Fatalf("asleep: the last allocation should stand in: %+v", p.Allocation)
	}

	// A cache that never read the pool says nothing rather than guess.
	var fresh inventoryCache
	if p := pool(fresh.inspect(context.Background(), f.probe(), nil)); p.Allocation != nil {
		t.Fatalf("asleep with no reading: %+v", p.Allocation)
	}
}
