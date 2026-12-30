package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// What survives a restart of the web service: runs it left behind, the
// runs it missed while it was down, and runs of other processes.

type restartEnv struct {
	dir  string
	st   *store.Store
	host *driver.MockHost
}

func newRestartEnv(t *testing.T) *restartEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &restartEnv{dir: dir, st: st, host: driver.NewMock()}
}

// engine starts an engine on the env's store, as the web service does when
// it starts, with extra drivers registered first.
func (r *restartEnv) engine(t *testing.T, drivers ...jobs.Driver) *jobs.Engine {
	t.Helper()
	eng := jobs.NewEngine(r.st, r.host, nil)
	for _, d := range drivers {
		eng.Register(d)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Stop)
	return eng
}

// backdate makes a job look as if it was created and last changed at when.
func (r *restartEnv) backdate(t *testing.T, jobID string, when time.Time) {
	t.Helper()
	db, err := store.OpenRawForTest(filepath.Join(r.dir, "diskyard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ts := when.UTC().Format(time.RFC3339Nano)
	if _, err := db.Exec(`UPDATE jobs SET created_at = ?, updated_at = ? WHERE id = ?`, ts, ts, jobID); err != nil {
		t.Fatal(err)
	}
}

func (r *restartEnv) job(t *testing.T, j domain.Job) domain.Job {
	t.Helper()
	if j.Spec == nil {
		j.Spec = json.RawMessage(`{}`)
	}
	if j.Name == "" {
		j.Name = j.ID
	}
	if err := r.st.UpsertJob(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return j
}

func (r *restartEnv) runs(t *testing.T, jobID string) []domain.JobRun {
	t.Helper()
	runs, err := r.st.ListJobRuns(context.Background(), jobID, 100)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// countingDriver counts its runs; each run blocks until release is closed
// (or its context ends) when release is set.
type countingDriver struct {
	kind    string
	mu      sync.Mutex
	n       int
	started chan string
	release chan struct{}
	output  func(io.Writer)
}

func (d *countingDriver) Kind() string                   { return d.kind }
func (d *countingDriver) Validate(json.RawMessage) error { return nil }
func (d *countingDriver) Run(ctx context.Context, jobID string, _ json.RawMessage, logOut io.Writer) (string, error) {
	d.mu.Lock()
	d.n++
	d.mu.Unlock()
	if d.output != nil {
		d.output(logOut)
	}
	if d.started != nil {
		d.started <- jobID
	}
	if d.release != nil {
		select {
		case <-ctx.Done():
			_, _ = io.WriteString(logOut, "stopping: "+context.Cause(ctx).Error()+"\n")
			return "", ctx.Err()
		case <-d.release:
		}
	}
	return "done", nil
}

func (d *countingDriver) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n
}

func eventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func jobAlert(t *testing.T, st *store.Store, host driver.Host, key string) (domain.ActiveAlert, bool) {
	t.Helper()
	ae := alerts.NewEngine(st, host, nil)
	ae.Confirm = 1
	list, err := ae.Evaluate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Key == key {
			return a, true
		}
	}
	return domain.ActiveAlert{}, false
}

// A run left "running" by a web service that stopped or crashed is closed
// as interrupted when the service starts again, with its output kept, and
// raises the job's failure alert like any failed run. A restore left behind
// is closed too, but is not the job's last run.
func TestStartupClosesRunsLeftRunningAsInterrupted(t *testing.T) {
	env := newRestartEnv(t)
	ctx := context.Background()
	backup := env.job(t, domain.Job{ID: "job-a", Name: "Nightly", Kind: "test.block", Enabled: true})
	restored := env.job(t, domain.Job{ID: "job-b", Name: "Docs", Kind: "test.block", Enabled: true})

	// The previous service: job-a was running, and a restore from job-b
	// after a good run of job-b.
	start := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if err := env.st.InsertJobRun(ctx, domain.JobRun{ID: "r-left", JobID: backup.ID, Kind: "test.block", Trigger: "schedule", Status: "running", StartedAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := env.st.SaveRunProgress(ctx, "r-left", "uploaded 40%\n"); err != nil {
		t.Fatal(err)
	}
	if err := env.st.InsertJobRun(ctx, domain.JobRun{ID: "r-ok", JobID: restored.ID, Kind: "test.block", Trigger: "schedule", Status: "ok", StartedAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := env.st.InsertJobRun(ctx, domain.JobRun{ID: "r-restore", JobID: restored.ID, Kind: domain.RunKindBackupRestore, Trigger: "restore", Status: "running", StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}

	env.engine(t, &countingDriver{kind: "test.block"})

	j, err := env.st.GetJob(ctx, backup.ID)
	if err != nil {
		t.Fatal(err)
	}
	if j.LastRun == nil || j.LastRun.ID != "r-left" || j.LastRun.Status != "failed" || !strings.HasPrefix(j.LastRun.Summary, "Interrupted:") {
		t.Fatalf("left-behind run = %+v, want failed and Interrupted", j.LastRun)
	}
	if j.LastRun.FinishedAt == "" || j.LastRun.DurationMs < int64(59*time.Minute/time.Millisecond) {
		t.Fatalf("interrupted run has no end or duration: %+v", j.LastRun)
	}
	logText, _ := env.st.GetJobRunLog(ctx, "r-left")
	if !strings.Contains(logText, "uploaded 40%") || !strings.Contains(logText, "Interrupted") {
		t.Fatalf("interrupted run's log lost its output or the reason:\n%s", logText)
	}
	if a, ok := jobAlert(t, env.st, env.host, "job:job-a:failed"); !ok || !strings.Contains(a.Message, "Interrupted") {
		t.Fatalf("no failure alert for the interrupted run: %+v %v", a, ok)
	}

	if st, _ := env.st.JobRunStatus(ctx, "r-restore"); st != "failed" {
		t.Fatalf("left-behind restore is %q, want failed", st)
	}
	b, _ := env.st.GetJob(ctx, restored.ID)
	if b.LastRun == nil || b.LastRun.ID != "r-ok" {
		t.Fatalf("an interrupted restore became the job's last run: %+v", b.LastRun)
	}
	if _, ok := jobAlert(t, env.st, env.host, "job:job-b:failed"); ok {
		t.Fatal("an interrupted restore raised the backup job's failure alert")
	}
}

// A run that another live process (the command line) is running is not
// closed, and no second run of that job starts beside it, whether a
// backup or a restore.
func TestARunOfAnotherProcessIsLeftAloneAndNotOverlapped(t *testing.T) {
	env := newRestartEnv(t)
	ctx := context.Background()
	j := newBackupJob(t, env.st, "bk-cli")
	j, err := env.st.GetJob(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	other := store.RunOwner{Token: "cli-process", PID: os.Getppid()}
	if err := env.st.ClaimJobRun(ctx, domain.JobRun{ID: "r-cli", JobID: j.ID, Kind: j.Kind, Trigger: "manual", StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}, other, j.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	eng := env.engine(t)
	if st, _ := env.st.JobRunStatus(ctx, "r-cli"); st != "running" {
		t.Fatalf("another process's run was closed at start: %s", st)
	}
	if _, err := eng.Trigger(ctx, j.ID, "manual"); !errors.Is(err, jobs.ErrJobRunning) {
		t.Fatalf("a second run started beside another process's: %v", err)
	}
	if _, err := eng.StartRestore(ctx, j.ID, "a1b2c3d4", domain.BackupRestoreOptions{Path: "/srv/documents/Photos"}, nil); !errors.Is(err, jobs.ErrJobRunning) {
		t.Fatalf("a restore started beside another process's run: %v", err)
	}
	if n := len(env.runs(t, j.ID)); n != 1 {
		t.Fatalf("%d runs recorded, want only the other process's", n)
	}
}

// A run whose process is gone is closed when the job is next started, and
// the new run goes ahead.
func TestARunOfAGoneProcessDoesNotHoldTheJob(t *testing.T) {
	env := newRestartEnv(t)
	ctx := context.Background()
	d := &countingDriver{kind: "test.block"}
	j := env.job(t, domain.Job{ID: "job-gone", Kind: "test.block", Enabled: true})
	eng := env.engine(t, d)
	j, err := env.st.GetJob(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	gone := store.RunOwner{Token: "dead-process", PID: deadPID(t)}
	if err := env.st.ClaimJobRun(ctx, domain.JobRun{ID: "r-dead", JobID: j.ID, Kind: j.Kind, Trigger: "manual", StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}, gone, j.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	run, err := eng.Trigger(ctx, j.ID, "manual")
	if err != nil {
		t.Fatalf("a dead process's run still holds the job: %v", err)
	}
	if fin := waitForRunFinish(t, env.st, j.ID, run.ID); fin.Status != "ok" {
		t.Fatalf("run = %+v", fin)
	}
	if st, _ := env.st.JobRunStatus(ctx, "r-dead"); st != "failed" {
		t.Fatalf("dead process's run is %q, want failed", st)
	}
}

// The settings copy is made while its own backup runs. Restored at once on
// another machine, where a program happens to have the old process's number,
// that run is closed and does not hold the job.
func TestARunInARestoredSettingsCopyDoesNotHoldTheJob(t *testing.T) {
	env := newRestartEnv(t)
	ctx := context.Background()
	j := env.job(t, domain.Job{ID: "job-copied", Kind: "test.block", Enabled: true})
	j, err := env.st.GetJob(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	owner := store.RunOwner{Token: "old-machine", PID: os.Getppid()}
	if err := env.st.ClaimJobRun(ctx, domain.JobRun{ID: "r-copied", JobID: j.ID, Kind: j.Kind, Trigger: "manual", StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}, owner, j.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	dir, err := env.st.SnapshotSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if live, err := env.st.RunningJobRuns(ctx, j.ID); err != nil || len(live) != 1 || live[0].Owner != owner {
		t.Fatalf("the copy changed the run on this machine: %+v %v", live, err)
	}
	cp, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cp.Close() })
	restored := &restartEnv{dir: dir, st: cp, host: driver.NewMock()}
	eng := restored.engine(t, &countingDriver{kind: "test.block"})
	if st, _ := cp.JobRunStatus(ctx, "r-copied"); st != "failed" {
		t.Fatalf("the copied run is %q, want failed", st)
	}
	run, err := eng.Trigger(ctx, j.ID, "manual")
	if err != nil {
		t.Fatalf("the copied run still holds the job: %v", err)
	}
	if fin := waitForRunFinish(t, cp, j.ID, run.ID); fin.Status != "ok" {
		t.Fatalf("run = %+v", fin)
	}
}

// deadPID is the pid of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	p, err := os.StartProcess("/bin/true", []string{"true"}, &os.ProcAttr{})
	if err != nil {
		t.Skip("no /bin/true:", err)
	}
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	return p.Pid
}

// Stopping the service (SIGTERM, an upgrade) stops its runs and records
// them as interrupted before Stop returns, so the store can close after
// it: never "running" forever, never "canceled by user".
func TestStopRecordsRunningRunsAsInterrupted(t *testing.T) {
	env := newRestartEnv(t)
	ctx := context.Background()
	d := &countingDriver{kind: "test.block", started: make(chan string, 1), release: make(chan struct{})}
	j := env.job(t, domain.Job{ID: "job-stop", Kind: "test.block", Enabled: true})
	eng := jobs.NewEngine(env.st, env.host, nil)
	eng.Register(d)
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := eng.Trigger(ctx, j.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	<-d.started
	eng.Stop()
	got, _ := env.st.GetJob(ctx, j.ID)
	if got.LastRun == nil || got.LastRun.ID != run.ID || got.LastRun.Status != "failed" || !strings.HasPrefix(got.LastRun.Summary, "Interrupted:") {
		t.Fatalf("run after Stop = %+v, want failed and Interrupted", got.LastRun)
	}
	logText, _ := env.st.GetJobRunLog(ctx, run.ID)
	if !strings.Contains(logText, "stopping") {
		t.Fatalf("the driver was not asked to stop:\n%s", logText)
	}

	// The next start of the service runs the job normally.
	close(d.release)
	eng2 := env.engine(t, d)
	run2, err := eng2.Trigger(ctx, j.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	<-d.started
	if fin := waitForRunFinish(t, env.st, j.ID, run2.ID); fin.Status != "ok" {
		t.Fatalf("run after restart = %+v", fin)
	}
}

// A scheduled time missed while the service was down (or the machine off)
// gives one run once the service is up again, like systemd's
// Persistent=true: one run however many times were missed, none for a
// paused job or a job that already ran
// since.
func TestMissedScheduleRunsOnceAfterStart(t *testing.T) {
	env := newRestartEnv(t)
	ctx := context.Background()
	d := &countingDriver{kind: "test.count"}
	twoDaysAgo := time.Now().Add(-48 * time.Hour)

	missed := env.job(t, domain.Job{ID: "missed", Kind: "test.count", Schedule: "0 3 * * *", Enabled: true})
	hourly := env.job(t, domain.Job{ID: "hourly", Kind: "test.count", Schedule: "0 * * * *", Enabled: true})
	paused := env.job(t, domain.Job{ID: "paused", Kind: "test.count", Schedule: "0 3 * * *", Enabled: false})
	ranSince := env.job(t, domain.Job{ID: "ran-since", Kind: "test.count", Schedule: "0 3 * * *", Enabled: true})
	fresh := env.job(t, domain.Job{ID: "fresh", Kind: "test.count", Schedule: "0 3 * * *", Enabled: true})
	unscheduled := env.job(t, domain.Job{ID: "manual-only", Kind: "test.count", Enabled: true})
	for _, j := range []domain.Job{missed, hourly, paused, ranSince, unscheduled} {
		env.backdate(t, j.ID, twoDaysAgo)
	}
	if err := env.st.InsertJobRun(ctx, domain.JobRun{ID: "r-since", JobID: ranSince.ID, Kind: "test.count", Trigger: "manual", Status: "ok",
		StartedAt: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
	// fresh was created just now: its first time is still to come.
	_ = fresh

	env.engine(t, d)
	eventually(t, "the missed runs", 5*time.Second, func() bool {
		return len(env.runs(t, missed.ID)) == 1 && len(env.runs(t, hourly.ID)) == 1
	})
	time.Sleep(300 * time.Millisecond) // anything more would have started by now
	for id, want := range map[string]int{missed.ID: 1, hourly.ID: 1, paused.ID: 0, ranSince.ID: 1, fresh.ID: 0, unscheduled.ID: 0} {
		runs := env.runs(t, id)
		if len(runs) != want {
			t.Errorf("job %s: %d runs, want %d", id, len(runs), want)
		}
		if id == missed.ID && len(runs) == 1 && runs[0].Trigger != "catch-up" {
			t.Errorf("missed run's trigger = %q, want catch-up", runs[0].Trigger)
		}
	}
	logText, _ := env.st.GetJobRunLog(ctx, env.runs(t, missed.ID)[0].ID)
	if !strings.Contains(logText, "missed") {
		t.Errorf("catch-up run does not say which time it makes up for:\n%s", logText)
	}

	// Starting again does not run the made-up job a second time.
	n := d.count()
	env.engine(t, d)
	time.Sleep(300 * time.Millisecond)
	if d.count() != n {
		t.Fatalf("a second start ran %d more catch-up runs", d.count()-n)
	}
}

// A schedule time that passed while the job's own run was still going is
// skipped: a backup that takes longer than its interval must not start
// again the moment it ends. An interrupted run did not do the work, so the
// time that passed still counts.
func TestScheduleTimesDuringARunAreSkipped(t *testing.T) {
	env := newRestartEnv(t)
	ctx := context.Background()
	d := &countingDriver{kind: "test.count"}
	long := env.job(t, domain.Job{ID: "long", Kind: "test.count", Schedule: "0 3 * * *", Enabled: true})
	cut := env.job(t, domain.Job{ID: "cut", Kind: "test.count", Schedule: "0 3 * * *", Enabled: true})
	started := time.Now().Add(-30 * time.Hour)
	for id, end := range map[string][2]string{long.ID: {"ok", "done"}, cut.ID: {"failed", "Interrupted: Diskyard stopped"}} {
		env.backdate(t, id, time.Now().Add(-72*time.Hour))
		if err := env.st.InsertJobRun(ctx, domain.JobRun{ID: "r-" + id, JobID: id, Kind: "test.count", Trigger: "schedule", Status: "running",
			StartedAt: started.UTC().Format(time.RFC3339Nano)}); err != nil {
			t.Fatal(err)
		}
		if err := env.st.FinishJobRun(ctx, "r-"+id, end[0], end[1], "", time.Since(started).Milliseconds()); err != nil {
			t.Fatal(err)
		}
	}
	env.engine(t, d)
	eventually(t, "the interrupted job's run", 5*time.Second, func() bool { return len(env.runs(t, cut.ID)) == 2 })
	time.Sleep(300 * time.Millisecond)
	if n := len(env.runs(t, long.ID)); n != 1 {
		t.Fatalf("the long job has %d runs, want only the one that just ended", n)
	}
}

// A running job's output is in the store while it runs, so another
// process (the command line, the web service after a restart) can read
// it, and a run's log is capped in size, keeping its start and its end.
func TestRunOutputIsStoredWhileItRunsAndCapped(t *testing.T) {
	env := newRestartEnv(t)
	ctx := context.Background()
	d := &countingDriver{kind: "test.block", started: make(chan string, 1), release: make(chan struct{}),
		output: func(w io.Writer) {
			_, _ = io.WriteString(w, "FIRST LINE\n")
			line := strings.Repeat("x", 99) + "\n"
			for i := 0; i < 50_000; i++ { // 5 MB
				_, _ = io.WriteString(w, line)
			}
			_, _ = io.WriteString(w, "LAST LINE\n")
		}}
	j := env.job(t, domain.Job{ID: "job-live", Kind: "test.block", Enabled: true})
	eng := env.engine(t, d)
	run, err := eng.Trigger(ctx, j.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	<-d.started
	eventually(t, "the output in the store", 10*time.Second, func() bool {
		text, _ := env.st.GetJobRunLog(ctx, run.ID)
		return strings.Contains(text, "LAST LINE")
	})
	text, _ := env.st.GetJobRunLog(ctx, run.ID)
	live, _ := eng.LiveLog(run.ID)
	for name, s := range map[string]string{"stored": text, "live": live} {
		if len(s) > 2<<20 || !strings.Contains(s, "FIRST LINE") || !strings.Contains(s, "LAST LINE") || !strings.Contains(s, "left out") {
			t.Fatalf("%s log: %d bytes, want under 2 MiB with the first and last lines and a note of what was left out", name, len(s))
		}
	}
	close(d.release)
	fin := waitForRunFinish(t, env.st, j.ID, run.ID)
	text, _ = env.st.GetJobRunLog(ctx, fin.ID)
	if len(text) > 2<<20 || !strings.Contains(text, "Completed") {
		t.Fatalf("final log: %d bytes", len(text))
	}
}

func TestInterruptedRunAfterClockRollbackHasNonnegativeDuration(t *testing.T) {
	env := newRestartEnv(t)
	j := env.job(t, domain.Job{ID: "clock", Kind: "test.block"})
	started := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	if err := env.st.InsertJobRun(t.Context(), domain.JobRun{ID: "future", JobID: j.ID, Kind: j.Kind, StartedAt: started, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	env.engine(t)
	run, err := env.st.LatestJobRun(t.Context(), j.ID)
	if err != nil || run.Status != "failed" || run.DurationMs != 0 {
		t.Fatalf("interrupted run after clock rollback = %+v, err %v", run, err)
	}
}

// A database that cannot take a run's end at once, as while another program
// holds it, does not turn a run that ended well into an interrupted one.
func TestARunsEndIsWrittenOnceTheDatabaseTakesIt(t *testing.T) {
	env := newRestartEnv(t)
	drv := &controllableDriver{kind: "test.end", started: make(chan struct{}), release: make(chan struct{})}
	eng := env.engine(t, drv)
	ctx := context.Background()
	if err := env.st.UpsertJob(ctx, domain.Job{ID: "end", Name: "End", Kind: "test.end", Enabled: true, Spec: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenRawForTest(filepath.Join(env.dir, "diskyard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TRIGGER no_end BEFORE UPDATE ON job_runs WHEN NEW.status != 'running' BEGIN SELECT RAISE(ABORT, 'no'); END"); err != nil {
		t.Fatal(err)
	}
	run, err := eng.Trigger(ctx, "end", "manual")
	if err != nil {
		t.Fatal(err)
	}
	<-drv.started
	close(drv.release)
	time.Sleep(300 * time.Millisecond)
	if _, err := eng.Trigger(ctx, "end", "manual"); !errors.Is(err, jobs.ErrJobRunning) {
		t.Fatalf("a second run before the end of the first is written: %v", err)
	}
	if _, err := db.Exec("DROP TRIGGER no_end"); err != nil {
		t.Fatal(err)
	}
	fin := waitForRunFinish(t, env.st, "end", run.ID)
	if fin.Status != "ok" || fin.Summary != "all good" {
		t.Fatalf("finished run: %+v", fin)
	}
}
