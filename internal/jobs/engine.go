package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"diskyard/internal/cronspec"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/robfig/cron/v3"
)

// Driver executes one kind of job (backup, mirror, replication, scrub, snapshot, recycle prune).
// Replaces v1's 8 separate job/scheduler/lockfile subsystems with one unified interface.
type Driver interface {
	Kind() string
	Validate(spec json.RawMessage) error
	Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (summary string, err error)
}

// Engine schedules, runs, tracks, and cancels all background jobs in diskyard v2.
type Engine struct {
	store   *store.Store
	host    driver.Host // nil in a process that only edits jobs
	drivers map[string]Driver
	onEvent func(topic string)
	meter   *repoMeter

	mu       sync.Mutex
	cron     *cron.Cron
	running  map[string]context.CancelCauseFunc // jobID -> cancel
	live     map[string]*liveLog                // runID -> output so far
	runs     sync.WaitGroup                     // runs in progress
	started  bool
	stopping bool
	// loaded identifies the job list the schedule was built from, so a
	// change made by another process (the CLI, a config restore) is picked up.
	loaded string
	// built is when the schedule was built, and builtWall what the wall
	// clock said then (see clockJumped).
	built, builtWall time.Time
	stopWatch        chan struct{}
}

// RunsKeptPerJob bounds each job's run history: a job run every hour keeps
// four days of it, a nightly backup more than three months, and neither
// pushes the other's history out.
const RunsKeptPerJob = 100

// ErrJobRunning is returned for a change that cannot be made while a run of
// the job is in progress.
var ErrJobRunning = errors.New("the job is already running; wait for the run to finish or cancel it first")

func NewEngine(st *store.Store, host driver.Host, onEvent func(topic string)) *Engine {
	e := &Engine{
		store:   st,
		host:    host,
		drivers: make(map[string]Driver),
		onEvent: onEvent,
		running: make(map[string]context.CancelCauseFunc),
		live:    make(map[string]*liveLog),
	}
	e.meter = newRepoMeter(st, host)
	e.Register(&recyclePruneDriver{store: st, host: host})
	locks := &storageLocks{}
	e.Register(&scrubDriver{host: host, locks: locks})
	e.Register(&snapraidSyncDriver{host: host, locks: locks})
	e.Register(&snapshotDriver{store: st, host: host})
	e.Register(&backupDriver{store: st, host: host, meter: e.meter})
	e.Register(&cloudMirrorDriver{store: st, host: host})
	e.Register(&replicationDriver{store: st, host: host})
	e.Register(&backupWatchDriver{store: st, host: host})
	e.Register(&backupVerifyDriver{store: st, host: host})
	e.Register(NewPullSSHDriver(st, host))
	e.Register(&placementMoveDriver{store: st, host: host})
	return e
}

func (e *Engine) Register(d Driver) {
	e.drivers[d.Kind()] = d
}

// Start loads enabled scheduled jobs from SQLite into robfig/cron, closes
// the runs a previous process left unfinished as interrupted, and runs once
// each job whose scheduled time passed while Diskyard was not running.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return nil
	}
	if err := e.reloadLocked(ctx); err != nil {
		e.mu.Unlock()
		return err
	}
	e.started = true
	e.stopping = false
	stop := make(chan struct{})
	e.stopWatch = stop
	e.mu.Unlock()
	e.closeAbandoned(ctx, "")
	e.catchUp(ctx)
	go e.watchStore(stop)
	return nil
}

// watchStore reloads the schedule when the jobs table changed behind the
// engine's back, so a job paused or edited from the CLI takes effect
// without restarting the web server, and when the clock jumped. It also
// closes runs whose process went away (a command line that was killed) and
// runs a scheduled time that was missed (the machine was asleep).
func (e *Engine) watchStore(stop <-chan struct{}) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			e.checkStore(context.Background())
		}
	}
}

