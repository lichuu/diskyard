package storage

import (
	"context"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"diskyard/internal/system"
)

// parseAll runs every parser on one input. None may panic.
func parseAll(s string) {
	_, _ = parseLsblk(s)
	_ = parseSmart(s, s, 0)
	_ = parseSmart(s, "", 2)
	_ = parseSmart(s, "", 0xff)
	l := parseZpoolList(s)
	st := parseZpoolStatus(s, time.UTC)
	_ = zfsPools(l, st, parseMounts(s), testNow)
	for _, a := range parseMdstat(s) {
		_ = a.pool()
	}
	_, _ = parseSnapraidConf(s)
	_, _ = probeMergerfs(MapFS{}, parseMounts(s), nil)
	_ = unescapeMount(s)
	tr := parseLsblkTree(s)
	for name := range tr.nodes {
		_ = tr.holds(name)
		_ = tr.disksUnder(tr.nodes[name])
		_ = tr.memberDisk(name)
	}
	_ = parseErrorStats(s)
	names, _ := parseBtrfsStats(s)
	_, _ = parseBtrfsScrub(s, testNow)
	_ = btrfsPool(btrfsFS{uuid: testFSID, label: s, devs: []btrfsDev{{devid: 1}, {devid: 2, missing: true}}}, names, tr, testNow)
	vg, _ := parseLVMReport(s, "vg")
	pv, _ := parseLVMReport(s, "pv")
	lv, _ := parseLVMReport(s, "lv")
	_ = lvmPools(vg, pv, lv, tr, parseMounts(s))
}

func FuzzBtrfs(f *testing.F) {
	for _, name := range []string{"btrfs_device_stats.json", "btrfs_device_stats_missing.json", "btrfs_scrub_finished.txt", "btrfs_scrub_errors.txt", "btrfs_scrub_running.txt"} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Fuzz(func(t *testing.T, s string) {
		// A device name from the tool reaches a member only through lsblk
		// or the strict device pattern.
		names, _ := parseBtrfsStats(s)
		p := btrfsPool(btrfsFS{uuid: testFSID, devs: []btrfsDev{{devid: 1}, {devid: 2}}}, names, parseLsblkTree("{}"), testNow)
		for _, m := range p.Members {
			if m.Path != "" && !devPathRe.MatchString(m.Path) {
				t.Errorf("member path %q", m.Path)
			}
		}
		c, _ := parseBtrfsScrub(s, testNow)
		if c != nil && c.InProgress && c.FinishedAt != nil {
			t.Errorf("running and finished: %+v", c)
		}
	})
}

func FuzzLVM(f *testing.F) {
	for _, name := range []string{"lvm_vgs.json", "lvm_pvs.json", "lvm_lvs.json", "lvm_vgs_partial.json", "lvm_pvs_partial.json", "lvm_lvs_partial.json"} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Fuzz(func(t *testing.T, s string) {
		tr := parseLsblkTree("{}")
		for _, key := range []string{"vg", "pv", "lv"} {
			rows, _ := parseLVMReport(s, key)
			_ = lvmPools(rows, rows, rows, tr, nil)
		}
	})
}

// Every fixture, cut at every byte, and with lines shuffled, parses
// without a panic.
func TestTruncatedFixtures(t *testing.T) {
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	for _, e := range entries {
		s := fixture(t, e.Name())
		for i := 0; i <= len(s); i++ {
			parseAll(s[:i])
		}
		ls := strings.Split(s, "\n")
		for n := 0; n < 50; n++ {
			rng.Shuffle(len(ls), func(i, j int) { ls[i], ls[j] = ls[j], ls[i] })
			parseAll(strings.Join(ls, "\n"))
		}
	}
}

