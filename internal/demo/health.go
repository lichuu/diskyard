package demo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/job"
	"diskyard/internal/system"
)

// The demo's disks, pool and backups are files the fake host's runner
// answers from (see system.DevRunner), read by the real parsers, so the
// pages show exactly what diskyard would make of such a host:
//   - seven SATA disks and two NVMe disks; sdc has 8 reallocated sectors (the
//     one storage problem) and sdd is asleep;
//   - a healthy raidz1 pool "tank" over sda, sdb and sdc, mounted on /mnt,
//     scrubbed a week ago (by hand; its monthly scrub runs on the 1st);
//   - md0, a raid1 mirror over the two NVMe disks, checked by hand;
//   - SnapRAID over sde and sdf with parity on sdg, synced nightly and
//     scrubbed weekly, one sync refused three nights ago and then synced
//     anyway (see maintenance.go);
//   - Btrfs filesystem "srv", raid1 over sdh and sdi, mounted on /srv (where
//     the archive share's subvolume is), scrubbed nine days ago;
//   - LVM volume group vg0 on sdj1, an SSD: thin pool "data" with the VM
//     disk the offsite backup snapshots, and "isos" mounted on /srv/isos;
//   - sdk, a new 8 TB disk with nothing on it: the disk the Storage page
//     offers in place of sdc, or to grow a pool (see stack.go);
//   - backups "offsite" (restic, a few hours old, holding /mnt/documents and
//     /mnt/media) and "local" (borg, several days old: the one backup
//     problem); offsite is a job diskyard runs, with a week of history (one
//     run a warning) and a verify six days ago.
//
// Every time is relative to when the files are written, at start, at every
// reset and every hour (RunRefresh), so the demo never ages into a stale
// backup or an overdue scrub by itself.

// RefreshEvery is how often RunRefresh writes the files again.
const RefreshEvery = time.Hour

type demoDisk struct {
	name, model, serial, tran string
	size                      int64
	rota                      bool
	temp, hours, realloc      int64
	asleep                    bool
}

var demoDisks = []demoDisk{
	{name: "sda", model: "WDC WD80EFZZ-68BTXN0", serial: "WD-DEMO0001", tran: "sata", size: 8001563222016, rota: true, temp: 33, hours: 21034},
	{name: "sdb", model: "WDC WD80EFZZ-68BTXN0", serial: "WD-DEMO0002", tran: "sata", size: 8001563222016, rota: true, temp: 34, hours: 21029},
	{name: "sdc", model: "WDC WD80EFZZ-68BTXN0", serial: "WD-DEMO0003", tran: "sata", size: 8001563222016, rota: true, temp: 35, hours: 20988, realloc: 8},
	{name: "sdd", model: "ST4000VN006-3CW104", serial: "ZDEMO0004", tran: "sata", size: 4000787030016, rota: true, asleep: true},
	{name: "nvme0n1", model: "Samsung SSD 980 1TB", serial: "S6DEMO0005", tran: "nvme", size: 1000204886016, temp: 38, hours: 9120},
	{name: "nvme1n1", model: "Samsung SSD 980 1TB", serial: "S6DEMO0006", tran: "nvme", size: 1000204886016, temp: 37, hours: 9118},
	{name: "sde", model: "ST8000VN004-3CP101", serial: "WDEMO0007", tran: "sata", size: 8001563222016, rota: true, temp: 32, hours: 15210},
	{name: "sdf", model: "ST8000VN004-3CP101", serial: "WDEMO0008", tran: "sata", size: 8001563222016, rota: true, temp: 33, hours: 15207},
	{name: "sdg", model: "ST8000VN004-3CP101", serial: "WDEMO0009", tran: "sata", size: 8001563222016, rota: true, temp: 31, hours: 15199},
	{name: "sdh", model: "ST4000VN006-3CW104", serial: "ZDEMO0010", tran: "sata", size: 4000787030016, rota: true, temp: 32, hours: 11870},
	{name: "sdi", model: "ST4000VN006-3CW104", serial: "ZDEMO0011", tran: "sata", size: 4000787030016, rota: true, temp: 33, hours: 11868},
	{name: "sdj", model: "Samsung SSD 870 EVO 2TB", serial: "S6DEMO0012", tran: "sata", size: 2000398934016, temp: 30, hours: 8211},
	{name: "sdk", model: "WDC WD80EFZZ-68BTXN0", serial: "WD-DEMO0013", tran: "sata", size: 8001563222016, rota: true, temp: 30, hours: 112},
}

