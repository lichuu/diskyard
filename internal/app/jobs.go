package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/fileutil"
	"diskyard/internal/job"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Backup jobs: the web service never runs one. It reads the state files the
// runner writes, starts the runner's systemd unit when a run is due or asked
// for, and turns failed runs into problems for the alerts. The runner is
// "diskyard backup run|verify NAME" (internal/job), outside the sandbox.

// CodeRunning means the job is running already.
const CodeRunning = "running"

// CodeStartFailed means systemd would not start the job's unit, most often
// because it is not installed: something the operator fixes on the host, not
// a fault in diskyard.
const CodeStartFailed = "start_failed"

// unitStartError is a run that systemctl refused to start. Its message is
// meant for the operator as it stands.
type unitStartError struct {
	msg string
	// notInstalled is set when the unit is not installed.
	notInstalled bool
}

func (e *unitStartError) Error() string { return e.msg }

const (
	// jobTick is how often the scheduler looks at each job.
	jobTick = 30 * time.Second
	// jobLogTail is how much of a log the API returns.
	jobLogTail = 64 << 10
)

// Unit names the systemd unit that runs a job of that kind.
func Unit(name, kind string) string {
	if kind == job.KindVerify {
		return "diskyard-backup-verify@" + name + ".service"
	}
	return "diskyard-backup@" + name + ".service"
}

// jobState is App's share of the backup jobs.
type jobState struct {
	mu sync.Mutex
	// fake holds the runs pretended on the fake host, by job name.
	fake map[string]string
	// fakeSteps is how long each pretended step takes; tests shorten it.
	fakeSteps time.Duration
	// finished is the last finish time seen per job and kind (zero while
	// running), and looked the jobs the scheduler has looked at once, so
	// it asks for a status recheck when a run ends.
	finished map[string]time.Time
	looked   map[string]bool
	// seen is what the scheduler last saw of each job's runs, so it can
	// publish an event when a run starts, changes step or ends.
	seen    map[string]string
	running bool
	// settingsErr is the last settings.json error the scheduler logged.
	settingsErr string
	// tick is replaced by tests.
	tick time.Duration
}

// JobsDir is diskyard's state directory, where the jobs keep their files.
func (a *App) stateDir() string { return filepath.Dir(a.Sys.HostPath(a.Sys.Cfg.StateFile)) }

func (a *App) jobDir(name string) string { return job.Dir(a.stateDir(), name) }

// jobEntry finds a backup in force by name (ignoring case) that has a job:
// one in the config file or one set on the page (settings.json), so the
// units' "diskyard backup run NAME" finds either.
func (a *App) jobEntry(name string) (system.BackupConfig, error) {
	f, ferr := a.backups()
	for _, b := range f.list {
		if strings.EqualFold(b.Name, name) {
			if b.Job == nil {
				return b, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("Backup %s has no job: diskyard only reports on it.", b.Name)}
			}
			return b, nil
		}
	}
	if ferr != nil {
		return system.BackupConfig{}, ferr
	}
	return system.BackupConfig{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no backup called %q.", name)}
}

// Job returns the runnable job for the command line: real programs, state
// under the state directory.
func (a *App) Job(name string) (*job.Job, error) {
	e, err := a.jobEntry(name)
	if err != nil {
		return nil, err
	}
	if e.EnvFile != "" {
		e.EnvFile = a.Sys.HostPath(e.EnvFile)
	}
	return &job.Job{Entry: e, StateDir: a.stateDir(), Exec: system.JobExec{}}, nil
}

// HasJobs reports whether any backup in force has a job.
func (a *App) HasJobs() bool {
	for _, b := range a.backupList() {
		if b.Job != nil {
			return true
		}
	}
	return false
}

// JobEntry is one backup that has a job.
type JobEntry struct {
	Name string   `json:"name"`
	Job  *JobView `json:"job"`
}

// Jobs lists the backups in force that have a job, the config's first,
// without looking at any repository.
func (a *App) Jobs() []JobEntry {
	out := []JobEntry{}
	for _, e := range a.backupList() {
		if e.Job != nil {
			out = append(out, JobEntry{Name: e.Name, Job: a.jobView(e)})
		}
	}
	return out
}

