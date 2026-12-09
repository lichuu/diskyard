package storage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/system"
)

// The fixtures' zpool dates are read in UTC and judged against this clock.
var testNow = time.Date(2025, 11, 20, 12, 0, 0, 0, time.UTC)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fakeRunner answers only the commands it is given and records every call,
// so a test can assert the complete set of commands a probe runs.
type fakeRunner struct {
	missing map[string]bool
	results map[string]system.Result
	errs    map[string]error
	calls   []string
	stdin   []string
	onRun   func(call string)
}

func (f *fakeRunner) Has(tool string) bool { return !f.missing[tool] }

func (f *fakeRunner) Run(_ context.Context, tool string, args []string, stdin string) (system.Result, error) {
	call := tool + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	f.stdin = append(f.stdin, stdin)
	if f.onRun != nil {
		f.onRun(call)
	}
	if f.missing[tool] {
		return system.Result{}, errors.New(tool + " is not installed")
	}
	if err, ok := f.errs[call]; ok {
		return system.Result{}, err
	}
	if res, ok := f.results[call]; ok {
		return res, nil
	}
	return system.Result{Code: 99, Stderr: "fakeRunner: no answer for " + call}, nil
}

const (
	cmdLsblk       = "lsblk --json --bytes -o NAME,PATH,SIZE,MODEL,SERIAL,ROTA,TYPE,TRAN,FSTYPE,UUID,MOUNTPOINT,MAJ:MIN,PTTYPE"
	cmdLsblkDisks  = "lsblk --json --bytes --nodeps -o NAME,PATH,SIZE,MODEL,SERIAL,ROTA,TYPE,TRAN"
	cmdZpoolList   = "zpool list -H -p -o name,size,alloc,free,health"
	cmdZpoolStatus = "zpool status -p"
)

func cmdSmart(path string) string {
	return "smartctl --json=c --nocheck=standby --info --health --attributes " + path
}

// fullHost has every backend present: four disks (ok, failing, asleep,
// NVMe), a degraded raidz2 pool, a healthy md RAID1, a SnapRAID config and
// two mergerfs mounts.
func fullHost(t *testing.T) (*fakeRunner, MapFS) {
	r := &fakeRunner{results: map[string]system.Result{
		cmdLsblk:                 {Stdout: fixture(t, "lsblk.json")},
		cmdLsblkDisks:            {Stdout: fixture(t, "lsblk.json")},
		cmdZpoolList:             {Stdout: fixture(t, "zpool_list_degraded.txt")},
		cmdZpoolStatus:           {Stdout: fixture(t, "zpool_status_raidz2_degraded.txt")},
		cmdSmart("/dev/sda"):     {Stdout: fixture(t, "smartctl_sata_ok.json")},
		cmdSmart("/dev/sdb"):     {Stdout: fixture(t, "smartctl_sata_failing.json"), Code: 24},
		cmdSmart("/dev/sdc"):     {Stdout: fixture(t, "smartctl_standby.json"), Code: 2},
		cmdSmart("/dev/nvme0n1"): {Stdout: fixture(t, "smartctl_nvme.json")},
	}}
	fsys := MapFS{Files: map[string]string{
		zfsModulePath: "2.1.11-1\n",
		mdstatPath:    fixture(t, "mdstat_raid1.txt"),
		mountsPath:    fixture(t, "mounts.txt"),
		snapraidConf:  fixture(t, "snapraid.conf"),
	}}
	return r, fsys
}

// TestProbeCommands is the read-only guarantee: on a host with everything
// present, these are all the commands Probe runs, with exactly these
// arguments, and none is given input.
func TestProbeCommands(t *testing.T) {
	r, fsys := fullHost(t)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	want := []string{
		cmdLsblk,
		cmdZpoolList,
		cmdZpoolStatus,
		cmdSmart("/dev/sda"),
		cmdSmart("/dev/sdb"),
		cmdSmart("/dev/sdc"),
		cmdSmart("/dev/nvme0n1"),
	}
	if !slices.Equal(r.calls, want) {
		t.Fatalf("commands run:\n%s\nwant:\n%s", strings.Join(r.calls, "\n"), strings.Join(want, "\n"))
	}
	for i, in := range r.stdin {
		if in != "" {
			t.Errorf("command %q was given input %q", r.calls[i], in)
		}
	}
	for _, s := range rep.Sources {
		if !s.Available || s.Error != "" {
			t.Errorf("source %+v: want available without error", s)
		}
	}
}