// backupsConfig is the demo's backups.json.
var backupsConfig = []system.BackupConfig{
	{Name: "offsite", Kind: system.BackupRestic, Repository: "s3:https://s3.example.com/demo-backups", MaxAgeHours: 36,
		EnvFile: demoEnvFile, Job: &system.BackupJob{
			Schedule: system.JobSchedule{At: "02:00"},
			Host:     "nas", Tags: []string{"nightly"},
			Sources: []system.JobSource{
				{Path: "/mnt/documents", RequireContent: true},
				{Path: "/mnt/media", RequireContent: true},
				{LVMSnapshot: "vg0/vm-101-disk-0"},
				{Pull: "backup@router.example.com:/etc/config/", Into: "/var/lib/diskyard-staging/router"},
			},
			Excludes:  []string{"*.tmp", ".Trash-*"},
			Retention: &system.JobRetention{KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 6, PruneOn: "sun", MaxUnused: "10%"},
			Verify: &system.JobVerify{Schedule: system.JobSchedule{At: "12:00", DayOfMonth: 1}, ReadDataSubset: "3%",
				RestoreSample: true, SampleUnder: []string{"/mnt/documents"}},
			Heartbeat: &system.JobHeartbeat{Kind: system.HeartbeatGatus, URLEnv: "GATUS_URL", TokenEnv: "GATUS_TOKEN",
				Endpoint: "backups_offsite", VerifyEndpoint: "backups_offsite-verify"},
		}},
	{Name: "local", Kind: system.BackupBorg, Repository: "/mnt/backups/borg", MaxAgeHours: 48},
}

// demoEnvFile is the offsite backup's env file on the fake host; its values
// are made up, for the heartbeat the job names.
const demoEnvFile = "/etc/diskyard/backup-offsite.env"