// ScheduleView is a schedule as the API shows it.
type ScheduleView struct {
	At         string   `json:"at"`
	Days       []string `json:"days"`
	DayOfMonth int      `json:"dayOfMonth"`
	// Text says it in words, such as "02:00 on mon, tue".
	Text string `json:"text"`
}

func scheduleView(s system.JobSchedule) ScheduleView {
	days := append([]string{}, s.Days...)
	return ScheduleView{At: s.At, Days: days, DayOfMonth: s.DayOfMonth, Text: job.Describe(s)}
}

// JobSourceView is one source of a job.
type JobSourceView struct {
	// Kind is path, lvm or pull.
	Kind  string `json:"kind"`
	Label string `json:"label"`
	// RequireContent: the run fails unless it answers and is not empty.
	RequireContent bool `json:"requireContent"`
}

// RetentionView is a job's retention.
type RetentionView struct {
	KeepLast    int    `json:"keepLast"`
	KeepDaily   int    `json:"keepDaily"`
	KeepWeekly  int    `json:"keepWeekly"`
	KeepMonthly int    `json:"keepMonthly"`
	KeepYearly  int    `json:"keepYearly"`
	PruneOn     string `json:"pruneOn"`
	MaxUnused   string `json:"maxUnused"`
}

// HeartbeatView names where a job reports; never the URL or token.
type HeartbeatView struct {
	Kind string `json:"kind"`
	// Verify is whether verify runs are reported too.
	Verify bool `json:"verify"`
}

// JobView is a backup's job as GET /api/backups shows it. No secret, env
// value or URL is in it.
type JobView struct {
	Schedule ScheduleView `json:"schedule"`
	NextRun  *time.Time   `json:"nextRun"`
	// NextRuns are the next three scheduled runs, NextRun first.
	NextRuns []time.Time `json:"nextRuns"`
	Running  bool        `json:"running"`
	// RunningKind is backup or verify while Running, else "".
	RunningKind string `json:"runningKind"`
	// Step is the step running now, "" when nothing runs.
	Step           string          `json:"step"`
	LastRun        *job.Record     `json:"lastRun"`
	LastVerify     *job.Record     `json:"lastVerify"`
	VerifySchedule *ScheduleView   `json:"verifySchedule"`
	NextVerify     *time.Time      `json:"nextVerify"`
	Sources        []JobSourceView `json:"sources"`
	Retention      *RetentionView  `json:"retention"`
	Heartbeat      *HeartbeatView  `json:"heartbeat"`
	// StartError says why diskyard could not start the last run (the unit
	// is not installed, say); "" when it could.
	StartError string `json:"startError"`
	// Error says why the job's state could not be read; "" when it could.
	Error string `json:"error"`
}

// BackupView is one backup's status and, when it has one, its job.
type BackupView struct {
	backup.Status
	// Source is "config" for a backup in the config file, "page" for one
	// set on the page.
	Source string   `json:"source"`
	Job    *JobView `json:"job"`
}

// jobRunning reports whether a run of the job is under way, and which kind.
func (a *App) jobRunning(name, dir string, last, lastVerify *job.Record) (bool, string) {
	if a.Sys.Root != "" {
		a.jobs.mu.Lock()
		kind := a.jobs.fake[name]
		a.jobs.mu.Unlock()
		return kind != "", kind
	}
	if !job.Held(dir) {
		return false, ""
	}
	switch {
	case lastVerify != nil && lastVerify.State == job.StateRunning && (last == nil || last.State != job.StateRunning || lastVerify.Started.After(last.Started)):
		return true, job.KindVerify
	default:
		return true, job.KindBackup
	}
}

