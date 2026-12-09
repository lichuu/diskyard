package demo

import (
	"fmt"
	"strings"
	"time"
)

// The block device tree under the demo's disks (partitions, the md array,
// LVM), udev's by-id names for them, the Btrfs filesystem's /sys record and
// scrub record, and LVM's reports: what the storage reader finds on a host
// like this. Every name, serial and id is made up.

// srvUUID is the demo Btrfs filesystem's id.
const srvUUID = "5d1e9c3a-7b2f-4c8e-9a61-0f2d3b4c5e6a"

func majMin(i int, d demoDisk) string {
	if d.tran == "nvme" {
		return fmt.Sprintf("259:%d", (i-4)*4)
	}
	n := i
	if i > 5 {
		n = i - 2 // the NVMe disks sit between sdd and sde in the list
	}
	return fmt.Sprintf("8:%d", n*16)
}

func udevFile(i int, d demoDisk) string { return "run/udev/data/b" + majMin(i, d) }

// udevRecord is the part of udev's record the reader uses: the by-id links.
func udevRecord(d demoDisk) string {
	model := strings.ReplaceAll(d.model, " ", "_")
	if d.tran == "nvme" {
		return "S:disk/by-id/nvme-" + model + "_" + d.serial + "\nS:disk/by-id/nvme-eui.0025385b71b0" + strings.ToLower(d.serial[len(d.serial)-4:]) + "\n"
	}
	return "S:disk/by-id/ata-" + model + "_" + d.serial + "\nS:disk/by-id/wwn-0x5000c500" + strings.ToLower(d.serial[len(d.serial)-4:]) + "beef\n"
}

func part(name, fstype, mountpoint string, size int64, children ...map[string]any) map[string]any {
	m := map[string]any{"name": name, "path": "/dev/" + name, "size": size, "type": "part", "fstype": nilIf(fstype), "mountpoint": nilIf(mountpoint)}
	if len(children) > 0 {
		m["children"] = children
	}
	return m
}

func nilIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// lsblkDisk is one disk as lsblk --json lists it with its children.
func lsblkDisk(i int, d demoDisk) map[string]any {
	m := map[string]any{"name": d.name, "path": "/dev/" + d.name, "size": d.size, "model": d.model, "serial": d.serial,
		"rota": d.rota, "type": "disk", "tran": d.tran, "maj:min": majMin(i, d), "pttype": nil, "fstype": nil}
	gpt := func(kids ...map[string]any) {
		m["pttype"] = "gpt"
		m["children"] = kids
	}
	md0 := map[string]any{"name": "md0", "path": "/dev/md0", "size": int64(960073039872), "type": "raid1", "fstype": "ext4", "mountpoint": "/srv/vm"}
	switch d.name {
	case "sda", "sdb", "sdc":
		// ZFS on a whole disk: its data partition and a small reserved one.
		gpt(part(d.name+"1", "zfs_member", "", d.size-8388608), part(d.name+"9", "", "", 8388608))
	case "nvme0n1":
		gpt(part("nvme0n1p1", "vfat", "/boot/efi", 536870912), part("nvme0n1p2", "ext4", "/", 38654705664),
			part("nvme0n1p3", "linux_raid_member", "", 960074088448, md0))
	case "nvme1n1":
		gpt(part("nvme1n1p1", "", "", 536870912), part("nvme1n1p2", "", "", 38654705664),
			part("nvme1n1p3", "linux_raid_member", "", 960074088448, md0))
	case "sde", "sdf", "sdg":
		mounts := map[string]string{"sde": "/srv/disk1", "sdf": "/srv/disk2", "sdg": "/srv/parity"}
		gpt(part(d.name+"1", "ext4", mounts[d.name], d.size-1048576))
	case "sdh", "sdi":
		// Btrfs on the whole disks.
		m["fstype"], m["uuid"] = "btrfs", srvUUID
		if d.name == "sdh" {
			m["mountpoint"] = "/srv"
		}
	case "sdj":
		lv := func(name, mountpoint string, size int64, kids ...map[string]any) map[string]any {
			l := map[string]any{"name": name, "path": "/dev/mapper/" + name, "size": size, "type": "lvm", "mountpoint": nilIf(mountpoint)}
			if mountpoint != "" {
				l["fstype"] = "ext4"
			}
			if len(kids) > 0 {
				l["children"] = kids
			}
			return l
		}
		thin := lv("vg0-data-tpool", "", 1500000000000, lv("vg0-data", "", 1500000000000), lv("vg0-vm--101--disk--0", "", 107374182400))
		gpt(part("sdj1", "LVM2_member", "", 2000397795328,
			lv("vg0-data_tmeta", "", 104857600, thin), lv("vg0-data_tdata", "", 1500000000000, thin),
			lv("vg0-isos", "/srv/isos", 214748364800)))
	}
	return m
}

