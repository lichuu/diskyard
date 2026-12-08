package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// helperRunner is the fake host, plus a hook for "systemctl start
// diskyard-smart.service": what the unit would do when started.
type helperRunner struct {
	*system.DevRunner
	mu      sync.Mutex
	starts  int
	onStart func()
}

func (h *helperRunner) Run(ctx context.Context, tool string, args []string, stdin string) (system.Result, error) {
	res, err := h.DevRunner.Run(ctx, tool, args, stdin)
	if tool == "systemctl" && len(args) == 3 && args[0] == "start" && args[2] == SmartUnit && res.Code == 0 {
		h.mu.Lock()
		h.starts++
		on := h.onStart
		h.mu.Unlock()
		if on != nil {
			on()
		}
	}
	return res, err
}

func (h *helperRunner) startCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.starts
}

const testSmartOK = `{"smartctl":{"messages":[]},"smart_status":{"passed":true},"temperature":{"current":31},` +
	`"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":0}}]}}`

const testSmartWorn = `{"smartctl":{"messages":[]},"smart_status":{"passed":true},` +
	`"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":8}}]}}`

// smartFixture is a host with two SATA disks (sdb has reallocated sectors)
// whose device nodes this process cannot see, as in the packaged service,
// and diskyard-smart.service installed.
func smartFixture(t *testing.T) (*fixture, *helperRunner) {
	t.Helper()
	f := newFixture(t)
	fake := filepath.Join(f.dir, "fake")
	for name, body := range map[string]string{
		"lsblk.json": `{"blockdevices":[` +
			`{"name":"sda","path":"/dev/sda","type":"disk","tran":"sata","serial":"S1","model":"Disk A"},` +
			`{"name":"sdb","path":"/dev/sdb","type":"disk","tran":"sata","serial":"S2","model":"Disk B"}]}`,
		"smartctl-sda.json": testSmartOK,
		"smartctl-sdb.json": testSmartWorn,
	} {
		if err := os.MkdirAll(fake, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fake, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.runner.FakeDir = fake
	f.runner.Units[SmartUnit] = "inactive"
	h := &helperRunner{DevRunner: f.runner}
	f.app.Sys.Runner = h
	f.app.smart.hidden = func(string) bool { return true }
	f.app.smart.poll = 5 * time.Millisecond
	return f, h
}

func smartCalls(r *system.DevRunner, sub string) int {
	n := 0
	for _, c := range r.Calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func readerAlerts(rep storage.Report) []storage.Alert {
	var out []storage.Alert
	for _, a := range rep.Alerts {
		if strings.HasPrefix(a.Key, "storage:smart-reader:") {
			out = append(out, a)
		}
	}
	return out
}

func diskHealth(t *testing.T, rep storage.Report, name string) *storage.Health {
	t.Helper()
	for _, d := range rep.Disks {
		if d.Name == name {
			return d.Health
		}
	}
	t.Fatalf("no disk %s in %+v", name, rep.Disks)
	return nil
}

// TestSmartVisibleNodesReadDirectly: a process that can see the device
// nodes reads them itself and never starts the reader; the fake host never
// hides one.
func TestSmartVisibleNodesReadDirectly(t *testing.T) {
	f, h := smartFixture(t)
	f.app.smart.hidden = func(string) bool { return false }
	v, err := f.app.Storage(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if h.startCount() != 0 || smartCalls(f.runner, "smartctl") != 2 {
		t.Errorf("starts %d, calls %q", h.startCount(), f.runner.Calls)
	}
	if hl := diskHealth(t, v.Report, "sdb"); hl == nil || hl.Status != "ok" || *hl.ReallocatedSectors != 8 {
		t.Errorf("sdb %+v", hl)
	}

	f.app.smart.hidden = nil
	if f.app.nodeHidden("/dev/null") {
		t.Error("/dev/null is hidden")
	}
	if !f.app.nodeHidden("/dev/diskyard-test-no-such-disk") {
		t.Error("a missing node is not hidden")
	}
	f.app.Sys.Root = f.dir
	if f.app.nodeHidden("/dev/diskyard-test-no-such-disk") {
		t.Error("the fake host hides a disk")
	}
}

// TestSmartReaderRoundTrip: with the nodes hidden, a storage read starts the
// reader, waits for its report, and takes the disks' health from it, disk
// problems included; the report is private to its owner.
func TestSmartReaderRoundTrip(t *testing.T) {
	f, h := smartFixture(t)
	h.onStart = func() {
		reader := New(&system.System{Cfg: f.app.Sys.Cfg, Runner: f.runner}, f.app.Store)
		if _, _, err := reader.WriteDiskHealth(ctx); err != nil {
			t.Error(err)
		}
	}
	v, err := f.app.Storage(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if h.startCount() != 1 {
		t.Errorf("reader started %d times", h.startCount())
	}
	if hl := diskHealth(t, v.Report, "sda"); hl == nil || hl.Status != "ok" || *hl.TemperatureC != 31 {
		t.Errorf("sda %+v", hl)
	}
	found := false
	for _, a := range v.Alerts {
		found = found || a.Key == "disk:S2:reallocated"
	}
	if !found || len(readerAlerts(v.Report)) != 0 || v.Sources[1].Error != "" {
		t.Errorf("alerts %+v, smartctl source %+v", v.Alerts, v.Sources[1])
	}
	fi, err := os.Stat(f.app.smartPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("report %v %v", fi, err)
	}
	data, _ := os.ReadFile(f.app.smartPath())
	var raw map[string]any
	if json.Unmarshal(data, &raw) != nil || raw["version"] != float64(1) || raw["readAt"] == nil {
		t.Errorf("report %s", data)
	}
}

// TestSmartReaderOnlyListedDisks: a report entry for a disk this process
// did not list is ignored, and one whose serial changed is not used.
func TestSmartReaderOnlyListedDisks(t *testing.T) {
	f, h := smartFixture(t)
	h.onStart = func() {
		rep := storage.HealthFile{Version: 1, ReadAt: time.Now().UTC(), SmartctlInstalled: true, Disks: []storage.HealthFileDisk{
			{Name: "sda", Path: "/dev/sda", Serial: "SWAPPED", Health: &storage.Health{Status: "failing"}},
			{Name: "sdb", Path: "/dev/sdb", Serial: "S2", Health: &storage.Health{Status: "ok"}},
			{Name: "sdz", Path: "/dev/sdz", Serial: "S9", Health: &storage.Health{Status: "failing"}},
		}}
		data, _ := json.Marshal(rep)
		if err := os.WriteFile(f.app.smartPath(), data, 0o600); err != nil {
			t.Error(err)
		}
	}
	v, err := f.app.Storage(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Disks) != 2 {
		t.Errorf("disks %+v", v.Disks)
	}
	if hl := diskHealth(t, v.Report, "sda"); hl == nil || hl.Status != "unknown" || !strings.Contains(hl.Error, "does not list this disk") {
		t.Errorf("sda %+v", hl)
	}
	if hl := diskHealth(t, v.Report, "sdb"); hl == nil || hl.Status != "ok" {
		t.Errorf("sdb %+v", hl)
	}
	for _, a := range v.Alerts {
		if strings.Contains(a.Key, ":failing") {
			t.Errorf("a failing disk came from the report: %+v", a)
		}
	}
}

// TestSmartReaderNotInstalled: one problem, worded as for the other units,
// every hidden disk unknown, and the problem reaches the health answer.
func TestSmartReaderNotInstalled(t *testing.T) {
	f, h := smartFixture(t)
	delete(f.runner.Units, SmartUnit)
	v, err := f.app.Storage(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	al := readerAlerts(v.Report)
	want := "Disk health cannot be read, so no disk alert can fire. diskyard's service cannot open the disks itself and reads them through diskyard-smart.service. " +
		"The unit diskyard-smart.service is not installed. Copy packaging/diskyard-smart.service to /etc/systemd/system/ and run \"systemctl daemon-reload\"."
	if len(al) != 1 || al[0].Key != "storage:smart-reader:not-installed" || al[0].Text != want {
		t.Errorf("alerts %+v", al)
	}
	for _, d := range v.Disks {
		if d.Health == nil || d.Health.Status != "unknown" || !strings.Contains(d.Health.Error, "could not be started") {
			t.Errorf("%s %+v", d.Name, d.Health)
		}
	}
	if h.startCount() != 0 {
		t.Errorf("starts %d", h.startCount())
	}
	g := f.app.gatherProblems(ctx, false)
	got := false
	for _, p := range g.problems {
		got = got || p.Key == "storage:smart-reader:not-installed"
	}
	if !got || sourceOf("storage:smart-reader:not-installed") != "storage" || problemLevel("storage:smart-reader:not-installed") != HealthDegraded {
		t.Errorf("problems %+v", g.problems)
	}
	// The disks were not read, so the storage source keeps its earlier
	// problems (a failing disk is not resolved by a broken reader).
	if g.failed["storage"] == "" {
		t.Errorf("storage not failed: %+v", g.failed)
	}

	// Any other refusal keeps systemctl's words.
	f.runner.Units[SmartUnit] = "inactive"
	f.runner.Fail = map[string]string{"systemctl": "Access denied"}
	al = readerAlerts(f.app.readStorage(ctx, true))
	if len(al) != 1 || al[0].Key != "storage:smart-reader:start-failed" ||
		!strings.Contains(al[0].Text, "systemd would not start diskyard-smart.service: Access denied.") || !strings.Contains(al[0].Text, "systemctl status diskyard-smart.service") {
		t.Errorf("alerts %+v", al)
	}
}

func writeReport(t *testing.T, a *App, at time.Time, mode os.FileMode) {
	t.Helper()
	data, _ := json.Marshal(storage.HealthFile{Version: 1, ReadAt: at.UTC(), SmartctlInstalled: true, Disks: []storage.HealthFileDisk{
		{Name: "sda", Path: "/dev/sda", Serial: "S1", Health: &storage.Health{Status: "ok"}},
		{Name: "sdb", Path: "/dev/sdb", Serial: "S2", Health: &storage.Health{Status: "asleep"}},
	}})
	if err := os.WriteFile(a.smartPath(), data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.smartPath(), mode); err != nil {
		t.Fatal(err)
	}
}

// TestSmartReaderStale: a reader that does not report in time leaves the
// last report in use while it is young, the disks "not read yet" just after
// start, and, once the report is older than three storage intervals, every
// disk unknown with one problem saying since when.
func TestSmartReaderStale(t *testing.T) {
	f, _ := smartFixture(t)
	f.app.smart.maxWait = 20 * time.Millisecond
	f.app.smart.late = true // no background watch in this test
	now := time.Date(2026, 3, 10, 9, 0, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }
	probe := func() storage.Report { return f.app.readStorage(ctx, true) }

	// A report from 6 minutes ago is still used.
	writeReport(t, f.app, now.Add(-6*time.Minute), 0o600)
	rep := probe()
	if hl := diskHealth(t, rep, "sdb"); hl == nil || hl.Status != "asleep" || len(readerAlerts(rep)) != 0 {
		t.Errorf("young report: %+v %+v", hl, rep.Alerts)
	}

	// Just started, with only an old report: not read yet, not a fault.
	f.app.smart.waitingSince = now.Add(-time.Minute)
	writeReport(t, f.app, now.Add(-20*time.Minute), 0o600)
	rep = probe()
	if hl := diskHealth(t, rep, "sda"); hl != nil || len(readerAlerts(rep)) != 0 || !strings.Contains(rep.Sources[1].Error, "has not reported yet") {
		t.Errorf("pending: %+v %+v %q", hl, rep.Alerts, rep.Sources[1].Error)
	}

	// Past the grace: stale.
	now = now.Add(5 * time.Minute)
	rep = probe()
	al := readerAlerts(rep)
	since := localMinute(now.Add(-25 * time.Minute))
	if len(al) != 1 || al[0].Key != "storage:smart-reader:stale" ||
		!strings.Contains(al[0].Text, "The disk health reader, diskyard-smart.service, has not reported since "+since+".") ||
		!strings.Contains(al[0].Text, "systemctl status diskyard-smart.service") {
		t.Errorf("stale: %+v", al)
	}
	if hl := diskHealth(t, rep, "sda"); hl == nil || hl.Status != "unknown" || !strings.Contains(hl.Error, "has not reported since "+since) {
		t.Errorf("stale disk: %+v", hl)
	}

	// Never reported at all.
	_ = os.Remove(f.app.smartPath())
	rep = probe()
	al = readerAlerts(rep)
	if len(al) != 1 || !strings.Contains(al[0].Text, "has not reported since diskyard started it at "+localMinute(now.Add(-6*time.Minute))) {
		t.Errorf("never: %+v", al)
	}

	// A report written now ends it.
	writeReport(t, f.app, now, 0o600)
	rep = probe()
	if len(readerAlerts(rep)) != 0 || !f.app.smart.waitingSince.IsZero() {
		t.Errorf("fresh: %+v %v", rep.Alerts, f.app.smart.waitingSince)
	}
}

// TestSmartReaderBadReport: a damaged report, or one others could have
// written, is not used.
func TestSmartReaderBadReport(t *testing.T) {
	f, _ := smartFixture(t)
	f.app.smart.maxWait = 20 * time.Millisecond
	f.app.smart.late = true
	for name, write := range map[string]func(){
		"garbage":  func() { _ = os.WriteFile(f.app.smartPath(), []byte("{not json"), 0o600) },
		"writable": func() { writeReport(t, f.app, time.Now(), 0o666) },
		"symlink": func() {
			_ = os.Remove(f.app.smartPath())
			target := filepath.Join(f.dir, "elsewhere.json")
			writeReport(t, f.app, time.Now(), 0o600)
			_ = os.Rename(f.app.smartPath(), target)
			_ = os.Symlink(target, f.app.smartPath())
		},
	} {
		_ = os.Remove(f.app.smartPath())
		write()
		rep := f.app.readStorage(ctx, true)
		al := readerAlerts(rep)
		if len(al) != 1 || al[0].Key != "storage:smart-reader:bad-report" || !strings.Contains(al[0].Text, "could not be read") {
			t.Errorf("%s: %+v", name, al)
		}
		if hl := diskHealth(t, rep, "sda"); hl == nil || hl.Status != "unknown" {
			t.Errorf("%s: %+v", name, hl)
		}
	}
}

// TestSmartReaderLateReport: a report that lands after the storage read
// gave up waiting is picked up by a second read that does not start the
// reader again.
func TestSmartReaderLateReport(t *testing.T) {
	f, h := smartFixture(t)
	f.app.smart.maxWait = 20 * time.Millisecond
	h.onStart = func() {
		go func() {
			time.Sleep(200 * time.Millisecond)
			reader := New(&system.System{Cfg: f.app.Sys.Cfg, Runner: f.runner}, f.app.Store)
			if _, _, err := reader.WriteDiskHealth(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	v, err := f.app.Storage(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if hl := diskHealth(t, v.Report, "sda"); hl != nil {
		t.Fatalf("health before the report landed: %+v", hl)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rep, _, _ := f.app.health.storage.peek()
		if hl := diskHealth(t, rep, "sda"); hl != nil {
			if hl.Status != "ok" || h.startCount() != 1 {
				t.Errorf("late: %+v, %d starts", hl, h.startCount())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the late report was never picked up")
}

func TestStartFailurePlainUnit(t *testing.T) {
	got := startFailure(SmartUnit, system.Result{Code: 5, Stderr: "Failed to start diskyard-smart.service: Unit diskyard-smart.service not found.\n"})
	if got != `The unit diskyard-smart.service is not installed. Copy packaging/diskyard-smart.service to /etc/systemd/system/ and run "systemctl daemon-reload".` {
		t.Errorf("%q", got)
	}
}

// testSmartNone is smartctl's answer for a device without SMART (QEMU's
// SCSI disk): it opened the disk and says SMART is unavailable.
const testSmartNone = `{"smartctl":{"exit_status":0,"messages":[]},"device":{"name":"/dev/sda","type":"scsi","protocol":"SCSI"},` +
	`"smart_support":{"available":false},"temperature":{"current":0}}`

// TestSmartReaderUnsupported: disks without SMART, read through the reader,
// are a definite answer: the smartctl source has no error, so the storage
// source is not unreadable, and nothing is raised.
func TestSmartReaderUnsupported(t *testing.T) {
	f, h := smartFixture(t)
	for _, n := range []string{"smartctl-sda.json", "smartctl-sdb.json"} {
		if err := os.WriteFile(filepath.Join(f.runner.FakeDir, n), []byte(testSmartNone), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h.onStart = func() {
		reader := New(&system.System{Cfg: f.app.Sys.Cfg, Runner: f.runner}, f.app.Store)
		if _, _, err := reader.WriteDiskHealth(ctx); err != nil {
			t.Error(err)
		}
	}
	v, err := f.app.Storage(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"sda", "sdb"} {
		if hl := diskHealth(t, v.Report, n); hl == nil || hl.Status != "unsupported" || hl.Error != "" || hl.TemperatureC != nil {
			t.Errorf("%s %+v", n, hl)
		}
	}
	if len(v.Alerts) != 0 || len(v.Problems) != 0 || v.Sources[1].Error != "" {
		t.Errorf("alerts %+v, problems %q, smartctl source %+v", v.Alerts, v.Problems, v.Sources[1])
	}
	g := f.app.gatherProblems(ctx, true)
	if g.failed["storage"] != "" || g.pending["storage"] != "" || len(g.problems) != 0 {
		t.Errorf("failed %q, pending %q, problems %+v", g.failed["storage"], g.pending["storage"], g.problems)
	}
}

// TestScrubStorageAlerts: the fake host's directory is removed from alert
// text as from every other message.
func TestScrubStorageAlerts(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := New(sys, nil).scrubStorage(storage.Report{
		Alerts:   []storage.Alert{{Key: "storage:x", Text: "could not read " + dir + "/proc/mdstat"}},
		Problems: []string{"could not read " + dir + "/proc/mdstat"},
	})
	if r.Alerts[0].Text != "could not read /proc/mdstat" || r.Problems[0] != "could not read /proc/mdstat" {
		t.Errorf("%+v", r)
	}
}