// jobView reads one job's state.
func (a *App) jobView(e system.BackupConfig) *JobView {
	j := e.Job
	now := a.now()
	dir := a.jobDir(e.Name)
	a.seedDevJob(e, dir, now)
	v := &JobView{Schedule: scheduleView(j.Schedule), Sources: []JobSourceView{}}
	if t := job.Next(j.Schedule, now.Local()); !t.IsZero() {
		v.NextRun = &t
	}
	v.NextRuns = sched.NextN(j.Schedule, now.Local(), 3)
	for _, s := range j.Sources {
		v.Sources = append(v.Sources, JobSourceView{Kind: s.Kind(), Label: job.Label(s), RequireContent: s.RequireContent})
	}
	if r := j.Retention; r != nil {
		mu := r.MaxUnused
		if mu == "" && r.PruneOn != "" {
			mu = "10%"
		}
		v.Retention = &RetentionView{KeepLast: r.KeepLast, KeepDaily: r.KeepDaily, KeepWeekly: r.KeepWeekly,
			KeepMonthly: r.KeepMonthly, KeepYearly: r.KeepYearly, PruneOn: r.PruneOn, MaxUnused: mu}
	}
	if h := j.Heartbeat; h != nil {
		v.Heartbeat = &HeartbeatView{Kind: h.Kind, Verify: h.VerifyEndpoint != "" || h.VerifyURLEnv != ""}
	}
	if vf := j.Verify; vf != nil {
		sv := scheduleView(vf.Schedule)
		v.VerifySchedule = &sv
		if t := job.Next(vf.Schedule, now.Local()); !t.IsZero() {
			v.NextVerify = &t
		}
	}
	var errs []string
	last, err := job.ReadRecord(dir, job.KindBackup)
	if err != nil {
		errs = append(errs, err.Error())
	}
	lastVerify, err := job.ReadRecord(dir, job.KindVerify)
	if err != nil {
		errs = append(errs, err.Error())
	}
	sched, err := job.ReadScheduler(dir)
	if err != nil {
		errs = append(errs, err.Error())
	}
	v.Running, v.RunningKind = a.jobRunning(e.Name, dir, last, lastVerify)
	held := v.Running
	v.LastRun = job.Effective(last, held && v.RunningKind == job.KindBackup)
	v.LastVerify = job.Effective(lastVerify, held && v.RunningKind == job.KindVerify)
	switch v.RunningKind {
	case job.KindBackup:
		if v.LastRun != nil {
			v.Step = v.LastRun.Step
		}
	case job.KindVerify:
		if v.LastVerify != nil {
			v.Step = v.LastVerify.Step
		}
	}
	v.StartError = a.Sys.Scrub(sched.StartError)
	v.Error = a.Sys.Scrub(strings.Join(errs, "; "))
	return v
}

// seedDevJob gives a job on the fake host a plausible history the first
// time it is looked at, so the page can be built and shown; the demo writes
// its own at every reset.
func (a *App) seedDevJob(e system.BackupConfig, dir string, now time.Time) {
	name := e.Name
	if a.Sys.Root == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(dir, "history.json")); !errors.Is(err, os.ErrNotExist) {
		return
	}
	if err := job.SeedDemo(dir, e, now, now.Add(-3*time.Hour-12*time.Minute), "5eedc0de"); err != nil {
		a.logger().Printf("dev: could not seed the history of backup job %s: %s", name, a.Sys.Scrub(err.Error()))
	}
}

