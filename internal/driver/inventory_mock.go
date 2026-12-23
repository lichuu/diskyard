package driver

import "diskyard/internal/domain"

// mockSMART is what smartctl would report for one mock disk: the counters
// on a Disk and the overall verdict. The mock judges health from it with
// domain.JudgeDiskHealth, as the Linux driver does.
type mockSMART struct {
	counters domain.Disk
	verdict  string
}

// mockBlockTree is the mock machine as lsblk would show it: an OS disk, two
// ZFS mirror members (one with early SMART warnings), three disks mounted
// for SnapRAID and mergerfs, two empty disks, and a disk moved from another
// NAS that still holds its files and has logged uncorrectable errors.
func mockBlockTree() ([]blockDev, map[string]string, map[string]mockSMART) {
	const tb8 = 8_001_563_222_016
	const tb4 = 4_000_787_030_016
	disk := func(name, model, serial, tran string, size int64, rota bool, kids ...blockDev) blockDev {
		return blockDev{Name: name, Path: "/dev/" + name, Type: "disk", Size: size, Model: model, Serial: serial, Tran: tran, Rota: rota, Children: kids}
	}
	part := func(name, fstype, label string, mps ...string) blockDev {
		return blockDev{Name: name, Path: "/dev/" + name, Type: "part", FSType: fstype, Label: label, Mountpoints: mps}
	}
	tree := []blockDev{
		disk("nvme0n1", "Samsung 990 PRO 1TB", "S6Z2001", "nvme", 1_000_204_886_016, false,
			part("nvme0n1p1", "vfat", "", "/boot/efi"),
			part("nvme0n1p2", "ext4", "", "/"),
			part("nvme0n1p3", "swap", "", "[SWAP]")),
		disk("sda", "WD Red Plus 8TB", "VDG101", "sata", tb8, true,
			part("sda1", "zfs_member", "tank"), part("sda9", "", "")),
		disk("sdb", "WD Red Plus 8TB", "VDG102", "sata", tb8, true,
			part("sdb1", "zfs_member", "tank"), part("sdb9", "", "")),
		disk("sdc", "Seagate IronWolf 8TB", "ST8003", "sata", tb8, true),
		disk("sdd", "Seagate IronWolf 8TB", "ST8004", "sata", tb8, true),
		disk("sde", "WD Red Plus 4TB", "VDG201", "sata", tb4, true, part("sde1", "ext4", "disk1", "/mnt/disk1")),
		disk("sdf", "WD Red Plus 4TB", "VDG202", "sata", tb4, true, part("sdf1", "ext4", "disk2", "/mnt/disk2")),
		disk("sdg", "WD Red Plus 4TB", "VDG203", "sata", tb4, true, part("sdg1", "ext4", "parity1", "/mnt/parity1")),
		disk("sdh", "Toshiba N300 4TB", "TSB304", "sata", tb4, true,
			blockDev{Name: "sdh1", Path: "/dev/sdh1", Type: "part", Size: tb4 - 1_048_576, FSType: "btrfs", Label: "disk3", UUID: "7b3e9c41-5d2a-4f8e-b61c-0a9d8e7f6c54"}),
		{Name: "sr0", Path: "/dev/sr0", Type: "rom", Size: 1_073_741_312, Model: "QEMU DVD-ROM", Tran: "sata"},
		{Name: "zram0", Path: "/dev/zram0", Type: "disk", Size: 4_294_967_296, Mountpoints: []string{"[SWAP]"}},
	}
	links := map[string]string{
		"/dev/disk/by-id/nvme-Samsung_SSD_990_PRO_1TB_S6Z2001":       "/dev/nvme0n1",
		"/dev/disk/by-id/nvme-eui.002538b231b2c3d4":                  "/dev/nvme0n1",
		"/dev/disk/by-id/nvme-Samsung_SSD_990_PRO_1TB_S6Z2001-part2": "/dev/nvme0n1p2",
		"/dev/disk/by-id/ata-WDC_WD80EFBX_VDG101":                    "/dev/sda",
		"/dev/disk/by-id/ata-WDC_WD80EFBX_VDG101-part1":              "/dev/sda1",
		"/dev/disk/by-id/wwn-0x50014ee2b5c1a101":                     "/dev/sda",
		"/dev/disk/by-id/ata-WDC_WD80EFBX_VDG102":                    "/dev/sdb",
		"/dev/disk/by-id/ata-WDC_WD80EFBX_VDG102-part1":              "/dev/sdb1",
		"/dev/disk/by-id/ata-ST8000VN004_ST8003":                     "/dev/sdc",
		"/dev/disk/by-id/ata-ST8000VN004_ST8004":                     "/dev/sdd",
		"/dev/disk/by-id/ata-WDC_WD40EFPX_VDG201":                    "/dev/sde",
		"/dev/disk/by-id/ata-WDC_WD40EFPX_VDG202":                    "/dev/sdf",
		"/dev/disk/by-id/ata-WDC_WD40EFPX_VDG203":                    "/dev/sdg",
		"/dev/disk/by-id/ata-TOSHIBA_HDWG440_TSB304":                 "/dev/sdh",
	}
	n := func(v int64) *int64 { return &v }
	i := func(v int) *int { return &v }
	ata := func(temp, hours int, realloc, pending int64) domain.Disk {
		return domain.Disk{TempC: i(temp), PowerHours: i(hours), ReallocatedSectors: n(realloc), PendingSectors: n(pending), OfflineUncorrectable: n(0),
			MaxTempC: i(temp + 14), UncorrectableErrors: n(0), LinkErrors: n(0),
			LastSelfTest: "Completed without error", LastSelfTestPassed: boolPtr(true)}
	}
	smart := map[string]mockSMART{
		"nvme0n1": {verdict: domain.SMARTPassed, counters: domain.Disk{TempC: i(41), TempWarnC: i(84), TempCriticalC: i(88), PowerHours: i(4120), PercentageUsed: i(3), AvailableSpare: i(100), AvailableSpareThreshold: i(10), MediaErrors: n(0)}},
		"sda":     {verdict: domain.SMARTPassed, counters: ata(34, 12450, 0, 0)},
		// Passes the drive's own check, but has started remapping sectors.
		"sdb": {verdict: domain.SMARTPassed, counters: ata(37, 18210, 8, 2)},
		"sdc": {verdict: domain.SMARTPassed, counters: ata(33, 4120, 0, 0)},
		"sdd": {verdict: domain.SMARTPassed, counters: ata(33, 4120, 0, 0)},
		"sde": {verdict: domain.SMARTPassed, counters: ata(35, 21030, 0, 0)},
		"sdf": {verdict: domain.SMARTPassed, counters: ata(36, 21030, 0, 0)},
		"sdg": {verdict: domain.SMARTPassed, counters: ata(35, 21030, 0, 0)},
		// Came from another NAS with uncorrectable errors already logged.
		"sdh": {verdict: domain.SMARTPassed, counters: func() domain.Disk { d := ata(34, 30210, 0, 0); d.UncorrectableErrors = n(214); return d }()},
	}
	return tree, links, smart
}