// Every tool the package runs must be in the system allowlist, or the real
// runner refuses it.
func TestToolsAllowed(t *testing.T) {
	src, err := os.ReadFile("../system/runner.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"lsblk", "smartctl", "zpool"} {
		if !strings.Contains(string(src), `"`+tool+`": true`) {
			t.Errorf("%s is not in the runner's allowlist", tool)
		}
	}
}

func TestProbeFullHost(t *testing.T) {
	r, fsys := fullHost(t)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)

	var names []string
	for _, d := range rep.Disks {
		names = append(names, d.Name)
	}
	if !slices.Equal(names, []string{"sda", "sdb", "sdc", "nvme0n1"}) {
		t.Fatalf("disks = %v", names)
	}
	statuses := map[string]string{}
	for _, d := range rep.Disks {
		statuses[d.Name] = d.Health.Status
	}
	wantStatus := map[string]string{"sda": "ok", "sdb": "failing", "sdc": "asleep", "nvme0n1": "ok"}
	for k, v := range wantStatus {
		if statuses[k] != v {
			t.Errorf("disk %s health = %q, want %q", k, statuses[k], v)
		}
	}

	var kinds []string
	for _, p := range rep.Pools {
		kinds = append(kinds, p.Kind+":"+p.Name)
	}
	wantKinds := []string{"zfs:tank", "mdadm:md0", "snapraid:snapraid", "mergerfs:/mnt/storage", "mergerfs:/mnt/fast pool"}
	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("pools = %v, want %v", kinds, wantKinds)
	}
	if rep.Pools[0].Mountpoint != "/tank" || rep.Pools[1].Mountpoint != "/srv/mirror" {
		t.Errorf("mountpoints = %q, %q", rep.Pools[0].Mountpoint, rep.Pools[1].Mountpoint)
	}

	wantProblems := []string{
		"Disk sdb (ST4000VN008-2DR166, serial ZTEST0002) is failing its SMART health check; copy its data off and replace it.",
		"Disk sdb (ST4000VN008-2DR166, serial ZTEST0002) has 24 sectors it could not read, waiting to be reallocated; check the pool it belongs to and watch the number.",
		"Disk sdb (ST4000VN008-2DR166, serial ZTEST0002) has reallocated 1832 sectors; replace it if the number keeps growing.",
		"ZFS pool tank is degraded: ata-ST8000VN004-2M2101_WTEST0003 (failed); replace or reconnect it.",
		"ZFS pool tank has I/O or checksum errors on ata-ST8000VN004-2M2101_WTEST0003 (23 read, 112 write, 0 checksum) and ata-ST8000VN004-2M2101_WTEST0006 (0 read, 0 write, 4 checksum); check those disks' cables and SMART data, then clear the counts with zpool clear.",
	}
	if !slices.Equal(rep.Problems, wantProblems) {
		t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(rep.Problems, "\n"), strings.Join(wantProblems, "\n"))
	}
	// Alerts carry the same sentences, in order, with keys free of counts
	// and dates.
	wantKeys := []string{"disk:ZTEST0002:failing", "disk:ZTEST0002:pending", "disk:ZTEST0002:reallocated", "pool:zfs:tank:degraded", "pool:zfs:tank:device-errors"}
	var gotKeys []string
	for i, a := range rep.Alerts {
		gotKeys = append(gotKeys, a.Key)
		if a.Text != rep.Problems[i] {
			t.Errorf("alert %d text %q", i, a.Text)
		}
	}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Errorf("alert keys %v, want %v", gotKeys, wantKeys)
	}
}

// The JSON field names are the API.
func TestReportJSON(t *testing.T) {
	r, fsys := fullHost(t)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		slices.Sort(ks)
		return ks
	}
	check := func(what string, m any, want ...string) {
		t.Helper()
		slices.Sort(want)
		if got := keys(m.(map[string]any)); !slices.Equal(got, want) {
			t.Errorf("%s keys = %v, want %v", what, got, want)
		}
	}
	check("report", doc, "alerts", "disks", "pools", "problems", "sources")
	disk := doc["disks"].([]any)[0]
	check("disk", disk, "name", "path", "sizeBytes", "model", "serial", "rotational", "transport", "health", "byId", "pools", "holds", "partTable")
	check("health", disk.(map[string]any)["health"], "status", "temperatureC", "powerOnHours", "reallocatedSectors", "pendingSectors", "percentageUsed", "mediaErrors", "error")
	pool := doc["pools"].([]any)[0]
	check("pool", pool, "name", "kind", "state", "summary", "sizeBytes", "usedBytes", "freeBytes", "members", "lastCheck", "mountpoint", "layout")
	check("member", pool.(map[string]any)["members"].([]any)[0], "name", "path", "disk", "role", "state", "readErrors", "writeErrors", "checksumErrors", "group")
	check("lastCheck", pool.(map[string]any)["lastCheck"], "kind", "finishedAt", "errors", "inProgress", "percentDone")
	check("source", doc["sources"].([]any)[0], "name", "available", "error")
}