// jobProblems are the failed runs of every job: a last backup run that
// failed or warned, a last verify that failed, and a run diskyard could not
// start. err is set when some job's state could not be read.
func (a *App) jobProblems() (out []backup.Problem, err error) {
	var errs []string
	f, ferr := a.backups()
	if ferr != nil {
		errs = append(errs, ferr.Error())
	}
	for _, e := range f.list {
		if e.Job == nil {
			continue
		}
		v := a.jobView(e)
		if v.Error != "" {
			errs = append(errs, v.Error)
		}
		if r := v.LastRun; r != nil {
			switch r.State {
			case job.StateFailed:
				out = append(out, backup.Problem{Key: "job:" + e.Name + ":run-failed",
					Message: fmt.Sprintf("The last run of backup job %s failed at %s: %s", e.Name, r.Step, strings.TrimSuffix(r.Error, ".")+".")})
			case job.StateWarning:
				out = append(out, backup.Problem{Key: "job:" + e.Name + ":run-failed",
					Message: fmt.Sprintf("The last run of backup job %s saved a snapshot but missed some files: %s", e.Name, r.Error)})
			}
		}
		if r := v.LastVerify; r != nil && r.State == job.StateFailed {
			out = append(out, backup.Problem{Key: "job:" + e.Name + ":verify-failed",
				Message: fmt.Sprintf("The last verify of backup job %s failed at %s: %s", e.Name, r.Step, strings.TrimSuffix(r.Error, ".")+".")})
		}
		if v.StartError != "" {
			out = append(out, backup.Problem{Key: "job:" + e.Name + ":start-failed",
				Message: fmt.Sprintf("diskyard could not start backup job %s: %s", e.Name, v.StartError)})
		}
	}
	if len(errs) > 0 {
		return out, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

// JobStart is what starting a run returns.
type JobStart struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Unit is the systemd unit started; "" on the fake host.
	Unit string `json:"unit"`
}

// RunJob starts a backup run (verify false) or a verify run of the named
// job now, through its systemd unit, as the scheduler does. It returns at
// once; the run's progress shows in GET /api/backups. Audited as
// backup.run or backup.verify. On the fake host nothing is started: the run
// is pretended, running for a few seconds and then ok.
func (a *App) RunJob(ctx context.Context, name string, verify bool) (JobStart, error) {
	kind, action := job.KindBackup, "backup.run"
	if verify {
		kind, action = job.KindVerify, "backup.verify"
	}
	res, err := a.runJob(ctx, name, kind)
	if lerr := a.record(ctx, action, name, outcome(err), nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return res, err
}

func (a *App) runJob(ctx context.Context, name, kind string) (JobStart, error) {
	e, err := a.jobEntry(name)
	if err != nil {
		return JobStart{}, err
	}
	if kind == job.KindVerify && e.Job.Verify == nil {
		if f, _ := a.backups(); f.source(e.Name) == SourcePage {
			return JobStart{}, invalid("Backup %s has no scheduled test, so there is nothing to test. Turn one on in its job on the Backups page first.", e.Name)
		}
		return JobStart{}, invalid("Backup %s has no verify block, so there is nothing to verify. Add one to its job in the config.", e.Name)
	}
	dir := a.jobDir(e.Name)
	last, _ := job.ReadRecord(dir, job.KindBackup)
	lastVerify, _ := job.ReadRecord(dir, job.KindVerify)
	if running, rk := a.jobRunning(e.Name, dir, last, lastVerify); running {
		return JobStart{}, &Error{Code: CodeRunning, Msg: fmt.Sprintf("Backup %s is running a %s now; wait for it to finish.", e.Name, rk)}
	}
	if a.Sys.Root != "" {
		a.fakeRun(e, dir, kind)
		return JobStart{Name: e.Name, Kind: kind}, nil
	}
	if err := a.startJobUnit(ctx, e.Name, dir, kind, job.TriggerManual); err != nil {
		var se *unitStartError
		if errors.As(err, &se) {
			return JobStart{}, &Error{Code: CodeStartFailed, Msg: se.msg}
		}
		return JobStart{}, &Error{Code: CodeInternal, Msg: err.Error()}
	}
	return JobStart{Name: e.Name, Kind: kind, Unit: Unit(e.Name, kind)}, nil
}

// unitStart is one start of a task's systemd unit. Backup jobs and pool
// maintenance share it: the request file that tells the run why it
// started, systemctl start --no-block, the start-failure wording, the
// scheduler's record of the start and the event.
type unitStart struct {
	// what names the task in an error ("backup offsite").
	what string
	dir  string
	// kind names the request file (request-<kind>.json).
	kind string
	unit string
	req  sched.Request
	// record saves the start, or why it failed, in the task's
	// scheduler.json.
	record func(now time.Time, startErr error) error
	event  string
	data   any
}

// startUnit leaves the run its request and starts its unit without waiting
// for it, recording the start (or why it failed).
func (a *App) startUnit(ctx context.Context, u unitStart) error {
	now := a.now()
	u.req.At = now.UTC()
	if err := sched.WriteRequest(u.dir, u.kind, u.req); err != nil {
		return fmt.Errorf("could not prepare the run of %s: %s", u.what, a.Sys.Scrub(err.Error()))
	}
	startErr := a.systemctlStart(ctx, u.unit)
	if werr := u.record(now, startErr); werr != nil {
		a.logger().Printf("%s: could not save scheduler.json: %s", u.what, a.Sys.Scrub(werr.Error()))
	}
	a.Publish(u.event, u.data)
	return startErr
}

// startJobUnit starts a backup job's unit.
func (a *App) startJobUnit(ctx context.Context, name, dir, kind, trigger string) error {
	return a.startUnit(ctx, unitStart{what: "backup " + name, dir: dir, kind: kind, unit: Unit(name, kind),
		req: sched.Request{Trigger: trigger}, event: EventBackups, data: map[string]string{"name": name},
		record: func(now time.Time, startErr error) error {
			s, rerr := job.ReadScheduler(dir)
			if rerr != nil {
				s = job.SchedulerState{}
			}
			if s.Since.IsZero() {
				s.Since = now.UTC()
			}
			if kind == job.KindVerify {
				s.LastVerify = now.UTC()
			} else {
				s.LastBackup = now.UTC()
			}
			s.StartError = ""
			if startErr != nil {
				s.StartError = startErr.Error()
			}
			return job.WriteScheduler(dir, s)
		}})
}

// systemctlStart asks systemd to start unit without waiting for it. A
// refusal is a *unitStartError worded by startFailure.
func (a *App) systemctlStart(ctx context.Context, unit string) error {
	res, err := a.Sys.Runner.Run(context.WithoutCancel(ctx), "systemctl", []string{"start", "--no-block", unit}, "")
	switch {
	case err != nil:
		return fmt.Errorf("systemctl start %s failed: %v", unit, err)
	case res.Code != 0:
		return &unitStartError{msg: startFailure(unit, res), notInstalled: unitMissing(unit, res)}
	}
	return nil
}

// unitMissing reports whether systemctl refused to start unit because it is
// not installed. systemctl exits 5 when the unit is not loaded, and says
// "Unit X not found." in every version diskyard supports.
func unitMissing(unit string, res system.Result) bool {
	msg := strings.Join(strings.Fields(res.Stderr), " ")
	return res.Code == 5 || (strings.Contains(msg, unit) && strings.Contains(msg, "not found"))
}

// startFailure words a refused systemctl start. A unit that is not
// installed says how to install it (a template's file for an instance);
// any other refusal keeps systemctl's own words.
func startFailure(unit string, res system.Result) string {
	msg := strings.Join(strings.Fields(res.Stderr), " ")
	template := unit
	if at, dot := strings.Index(unit, "@"), strings.LastIndex(unit, "."); at >= 0 && dot > at {
		template = unit[:at+1] + unit[dot:]
	}
	if unitMissing(unit, res) {
		if template == unit {
			return fmt.Sprintf("The unit %s is not installed. Copy packaging/%s to /etc/systemd/system/ and run \"systemctl daemon-reload\".", unit, unit)
		}
		return fmt.Sprintf("The unit %s is not installed, so diskyard cannot start %s. Copy packaging/%s to /etc/systemd/system/ and run \"systemctl daemon-reload\".", template, unit, template)
	}
	if msg == "" {
		msg = fmt.Sprintf("exit status %d", res.Code)
	}
	if len(msg) > 300 {
		msg = msg[:300] + "..."
	}
	return fmt.Sprintf("systemd would not start %s: %s", unit, msg)
}

// fakeRun pretends a run on the fake host: running through a few steps,
// then ok, with the history updated as a real run would.
func (a *App) fakeRun(e system.BackupConfig, dir, kind string) {
	name := e.Name
	a.jobs.mu.Lock()
	if a.jobs.fake == nil {
		a.jobs.fake = map[string]string{}
	}
	a.jobs.fake[name] = kind
	stepTime := a.jobs.fakeSteps
	a.jobs.mu.Unlock()
	if stepTime <= 0 {
		stepTime = 2 * time.Second
	}
	steps := []string{"unlock", "backup", "forget"}
	if kind == job.KindVerify {
		steps = []string{"unlock", "check", "sample"}
	}
	start := a.now()
	rec := job.Record{Kind: kind, Trigger: job.TriggerManual, Started: start.UTC(), State: job.StateRunning, Step: steps[0]}
	save := func() {
		if err := job.WriteRecord(dir, rec); err != nil {
			a.logger().Printf("dev: could not write the pretended run of %s: %s", name, a.Sys.Scrub(err.Error()))
		}
		a.Publish(EventBackups, map[string]string{"name": name})
	}
	save()
	go func() {
		defer func() {
			a.jobs.mu.Lock()
			delete(a.jobs.fake, name)
			a.jobs.mu.Unlock()
			// Only now does the job read as not running.
			a.Publish(EventBackups, map[string]string{"name": name})
		}()
		for _, s := range steps[1:] {
			time.Sleep(stepTime)
			rec.Step = s
			save()
		}
		time.Sleep(stepTime)
		end := a.now()
		fin := end.UTC()
		rec.Finished, rec.State, rec.Step = &fin, job.StateOK, ""
		rec.DurationSeconds = int64(end.Sub(start) / time.Second)
		if kind == job.KindVerify {
			rec.SampledFile = "/mnt/media/photos/2024/IMG_0412.jpg"
		} else {
			rec.SnapshotID = fmt.Sprintf("%08x", uint32(start.Unix()))
			rec.Summary = &job.Summary{FilesNew: 14, FilesChanged: 3, FilesUnmodified: 418470, DirsChanged: 6,
				DataAdded: 48211968, DataAddedPacked: 41003008, TotalFilesProcessed: 418487, TotalBytesProcessed: 1855800000000}
		}
		save()
		logPath := filepath.Join(dir, job.LogFile(kind))
		if _, err := os.Stat(logPath); err == nil {
			_ = os.Rename(logPath, logPath+".1") // a pretended log; losing the old one is harmless
		}
		if err := fileutil.WriteAtomic(logPath, []byte(job.DemoLog(e, rec)), 0o600); err != nil {
			a.logger().Printf("dev: could not write the log of the pretended run of %s: %s", name, a.Sys.Scrub(err.Error()))
		}
		if err := job.AppendHistory(dir, rec); err != nil {
			a.logger().Printf("dev: could not write the history of %s: %s", name, a.Sys.Scrub(err.Error()))
		}
		a.RecheckBackup(name)
	}()
}

// JobLogView is the end of a job's latest log.
type JobLogView struct {
	Name  string `json:"name"`
	Which string `json:"which"`
	// Text is the last 64 KiB at most, starting at a line; secrets were
	// replaced with [redacted] as it was written.
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

// JobLog returns the end of the latest run or verify log.
func (a *App) JobLog(name, which string) (JobLogView, error) {
	if which == "" {
		which = "run"
	}
	kind := job.KindBackup
	switch which {
	case "run":
	case "verify":
		kind = job.KindVerify
	default:
		return JobLogView{}, invalid("which must be run or verify.")
	}
	e, err := a.jobEntry(name)
	if err != nil {
		return JobLogView{}, err
	}
	text, trunc, err := job.ReadLogTail(filepath.Join(a.jobDir(e.Name), job.LogFile(kind)), jobLogTail)
	if err != nil {
		return JobLogView{}, &Error{Code: CodeInternal, Msg: "The log could not be read: " + a.Sys.Scrub(err.Error())}
	}
	return JobLogView{Name: e.Name, Which: which, Text: a.Sys.Scrub(text), Truncated: trunc}, nil
}

// JobHistory returns the job's last 30 finished runs, newest first.
func (a *App) JobHistory(name string) ([]job.Record, error) {
	e, err := a.jobEntry(name)
	if err != nil {
		return nil, err
	}
	dir := a.jobDir(e.Name)
	a.seedDevJob(e, dir, a.now())
	h, err := job.ReadHistory(dir)
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return h, nil
}

// RunJobs is the scheduler: every 30 seconds it starts each job's backup or
// verify run that is due, through its unit, and asks for a backup status
// recheck when a run has finished. Only "diskyard serve" calls it, and on
// the fake host it does nothing. A time missed while diskyard was down is
// run once when it starts again. It runs with no job too, since a job set
// on the page is picked up at the next look, without a restart.
func (a *App) RunJobs(ctx context.Context) {
	if a.Sys.Root != "" {
		return
	}
	a.jobs.mu.Lock()
	if a.jobs.running {
		a.jobs.mu.Unlock()
		return
	}
	a.jobs.running = true
	tick := a.jobs.tick
	a.jobs.mu.Unlock()
	if tick <= 0 {
		tick = jobTick
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		a.scheduleJobs(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// scheduleJobs is one look at every job.
func (a *App) scheduleJobs(ctx context.Context) {
	now := a.now()
	log := a.logger()
	f, ferr := a.backups()
	a.jobs.mu.Lock()
	msg := ""
	if ferr != nil {
		msg = a.Sys.Scrub(ferr.Error())
	}
	repeat := msg == a.jobs.settingsErr
	a.jobs.settingsErr = msg
	a.jobs.mu.Unlock()
	if msg != "" && !repeat {
		// Said once, not every 30 seconds; the config's jobs still run.
		log.Printf("backup jobs: %s; only the jobs in the config file are scheduled until it is fixed", msg)
	}
	for _, e := range f.list {
		if e.Job == nil || ctx.Err() != nil {
			continue
		}
		dir := a.jobDir(e.Name)
		s, err := job.ReadScheduler(dir)
		if err != nil {
			log.Printf("backup job %s: %s; move it aside to start the schedule again", e.Name, a.Sys.Scrub(err.Error()))
			continue
		}
		if s.Since.IsZero() {
			s.Since = now.UTC()
			if err := job.WriteScheduler(dir, s); err != nil {
				log.Printf("backup job %s: could not save scheduler.json: %s", e.Name, a.Sys.Scrub(err.Error()))
				continue
			}
		}
		last, err1 := job.ReadRecord(dir, job.KindBackup)
		lastVerify, err2 := job.ReadRecord(dir, job.KindVerify)
		if err := errors.Join(err1, err2); err != nil {
			log.Printf("backup job %s: %s", e.Name, a.Sys.Scrub(err.Error()))
			continue
		}
		a.noticeFinished(e.Name, last, lastVerify)
		held := job.Held(dir)
		a.noticeRunChange(e.Name, held, last, lastVerify)
		if held {
			continue // a run is under way; the other kind waits for it
		}
		lastStart := s.LastBackup
		if last != nil && last.Started.After(lastStart) {
			lastStart = last.Started
		}
		if due, trig := job.Due(e.Job.Schedule, lastStart, s.Since, now.Local()); due {
			a.startScheduled(ctx, e.Name, dir, job.KindBackup, trig)
			continue
		}
		if v := e.Job.Verify; v != nil {
			lastV := s.LastVerify
			if lastVerify != nil && lastVerify.Started.After(lastV) {
				lastV = lastVerify.Started
			}
			if due, trig := job.Due(v.Schedule, lastV, s.Since, now.Local()); due {
				a.startScheduled(ctx, e.Name, dir, job.KindVerify, trig)
			}
		}
	}
}

func (a *App) startScheduled(ctx context.Context, name, dir, kind, trigger string) {
	if err := a.startJobUnit(ctx, name, dir, kind, trigger); err != nil {
		a.logger().Printf("backup job %s: %s", name, err)
		return
	}
	a.logger().Printf("backup job %s: started %s (%s)", name, Unit(name, kind), trigger)
}

// noticeRunChange publishes a backups event when a job's runs look
// different from the scheduler's last look: a run started (its lock is
// held), moved to another step, or finished. The runs happen in another
// process, so this look every 30 seconds is where diskyard learns of them.
// The first look after start only remembers.
func (a *App) noticeRunChange(name string, held bool, records ...*job.Record) {
	sig := fmt.Sprint(held)
	for _, r := range records {
		if r == nil {
			sig += "|-"
			continue
		}
		sig += fmt.Sprintf("|%s %s %s %s %v", r.Kind, r.State, r.Step, r.Started.UTC().Format(time.RFC3339Nano), r.Finished != nil)
	}
	a.jobs.mu.Lock()
	if a.jobs.seen == nil {
		a.jobs.seen = map[string]string{}
	}
	prev, ok := a.jobs.seen[name]
	a.jobs.seen[name] = sig
	a.jobs.mu.Unlock()
	if ok && prev != sig {
		a.Publish(EventBackups, map[string]string{"name": name})
	}
}

// noticeFinished asks the backup status check to look again at this backup
// when a run or verify of it has finished since the scheduler last looked:
// its record went from running to finished, or a newer finished record
// appeared (the first run ever included). The first look after diskyard
// starts only remembers what it sees: the check that starts with the
// daemon covers anything that finished while it was down.
func (a *App) noticeFinished(name string, records ...*job.Record) {
	changed := false
	a.jobs.mu.Lock()
	if a.jobs.finished == nil {
		a.jobs.finished = map[string]time.Time{}
	}
	for _, r := range records {
		if r == nil {
			continue
		}
		var fin time.Time
		if r.Finished != nil {
			fin = *r.Finished
		}
		k := name + "\x00" + r.Kind
		prev, seen := a.jobs.finished[k]
		a.jobs.finished[k] = fin
		if !fin.IsZero() && !fin.Equal(prev) && (seen || a.jobs.looked[name]) {
			changed = true
		}
	}
	if a.jobs.looked == nil {
		a.jobs.looked = map[string]bool{}
	}
	a.jobs.looked[name] = true
	a.jobs.mu.Unlock()
	if changed {
		a.RecheckBackup(name)
	}
}