func boolPtr(b bool) *bool { return &b }

// mockDisks turns the mock's block tree, SMART readings and pools into the
// disk list with the same functions the Linux driver uses.
func mockDisks(tree []blockDev, links map[string]string, smart map[string]mockSMART, pools []domain.Pool) ([]domain.Disk, []string) {
	disks := disksFromTree(tree, links)
	var problems []string
	for i := range disks {
		d := &disks[i]
		if s, ok := smart[d.Name]; ok {
			c := s.counters
			d.TempC, d.MaxTempC, d.PowerHours = c.TempC, c.MaxTempC, c.PowerHours
			d.TempWarnC, d.TempCriticalC = c.TempWarnC, c.TempCriticalC
			d.UncorrectableErrors, d.LinkErrors = c.UncorrectableErrors, c.LinkErrors
			d.ReallocatedSectors, d.PendingSectors, d.OfflineUncorrectable = c.ReallocatedSectors, c.PendingSectors, c.OfflineUncorrectable
			d.MediaErrors, d.PercentageUsed, d.AvailableSpare, d.AvailableSpareThreshold = c.MediaErrors, c.PercentageUsed, c.AvailableSpare, c.AvailableSpareThreshold
			d.LastSelfTest, d.LastSelfTestPassed = c.LastSelfTest, c.LastSelfTestPassed
			domain.JudgeDiskHealth(d, s.verdict)
		}
		problems = append(problems, diskProblems(*d)...)
	}
	assignDiskUsage(disks, tree, pools, usageEnv{links: links})
	return disks, problems
}
