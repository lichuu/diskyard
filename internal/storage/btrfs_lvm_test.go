package storage

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/system"
)

const testFSID = "3f6e1d2a-8b4c-4e7f-9a10-2b3c4d5e6f70"

func cmdBtrfsStats(mount string) string { return "btrfs --format json device stats " + mount }

func cmdLVM(tool, columns string) string {
	return tool + " --reportformat json --units b --nosuffix --nolocking --nohints --config log/report_command_log=0 --devices /dev/sdj1 -o " + columns
}

// stackHost has a two-device Btrfs raid1 on sdh and sdi mounted on /srv,
// LVM volume group vg0 on sdj1 (a thin pool, a thin volume and a linear
// volume mounted on /srv/isos), a blank disk sdk, sdl with an ext4
// partition, and sdm with a Btrfs filesystem that is not mounted.
func stackHost(t *testing.T) (*fakeRunner, MapFS) {
	sys := btrfsSysDir + testFSID + "/"
	r := &fakeRunner{missing: map[string]bool{"zpool": true, "smartctl": true}, results: map[string]system.Result{
		cmdLsblk:                 {Stdout: fixture(t, "lsblk_tree.json")},
		cmdBtrfsStats("/srv"):    {Stdout: fixture(t, "btrfs_device_stats.json")},
		cmdLVM("vgs", vgColumns): {Stdout: fixture(t, "lvm_vgs.json")},
		cmdLVM("pvs", pvColumns): {Stdout: fixture(t, "lvm_pvs.json")},
		cmdLVM("lvs", lvColumns): {Stdout: fixture(t, "lvm_lvs.json")},
	}}
	fsys := MapFS{Files: map[string]string{
		mountsPath: "/dev/sdh /srv btrfs rw,relatime,space_cache=v2,subvolid=5,subvol=/ 0 0\n" +
			"/dev/sdh /srv/archive btrfs rw,relatime,subvolid=257,subvol=/archive 0 0\n" +
			"/dev/mapper/vg0-isos /srv/isos ext4 rw,relatime 0 0\n" +
			"/dev/sdl1 /backup ext4 rw,relatime 0 0\n",
		sys + "label":                                "srv\n",
		sys + "devinfo/1/missing":                    "0\n",
		sys + "devinfo/1/replace_target":             "0\n",
		sys + "devinfo/1/error_stats":                "write_errs 0\nread_errs 0\nflush_errs 0\ncorruption_errs 0\ngeneration_errs 0\n",
		sys + "devinfo/2/missing":                    "0\n",
		sys + "devinfo/2/replace_target":             "0\n",
		sys + "devinfo/2/error_stats":                "write_errs 0\nread_errs 0\nflush_errs 0\ncorruption_errs 0\ngeneration_errs 0\n",
		sys + "devices/sdh/size":                     "7814037168\n",
		sys + "devices/sdi/size":                     "7814037168\n",
		sys + "allocation/data/raid1/used_bytes":     "1203942309888\n",
		sys + "allocation/data/disk_used":            "2407884619776\n",
		sys + "allocation/metadata/raid1/used_bytes": "658825216\n",
		sys + "allocation/metadata/disk_used":        "1317650432\n",
		sys + "allocation/system/raid1/used_bytes":   "16384\n",
		sys + "allocation/system/disk_used":          "32768\n",
		btrfsScrubPrefix + testFSID:                  fixture(t, "btrfs_scrub_finished.txt"),
		udevDataDir + "b8:160":                       fixture(t, "udev_b8_160.txt"),
	}}
	return r, fsys
}

func findPool(t *testing.T, rep Report, kind, name string) Pool {
	t.Helper()
	for _, p := range rep.Pools {
		if p.Kind == kind && p.Name == name {
			return p
		}
	}
	t.Fatalf("no %s pool %s in %+v", kind, name, rep.Pools)
	return Pool{}
}