// writeHealth writes the fake host's status files in dir (the System's
// Root), with times relative to now.
func writeHealth(dir string, now time.Time) error {
	files := map[string][]byte{}
	put := func(name string, v any) error {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		files[name] = append(b, '\n')
		return nil
	}

	var devs []map[string]any
	for i, d := range demoDisks {
		devs = append(devs, lsblkDisk(i, d))
		files[udevFile(i, d)] = []byte(udevRecord(d))
		if err := put("fake/smartctl-"+d.name+".json", smartJSON(d)); err != nil {
			return err
		}
		if d.asleep {
			files["fake/smartctl-"+d.name+".json"] = append([]byte("# exit 2\n"), files["fake/smartctl-"+d.name+".json"]...)
		}
	}
	if err := put("fake/lsblk.json", map[string]any{"blockdevices": devs}); err != nil {
		return err
	}

	// zpool list -p counts raw space, parity included.
	const size, alloc = 23991808753664, 9216850591744
	files["fake/zpool-list.txt"] = fmt.Appendf(nil, "tank\t%d\t%d\t%d\tONLINE\n", size, alloc, size-alloc)
	scrub := now.Add(-7 * 24 * time.Hour).Local()
	var status strings.Builder
	fmt.Fprintf(&status, "  pool: tank\n state: ONLINE\n  scan: scrub repaired 0B in 07:41:12 with 0 errors on %s\nconfig:\n\n", scrub.Format("Mon Jan _2 15:04:05 2006"))
	fmt.Fprintf(&status, "\t%-40s  %-8s %5s %5s %5s\n", "NAME", "STATE", "READ", "WRITE", "CKSUM")
	fmt.Fprintf(&status, "\t%-40s  %-8s %5d %5d %5d\n", "tank", "ONLINE", 0, 0, 0)
	fmt.Fprintf(&status, "\t  %-38s  %-8s %5d %5d %5d\n", "raidz1-0", "ONLINE", 0, 0, 0)
	for _, d := range demoDisks[:3] {
		id := "ata-" + strings.ReplaceAll(d.model, " ", "_") + "_" + d.serial
		fmt.Fprintf(&status, "\t    %-36s  %-8s %5d %5d %5d\n", id, "ONLINE", 0, 0, 0)
	}
	status.WriteString("\nerrors: No known data errors\n")
	files["fake/zpool-status.txt"] = []byte(status.String())
	files["sys/module/zfs/version"] = []byte("2.2.7-1\n")
	files["proc/mounts"] = []byte("sysfs /sys sysfs rw,nosuid,nodev,noexec,relatime 0 0\n" +
		"proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0\n" +
		"/dev/nvme0n1p2 / ext4 rw,relatime 0 0\n" +
		"/dev/nvme0n1p1 /boot/efi vfat rw,relatime 0 0\n" +
		"tank /mnt zfs rw,xattr,posixacl 0 0\n" +
		"/dev/sdh /srv btrfs rw,relatime,space_cache=v2,subvolid=5,subvol=/ 0 0\n" +
		"/dev/sdh /srv/archive btrfs rw,relatime,space_cache=v2,subvolid=256,subvol=/archive 0 0\n" +
		"/dev/mapper/vg0-isos /srv/isos ext4 rw,relatime 0 0\n" +
		"/dev/md0 /srv/vm ext4 rw,relatime 0 0\n" +
		"/dev/sde1 /srv/disk1 ext4 rw,relatime 0 0\n" +
		"/dev/sdf1 /srv/disk2 ext4 rw,relatime 0 0\n" +
		"/dev/sdg1 /srv/parity ext4 rw,relatime 0 0\n")
	// md0: a raid1 mirror over the two NVMe disks, idle.
	files["proc/mdstat"] = []byte("Personalities : [raid1] [linear] [raid0] [raid6] [raid5] [raid4] [raid10] \n" +
		"md0 : active raid1 nvme1n1p3[1] nvme0n1p3[0]\n" +
		"      937571328 blocks super 1.2 [2/2] [UU]\n" +
		"      bitmap: 1/7 pages [4KB], 65536KB chunk\n\n" +
		"unused devices: <none>\n")
	for attr, v := range map[string]string{"level": "raid1", "sync_action": "idle", "sync_completed": "none", "degraded": "0", "array_state": "clean", "mismatch_cnt": "0"} {
		files["sys/block/md0/md/"+attr] = []byte(v + "\n")
	}
	// SnapRAID: two data disks and a parity disk.
	files["etc/snapraid.conf"] = []byte(demoSnapraidConf)
	if err := writeStack(files, put, now); err != nil {
		return err
	}
	if err := put("maintenance.json", maintenanceConfig); err != nil {
		return err
	}

	// restic: one snapshot a day for a week, the newest a few hours ago.
	var snaps []map[string]any
	newest := now.Add(-3*time.Hour - 12*time.Minute)
	for i := 6; i >= 0; i-- {
		t := newest.Add(-time.Duration(i) * 24 * time.Hour).UTC()
		id := fakeID("offsite", i)
		snaps = append(snaps, map[string]any{
			"time": t.Format(time.RFC3339Nano), "tree": fakeID("tree", i),
			"paths": []string{"/mnt/documents", "/mnt/media"}, "hostname": "nas", "username": "root",
			"id": id, "short_id": id[:8],
			"summary": map[string]any{"total_bytes_processed": int64(1843200000000) + int64(6-i)*2100000000},
		})
	}
	if err := put("fake/restic-offsite.json", snaps); err != nil {
		return err
	}
	// What every snapshot of offsite holds, for Get files back.
	if err := writeBackupFiles(filepath.Join(dir, "fake", "restic-offsite.files"), now); err != nil {
		return err
	}

	// borg: fourteen nightly archives, the newest four days old. borg 1.x
	// prints local time without an offset.
	var archives []map[string]any
	last := now.Add(-4*24*time.Hour - 2*time.Hour).Local()
	for i := 13; i >= 0; i-- {
		t := last.Add(-time.Duration(i) * 24 * time.Hour)
		name := "nas-" + t.Format("2006-01-02T15:04:05")
		archives = append(archives, map[string]any{"archive": name, "name": name, "barchive": name,
			"id": fakeID("local", i), "start": t.Format("2006-01-02T15:04:05.000000"), "time": t.Format("2006-01-02T15:04:05.000000")})
	}
	if err := put("fake/borg-local.json", map[string]any{
		"archives":   archives,
		"encryption": map[string]any{"mode": "repokey-blake2"},
		"repository": map[string]any{"id": fakeID("repo", 0), "last_modified": last.Format("2006-01-02T15:04:05.000000"), "location": "/mnt/backups/borg"},
	}); err != nil {
		return err
	}
	if err := put("backups.json", backupsConfig); err != nil {
		return err
	}
	if err := mirrorFiles(put, files); err != nil {
		return err
	}

	for name, data := range files {
		if err := system.WriteAtomic(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
	}
	// The offsite job: its env file and a week of history whose newest run
	// made the newest restic snapshot above.
	if err := system.WriteAtomic(filepath.Join(dir, demoEnvFile), []byte("GATUS_URL=https://status.example.com\nGATUS_TOKEN=demo-not-a-secret\n"), 0o600); err != nil {
		return err
	}
	if err := job.SeedDemo(job.Dir(dir, "offsite"), backupsConfig[0], now, newest, fakeID("offsite", 0)[:8]); err != nil {
		return err
	}
	return seedMaintenance(dir, now, scrub)
}

// smartJSON is what smartctl --json=c prints for a demo disk.
func smartJSON(d demoDisk) map[string]any {
	path := "/dev/" + d.name
	head := map[string]any{"version": []int{7, 4}, "exit_status": 0,
		"argv": []string{"smartctl", "--json=c", "--nocheck=standby", "--info", "--health", "--attributes", path}}
	doc := map[string]any{"json_format_version": []int{1, 0}, "smartctl": head}
	if d.asleep {
		head["exit_status"] = 2
		head["messages"] = []map[string]string{{"string": "Device is in STANDBY mode, exit(2)", "severity": "information"}}
		doc["device"] = map[string]any{"name": path, "type": "sat", "protocol": "ATA"}
		return doc
	}
	doc["model_name"], doc["serial_number"] = d.model, d.serial
	doc["user_capacity"] = map[string]any{"bytes": d.size}
	doc["smart_status"] = map[string]any{"passed": true}
	doc["temperature"] = map[string]any{"current": d.temp}
	doc["power_on_time"] = map[string]any{"hours": d.hours}
	if d.tran == "nvme" {
		doc["device"] = map[string]any{"name": path, "type": "nvme", "protocol": "NVMe"}
		doc["nvme_smart_health_information_log"] = map[string]any{"critical_warning": 0, "temperature": d.temp,
			"percentage_used": 4, "media_errors": 0, "power_on_hours": d.hours}
		return doc
	}
	doc["device"] = map[string]any{"name": path, "type": "sat", "protocol": "ATA"}
	attr := func(id int, name string, raw int64) map[string]any {
		return map[string]any{"id": id, "name": name, "raw": map[string]any{"value": raw, "string": fmt.Sprint(raw)}}
	}
	doc["ata_smart_attributes"] = map[string]any{"revision": 16, "table": []map[string]any{
		attr(5, "Reallocated_Sector_Ct", d.realloc), attr(9, "Power_On_Hours", d.hours),
		attr(194, "Temperature_Celsius", d.temp), attr(197, "Current_Pending_Sector", 0),
	}}
	return doc
}

// fakeID is a stable 64-digit hex id, so the demo's ids look real and do
// not change between resets.
func fakeID(kind string, i int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "diskyard demo %s %d", kind, i))
	return hex.EncodeToString(sum[:])
}

// RunRefresh writes the status files again every hour until ctx is done, so
// a demo that is never reset does not age either.
func RunRefresh(ctx context.Context, a *app.App, logger *log.Logger) {
	t := time.NewTicker(RefreshEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := writeHealth(a.Sys.Root, time.Now()); err != nil {
			logger.Printf("demo: could not refresh the storage and backup samples: %v", a.Sys.Scrub(err.Error()))
		}
	}
}
