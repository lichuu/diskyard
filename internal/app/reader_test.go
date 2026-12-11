package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// lvmFixture is smartFixture with LVM: volume group vg0 on sdb1, one
// linear volume "films". As in the packaged service, this process cannot
// see the disks or the physical volume.
func lvmFixture(t *testing.T) (*fixture, *helperRunner) {
	t.Helper()
	f, h := smartFixture(t)
	for name, body := range map[string]string{
		"lsblk.json": `{"blockdevices":[` +
			`{"name":"sda","path":"/dev/sda","type":"disk","tran":"sata","serial":"S1","model":"Disk A"},` +
			`{"name":"sdb","path":"/dev/sdb","type":"disk","tran":"sata","serial":"S2","model":"Disk B","children":[` +
			`{"name":"sdb1","path":"/dev/sdb1","type":"part","fstype":"LVM2_member"}]}]}`,
		"vgs.json": `{"report":[{"vg":[{"vg_name":"vg0","vg_uuid":"u1","vg_size":"1000","vg_free":"100","vg_attr":"wz--n-",` +
			`"pv_count":"1","lv_count":"1","vg_missing_pv_count":"0"}]}]}`,
		"pvs.json": `{"report":[{"pv":[{"pv_name":"/dev/sdb1","pv_uuid":"p1","vg_name":"vg0","pv_size":"1000","pv_free":"100","pv_attr":"a--"}]}]}`,
		"lvs.json": `{"report":[{"lv":[{"vg_name":"vg0","lv_name":"films","lv_path":"/dev/vg0/films","lv_dm_path":"/dev/mapper/vg0-films",` +
			`"lv_size":"900","lv_attr":"-wi-ao----","segtype":"linear","pool_lv":"","lv_health_status":"","sync_percent":"",` +
			`"data_percent":"","metadata_percent":""}]}]}`,
	} {
		if err := os.WriteFile(filepath.Join(f.runner.FakeDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f, h
}

// runReader is what starting the unit does: the reader, a separate process
// that can open every device, writes both reports.
func runReader(t *testing.T, f *fixture) {
	t.Helper()
	reader := New(&system.System{Cfg: f.app.Sys.Cfg, Runner: f.runner}, f.app.Store)
	reader.smart.canOpen = func(string) error { return nil }
	if _, _, _, err := reader.WriteDiskHealth(ctx); err != nil {
		t.Error(err)
	}
}

func lvmSource(t *testing.T, rep storage.Report) storage.Source {
	t.Helper()
	for _, s := range rep.Sources {
		if s.Name == "lvm" {
			return s
		}
	}
	t.Fatalf("no lvm source in %+v", rep.Sources)
	return storage.Source{}
}

func lvmPool(rep storage.Report) *storage.Pool {
	for i, p := range rep.Pools {
		if p.Kind == "lvm" {
			return &rep.Pools[i]
		}
	}
	return nil
}

func lvmRuns(r *system.DevRunner) int {
	return smartCalls(r, "vgs ") + smartCalls(r, "pvs ") + smartCalls(r, "lvs ")
}

// TestLVMReaderRoundTrip: with the disks and the physical volume hidden,
// one start of the reader serves both the disks' health and LVM, this
// process runs no LVM command, and the volume group shows as a direct read
// shows it; the LVM report is private to its owner.
func TestLVMReaderRoundTrip(t *testing.T) {
	f, h := lvmFixture(t)
	h.onStart = func() { runReader(t, f) }
	v, err := f.app.Storage(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if h.startCount() != 1 {
		t.Errorf("reader started %d times", h.startCount())
	}
	p := lvmPool(v.Report)
	if p == nil || p.Name != "vg0" || p.State != "healthy" || len(p.Volumes) != 1 || p.Volumes[0].Name != "films" || p.Members[0].Disk != "sdb" {
		t.Fatalf("pool %+v", p)
	}
	if s := lvmSource(t, v.Report); !s.Available || s.Note != "" || s.Error != "" {
		t.Errorf("source %+v", s)
	}
	// Only the reader ran vgs, pvs and lvs: three commands, once.
	if n := lvmRuns(f.runner); n != 3 {
		t.Errorf("%d LVM commands: %q", n, f.runner.Calls)
	}
	fi, err := os.Stat(f.app.lvmPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("report %v %v", fi, err)
	}

	// A process that sees the nodes reads LVM itself and starts nothing.
	f.app.smart.hidden = func(string) bool { return false }
	before := lvmRuns(f.runner)
	rep := f.app.readStorage(ctx, true)
	if lvmPool(rep) == nil || lvmRuns(f.runner) != before+3 || h.startCount() != 1 {
		t.Errorf("direct: pool %+v, runs %d, starts %d", lvmPool(rep), lvmRuns(f.runner)-before, h.startCount())
	}
}

// TestLVMReaderOnlyPVHidden: when only the physical volume is hidden, the
// disks are read here and LVM alone starts the reader.
func TestLVMReaderOnlyPVHidden(t *testing.T) {
	f, h := lvmFixture(t)
	f.app.smart.hidden = func(p string) bool { return p == "/dev/sdb1" }
	h.onStart = func() { runReader(t, f) }
	rep := f.app.readStorage(ctx, true)
	if h.startCount() != 1 || lvmPool(rep) == nil {
		t.Errorf("starts %d, pool %+v, source %+v", h.startCount(), lvmPool(rep), lvmSource(t, rep))
	}
	if hl := diskHealth(t, rep, "sda"); hl == nil || hl.Status != "ok" || len(readerAlerts(rep)) != 0 {
		t.Errorf("sda %+v alerts %+v", hl, rep.Alerts)
	}
}

func writeLVMReport(t *testing.T, a *App, at time.Time, mode os.FileMode) {
	t.Helper()
	data, _ := json.Marshal(storage.LVMFile{Version: 1, ReadAt: at.UTC(), Devices: []string{"/dev/sdb1"},
		VGs: []map[string]string{{"vg_name": "vg0", "vg_size": "1000", "vg_free": "100", "vg_attr": "wz--n-"}},
		PVs: []map[string]string{{"pv_name": "/dev/sdb1", "vg_name": "vg0", "pv_attr": "a--"}},
		LVs: []map[string]string{{"vg_name": "vg0", "lv_name": "films", "lv_attr": "-wi-ao----", "segtype": "linear"}}})
	if err := os.WriteFile(a.lvmPath(), data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.lvmPath(), mode); err != nil {
		t.Fatal(err)
	}
}

// TestLVMReaderStale: a young report is used; just after the start an old
// or missing one is "waiting"; past the grace the source says since when,
// and shows no volume group rather than an empty list as if there were
// none; a report written now ends it.
func TestLVMReaderStale(t *testing.T) {
	f, _ := lvmFixture(t)
	f.app.smart.hidden = func(p string) bool { return p == "/dev/sdb1" }
	f.app.smart.maxWait = 20 * time.Millisecond
	f.app.smart.late = true // no background watch in this test
	now := time.Date(2026, 3, 10, 9, 0, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }
	probe := func() storage.Report { return f.app.readStorage(ctx, true) }

	writeLVMReport(t, f.app, now.Add(-6*time.Minute), 0o600)
	rep := probe()
	if lvmPool(rep) == nil || lvmSource(t, rep).Note != "" {
		t.Errorf("young report: %+v %+v", lvmPool(rep), lvmSource(t, rep))
	}

	f.app.smart.lvmWaitingSince = now.Add(-time.Minute)
	writeLVMReport(t, f.app, now.Add(-20*time.Minute), 0o600)
	rep = probe()
	if lvmPool(rep) != nil || lvmSource(t, rep).Note != "Waiting for the first LVM report from diskyard-smart.service." {
		t.Errorf("pending: %+v %+v", lvmPool(rep), lvmSource(t, rep))
	}

	now = now.Add(5 * time.Minute)
	rep = probe()
	since := localMinute(now.Add(-25 * time.Minute))
	want := "LVM isn't shown: diskyard-smart.service hasn't reported since " + since + `. Check "journalctl -u diskyard-smart.service".`
	if s := lvmSource(t, rep); lvmPool(rep) != nil || s.Note != want || s.Error != "" {
		t.Errorf("stale: %+v %+v", lvmPool(rep), s)
	}

	_ = os.Remove(f.app.lvmPath())
	rep = probe()
	if s := lvmSource(t, rep); lvmPool(rep) != nil || !strings.Contains(s.Note, "hasn't reported since it was started at "+localMinute(now.Add(-6*time.Minute))) {
		t.Errorf("never: %+v", s)
	}

	writeLVMReport(t, f.app, now, 0o600)
	rep = probe()
	if lvmPool(rep) == nil || !f.app.smart.lvmWaitingSince.IsZero() {
		t.Errorf("fresh: %+v %v", lvmSource(t, rep), f.app.smart.lvmWaitingSince)
	}
}

// TestLVMReaderBadReport: a damaged report, one others could have written,
// a link, or one from another version is not used, and the lvm source's
// error says so.
func TestLVMReaderBadReport(t *testing.T) {
	f, _ := lvmFixture(t)
	f.app.smart.hidden = func(p string) bool { return p == "/dev/sdb1" }
	f.app.smart.maxWait = 20 * time.Millisecond
	f.app.smart.late = true
	for name, write := range map[string]func(){
		"garbage":  func() { _ = os.WriteFile(f.app.lvmPath(), []byte("{not json"), 0o600) },
		"writable": func() { writeLVMReport(t, f.app, time.Now(), 0o666) },
		"version": func() {
			_ = os.WriteFile(f.app.lvmPath(), []byte(`{"version":2,"readAt":"`+time.Now().UTC().Format(time.RFC3339)+`"}`), 0o600)
		},
		"symlink": func() {
			target := filepath.Join(f.dir, "elsewhere.json")
			writeLVMReport(t, f.app, time.Now(), 0o600)
			_ = os.Rename(f.app.lvmPath(), target)
			_ = os.Symlink(target, f.app.lvmPath())
		},
	} {
		_ = os.Remove(f.app.lvmPath())
		write()
		rep := f.app.readStorage(ctx, true)
		if s := lvmSource(t, rep); lvmPool(rep) != nil || !strings.HasPrefix(s.Error, "couldn't read the LVM report of diskyard-smart.service: ") {
			t.Errorf("%s: %+v", name, s)
		}
	}
}

// TestLVMReaderNoSecondWait: once the disk health report of this read has
// landed, the LVM report of the same run is already written, so a missing
// one is not waited for a second time.
func TestLVMReaderNoSecondWait(t *testing.T) {
	f, h := lvmFixture(t)
	f.app.smart.maxWait = 3 * time.Second
	h.onStart = func() {
		data, _ := json.Marshal(storage.HealthFile{Version: 1, ReadAt: time.Now().UTC(), SmartctlInstalled: true, Disks: []storage.HealthFileDisk{
			{Name: "sda", Path: "/dev/sda", Serial: "S1", Health: &storage.Health{Status: "ok"}},
			{Name: "sdb", Path: "/dev/sdb", Serial: "S2", Health: &storage.Health{Status: "ok"}},
		}})
		if err := os.WriteFile(f.app.smartPath(), data, 0o600); err != nil {
			t.Error(err)
		}
	}
	began := time.Now()
	rep := f.app.readStorage(ctx, true)
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("took %v", took)
	}
	if lvmPool(rep) != nil || lvmSource(t, rep).Note != "Waiting for the first LVM report from diskyard-smart.service." {
		t.Errorf("%+v", lvmSource(t, rep))
	}

	// The disks' health asleep is the reader's word too: no LVM then.
	h.onStart = func() { writeReport(t, f.app, time.Now(), 0o600) }
	time.Sleep(10 * time.Millisecond)
	rep = f.app.readStorage(ctx, true)
	if s := lvmSource(t, rep); s.Note != "LVM isn't read while sdb is asleep." {
		t.Errorf("asleep: %+v", s)
	}
}

// TestLVMReaderNotInstalled: a reader that cannot be started is said in
// the lvm source too, and nothing is shown.
func TestLVMReaderNotInstalled(t *testing.T) {
	f, _ := lvmFixture(t)
	f.app.smart.hidden = func(p string) bool { return p == "/dev/sdb1" }
	delete(f.runner.Units, SmartUnit)
	rep := f.app.readStorage(ctx, true)
	want := `LVM isn't shown: couldn't start diskyard-smart.service. Check "journalctl -u diskyard-smart.service".`
	if s := lvmSource(t, rep); lvmPool(rep) != nil || s.Note != want {
		t.Errorf("%+v", s)
	}
}

// TestFakeHostHiddenDevices: dev mode hides exactly the device paths its
// fake/hidden-devices.txt lists, and waits briefly with no grace, so its
// pages show the reader's states at once.
func TestFakeHostHiddenDevices(t *testing.T) {
	f, _ := lvmFixture(t)
	f.app.smart.hidden = nil
	f.app.Sys.Root = f.dir
	if f.app.nodeHidden("/dev/sdb1") {
		t.Error("hidden without the file")
	}
	if err := os.WriteFile(filepath.Join(f.dir, "fake", "hidden-devices.txt"), []byte("/dev/sdb1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !f.app.nodeHidden("/dev/sdb1") || f.app.nodeHidden("/dev/sdb") {
		t.Error("the file is not followed")
	}
	if f.app.readerGrace() != 0 || f.app.readerWait() != time.Second {
		t.Errorf("timing %v %v", f.app.readerGrace(), f.app.readerWait())
	}
}