func findDisk(t *testing.T, rep Report, name string) Disk {
	t.Helper()
	for _, d := range rep.Disks {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("no disk %s", name)
	return Disk{}
}

// TestStackCommands is the read-only guarantee for the two new kinds: one
// btrfs command per mounted filesystem and three LVM reports limited to the
// physical volumes, nothing else.
func TestStackCommands(t *testing.T) {
	r, fsys := stackHost(t)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	want := []string{cmdLsblk, cmdBtrfsStats("/srv"), cmdLVM("vgs", vgColumns), cmdLVM("pvs", pvColumns), cmdLVM("lvs", lvColumns)}
	if !slices.Equal(r.calls, want) {
		t.Fatalf("commands run:\n%s\nwant:\n%s", strings.Join(r.calls, "\n"), strings.Join(want, "\n"))
	}
	if len(rep.Problems) != 0 {
		t.Errorf("problems %q", rep.Problems)
	}
	for _, s := range rep.Sources {
		if s.Name != "smartctl" && (s.Error != "" || s.Note != "") {
			t.Errorf("source %+v", s)
		}
	}
}

func TestBtrfsHealthy(t *testing.T) {
	r, fsys := stackHost(t)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	p := findPool(t, rep, "btrfs", "srv")
	if p.State != "healthy" || p.Mountpoint != "/srv" || p.Profile != "raid1" || p.UUID != testFSID {
		t.Errorf("pool %+v", p)
	}
	if p.Summary != "Healthy: all 2 devices are present and the scrub on 2025-11-15 found no errors." {
		t.Errorf("summary %q", p.Summary)
	}
	if p.SizeBytes == nil || *p.SizeBytes != 2*7814037168*512 || p.UsedBytes == nil || *p.UsedBytes != 2407884619776+1317650432+32768 {
		t.Errorf("sizes %v %v", p.SizeBytes, p.UsedBytes)
	}
	if len(p.Members) != 2 || p.Members[0].Name != "sdh" || p.Members[0].Disk != "sdh" || *p.Members[1].Devid != 2 || p.Members[1].Path != "/dev/sdi" {
		t.Errorf("members %+v", p.Members)
	}
	if c := p.LastCheck; c == nil || c.Kind != "scrub" || c.FinishedAt == nil || *c.Errors != 0 {
		t.Errorf("scrub %+v", c)
	}
	// The second filesystem lsblk sees is not mounted: listed, not judged.
	u := findPool(t, rep, "btrfs", "c0ffee00-1234-4abc-8def-0123456789ab")
	if u.State != "unknown" || !strings.HasPrefix(u.Summary, "Not mounted") || len(u.Members) != 1 || u.Members[0].Disk != "sdm" {
		t.Errorf("unmounted %+v", u)
	}
}

func TestBtrfsMissingDevice(t *testing.T) {
	r, fsys := stackHost(t)
	sys := btrfsSysDir + testFSID + "/"
	fsys.Files[sys+"devinfo/2/missing"] = "1\n"
	delete(fsys.Files, sys+"devices/sdi/size")
	r.results[cmdBtrfsStats("/srv")] = system.Result{Stdout: fixture(t, "btrfs_device_stats_missing.json")}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	p := findPool(t, rep, "btrfs", "srv")
	if p.State != "degraded" || p.Members[1].State != "missing" || p.Members[1].Name != "devid 2" || p.Members[1].Disk != "" {
		t.Errorf("pool %+v", p)
	}
	want := "Btrfs filesystem srv is degraded: 1 of 2 devices is missing. Replace or reconnect it."
	if !slices.Contains(rep.Problems, want) {
		t.Errorf("problems %q", rep.Problems)
	}
	if rep.Alerts[0].Key != "pool:btrfs:srv:degraded" {
		t.Errorf("alerts %+v", rep.Alerts)
	}
	// sdi left the filesystem: it is in no pool now, and holds a btrfs
	// signature, so it is not offered as a new disk.
	if d := findDisk(t, rep, "sdi"); len(d.Pools) != 0 || !strings.Contains(d.Holds, "btrfs") {
		t.Errorf("sdi %+v", d)
	}
}

func TestBtrfsSingleProfileMissingIsFailed(t *testing.T) {
	r, fsys := stackHost(t)
	sys := btrfsSysDir + testFSID + "/"
	for _, typ := range []string{"data", "metadata", "system"} {
		for k, v := range fsys.Files {
			if strings.HasPrefix(k, sys+"allocation/"+typ+"/raid1/") {
				delete(fsys.Files, k)
				fsys.Files[strings.Replace(k, "/raid1/", "/single/", 1)] = v
			}
		}
	}
	fsys.Files[sys+"devinfo/2/missing"] = "1\n"
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	p := findPool(t, rep, "btrfs", "srv")
	if p.State != "failed" || p.Profile != "single" || rep.Alerts[0].Key != "pool:btrfs:srv:failed" {
		t.Errorf("pool %+v alerts %+v", p, rep.Alerts)
	}
}

func TestBtrfsErrorCounters(t *testing.T) {
	r, fsys := stackHost(t)
	sys := btrfsSysDir + testFSID + "/"
	fsys.Files[sys+"devinfo/2/error_stats"] = "write_errs 0\nread_errs 12\nflush_errs 0\ncorruption_errs 3\ngeneration_errs 0\n"
	fsys.Files[btrfsScrubPrefix+testFSID] = fixture(t, "btrfs_scrub_errors.txt")
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	p := findPool(t, rep, "btrfs", "srv")
	if p.State != "healthy" || deref(p.Members[1].ReadErrors) != 12 || deref(p.Members[1].ChecksumErrors) != 3 {
		t.Errorf("pool %+v", p)
	}
	var keys []string
	for _, a := range rep.Alerts {
		keys = append(keys, a.Key)
	}
	if !slices.Equal(keys, []string{"pool:btrfs:srv:device-errors", "pool:btrfs:srv:scrub-errors"}) {
		t.Errorf("keys %v", keys)
	}
	if !strings.Contains(rep.Problems[0], "sdi (12 read, 0 write, 0 flush, 3 corruption, 0 generation)") || !strings.Contains(rep.Problems[0], "btrfs device stats -z /srv") {
		t.Errorf("problem %q", rep.Problems[0])
	}
}

func TestBtrfsScrubRecord(t *testing.T) {
	cases := []struct {
		file              string
		running, canceled bool
		errors            int64
	}{
		{"btrfs_scrub_finished.txt", false, false, 0},
		{"btrfs_scrub_errors.txt", false, false, 15},
		{"btrfs_scrub_running.txt", true, false, -1},
	}
	for _, c := range cases {
		s := ParseBtrfsScrub(fixture(t, c.file), testNow)
		if !s.Found || s.InProgress != c.running || s.Canceled != c.canceled {
			t.Errorf("%s: %+v", c.file, s)
		}
		if c.errors >= 0 && (s.Errors == nil || *s.Errors != c.errors) {
			t.Errorf("%s: errors %v", c.file, s.Errors)
		}
	}
	// The same running record, an hour later, is a scrub whose process
	// died: interrupted, shown as canceled.
	if s := ParseBtrfsScrub(fixture(t, "btrfs_scrub_running.txt"), testNow.Add(time.Hour)); s.InProgress || !s.Canceled {
		t.Errorf("stale record %+v", s)
	}
	if s := ParseBtrfsScrub("scrub status:1\n", testNow); s.Found {
		t.Errorf("empty record %+v", s)
	}
}

func TestBtrfsNotInstalled(t *testing.T) {
	r, fsys := stackHost(t)
	r.missing["btrfs"] = true
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	for _, p := range rep.Pools {
		if p.Kind == "btrfs" {
			t.Errorf("btrfs pool without btrfs: %+v", p)
		}
	}
	if s := rep.Sources[6]; s.Name != "btrfs" || s.Available || s.Error != "" {
		t.Errorf("source %+v", s)
	}
}

// A mount point a shell would read differently is never put on a command
// line; the devices are then named by id.
func TestBtrfsOddMountpointNotRun(t *testing.T) {
	r, fsys := stackHost(t)
	fsys.Files[mountsPath] = "/dev/sdh /srv/my\\040data btrfs rw 0 0\n"
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	for _, c := range r.calls {
		if strings.HasPrefix(c, "btrfs") {
			t.Errorf("ran %q", c)
		}
	}
	p := findPool(t, rep, "btrfs", "srv")
	if p.Mountpoint != "/srv/my data" || p.Members[0].Name != "devid 1" {
		t.Errorf("pool %+v", p)
	}
}

// The kernel says which device has which id; the command is then not run,
// whatever the mount point is called.
func TestBtrfsNamedByKernel(t *testing.T) {
	r, fsys := stackHost(t)
	fsys.Files[mountsPath] = "/dev/sdh /srv/my\\040data btrfs rw 0 0\n"
	fsys.BtrfsDevs = map[string]map[int64]string{"/srv/my data": {1: "/dev/sdh", 2: "/dev/sdi"}}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	for _, c := range r.calls {
		if strings.HasPrefix(c, "btrfs") {
			t.Errorf("ran %q", c)
		}
	}
	p := findPool(t, rep, "btrfs", "srv")
	if len(p.Members) != 2 || p.Members[0].Name != "sdh" || p.Members[0].Disk != "sdh" || p.Members[1].Path != "/dev/sdi" {
		t.Errorf("members %+v", p.Members)
	}
	for _, s := range rep.Sources {
		if s.Name == "btrfs" && s.Error != "" {
			t.Errorf("source %+v", s)
		}
	}
}

func TestSafeMountpoint(t *testing.T) {
	for p, want := range map[string]bool{
		"/srv": true, "/mnt/pool-1/a_b.c": true, "/": true,
		"/srv/my data": false, "/srv/$(reboot)": false, "/srv/../etc": false, "srv": false, "/srv;ls": false, "/srv/a\nb": false,
		"/srv/*": false, "/srv/'x'": false,
	} {
		if SafeMountpoint(p) != want {
			t.Errorf("%q: %v", p, !want)
		}
	}
}

func TestLVMHealthy(t *testing.T) {
	r, fsys := stackHost(t)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	p := findPool(t, rep, "lvm", "vg0")
	if p.State != "healthy" || p.Summary != "Healthy: its physical volume is present, with 3 logical volumes." {
		t.Errorf("pool %+v", p)
	}
	if len(p.Members) != 1 || p.Members[0].Path != "/dev/sdj1" || p.Members[0].Disk != "sdj" {
		t.Errorf("members %+v", p.Members)
	}
	if *p.SizeBytes != 2000397795328 || *p.UsedBytes != 2000397795328-84825604096 {
		t.Errorf("sizes %v %v", *p.SizeBytes, *p.UsedBytes)
	}
	byName := map[string]LogicalVolume{}
	for _, lv := range p.Volumes {
		byName[lv.Name] = lv
	}
	if lv := byName["data"]; lv.Layout != "thin-pool" || *lv.DataPercent != 62.18 || *lv.MetadataPercent != 21.04 || !lv.Active {
		t.Errorf("data %+v", lv)
	}
	if lv := byName["isos"]; lv.Mountpoint != "/srv/isos" || lv.Layout != "linear" {
		t.Errorf("isos %+v", lv)
	}
	if lv := byName["vm-101-disk-0"]; lv.Pool != "data" || lv.Layout != "thin" {
		t.Errorf("thin %+v", lv)
	}
	if d := findDisk(t, rep, "sdj"); !slices.Equal(d.Pools, []PoolRef{{Kind: "lvm", Name: "vg0"}}) || d.Holds != "" {
		t.Errorf("sdj %+v", d)
	}
}

// Without the device-mapper control node lvm2 prints X where it would say
// whether a volume is active. That is "unknown", never "inactive", and no
// problem.
func TestLVMStateNotAsked(t *testing.T) {
	r, fsys := stackHost(t)
	lvs := strings.Replace(fixture(t, "lvm_lvs.json"), `"lv_attr":"-wi-ao----"`, `"lv_attr":"-wi-XX----"`, 1)
	r.results[cmdLVM("lvs", lvColumns)] = system.Result{Stdout: lvs}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	p := findPool(t, rep, "lvm", "vg0")
	for _, lv := range p.Volumes {
		if lv.Name == "isos" && (lv.State != "unknown" || lv.Active) {
			t.Errorf("isos %+v", lv)
		}
	}
	if p.State != "healthy" || len(rep.Alerts) != 0 {
		t.Errorf("state %s, alerts %+v", p.State, rep.Alerts)
	}
}

func TestLVMThinPoolThresholds(t *testing.T) {
	cases := []struct {
		data, meta string
		keys       []string
		word       string
	}{
		{"89.99", "79.99", nil, ""},
		{"90.00", "10.00", []string{"pool:lvm:vg0:data:thin-data-full"}, "nearly full"},
		{"96.50", "10.00", []string{"pool:lvm:vg0:data:thin-data-full"}, "critically full"},
		{"100.00", "10.00", []string{"pool:lvm:vg0:data:thin-data-full"}, "writes to its volumes fail"},
		{"10.00", "80.00", []string{"pool:lvm:vg0:data:thin-metadata-full"}, "nearly full"},
		{"95.00", "100.00", []string{"pool:lvm:vg0:data:thin-metadata-full", "pool:lvm:vg0:data:thin-data-full"}, "full"},
	}
	for _, c := range cases {
		r, fsys := stackHost(t)
		lvs := strings.Replace(fixture(t, "lvm_lvs.json"), `"data_percent":"62.18", "metadata_percent":"21.04"`, `"data_percent":"`+c.data+`", "metadata_percent":"`+c.meta+`"`, 1)
		r.results[cmdLVM("lvs", lvColumns)] = system.Result{Stdout: lvs}
		rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
		var keys []string
		for _, a := range rep.Alerts {
			keys = append(keys, a.Key)
		}
		if !slices.Equal(keys, c.keys) {
			t.Errorf("%s/%s: keys %v", c.data, c.meta, keys)
		}
		if c.word != "" && !strings.Contains(rep.Problems[0], c.word) {
			t.Errorf("%s/%s: %q", c.data, c.meta, rep.Problems[0])
		}
		// A thin pool that fills is a warning, not a pool that has failed.
		if p := findPool(t, rep, "lvm", "vg0"); p.State != "healthy" {
			t.Errorf("%s/%s: state %s", c.data, c.meta, p.State)
		}
	}
}

func TestLVMPartial(t *testing.T) {
	r, fsys := stackHost(t)
	r.results[cmdLVM("vgs", vgColumns)] = system.Result{Code: 5, Stdout: fixture(t, "lvm_vgs_partial.json"), Stderr: "  WARNING: Couldn't find device with uuid Pv1bbb-Test-0003-AbCd-EfGh-IjKl-MnOpQr.\n"}
	r.results[cmdLVM("pvs", pvColumns)] = system.Result{Stdout: fixture(t, "lvm_pvs_partial.json")}
	r.results[cmdLVM("lvs", lvColumns)] = system.Result{Stdout: fixture(t, "lvm_lvs_partial.json")}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	p := findPool(t, rep, "lvm", "vgraid")
	if p.State != "failed" || len(p.Volumes) != 2 || p.Members[1].State != "missing" || !strings.HasPrefix(p.Members[1].Name, "missing (Pv1bbb") {
		t.Errorf("pool %+v", p)
	}
	if p.Volumes[0].State != "degraded" || p.Volumes[1].State != "failed" {
		t.Errorf("volumes %+v", p.Volumes)
	}
	want := "LVM volume group vgraid lost 1 physical volume and logical volume scratch can't be read. Reconnect the missing disk before anything else."
	if !slices.Contains(rep.Problems, want) || rep.Alerts[0].Key != "pool:lvm:vgraid:failed" {
		t.Errorf("problems %q alerts %+v", rep.Problems, rep.Alerts)
	}
	// Only the redundant volume lost a device: degraded.
	lvs := strings.Join(strings.Split(fixture(t, "lvm_lvs_partial.json"), "\n")[:5], "\n") + "\n]}]}"
	r.results[cmdLVM("lvs", lvColumns)] = system.Result{Stdout: lvs}
	rep = probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	if p := findPool(t, rep, "lvm", "vgraid"); p.State != "degraded" || rep.Alerts[0].Key != "pool:lvm:vgraid:degraded" {
		t.Errorf("pool %+v alerts %+v", p, rep.Alerts)
	}
}

// LVM reads the physical volumes, so it is skipped when one is on a disk
// SMART found asleep, and when this process cannot see the device node.
func TestLVMLeavesSleepingAndHiddenDisks(t *testing.T) {
	r, fsys := stackHost(t)
	delete(r.missing, "smartctl")
	r.results[cmdSmart("/dev/sdj")] = system.Result{Stdout: fixture(t, "smartctl_standby.json"), Code: 2}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	for _, c := range r.calls {
		if strings.HasPrefix(c, "vgs") || strings.HasPrefix(c, "pvs") || strings.HasPrefix(c, "lvs") {
			t.Errorf("ran %q", c)
		}
	}
	if s := rep.Sources[7]; s.Name != "lvm" || s.Error != "" || !strings.Contains(s.Note, "while sdj is asleep") {
		t.Errorf("source %+v", s)
	}

	r, fsys = stackHost(t)
	rep = probe(context.Background(), r, fsys, Options{Hidden: func(p string) bool { return p == "/dev/sdj1" }}, testNow, time.UTC)
	if s := rep.Sources[7]; s.Error != "" || !strings.Contains(s.Note, "service sandbox") {
		t.Errorf("source %+v", s)
	}
	for _, p := range rep.Pools {
		if p.Kind == "lvm" {
			t.Errorf("lvm pool %+v", p)
		}
	}
}

func TestLVMNoPhysicalVolumesRunsNothing(t *testing.T) {
	r, fsys := fullHost(t)
	probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	for _, c := range r.calls {
		if strings.HasPrefix(c, "vgs") || strings.HasPrefix(c, "btrfs") {
			t.Errorf("ran %q", c)
		}
	}
}

func TestLVMFailedRead(t *testing.T) {
	r, fsys := stackHost(t)
	r.results[cmdLVM("vgs", vgColumns)] = system.Result{Code: 5, Stderr: "  Unrecognised option --devices\n"}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	if s := rep.Sources[7]; !strings.Contains(s.Error, "vgs failed (exit 5): Unrecognised option --devices") {
		t.Errorf("source %+v", s)
	}
}

func TestDisksLinked(t *testing.T) {
	r, fsys := stackHost(t)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	k := findDisk(t, rep, "sdk")
	if k.Holds != "" || len(k.Pools) != 0 || k.ByID != "/dev/disk/by-id/ata-WDC_WD80EFZZ-68BTXN0_WD-TEST0011" {
		t.Errorf("sdk %+v", k)
	}
	if l := findDisk(t, rep, "sdl"); l.Holds != "partition sdl1 (mounted at /backup)" {
		t.Errorf("sdl holds %q", l.Holds)
	}
	for _, n := range []string{"sdh", "sdi"} {
		if d := findDisk(t, rep, n); !slices.Equal(d.Pools, []PoolRef{{Kind: "btrfs", Name: "srv"}}) {
			t.Errorf("%s pools %+v", n, d.Pools)
		}
	}
}

// A share's folder is traced to its pool on Btrfs and on an LVM volume as
// it is on ZFS.
func TestPoolOf(t *testing.T) {
	r, fsys := stackHost(t)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	rep.Pools = append(rep.Pools, Pool{Kind: "zfs", Name: "tank", Mountpoint: "/mnt"},
		Pool{Kind: "snapraid", Name: "snapraid", Members: []Member{{Name: "d1", Path: "/srv/disk1/", Role: "data"}}})
	for folder, want := range map[string]string{
		"/srv/archive": "btrfs:srv", "/srv": "btrfs:srv", "/srv/isos/linux": "lvm:vg0", "/srv/isosx": "btrfs:srv",
		"/srv/disk1/media": "snapraid:snapraid", "/backup/x": "", "/home": "", "relative": "",
	} {
		got := ""
		if p := PoolOf(rep, folder, ""); p != nil {
			got = p.Kind + ":" + p.Name
		}
		if got != want {
			t.Errorf("%s: %q, want %q", folder, got, want)
		}
	}
	if p := PoolOf(rep, "/mnt/media", "tank/media"); p == nil || *p != (PoolRef{Kind: "zfs", Name: "tank"}) {
		t.Errorf("dataset: %v", p)
	}
}

func TestByIDRank(t *testing.T) {
	got := bestByID([]string{"/dev/disk/by-id/wwn-0x5000c500a1b2c3d4", "/dev/disk/by-id/ata-ST8000VN004-3CP101_WTEST", "/dev/disk/by-id/ata-ST8000VN004-3CP101_WTEST-part1"})
	if got != "/dev/disk/by-id/ata-ST8000VN004-3CP101_WTEST" {
		t.Errorf("%q", got)
	}
	if bestByID([]string{"/dev/disk/by-id/nvme-eui.0025385b71b0e2c1", "/dev/disk/by-id/nvme-Samsung_SSD_980_1TB_S6TEST"}) != "/dev/disk/by-id/nvme-Samsung_SSD_980_1TB_S6TEST" {
		t.Error("nvme model name not preferred")
	}
	if bestByID([]string{"/dev/disk/by-id/ata-X-part1"}) != "" {
		t.Error("a partition is not a disk's name")
	}
}

// Links of any other shape in udev's database are never taken.
func TestUdevLinksStrict(t *testing.T) {
	tr := parseLsblkTree(`{"blockdevices":[{"name":"sdx","path":"/dev/sdx","type":"disk","maj:min":"8:0"}]}`)
	tr.readUdevLinks(MapFS{Files: map[string]string{udevDataDir + "b8:0": "S:disk/by-id/ata-a$(reboot)\nS:disk/by-id/ata-ok_1\nS:disk/by-id/usb-a b\nS:../../etc/passwd\n"}})
	if n := tr.nodes["sdx"]; !slices.Equal(n.byID, []string{"/dev/disk/by-id/ata-ok_1"}) {
		t.Errorf("%v", n.byID)
	}
}
