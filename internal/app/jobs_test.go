package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/job"
	"diskyard/internal/system"
)

func addJob(f *fixture) {
	f.app.Sys.Cfg.Backups = []system.BackupConfig{{Name: "offsite", Kind: system.BackupRestic, Repository: "/srv/repo",
		Job: &system.BackupJob{
			Schedule:  system.JobSchedule{At: "02:00"},
			Sources:   []system.JobSource{{Path: "/srv/documents", RequireContent: true}, {LVMSnapshot: "vg0/data"}},
			Retention: &system.JobRetention{KeepDaily: 7, PruneOn: "sun"},
			Verify:    &system.JobVerify{Schedule: system.JobSchedule{At: "12:00", DayOfMonth: 1}},
			Heartbeat: &system.JobHeartbeat{Kind: system.HeartbeatHealthchecks, URLEnv: "HC_URL"},
		}}}
	f.runner.Units = map[string]string{"diskyard-backup@offsite.service": "inactive", "diskyard-backup-verify@offsite.service": "inactive"}
}

func starts(f *fixture) []string {
	var out []string
	for _, c := range f.runner.Calls {
		if strings.HasPrefix(c, "systemctl start") {
			out = append(out, c)
		}
	}
	return out
}

// TestScheduler: a new job waits for its first time, runs then, does not
// run twice, and a missed time is caught up once.
func TestScheduler(t *testing.T) {
	f := newFixture(t)
	addJob(f)
	loc := time.Local
	now := time.Date(2026, 3, 10, 1, 0, 0, 0, loc)
	f.app.health.clock = func() time.Time { return now }
	dir := f.app.jobDir("offsite")

	f.app.scheduleJobs(ctx)
	if s := starts(f); len(s) != 0 {
		t.Fatalf("a new job started at once: %v", s)
	}
	sched, err := job.ReadScheduler(dir)
	if err != nil || !sched.Since.Equal(now.UTC()) {
		t.Fatalf("scheduler.json %+v %v", sched, err)
	}

	now = time.Date(2026, 3, 10, 2, 0, 30, 0, loc)
	f.app.scheduleJobs(ctx)
	f.app.scheduleJobs(ctx)
	if s := starts(f); len(s) != 1 || s[0] != "systemctl start --no-block diskyard-backup@offsite.service" {
		t.Fatalf("starts %v", s)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "request-backup.json"))
	if !strings.Contains(string(data), `"schedule"`) {
		t.Errorf("request %s", data)
	}

	// The host was off for two days: one catch-up run.
	now = time.Date(2026, 3, 12, 9, 0, 0, 0, loc)
	f.app.scheduleJobs(ctx)
	f.app.scheduleJobs(ctx)
	if s := starts(f); len(s) != 2 {
		t.Fatalf("starts %v", s)
	}
	data, _ = os.ReadFile(filepath.Join(dir, "request-backup.json"))
	if !strings.Contains(string(data), `"catch-up"`) {
		t.Errorf("request %s", data)
	}

	// While a run holds the lock nothing starts, verify included.
	unlock, err := job.Lock(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	now = time.Date(2026, 4, 1, 12, 0, 0, 0, loc)
	f.app.scheduleJobs(ctx)
	if s := starts(f); len(s) != 2 {
		t.Fatalf("started while locked: %v", s)
	}
	unlock()
	// The backup (owed since 02:00) goes first, then the verify.
	f.app.scheduleJobs(ctx)
	f.app.scheduleJobs(ctx)
	s := starts(f)
	if len(s) != 4 || !strings.Contains(s[2], "diskyard-backup@") || !strings.Contains(s[3], "diskyard-backup-verify@") {
		t.Fatalf("starts %v", s)
	}
}

func TestSchedulerStartFailure(t *testing.T) {
	f := newFixture(t)
	addJob(f)
	f.runner.Units = nil
	now := time.Date(2026, 3, 10, 1, 0, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }
	f.app.scheduleJobs(ctx)
	now = now.Add(time.Hour)
	f.app.scheduleJobs(ctx)
	f.app.scheduleJobs(ctx)
	if s := starts(f); len(s) != 1 {
		t.Fatalf("a failed start was retried: %v", s)
	}
	v := f.app.Jobs()[0].Job
	if !strings.Contains(v.StartError, "The unit diskyard-backup@.service is not installed") || !strings.Contains(v.StartError, "daemon-reload") ||
		strings.Contains(v.StartError, "internal") {
		t.Errorf("start error %q", v.StartError)
	}
	probs, err := f.app.jobProblems()
	if err != nil || len(probs) != 1 || probs[0].Key != "job:offsite:start-failed" {
		t.Errorf("%+v %v", probs, err)
	}
}