func (e *Engine) checkStore(ctx context.Context) {
	if fp, err := e.store.JobsFingerprint(ctx); err == nil {
		e.mu.Lock()
		if e.started && (fp != e.loaded || clockJumped(e.built, e.builtWall, time.Now())) {
			_ = e.reloadLocked(ctx)
		}
		e.mu.Unlock()
	}
	e.closeAbandoned(ctx, "")
	e.catchUp(ctx)
}

// clockJumped reports whether the wall clock moved by more or less than the
// time that passed since built: the machine was asleep, or its clock was
// set. The scheduler's timers count only the time awake, so they would start
// each job late, and once more after catchUp already ran it.
func clockJumped(built, builtWall, now time.Time) bool {
	moved := now.Round(0).Sub(builtWall)
	return (moved - now.Sub(built)).Abs() > time.Second
}

// Stop stops the schedule and every run in progress, and returns once the
// runs are recorded as interrupted (or after stopWait), so the store can be
// closed after it.
func (e *Engine) Stop() {
	e.mu.Lock()
	c := e.cron
	cancels := make([]context.CancelCauseFunc, 0, len(e.running))
	for _, fn := range e.running {
		cancels = append(cancels, fn)
	}
	e.started = false
	e.stopping = true
	if e.stopWatch != nil {
		close(e.stopWatch)
		e.stopWatch = nil
	}
	e.mu.Unlock()
	if c != nil {
		<-c.Stop().Done()
	}
	for _, fn := range cancels {
		fn(errShutdown)
	}
	e.meter.stop()
	done := make(chan struct{})
	go func() {
		e.runs.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(stopWait):
		e.interruptStuck()
	}
}

func (e *Engine) Reload(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.started {
		return nil
	}
	return e.reloadLocked(ctx)
}

func (e *Engine) reloadLocked(ctx context.Context) error {
	// Build the replacement before touching the running scheduler. A failed
	// read or invalid schedule must leave every existing trigger intact.
	next := cron.New()
	fp, err := e.store.JobsFingerprint(ctx)
	if err != nil {
		return err
	}
	list, err := e.store.ListJobs(ctx)
	if err != nil {
		return err
	}
	for _, j := range list {
		if !j.Enabled || j.Schedule == "" {
			continue
		}
		jobID, schedule := j.ID, j.Schedule
		sched, err := cronspec.Parse(schedule)
		if err != nil {
			return fmt.Errorf("job %q: %w", j.Name, err)
		}
		next.Schedule(sched, cron.FuncJob(func() {
			_, _ = e.trigger(context.Background(), jobID, "schedule", schedule, "")
		}))
	}
	if e.cron != nil {
		e.cron.Stop()
	}
	e.cron = next
	e.loaded = fp
	e.built = time.Now()
	e.builtWall = e.built.Round(0)
	next.Start()
	return nil
}

// WhileIdle runs fn, which changes how a job runs (its spec or secret),
// only when no run of the job is in progress, and keeps a run from
// starting until fn returns. A run reads its job when it starts, so it
// always sees either the old job or the new one, never a mix.
func (e *Engine) WhileIdle(jobID string, fn func() error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, busy := e.running[jobID]; busy {
		return ErrJobRunning
	}
	// A run in another process (the command line) holds the job too.
	list, err := e.store.RunningJobRuns(context.Background(), jobID)
	if err != nil {
		return fmt.Errorf("check running jobs: %w", err)
	}
	now := time.Now()
	for _, r := range list {
		if !abandoned(r, now) {
			return ErrJobRunning
		}
	}
	return fn()
}

// IsRunning reports whether a run of the job is in progress.
func (e *Engine) IsRunning(jobID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, busy := e.running[jobID]
	return busy
}

// LiveLog returns the output so far of a run in progress.
func (e *Engine) LiveLog(runID string) (string, bool) {
	e.mu.Lock()
	l, ok := e.live[runID]
	e.mu.Unlock()
	if !ok {
		return "", false
	}
	return l.String(), true
}