// writeStack writes the Btrfs and LVM files.
func writeStack(files map[string][]byte, put func(string, any) error, now time.Time) error {
	sys := "sys/fs/btrfs/" + srvUUID + "/"
	const dataUsed, metaUsed = int64(1394021875712), int64(4294967296)
	for name, v := range map[string]string{
		"label":             "srv",
		"devinfo/1/missing": "0", "devinfo/1/replace_target": "0",
		"devinfo/2/missing": "0", "devinfo/2/replace_target": "0",
		"devinfo/1/error_stats": "write_errs 0\nread_errs 0\nflush_errs 0\ncorruption_errs 0\ngeneration_errs 0",
		"devinfo/2/error_stats": "write_errs 0\nread_errs 0\nflush_errs 0\ncorruption_errs 0\ngeneration_errs 0",
		// devices/*/size is in 512-byte sectors.
		"devices/sdh/size":                     "7814037168",
		"devices/sdi/size":                     "7814037168",
		"allocation/data/raid1/used_bytes":     fmt.Sprint(dataUsed / 2),
		"allocation/data/disk_used":            fmt.Sprint(dataUsed),
		"allocation/metadata/raid1/used_bytes": fmt.Sprint(metaUsed / 2),
		"allocation/metadata/disk_used":        fmt.Sprint(metaUsed),
		"allocation/system/raid1/used_bytes":   "16384",
		"allocation/system/disk_used":          "65536",
	} {
		files[sys+name] = []byte(v + "\n")
	}
	// The last scrub, nine days ago, took two and a half hours.
	start := now.Add(-9 * 24 * time.Hour).Unix()
	var scrub strings.Builder
	scrub.WriteString("scrub status:1\n")
	for devid := 1; devid <= 2; devid++ {
		fmt.Fprintf(&scrub, "%s:%d|data_extents_scrubbed:1712204|tree_extents_scrubbed:65536|data_bytes_scrubbed:%d|tree_bytes_scrubbed:%d|read_errors:0|csum_errors:0|verify_errors:0|no_csum:4096|csum_discards:0|super_errors:0|malloc_errors:0|uncorrectable_errors:0|corrected_errors:0|last_physical:%d|t_start:%d|t_resumed:0|duration:%d|canceled:0|finished:1\n",
			srvUUID, devid, dataUsed/2, metaUsed/2, dataUsed/2+metaUsed/2, start, 9000+devid*61)
	}
	files["var/lib/btrfs/scrub.status."+srvUUID] = []byte(scrub.String())
	stats := func(dev string, devid int) map[string]any {
		return map[string]any{"device": dev, "devid": devid, "write_io_errs": 0, "read_io_errs": 0, "flush_io_errs": 0, "corruption_errs": 0, "generation_errs": 0}
	}
	if err := put("fake/btrfs-device-stats.json", map[string]any{"/srv": map[string]any{
		"__header": map[string]any{"version": "1"}, "device-stats": []any{stats("/dev/sdh", 1), stats("/dev/sdi", 2)},
	}}); err != nil {
		return err
	}

	// LVM reports every value as a string.
	report := func(key string, rows ...map[string]string) error {
		return put("fake/"+key+"s.json", map[string]any{"report": []any{map[string]any{key: rows}}})
	}
	if err := report("vg", map[string]string{"vg_name": "vg0", "vg_uuid": "Dm0vG0-Demo-0001-Vg00-AbCd-EfGh-IjKlMn", "vg_size": "2000397795328",
		"vg_free": "177649631232", "vg_attr": "wz--n-", "pv_count": "1", "lv_count": "3", "vg_missing_pv_count": "0"}); err != nil {
		return err
	}
	if err := report("pv", map[string]string{"pv_name": "/dev/sdj1", "pv_uuid": "Dm0pV1-Demo-0001-AbCd-EfGh-IjKl-MnOpQr", "vg_name": "vg0",
		"pv_size": "2000397795328", "pv_free": "177649631232", "pv_attr": "a--"}); err != nil {
		return err
	}
	lvRow := func(name, path, dm, size, attr, seg, pool, data, meta string) map[string]string {
		return map[string]string{"vg_name": "vg0", "lv_name": name, "lv_path": path, "lv_dm_path": dm, "lv_size": size, "lv_attr": attr,
			"segtype": seg, "pool_lv": pool, "lv_health_status": "", "sync_percent": "", "data_percent": data, "metadata_percent": meta}
	}
	return report("lv",
		lvRow("data", "", "/dev/mapper/vg0-data", "1500000000000", "twi-aotz--", "thin-pool", "", "41.37", "12.06"),
		lvRow("isos", "/dev/vg0/isos", "/dev/mapper/vg0-isos", "214748364800", "-wi-ao----", "linear", "", "", ""),
		lvRow("vm-101-disk-0", "/dev/vg0/vm-101-disk-0", "/dev/mapper/vg0-vm--101--disk--0", "107374182400", "Vwi-aotz--", "thin", "data", "73.80", ""),
	)
}
