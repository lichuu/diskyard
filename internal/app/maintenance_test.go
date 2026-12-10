package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/maint"
	"diskyard/internal/sched"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// maintFixture is a host (not the fake one) whose storage report has a ZFS
// pool tank, SnapRAID and a mergerfs mount, with the maintenance units
// installed and zpool and snapraid present.
func maintFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	fin := "2026-03-01T04:00:00Z"
	rep := storage.Report{
		Pools: []storage.Pool{
			{Name: "tank", Kind: "zfs", State: "healthy", Members: []storage.Member{}, LastCheck: &storage.Check{Kind: "scrub", FinishedAt: &fin}},
			{Name: "snapraid", Kind: "snapraid", State: "unknown", Members: []storage.Member{}},
			{Name: "media", Kind: "mergerfs", State: "unknown", Members: []storage.Member{}},
		},
		Problems: []string{"tank was last scrubbed on 2026-03-01, more than 35 days ago; start a scrub."},
		Alerts:   []storage.Alert{{Key: "pool:zfs:tank:scrub-overdue", Text: "tank was last scrubbed on 2026-03-01, more than 35 days ago; start a scrub."}},
		Sources:  []storage.Source{{Name: "zfs", Available: true}, {Name: "mdadm"}, {Name: "snapraid", Available: true}},
	}
	f.app.health.probe = func(context.Context) storage.Report { return rep }
	f.app.maint.tool = func(name string) string { return "/usr/sbin/" + name }
	f.runner.Units = map[string]string{}
	for _, u := range []string{"zfs-scrub-tank", "snapraid-sync-snapraid", "snapraid-scrub-snapraid"} {
		f.runner.Units["diskyard-maintenance@"+u+".service"] = "inactive"
	}
	return f
}