func TestProbeHealthyHostHasNoProblems(t *testing.T) {
	r := &fakeRunner{results: map[string]system.Result{
		cmdLsblk:                 {Stdout: fixture(t, "lsblk_strings.json")},
		cmdZpoolList:             {Stdout: fixture(t, "zpool_list.txt")},
		cmdZpoolStatus:           {Stdout: fixture(t, "zpool_status_mirror.txt")},
		cmdSmart("/dev/sda"):     {Stdout: fixture(t, "smartctl_sata_ok.json")},
		cmdSmart("/dev/nvme0n1"): {Stdout: fixture(t, "smartctl_nvme.json")},
	}}
	fsys := MapFS{Files: map[string]string{zfsModulePath: "2.1.11-1\n", mdstatPath: fixture(t, "mdstat_raid1.txt"), mountsPath: ""}}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"problems":[]`) {
		t.Errorf("problems should be an empty list: %v", rep.Problems)
	}
	if len(rep.Pools) != 2 || rep.Pools[0].State != "healthy" || rep.Pools[1].State != "healthy" {
		t.Errorf("pools = %+v", rep.Pools)
	}
	if got := rep.Pools[0].Summary; got != "Healthy: all 2 devices are online; the last scrub, on 2025-11-09, found no errors." {
		t.Errorf("summary = %q", got)
	}
	for _, s := range rep.Sources {
		if s.Error != "" {
			t.Errorf("source %s error %q", s.Name, s.Error)
		}
		if s.Name == "snapraid" || s.Name == "mergerfs" {
			if s.Available {
				t.Errorf("source %s should not be available", s.Name)
			}
		}
	}
}

func TestProbeSmartctlMissing(t *testing.T) {
	r, fsys := fullHost(t)
	r.missing = map[string]bool{"smartctl": true}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	for _, c := range r.calls {
		if strings.HasPrefix(c, "smartctl") {
			t.Errorf("ran %q although smartctl is missing", c)
		}
	}
	for _, d := range rep.Disks {
		if d.Health != nil {
			t.Errorf("disk %s has health %+v", d.Name, d.Health)
		}
	}
	n := 0
	for _, s := range rep.Sources {
		if s.Name == "smartctl" {
			n++
			if s.Available || !strings.Contains(s.Error, "smartctl is not installed") {
				t.Errorf("smartctl source = %+v", s)
			}
		}
	}
	if n != 1 {
		t.Errorf("smartctl source listed %d times", n)
	}
	for _, p := range rep.Problems {
		if strings.Contains(p, "smartctl") {
			t.Errorf("missing smartctl repeated in problems: %q", p)
		}
	}
}

func TestProbeSmartctlPermission(t *testing.T) {
	r, fsys := fullHost(t)
	r.results[cmdSmart("/dev/sda")] = system.Result{Stdout: fixture(t, "smartctl_permission.json"), Code: 2}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	h := rep.Disks[0].Health
	if h.Status != "unknown" || !strings.Contains(h.Error, "Permission denied") {
		t.Errorf("health = %+v", h)
	}
	if s := rep.Sources[1]; !strings.Contains(s.Error, "1 of 4 disks") {
		t.Errorf("smartctl source = %+v", s)
	}
}

func TestProbeLsblkFails(t *testing.T) {
	r, fsys := fullHost(t)
	r.results[cmdLsblk] = system.Result{Code: 1, Stderr: "lsblk: unknown column: PATH\n"}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	if rep.Disks != nil {
		t.Errorf("disks = %+v, want null", rep.Disks)
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"disks":null`) {
		t.Error("a failed disk list must be null, not empty")
	}
	if s := rep.Sources[0]; s.Name != "lsblk" || !strings.Contains(s.Error, "unknown column: PATH") {
		t.Errorf("lsblk source = %+v", s)
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "smartctl") {
			t.Errorf("ran %q without a disk list", c)
		}
	}
	if len(rep.Pools) == 0 {
		t.Error("the pools should still be reported")
	}

	r.results[cmdLsblk] = system.Result{Stdout: `{"blockdevices": [`}
	rep = probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	if rep.Disks != nil || rep.Sources[0].Error == "" {
		t.Errorf("truncated lsblk output: disks %v, source %+v", rep.Disks, rep.Sources[0])
	}
}