func TestJobViewAndProblems(t *testing.T) {
	f := newFixture(t)
	addJob(f)
	now := time.Date(2026, 3, 10, 9, 0, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }
	dir := f.app.jobDir("offsite")

	v := f.app.Jobs()[0].Job
	if v.Schedule.Text != "02:00 every day" || v.NextRun == nil || v.LastRun != nil || v.Running || len(v.Sources) != 2 ||
		v.Sources[1].Kind != "lvm" || v.Retention.MaxUnused != "10%" || v.Heartbeat.Kind != "healthchecks" || v.Heartbeat.Verify || v.NextVerify == nil {
		t.Errorf("%+v", v)
	}

	fin := now.Add(-time.Hour).UTC()
	_ = job.WriteRecord(dir, job.Record{Kind: job.KindBackup, Started: fin.Add(-time.Minute), Finished: &fin, State: job.StateFailed, Step: "guard", Error: "/srv/documents is empty."})
	_ = job.WriteRecord(dir, job.Record{Kind: job.KindVerify, Started: now.Add(-time.Hour), State: job.StateRunning, Step: "check"})
	probs, err := f.app.jobProblems()
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for _, p := range probs {
		keys = append(keys, p.Key)
	}
	// The verify says running but nobody holds the lock: interrupted.
	if strings.Join(keys, ",") != "job:offsite:run-failed,job:offsite:verify-failed" || !strings.Contains(probs[0].Message, "failed at guard: /srv/documents is empty.") ||
		!strings.Contains(probs[1].Message, "interrupted") {
		t.Errorf("%+v", probs)
	}
	g := f.app.gatherProblems(ctx, false)
	n := 0
	for _, p := range g.problems {
		if strings.HasPrefix(p.Key, "job:") {
			n++
		}
	}
	if n != 2 || g.failed["jobs"] != "" {
		t.Errorf("gathered %+v", g)
	}

	// A damaged state file is a failed source, not "no problems".
	_ = os.WriteFile(filepath.Join(dir, "run.json"), []byte("{"), 0o600)
	if g := f.app.gatherProblems(ctx, false); g.failed["jobs"] == "" {
		t.Error("damaged run.json not reported")
	}
}