// Hostile shapes that have caught parsers before: deep indentation, huge
// numbers, lone keys, empty fields, odd tokens.
func TestHostileInput(t *testing.T) {
	hostile := []string{
		"", "\n", "\t", "\x00\x01\x02", strings.Repeat("\t", 10000),
		"  pool: \n state: \nconfig:\n\t\n\t  \n\t                    x\n",
		"  pool: a\nconfig:\n\tNAME STATE\n\ta\n\t  b\n\t    c ONLINE 99999999999999999999 -1 x\n",
		"  pool: a\n  scan: scrub in progress since\n\t999999% done\n",
		"  pool: a\n  scan: scrub repaired 0B in 1 with 1 errors on Xyz Abc 99 99:99:99 99999\n",
		"  pool: a\n  scan: resilvered\n",
		"md0 : active\nmd1 :\nmd2 : active raid5 [0] a[] b[x] c[1](FF)(S)\n      [4/9] [U]\n      [99/3] recovery = 300.0%\n",
		"md0 : inactive\n      blocks\n",
		"md : active raid1 a[0]\n      x blocks [0/0] []\n",
		"parity\n2-parity\ndata\ndata a\n#\n",
		"a b fuse.mergerfs\n:::: /m fuse.mergerfs rw 0 0\n\\ \\ fuse.mergerfs\n",
		"\t1\t2\t3\t4\n" + strings.Repeat("x\t", 100),
		`{"blockdevices":[null,{},{"type":"disk"},{"type":"disk","name":"sda","size":1e400}]}`,
		`{"smart_status":{"passed":"yes"},"ata_smart_attributes":{"table":[{"id":"5"}]}}`,
		`{"nvme_smart_health_information_log":{"media_errors":340282366920938463463374607431768211455}}`,
		`{"smartctl":{"messages":"x"}}`,
	}
	for _, s := range hostile {
		parseAll(s)
	}
	rng := rand.New(rand.NewSource(2))
	alphabet := []byte("\t \n:[]()_U%=0123456789.abcdefmdpoolstatescanconfigONLINEDEGRADED{}\",")
	for n := 0; n < 2000; n++ {
		b := make([]byte, rng.Intn(400))
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		parseAll(string(b))
	}
}

// The whole probe on garbage output never panics and still lists every
// source.
func TestProbeGarbage(t *testing.T) {
	garbage := system.Result{Stdout: "\x00garbage\n\tNAME\n", Stderr: "\xff", Code: 255}
	r := &fakeRunner{results: map[string]system.Result{
		cmdLsblk:             {Stdout: `{"blockdevices":[{"name":"sda","path":"/dev/sda","type":"disk"}]}`},
		cmdZpoolList:         garbage,
		cmdZpoolStatus:       garbage,
		cmdSmart("/dev/sda"): garbage,
	}}
	fsys := MapFS{Files: map[string]string{zfsModulePath: "x", mdstatPath: "\x00", mountsPath: "\x00", snapraidConf: "\x00"}}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	if len(rep.Sources) != 8 || rep.Problems == nil || rep.Pools == nil {
		t.Errorf("report = %+v", rep)
	}
	if rep.Disks[0].Health == nil || rep.Disks[0].Health.Status != "unknown" {
		t.Errorf("health = %+v", rep.Disks[0].Health)
	}
}

func FuzzZpoolStatus(f *testing.F) {
	for _, name := range []string{"zpool_status_mirror.txt", "zpool_status_raidz2_degraded.txt", "zpool_status_scrub.txt", "zpool_status_resilver.txt"} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Fuzz(func(t *testing.T, s string) {
		_ = zfsPools(parseZpoolList(s), parseZpoolStatus(s, time.UTC), nil, testNow)
	})
}

func FuzzMdstat(f *testing.F) {
	for _, name := range []string{"mdstat_raid1.txt", "mdstat_raid5_rebuild.txt", "mdstat_raid5_degraded.txt", "mdstat_inactive.txt", "mdstat_check.txt"} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, a := range parseMdstat(s) {
			_ = a.pool()
		}
	})
}

func FuzzSmart(f *testing.F) {
	for _, name := range []string{"smartctl_sata_ok.json", "smartctl_sata_failing.json", "smartctl_nvme.json", "smartctl_standby.json", "smartctl_permission.json", "smartctl_scsi_no_smart.json", "smartctl_ata_no_smart.json", "smartctl_sata_disabled.json", "smartctl_virtio.json"} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b), 0)
	}
	f.Fuzz(func(t *testing.T, s string, code int) {
		h := parseSmart(s, "", code)
		switch h.Status {
		case "ok", "failing", "unknown", "asleep":
		case "unsupported":
			// A definite "no SMART" carries no reason and no numbers.
			if h.Error != "" || h.TemperatureC != nil || h.PowerOnHours != nil {
				t.Errorf("unsupported with %+v", h)
			}
		default:
			t.Errorf("status %q", h.Status)
		}
		// A failed read always says why; a definite answer never does.
		if (h.Status == "unknown") != (h.Error != "") {
			t.Errorf("%q with error %q", h.Status, h.Error)
		}
	})
}