func maintCalls(f *fixture, prefix string) []string {
	var out []string
	for _, c := range f.runner.Calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func storagePool(t *testing.T, f *fixture, name string) PoolView {
	t.Helper()
	v, err := f.app.Storage(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range v.Pools {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no pool %s", name)
	return PoolView{}
}

func TestPoolViews(t *testing.T) {
	f := maintFixture(t)
	f.app.Sys.Cfg.Maintenance = []system.MaintenanceConfig{{Pool: "tank", Operation: "scrub", Schedule: system.JobSchedule{At: "03:00", DayOfMonth: 1}}}
	tank := storagePool(t, f, "tank")
	if len(tank.Operations) != 1 || tank.Operations[0].Name != "scrub" || !tank.Operations[0].CanStart || tank.Operations[0].Schedule == nil ||
		tank.Operations[0].Schedule.Text != "03:00 on day 1 of every month" || tank.Operations[0].NextRun == nil || tank.Running != nil {
		t.Errorf("tank %+v", tank.Operations)
	}
	sr := storagePool(t, f, "snapraid")
	if len(sr.Operations) != 2 || sr.Operations[0].Name != "sync" || *sr.Operations[0].Options.MaxDeleted != 50 ||
		sr.Operations[1].Name != "scrub" || *sr.Operations[1].Options.ScrubPercent != 8 || sr.Operations[0].Schedule != nil {
		t.Errorf("snapraid %+v", sr.Operations)
	}
	if !strings.Contains(sr.Summary, "no record of a sync") {
		t.Errorf("snapraid summary %q", sr.Summary)
	}
	if m := storagePool(t, f, "media"); m.Operations == nil || len(m.Operations) != 0 {
		t.Errorf("mergerfs %+v", m.Operations)
	}
	// The JSON shape: "pools" carry the new fields, once.
	v, _ := f.app.Storage(ctx, false)
	data, _ := json.Marshal(v)
	if strings.Count(string(data), `"pools":`) != 1 || !strings.Contains(string(data), `"operations":[{"name":"scrub","label":"Scrub","canStart":true`) {
		t.Errorf("json %s", data)
	}
	// A schedule is set, so the overdue problem is left as it was.
	if strings.Contains(strings.Join(v.Problems, " "), "maintenance in the config") {
		t.Errorf("problems %v", v.Problems)
	}
}

// A healthy host's report has no problems: the page reads "problems" as a
// list, so it must be [], never null.
func TestPatchStorageKeepsEmptyLists(t *testing.T) {
	a := &App{}
	data, err := json.Marshal(a.patchStorage(storage.Report{Pools: []storage.Pool{}, Problems: []string{}, Alerts: []storage.Alert{}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"pools":[]`, `"problems":[]`, `"alerts":[]`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("want %s in %s", want, data)
		}
	}
}

func TestScrubOverdueMentionsSchedule(t *testing.T) {
	f := maintFixture(t)
	v, _ := f.app.Storage(ctx, false)
	want := " To have diskyard scrub it every month, add a scrub of tank to maintenance in the config."
	if !strings.HasSuffix(v.Problems[0], want) || !strings.HasSuffix(v.Alerts[0].Text, want) {
		t.Errorf("%q / %q", v.Problems[0], v.Alerts[0].Text)
	}
}

func TestStartPoolOperation(t *testing.T) {
	f := maintFixture(t)
	actx := WithActor(ctx, Actor{Name: "admin", Via: "web"})
	res, err := f.app.StartPoolOperation(actx, "tank", "scrub", false)
	if err != nil || res.Unit != "diskyard-maintenance@zfs-scrub-tank.service" || res.Kind != "zfs" {
		t.Fatalf("%+v %v", res, err)
	}
	if c := maintCalls(f, "systemctl start"); len(c) != 1 || c[0] != "systemctl start --no-block diskyard-maintenance@zfs-scrub-tank.service" {
		t.Errorf("calls %v", c)
	}
	dir := f.app.maintDir("zfs", "tank")
	req := sched.TakeRequest(dir, "scrub", f.app.now())
	if req.Trigger != sched.TriggerManual || req.By != "admin" || req.Force {
		t.Errorf("request %+v", req)
	}
	// Wrong operation, unknown pool, force where it does not apply.
	_, err = f.app.StartPoolOperation(actx, "tank", "check", false)
	wantCode(t, err, CodeInvalid, "tank offers scrub, not check")
	_, err = f.app.StartPoolOperation(actx, "nope", "scrub", false)
	wantCode(t, err, CodeNotFound, "no pool called")
	_, err = f.app.StartPoolOperation(actx, "tank", "repair", false)
	wantCode(t, err, CodeNotFound, "not a pool operation")
	_, err = f.app.StartPoolOperation(actx, "tank", "scrub", true)
	wantCode(t, err, CodeInvalid, "only to a SnapRAID sync")
	_, err = f.app.StartPoolOperation(actx, "media", "scrub", false)
	wantCode(t, err, CodeNotFound)

	// Sync anyway is passed to the run and audited as such.
	if _, err := f.app.StartPoolOperation(actx, "snapraid", "sync", true); err != nil {
		t.Fatal(err)
	}
	if req := sched.TakeRequest(f.app.maintDir("snapraid", "snapraid"), "sync", f.app.now()); !req.Force || req.By != "admin" {
		t.Errorf("force request %+v", req)
	}
	audit := fileOrEmpty(f.app.AuditPath())
	for _, a := range []string{`"action":"pool.scrub"`, `"action":"pool.sync.force"`, `"action":"pool.check"`} {
		if !strings.Contains(audit, a) {
			t.Errorf("audit lacks %s:\n%s", a, audit)
		}
	}

	// While the run holds the pool's lock: 409, and the view says so.
	unlock, err := sched.Lock(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	pct := 25.0
	_ = maint.WriteRecord(dir, maint.Record{Operation: "scrub", Trigger: "manual", By: "admin", Unit: "diskyard-maintenance@zfs-scrub-tank.service",
		Started: f.app.now().UTC(), Outcome: maint.OutcomeRunning, Step: "scrubbing", Percent: &pct})
	_, err = f.app.StartPoolOperation(actx, "tank", "scrub", false)
	wantCode(t, err, CodeRunning, "running")
	tank := storagePool(t, f, "tank")
	if tank.Running == nil || tank.Running.Operation != "scrub" || *tank.Running.Percent != 25 || !tank.Running.CanStop || tank.Operations[0].CanStart {
		t.Errorf("running %+v %+v", tank.Running, tank.Operations)
	}
	if _, err := f.app.StopPoolOperation(actx, "tank"); err != nil {
		t.Fatal(err)
	}
	if c := maintCalls(f, "systemctl stop"); len(c) != 1 || c[0] != "systemctl stop --no-block diskyard-maintenance@zfs-scrub-tank.service" {
		t.Errorf("stop calls %v", c)
	}
	// A run started in a terminal cannot be stopped from here.
	_ = maint.WriteRecord(dir, maint.Record{Operation: "scrub", Started: f.app.now().UTC(), Outcome: maint.OutcomeRunning, Step: "scrubbing"})
	_, err = f.app.StopPoolOperation(actx, "tank")
	wantCode(t, err, CodeInvalid, "Ctrl-C")
	unlock()
	// Nothing running.
	_, err = f.app.StopPoolOperation(actx, "tank")
	wantCode(t, err, CodeInvalid, "not running anything")
	if !strings.Contains(fileOrEmpty(f.app.AuditPath()), `"action":"pool.stop"`) {
		t.Error("stop not audited")
	}
	// The record a killed run left reads as interrupted.
	if tank := storagePool(t, f, "tank"); tank.Operations[0].LastRun.Outcome != maint.OutcomeFailed || tank.Operations[0].LastRun.Result != maint.Interrupted {
		t.Errorf("interrupted %+v", tank.Operations[0].LastRun)
	}
}

func TestStartFailedIsAProblem(t *testing.T) {
	f := maintFixture(t)
	f.runner.Units = nil
	_, err := f.app.StartPoolOperation(ctx, "tank", "scrub", false)
	wantCode(t, err, CodeStartFailed, "The unit diskyard-maintenance@.service is not installed", "packaging/diskyard-maintenance@.service")
	rep := f.app.cachedStorage()
	probs, perr := f.app.maintProblems(rep)
	if perr != nil || len(probs) != 1 || probs[0].Key != "maintenance:tank:scrub:start-failed" {
		t.Errorf("%+v %v", probs, perr)
	}
	if tank := storagePool(t, f, "tank"); !strings.Contains(tank.Operations[0].StartError, "not installed") {
		t.Errorf("view %+v", tank.Operations[0])
	}
}

func TestMaintProblems(t *testing.T) {
	f := maintFixture(t)
	f.app.Sys.Cfg.Maintenance = []system.MaintenanceConfig{
		{Pool: "gone", Operation: "scrub", Schedule: system.JobSchedule{At: "03:00"}},
		{Pool: "tank", Operation: "check", Schedule: system.JobSchedule{At: "03:00"}},
	}
	fin := f.app.now().UTC()
	srDir := f.app.maintDir("snapraid", "snapraid")
	n := int64(3)
	_ = maint.WriteRecord(srDir, maint.Record{Operation: "sync", Started: fin, Finished: &fin, Outcome: maint.OutcomeRefused,
		Result: "Sync refused: 212 files would be removed from parity, more than the 50 allowed. If that is expected, start the sync by hand and choose to sync anyway."})
	_ = maint.WriteRecord(srDir, maint.Record{Operation: "scrub", Started: fin, Finished: &fin, Outcome: maint.OutcomeErrors,
		Result: "Scrub finished with errors.", Numbers: &maint.Numbers{DataErrors: &n}})
	// ZFS errors are the storage report's own problem.
	_ = maint.WriteRecord(f.app.maintDir("zfs", "tank"), maint.Record{Operation: "scrub", Started: fin, Finished: &fin, Outcome: maint.OutcomeErrors, Result: "x"})
	// A pool no longer in the report leaves no problem.
	_ = maint.WriteRecord(f.app.maintDir("zfs", "old"), maint.Record{Operation: "scrub", Started: fin, Finished: &fin, Outcome: maint.OutcomeFailed, Result: "x"})
	_, _ = f.app.Storage(ctx, false)
	probs, err := f.app.maintProblems(f.app.cachedStorage())
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, p := range probs {
		keys = append(keys, p.Key)
	}
	want := "maintenance:gone:scrub:missing maintenance:snapraid:scrub:errors maintenance:snapraid:sync:failed maintenance:tank:check:unsupported"
	if strings.Join(keys, " ") != want {
		t.Errorf("keys %v", keys)
	}
	for _, p := range probs {
		if p.Key == "maintenance:snapraid:sync:failed" && !strings.HasPrefix(p.Message, "The last sync of snapraid was refused: Sync refused: 212 files") {
			t.Errorf("%q", p.Message)
		}
	}
	// Before the first probe, the records alone still count.
	if probs, _ := f.app.maintProblems(nil); len(probs) != 3 {
		t.Errorf("no report: %+v", probs)
	}
	// The next good run resolves it.
	_ = maint.WriteRecord(srDir, maint.Record{Operation: "sync", Started: fin, Finished: &fin, Outcome: maint.OutcomeOK, Result: "Sync finished: no errors."})
	probs, _ = f.app.maintProblems(f.app.cachedStorage())
	for _, p := range probs {
		if p.Key == "maintenance:snapraid:sync:failed" {
			t.Error("not resolved")
		}
	}
	// Through the health answer, as source maintenance.
	g := f.app.gatherProblems(ctx, true)
	found := false
	for _, p := range g.problems {
		if p.Key == "maintenance:snapraid:scrub:errors" {
			found = sourceOf(p.Key) == "maintenance"
		}
	}
	if !found {
		t.Errorf("gathered %+v", g.problems)
	}
	// SnapRAID's state and last check come from diskyard's records.
	// What reprobeStorage starts in the background, done here and waited for.
	f.app.rereadStorage(true)
	sr := storagePool(t, f, "snapraid")
	if sr.State != "degraded" || sr.LastCheck == nil || sr.LastCheck.Kind != "sync" {
		t.Errorf("snapraid %+v %+v", sr.State, sr.LastCheck)
	}
}

func TestMaintScheduler(t *testing.T) {
	f := maintFixture(t)
	f.app.Sys.Cfg.Maintenance = []system.MaintenanceConfig{{Pool: "tank", Operation: "scrub", Schedule: system.JobSchedule{At: "03:00", DayOfMonth: 1}}}
	loc := time.Local
	now := time.Date(2026, 3, 31, 12, 0, 0, 0, loc)
	f.app.health.clock = func() time.Time { return now }
	_, _ = f.app.Storage(ctx, false)
	f.app.scheduleMaintenance(ctx)
	if s := maintCalls(f, "systemctl start"); len(s) != 0 {
		t.Fatalf("a new entry started at once: %v", s)
	}
	now = time.Date(2026, 4, 1, 3, 0, 30, 0, loc)
	f.app.scheduleMaintenance(ctx)
	f.app.scheduleMaintenance(ctx)
	if s := maintCalls(f, "systemctl start"); len(s) != 1 || s[0] != "systemctl start --no-block diskyard-maintenance@zfs-scrub-tank.service" {
		t.Fatalf("starts %v", s)
	}
	dir := f.app.maintDir("zfs", "tank")
	if req := sched.TakeRequest(dir, "scrub", now); req.Trigger != sched.TriggerSchedule || req.By != "" {
		t.Errorf("request %+v", req)
	}
	// Missed while down: caught up once.
	now = time.Date(2026, 5, 1, 9, 0, 0, 0, loc)
	f.app.scheduleMaintenance(ctx)
	f.app.scheduleMaintenance(ctx)
	if s := maintCalls(f, "systemctl start"); len(s) != 2 {
		t.Fatalf("starts %v", s)
	}
	if req := sched.TakeRequest(dir, "scrub", now); req.Trigger != sched.TriggerCatchUp {
		t.Errorf("request %+v", req)
	}
	// Due while another run holds the pool: it waits.
	unlock, _ := sched.Lock(ctx, dir)
	now = time.Date(2026, 6, 1, 3, 1, 0, 0, loc)
	f.app.scheduleMaintenance(ctx)
	if s := maintCalls(f, "systemctl start"); len(s) != 2 {
		t.Fatalf("started while held: %v", s)
	}
	unlock()
	f.app.scheduleMaintenance(ctx)
	if s := maintCalls(f, "systemctl start"); len(s) != 3 {
		t.Fatalf("not started after: %v", s)
	}
	data, _ := os.ReadFile(filepath.Join(dir, maint.SchedulerFile))
	if !strings.Contains(string(data), `"lastStart"`) {
		t.Errorf("scheduler.json %s", data)
	}
}

// TestFakeMaint: on the fake host a start pretends the run: running with a
// percent, then ok with its numbers, in the record and the history; a stop
// ends it as stopped; no unit is started.
func TestFakeMaint(t *testing.T) {
	f := maintFixture(t)
	f.app.Sys.Root = f.dir
	// Long enough that a run is still going when the lines after its start
	// look, on a machine that is slow to get to them.
	f.app.maint.fakeTime = 500 * time.Millisecond
	actx := WithActor(ctx, Actor{Name: "admin", Via: "web"})
	wait := func(name string) PoolView {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			p := storagePool(t, f, name)
			if p.Running == nil {
				return p
			}
			if time.Now().After(deadline) {
				t.Fatalf("the pretended run on %s never finished", name)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	res, err := f.app.StartPoolOperation(actx, "snapraid", "sync", true)
	if err != nil || res.Unit != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if p := storagePool(t, f, "snapraid"); p.Running == nil || p.Running.Operation != "sync" || !p.Running.CanStop || p.Running.By != "admin" {
		t.Errorf("not running: %+v", p.Running)
	}
	_, err = f.app.StartPoolOperation(actx, "snapraid", "scrub", false)
	wantCode(t, err, CodeRunning)
	p := wait("snapraid")
	last := p.Operations[0].LastRun
	if last == nil || last.Outcome != maint.OutcomeOK || !last.Force || last.Numbers == nil || *last.Numbers.Removed != 3 || last.Result != "Sync finished: no errors." {
		t.Errorf("last run %+v", last)
	}
	h, err := f.app.PoolHistory(ctx, "snapraid")
	if err != nil || len(h) != 1 || h[0].Operation != "sync" {
		t.Errorf("history %+v %v", h, err)
	}
	lg, err := f.app.PoolLog(ctx, "snapraid", "")
	if err != nil || !strings.Contains(lg.Text, "sync anyway") || !strings.Contains(lg.Text, "3 removed") {
		t.Errorf("log %+v %v", lg, err)
	}

	f.app.maint.fakeTime = 5 * time.Second
	if _, err := f.app.StartPoolOperation(actx, "tank", "scrub", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.StopPoolOperation(actx, "tank"); err != nil {
		t.Fatal(err)
	}
	if last := wait("tank").Operations[0].LastRun; last == nil || last.Outcome != maint.OutcomeStopped || !strings.Contains(last.Result, "stopped at") {
		t.Errorf("stopped run %+v", last)
	}
	if c := maintCalls(f, "systemctl"); len(c) != 0 {
		t.Errorf("the fake host ran %v", c)
	}
}

// A run that ends shows in the pools at the next read, not at the next
// storage probe: the cached report is patched again on each read, without
// changing the cached copy and without doubling the scrub hint.
func TestPoolStateFollowsRecords(t *testing.T) {
	f := maintFixture(t)
	if p := storagePool(t, f, "snapraid"); p.State != "unknown" {
		t.Fatalf("state %s", p.State)
	}
	dir := f.app.maintDir("snapraid", "snapraid")
	fin := f.app.now().UTC()
	if err := maint.WriteRecord(dir, maint.Record{Operation: "sync", Trigger: "manual", Started: fin.Add(-time.Minute), Finished: &fin,
		Outcome: maint.OutcomeOK, Result: "Sync finished: no errors."}); err != nil {
		t.Fatal(err)
	}
	p := storagePool(t, f, "snapraid")
	if p.State != "healthy" || p.LastCheck == nil || p.LastCheck.Kind != "sync" || !strings.Contains(p.Summary, "never runs snapraid status") {
		t.Errorf("after the sync: %s %+v %q", p.State, p.LastCheck, p.Summary)
	}
	v, err := f.app.Storage(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, rp := range v.Report.Pools {
		if rp.Name == "snapraid" && rp.State != "unknown" {
			t.Errorf("the cached report was changed: %s", rp.State)
		}
	}
	hint := "add a scrub of tank to maintenance in the config."
	if n := strings.Count(strings.Join(v.Problems, "\n"), hint); n != 1 {
		t.Errorf("hint %d times: %v", n, v.Problems)
	}
}