// TestFakeRun: on the fake host "Run now" pretends a run that is running
// for a few steps, then ok; the scheduler does nothing.
func TestFakeRun(t *testing.T) {
	f := newFixture(t)
	addJob(f)
	f.app.Sys.Root = f.dir
	// Long enough that the run is still going when the next lines look, on
	// a machine that is slow to get to them: three steps of this each.
	f.app.jobs.fakeSteps = 300 * time.Millisecond
	res, err := f.app.RunJob(ctx, "offsite", false)
	if err != nil || res.Unit != "" || res.Kind != job.KindBackup {
		t.Fatalf("%+v %v", res, err)
	}
	if v := f.app.Jobs()[0].Job; !v.Running || v.RunningKind != job.KindBackup {
		t.Errorf("not running: %+v", v)
	}
	if _, err := f.app.RunJob(ctx, "offsite", true); err == nil || !strings.Contains(err.Error(), "running a backup") {
		t.Errorf("second run: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for f.app.Jobs()[0].Job.Running {
		if time.Now().After(deadline) {
			t.Fatal("the pretended run never finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
	v := f.app.Jobs()[0].Job
	if v.LastRun == nil || v.LastRun.State != job.StateOK || v.LastRun.SnapshotID == "" {
		t.Errorf("%+v", v.LastRun)
	}
	h, err := f.app.JobHistory("offsite")
	if err != nil || len(h) < 2 || h[0].State != job.StateOK {
		t.Errorf("history %d %v", len(h), err)
	}
	f.app.RunJobs(ctx) // returns at once on the fake host
	if len(starts(f)) != 0 {
		t.Error("the fake host started a unit")
	}
}

func TestRunJobErrors(t *testing.T) {
	f := newFixture(t)
	addJob(f)
	f.app.Sys.Cfg.Backups[0].Job.Verify = nil
	if _, err := f.app.RunJob(ctx, "offsite", true); err == nil || !strings.Contains(err.Error(), "no verify block") {
		t.Errorf("%v", err)
	}
	if _, err := f.app.RunJob(ctx, "nope", false); err == nil {
		t.Error("unknown backup")
	}
	if _, err := f.app.JobLog("offsite", "both"); err == nil {
		t.Error("bad which")
	}
}

// TestRunJobNotInstalled: a unit that is not installed is start_failed with
// a sentence that says how to install it, for a run and for a verify; any
// other refusal keeps systemctl's words.
func TestRunJobNotInstalled(t *testing.T) {
	f := newFixture(t)
	addJob(f)
	f.runner.Units = nil
	_, err := f.app.RunJob(ctx, "offsite", false)
	wantCode(t, err, CodeStartFailed, "The unit diskyard-backup@.service is not installed", "packaging/diskyard-backup@.service", "/etc/systemd/system/", "systemctl daemon-reload")
	_, err = f.app.RunJob(ctx, "offsite", true)
	wantCode(t, err, CodeStartFailed, "The unit diskyard-backup-verify@.service is not installed", "packaging/diskyard-backup-verify@.service")
	if v := f.app.Jobs()[0].Job; !strings.Contains(v.StartError, "diskyard-backup-verify@.service is not installed") {
		t.Errorf("start error %q", v.StartError)
	}

	got := startFailure("diskyard-backup@offsite.service", system.Result{Code: 1,
		Stderr: "Job for diskyard-backup@offsite.service failed because the control process exited with error code.\nSee \"systemctl status\" for details.\n"})
	if got != `systemd would not start diskyard-backup@offsite.service: Job for diskyard-backup@offsite.service failed because the control process exited with error code. See "systemctl status" for details.` {
		t.Errorf("%q", got)
	}
}

// TestRecheckAfterRun: when the scheduler sees a run finish (the first run
// ever included) or a verify finish, the status of that backup is checked
// again at once, without waiting for the 30-minute check.
func TestRecheckAfterRun(t *testing.T) {
	f := newFixture(t)
	addJob(f)
	f.app.Sys.Cfg.Backups[0].Job.Heartbeat = nil // it would need an env file
	f.runner.FakeDir = filepath.Join(f.dir, "fake")
	f.runner.RepoNames = map[string]string{"restic /srv/repo": "offsite"}
	if err := os.MkdirAll(f.runner.FakeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(f.runner.FakeDir, "restic-offsite.json")
	if err := os.WriteFile(fake, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 10, 9, 0, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := f.app.RunBackups(runCtx); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		v, err := f.app.Backups(ctx)
		if err != nil || v.Checking {
			return ""
		}
		return v.Backups[0].State
	}
	waitUntil(t, "the first check", func() bool { return state() == "never" })
	restic := func() int {
		n := 0
		for _, c := range f.runner.CallList() {
			if strings.HasPrefix(c, "restic") {
				n++
			}
		}
		return n
	}
	dir := f.app.jobDir("offsite")
	f.app.scheduleJobs(ctx) // the first look remembers that nothing has run
	rec := job.Record{Kind: job.KindBackup, Trigger: job.TriggerManual, Started: now.UTC(), State: job.StateRunning, Step: "backup"}
	if err := job.WriteRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	f.app.scheduleJobs(ctx)
	before := restic()

	// The first run finishes and the repository now holds a snapshot.
	snaps, err := os.ReadFile("../backup/testdata/restic_snapshots.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, snaps, 0o644); err != nil {
		t.Fatal(err)
	}
	fin := now.Add(5 * time.Minute).UTC()
	rec.Finished, rec.State, rec.Step = &fin, job.StateOK, ""
	if err := job.WriteRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	f.app.scheduleJobs(ctx)
	waitUntil(t, "the recheck after the run", func() bool { s := state(); return s != "" && s != "never" })
	if got := restic() - before; got != 1 {
		t.Errorf("restic ran %d times for the recheck", got)
	}

	// Nothing new finished: no recheck.
	before = restic()
	f.app.scheduleJobs(ctx)
	time.Sleep(20 * time.Millisecond)
	if restic() != before {
		t.Error("rechecked with nothing new")
	}

	// A verify finishing is noticed too.
	vfin := now.Add(time.Hour).UTC()
	if err := job.WriteRecord(dir, job.Record{Kind: job.KindVerify, Trigger: job.TriggerManual, Started: now.UTC(), Finished: &vfin, State: job.StateOK}); err != nil {
		t.Fatal(err)
	}
	f.app.scheduleJobs(ctx)
	waitUntil(t, "the recheck after the verify", func() bool { return restic() == before+1 })
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}