// NextRuns returns the next n times a cron schedule fires after from, in
// from's location. An empty schedule never fires.
func NextRuns(schedule string, from time.Time, n int) ([]time.Time, error) {
	if strings.TrimSpace(schedule) == "" {
		return nil, nil
	}
	sched, err := cronspec.Parse(schedule)
	if err != nil {
		return nil, err
	}
	out := make([]time.Time, 0, n)
	t := from
	for i := 0; i < n; i++ {
		t = sched.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out, nil
}

// ValidateJob checks that the driver exists, spec is valid, and cron syntax parses.
func (e *Engine) ValidateJob(j domain.Job) error {
	d, ok := e.drivers[j.Kind]
	if !ok {
		return fmt.Errorf("unknown job kind %q", j.Kind)
	}
	if j.Schedule != "" {
		if _, err := cronspec.Parse(j.Schedule); err != nil {
			return fmt.Errorf("invalid cron schedule %q: %w", j.Schedule, err)
		}
	}
	if err := validateReport(j.Spec); err != nil {
		return err
	}
	return d.Validate(j.Spec)
}

// Trigger launches a job asynchronously, returning the created JobRun immediately.
func (e *Engine) Trigger(ctx context.Context, jobID, trigger string) (domain.JobRun, error) {
	return e.trigger(ctx, jobID, trigger, "", "")
}

func (e *Engine) trigger(ctx context.Context, jobID, trigger, schedule, note string) (domain.JobRun, error) {
	return e.start(ctx, jobID, trigger, note, func(j domain.Job) (string, runFunc, error) {
		if (trigger == "schedule" || trigger == "catch-up") && !j.Enabled {
			// Paused after the schedule was built (by another process).
			return "", nil, errors.New("job is paused")
		}
		// The CLI may have changed the schedule before the next reload, or
		// another run may have finished since catchUp listed the jobs.
		if schedule != "" && j.Schedule != schedule {
			return "", nil, errors.New("job schedule changed")
		}
		if trigger == "catch-up" {
			if _, due := missedRun(j, time.Now()); !due {
				return "", nil, errors.New("no missed run to catch up")
			}
		}
		d, ok := e.drivers[j.Kind]
		if !ok {
			return "", nil, fmt.Errorf("no driver registered for kind %q", j.Kind)
		}
		return j.Kind, func(ctx context.Context, logOut io.Writer) (string, error) {
			return d.Run(ctx, j.ID, j.Spec, logOut)
		}, nil
	})
}

// Cancel stops a currently running job.
func (e *Engine) Cancel(jobID string) bool {
	e.mu.Lock()
	cancel, ok := e.running[jobID]
	e.mu.Unlock()
	if ok {
		cancel(context.Canceled)
	}
	return ok
}

func (e *Engine) notify(topic string) {
	if e.onEvent != nil {
		e.onEvent(topic)
	}
}

// --- Built-in Phase 1 Drivers ---

type recyclePruneSpec struct {
	ShareName     string `json:"shareName"`
	OlderThanDays int    `json:"olderThanDays"`
}

type recyclePruneDriver struct {
	store *store.Store
	host  driver.Host
}

func (d *recyclePruneDriver) Kind() string { return "recycle.prune" }

func (d *recyclePruneDriver) Validate(spec json.RawMessage) error {
	var s recyclePruneSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	if s.ShareName == "" || s.OlderThanDays <= 0 {
		return errors.New("recycle.prune requires shareName and olderThanDays > 0")
	}
	return nil
}

func (d *recyclePruneDriver) Run(ctx context.Context, _ string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s recyclePruneSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	cfg, err := d.store.GetConfig(ctx)
	if err != nil {
		return "", err
	}
	sh, err := d.store.GetShare(ctx, s.ShareName)
	if err != nil {
		return "", fmt.Errorf("share %q: %w", s.ShareName, err)
	}
	// .recycle is Samba's recycle bin only where Diskyard turned one on. On any
	// other share a folder of that name is the user's own data.
	if !sh.SMB.Enabled || !sh.SMB.RecycleBin {
		return "", fmt.Errorf("share %q has no recycle bin; not deleting anything from %s/.recycle", sh.Name, sh.Path)
	}
	n, err := d.host.PruneRecycleBin(ctx, cfg.ShareRoots, sh.Path, s.OlderThanDays)
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(logOut, "Pruned %d expired file(s) from %s/.recycle (older than %d days)\n", n, sh.Path, s.OlderThanDays)
	return fmt.Sprintf("Removed %d expired files", n), nil
}

type scrubSpec struct {
	Kind       string `json:"kind"` // zfs | btrfs
	Pool       string `json:"pool"`
	Mountpoint string `json:"mountpoint,omitempty"`
}

type scrubDriver struct {
	host  driver.Host
	locks *storageLocks
}

func (d *scrubDriver) Kind() string { return "maint.scrub" }

func (d *scrubDriver) Validate(spec json.RawMessage) error {
	var s scrubSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	if (s.Kind != "zfs" && s.Kind != "btrfs" && s.Kind != "mdadm" && s.Kind != "snapraid") || !domain.PoolNameRe.MatchString(s.Pool) {
		return errors.New("maint.scrub requires kind (zfs|btrfs|mdadm|snapraid) and valid pool name")
	}
	return nil
}

func (d *scrubDriver) Run(ctx context.Context, _ string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s scrubSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	release, err := d.locks.take(ctx, storageKey(s.Kind, s.Pool), "scrub", logOut)
	if err != nil {
		return "", err
	}
	defer release()
	var res *resultLines
	if err := whenFree(ctx, logOut, func(logOut io.Writer) error {
		plan, err := d.host.PlanStorageOp(ctx, domain.StorageOpRequest{
			Action:     "scrub_pool",
			Kind:       s.Kind,
			Pool:       s.Pool,
			Mountpoint: s.Mountpoint,
		})
		if err != nil {
			return err
		}
		res = &resultLines{w: logOut}
		return d.host.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{
			PlanID:        plan.PlanID,
			ConfirmPhrase: plan.ConfirmPhrase,
		}, res)
	}); err != nil {
		return "", err
	}
	if res.last == "" {
		return fmt.Sprintf("Scrubbed %s pool %s", s.Kind, s.Pool), nil
	}
	return fmt.Sprintf("Scrubbed %s pool %s: %s", s.Kind, s.Pool, res.last), nil
}