func TestProbeLsblkMissing(t *testing.T) {
	r, fsys := fullHost(t)
	r.missing = map[string]bool{"lsblk": true}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	if rep.Disks != nil || rep.Sources[0].Available || rep.Sources[0].Error == "" {
		t.Errorf("disks %v, source %+v", rep.Disks, rep.Sources[0])
	}
}

// When the deadline passes during the SMART reads, what was read is kept and
// the rest is left null, with the smartctl source saying so.
func TestProbeDeadline(t *testing.T) {
	r, fsys := fullHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.onRun = func(call string) {
		if call == cmdSmart("/dev/sdb") {
			cancel()
		}
	}
	rep := probe(ctx, r, fsys, Options{}, testNow, time.UTC)
	if rep.Disks[0].Health == nil || rep.Disks[1].Health == nil {
		t.Fatal("disks read before the deadline lost their health")
	}
	if rep.Disks[2].Health != nil || rep.Disks[3].Health != nil {
		t.Error("disks after the deadline should have no health")
	}
	if s := rep.Sources[1]; !strings.Contains(s.Error, "2 of 4 disks") {
		t.Errorf("smartctl source = %+v", s)
	}
	if slices.Contains(r.calls, cmdSmart("/dev/sdc")) {
		t.Error("smartctl ran after the deadline")
	}
}

func TestProbeDeadlineBeforeZFS(t *testing.T) {
	r, fsys := fullHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	r.onRun = func(call string) {
		if call == cmdLsblk {
			cancel()
		}
	}
	rep := probe(ctx, r, fsys, Options{}, testNow, time.UTC)
	if !slices.Equal(r.calls, []string{cmdLsblk}) {
		t.Errorf("calls after the deadline: %v", r.calls)
	}
	if rep.Sources[2].Error == "" || rep.Sources[1].Error == "" {
		t.Errorf("sources = %+v", rep.Sources)
	}
	if len(rep.Pools) == 0 {
		t.Error("file-based pools need no time and should still be there")
	}
}

// zpool is never run unless the ZFS module is loaded: libzfs would load it.
func TestProbeZFSModuleNotLoaded(t *testing.T) {
	r, fsys := fullHost(t)
	delete(fsys.Files, zfsModulePath)
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	for _, c := range r.calls {
		if strings.HasPrefix(c, "zpool") {
			t.Errorf("ran %q without the ZFS module loaded", c)
		}
	}
	if s := rep.Sources[2]; !s.Available || !strings.Contains(s.Error, "not loaded") {
		t.Errorf("zfs source = %+v", s)
	}
}

func TestProbeZpoolMissing(t *testing.T) {
	r, fsys := fullHost(t)
	r.missing = map[string]bool{"zpool": true}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	if s := rep.Sources[2]; s.Available || s.Error != "" {
		t.Errorf("zfs source = %+v", s)
	}
	if rep.Pools[0].Kind == "zfs" {
		t.Error("no zfs pool without zpool")
	}
}

func TestProbeZpoolStatusFails(t *testing.T) {
	r, fsys := fullHost(t)
	r.results[cmdZpoolStatus] = system.Result{Code: 1, Stderr: "internal error: something\n"}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	if s := rep.Sources[2]; !strings.Contains(s.Error, "zpool status failed") {
		t.Errorf("zfs source = %+v", s)
	}
	p := rep.Pools[0]
	if p.Kind != "zfs" || p.State != "degraded" || p.SizeBytes == nil {
		t.Errorf("pool from zpool list alone = %+v", p)
	}
}

func TestProbeFileErrors(t *testing.T) {
	r, fsys := fullHost(t)
	denied := errors.New("permission denied")
	fsys.Errs = map[string]error{mdstatPath: denied, mountsPath: denied, snapraidConf: denied}
	rep := probe(context.Background(), r, fsys, Options{}, testNow, time.UTC)
	for _, s := range rep.Sources[3:6] {
		if !strings.Contains(s.Error, "permission denied") {
			t.Errorf("source %+v should report the read error", s)
		}
	}
}