// resultLines passes a storage run's log through and keeps its last
// "Result: " line, which says what a scrub or check found, and its last
// "Report: " line, what a step reports as data.
type resultLines struct {
	w      io.Writer
	buf    []byte
	last   string
	report string
}

func (r *resultLines) Write(p []byte) (int, error) {
	r.buf = append(r.buf, p...)
	for {
		i := bytes.IndexByte(r.buf, '\n')
		if i < 0 {
			break
		}
		if v, ok := strings.CutPrefix(string(r.buf[:i]), "Result: "); ok {
			r.last = v
		}
		if v, ok := strings.CutPrefix(string(r.buf[:i]), "Report: "); ok {
			r.report = v
		}
		r.buf = r.buf[i+1:]
	}
	if r.w == nil {
		return len(p), nil
	}
	return r.w.Write(p)
}

type snapraidSyncDriver struct {
	host  driver.Host
	locks *storageLocks
}

func (d *snapraidSyncDriver) Kind() string { return "maint.snapraid.sync" }

func (d *snapraidSyncDriver) Validate(_ json.RawMessage) error { return nil }

func (d *snapraidSyncDriver) Run(ctx context.Context, _ string, _ json.RawMessage, logOut io.Writer) (string, error) {
	release, err := d.locks.take(ctx, storageKey("snapraid", ""), "parity sync", logOut)
	if err != nil {
		return "", err
	}
	defer release()
	if err := whenFree(ctx, logOut, func(logOut io.Writer) error {
		plan, err := d.host.PlanStorageOp(ctx, domain.StorageOpRequest{
			Action: "sync_array", Kind: "snapraid", Pool: "snapraid",
		})
		if err != nil {
			return err
		}
		return d.host.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{
			PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase,
		}, logOut)
	}); err != nil {
		return "", err
	}
	return "SnapRAID parity sync completed", nil
}