// A device path that does not match devPathRe never reaches smartctl.
func TestUnusualDevicePathNotRun(t *testing.T) {
	r := &fakeRunner{results: map[string]system.Result{
		cmdLsblk: {Stdout: `{"blockdevices":[{"name":"sdx","path":"/dev/sdx;reboot","type":"disk"},{"name":"sdy","path":"-d","type":"disk"},{"name":"sdz","path":"/dev/sd z","type":"disk"}]}`},
	}, missing: map[string]bool{"zpool": true}}
	rep := probe(context.Background(), r, MapFS{}, Options{}, testNow, time.UTC)
	if !slices.Equal(r.calls, []string{cmdLsblk}) {
		t.Errorf("calls = %v", r.calls)
	}
	for _, d := range rep.Disks {
		if d.Health == nil || d.Health.Status != "unknown" {
			t.Errorf("disk %s health = %+v", d.Name, d.Health)
		}
	}
}

func TestCaps(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"blockdevices":[`)
	for i := 0; i < 300; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"name":"sd` + string(rune('a'+i%26)) + `","path":"/dev/sda","type":"disk"}`)
	}
	b.WriteString(`]}`)
	r := &fakeRunner{results: map[string]system.Result{cmdLsblk: {Stdout: b.String()}}, missing: map[string]bool{"smartctl": true, "zpool": true}}

	var md strings.Builder
	for i := 0; i < 300; i++ {
		md.WriteString("md" + strings.Repeat("1", 1) + string(rune('a'+i%26)) + " : active raid1 sda1[0] sdb1[1]\n      100 blocks super 1.2 [2/2] [UU]\n\n")
	}
	rep := probe(context.Background(), r, MapFS{Files: map[string]string{mdstatPath: md.String()}}, Options{}, testNow, time.UTC)
	if len(rep.Disks) != maxItems || !strings.Contains(rep.Sources[0].Error, "more than 256 disks") {
		t.Errorf("%d disks, source %+v", len(rep.Disks), rep.Sources[0])
	}
	if len(rep.Pools) != maxItems {
		t.Errorf("%d pools", len(rep.Pools))
	}

	members, cut := parseSnapraidConf(strings.Repeat("data d1 /mnt/d1\n", 1000))
	if len(members) != maxItems || !cut {
		t.Errorf("%d snapraid members", len(members))
	}
}

func TestClip(t *testing.T) {
	big := strings.Repeat("x", maxOutput+10)
	s, cut := clip(big)
	if len(s) != maxOutput || !cut {
		t.Errorf("clip kept %d bytes, cut=%v", len(s), cut)
	}
	r := &fakeRunner{results: map[string]system.Result{cmdLsblk: {Stdout: `{"blockdevices":[]}` + big}}, missing: map[string]bool{"zpool": true}}
	rep := probe(context.Background(), r, MapFS{}, Options{}, testNow, time.UTC)
	if !strings.Contains(rep.Sources[0].Error, "1 MiB") {
		t.Errorf("lsblk source = %+v", rep.Sources[0])
	}
}

func TestOSFS(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "big")
	if err := os.WriteFile(p, []byte(strings.Repeat("y", maxOutput+5000)), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := OSFS{}.ReadFile(p)
	if err != nil || len(b) != maxOutput+1 {
		t.Errorf("read %d bytes, err %v", len(b), err)
	}
	if _, err := (OSFS{}).ReadFile(filepath.Join(dir, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file err = %v", err)
	}
	if _, err := (MapFS{}).ReadFile("/none"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("MapFS missing file err = %v", err)
	}
}

// The keys stay the same while a condition persists and its numbers change.
func TestAlertKeysStable(t *testing.T) {
	d := Disk{Name: "sda", Serial: "S1", Health: &Health{Status: "ok", ReallocatedSectors: ptr(int64(8))}}
	a := diskAlerts(d)
	d.Health.ReallocatedSectors = ptr(int64(9))
	b := diskAlerts(d)
	if len(a) != 1 || a[0].Key != "disk:S1:reallocated" || b[0].Key != a[0].Key || a[0].Text == b[0].Text {
		t.Errorf("%+v %+v", a, b)
	}
	d.Serial = ""
	if k := diskAlerts(d)[0].Key; k != "disk:sda:reallocated" {
		t.Errorf("without a serial: %s", k)
	}
	day := 24 * time.Hour
	for _, finished := range []time.Time{testNow.Add(-40 * day), testNow.Add(-90 * day)} {
		p := Pool{Name: "tank", Kind: "zfs", State: "healthy", LastCheck: &Check{Kind: "scrub", FinishedAt: ptr("x"), Errors: ptr(int64(0)), finished: finished}}
		assessZFS(&p, &zstatus{}, testNow)
		if len(p.alerts) != 1 || p.alerts[0].Key != "pool:zfs:tank:scrub-overdue" {
			t.Errorf("overdue scrub: %+v", p.alerts)
		}
	}
}
