package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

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
	drivers map[string]Driver
	onEvent func(topic string)

	mu      sync.Mutex
	cron    *cron.Cron
	running map[string]context.CancelFunc // jobID -> cancel
	live    map[string]*liveLog           // runID -> output so far
	started bool
	// loaded identifies the job list the schedule was built from, so a
	// change made by another process (the CLI, a config restore) is picked up.
	loaded    string
	stopWatch chan struct{}
}

// RunsKeptPerJob bounds each job's run history: a job run every hour keeps
// four days of it, a nightly backup more than three months, and neither
// pushes the other's history out.
const RunsKeptPerJob = 100

// ErrJobRunning is returned for a change that cannot be made while a run of
// the job is in progress.
var ErrJobRunning = errors.New("the job is running; wait for the run to finish or cancel it first")

// liveLog is a run's output while it runs, readable from other goroutines.
type liveLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *liveLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *liveLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func NewEngine(st *store.Store, host driver.Host, onEvent func(topic string)) *Engine {
	e := &Engine{
		store:   st,
		drivers: make(map[string]Driver),
		onEvent: onEvent,
		running: make(map[string]context.CancelFunc),
		live:    make(map[string]*liveLog),
	}
	e.Register(&recyclePruneDriver{store: st, host: host})
	e.Register(&scrubDriver{host: host})
	e.Register(&snapraidSyncDriver{host: host})
	e.Register(&snapshotDriver{store: st, host: host})
	e.Register(&resticBackupDriver{store: st, host: host})
	e.Register(&cloudMirrorDriver{store: st, host: host})
	e.Register(&replicationDriver{store: st, host: host})
	e.Register(&backupWatchDriver{store: st, host: host})
	e.Register(&backupVerifyDriver{store: st, host: host})
	e.Register(NewPullSSHDriver(st, host))
	return e
}

func (e *Engine) Register(d Driver) {
	e.drivers[d.Kind()] = d
}

// Start loads enabled scheduled jobs from SQLite into robfig/cron.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started {
		return nil
	}
	if err := e.reloadLocked(ctx); err != nil {
		return err
	}
	e.started = true
	e.stopWatch = make(chan struct{})
	go e.watchStore(e.stopWatch)
	return nil
}

// watchStore reloads the schedule when the jobs table changed behind the
// engine's back, so a job paused or edited from the CLI takes effect
// without restarting the web server.
func (e *Engine) watchStore(stop <-chan struct{}) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			fp, err := e.store.JobsFingerprint(context.Background())
			if err != nil {
				continue
			}
			e.mu.Lock()
			if e.started && fp != e.loaded {
				_ = e.reloadLocked(context.Background())
			}
			e.mu.Unlock()
		}
	}
}

func (e *Engine) Stop() {
	e.mu.Lock()
	c := e.cron
	cancels := make([]context.CancelFunc, 0, len(e.running))
	for _, fn := range e.running {
		cancels = append(cancels, fn)
	}
	e.started = false
	if e.stopWatch != nil {
		close(e.stopWatch)
		e.stopWatch = nil
	}
	e.mu.Unlock()
	if c != nil {
		<-c.Stop().Done()
	}
	for _, fn := range cancels {
		fn()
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
		jobID := j.ID
		if _, err := next.AddFunc(j.Schedule, func() {
			_, _ = e.Trigger(context.Background(), jobID, "schedule")
		}); err != nil {
			return fmt.Errorf("job %q: %w", j.Name, err)
		}
	}
	if e.cron != nil {
		e.cron.Stop()
	}
	e.cron = next
	e.loaded = fp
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
	sched, err := cron.ParseStandard(schedule)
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

// A paused schedule can still run manually. A lossy V1 conversion must
// first be reviewed and saved with a replacement spec.
func checkMigrationReview(j domain.Job) error {
	if reason := specField(j.Spec, "migrationReview"); reason != "" {
		return invalidf("%s Review the job and remove migrationReview from its spec before running it.", reason)
	}
	return nil
}

// ValidateJob checks that the driver exists, spec is valid, and cron syntax parses.
func (e *Engine) ValidateJob(j domain.Job) error {
	d, ok := e.drivers[j.Kind]
	if !ok {
		return fmt.Errorf("unknown job kind %q", j.Kind)
	}
	if j.Schedule != "" {
		if _, err := cron.ParseStandard(j.Schedule); err != nil {
			return fmt.Errorf("invalid cron schedule %q: %w", j.Schedule, err)
		}
	}
	if j.Enabled {
		if err := checkMigrationReview(j); err != nil {
			return err
		}
	}
	return d.Validate(j.Spec)
}

// Trigger launches a job asynchronously, returning the created JobRun immediately.
func (e *Engine) Trigger(ctx context.Context, jobID, trigger string) (domain.JobRun, error) {
	// Claim the job before reading it, so an edit (WhileIdle) either
	// finishes first or waits for this run.
	e.mu.Lock()
	if _, busy := e.running[jobID]; busy {
		e.mu.Unlock()
		return domain.JobRun{}, errors.New("job is already running")
	}
	runCtx, cancel := context.WithCancel(context.Background())
	e.running[jobID] = cancel
	e.mu.Unlock()
	release := func() {
		cancel()
		e.mu.Lock()
		delete(e.running, jobID)
		e.mu.Unlock()
	}

	j, err := e.store.GetJob(ctx, jobID)
	if err != nil {
		release()
		return domain.JobRun{}, err
	}
	if err := checkMigrationReview(j); err != nil {
		release()
		return domain.JobRun{}, err
	}
	if trigger == "schedule" && !j.Enabled {
		// Paused after the schedule was built (by another process).
		release()
		return domain.JobRun{}, errors.New("job is paused")
	}
	d, ok := e.drivers[j.Kind]
	if !ok {
		release()
		return domain.JobRun{}, fmt.Errorf("no driver registered for kind %q", j.Kind)
	}

	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	started := time.Now().UTC()
	run := domain.JobRun{
		ID:        hex.EncodeToString(idBytes),
		JobID:     j.ID,
		JobName:   j.Name,
		Kind:      j.Kind,
		Trigger:   trigger,
		Status:    "running",
		StartedAt: started.Format(time.RFC3339Nano),
	}
	if err := e.store.InsertJobRun(ctx, run); err != nil {
		release()
		return domain.JobRun{}, err
	}
	logBuf := &liveLog{}
	e.mu.Lock()
	e.live[run.ID] = logBuf
	e.mu.Unlock()
	e.notify("jobs")

	go func() {
		defer func() {
			e.mu.Lock()
			delete(e.live, run.ID)
			e.mu.Unlock()
			release()
			e.notify("jobs")
		}()
		_, _ = fmt.Fprintf(logBuf, "[%s] Starting job %q (%s, trigger=%s)\n", started.Format(time.RFC3339), j.Name, j.Kind, trigger)
		summary, runErr := d.Run(runCtx, j.ID, j.Spec, logBuf)
		durMs := time.Since(started).Milliseconds()
		status := "ok"
		if runErr != nil {
			if errors.Is(runCtx.Err(), context.Canceled) {
				status = "canceled"
				summary = "Canceled by user"
			} else {
				status = "failed"
				summary = runErr.Error()
			}
			_, _ = fmt.Fprintf(logBuf, "[%s] Finished with status=%s: %s\n", time.Now().UTC().Format(time.RFC3339), status, summary)
		} else {
			_, _ = fmt.Fprintf(logBuf, "[%s] Completed: %s\n", time.Now().UTC().Format(time.RFC3339), summary)
		}
		_ = e.store.FinishJobRun(context.Background(), run.ID, status, summary, logBuf.String(), durMs)
		_ = e.store.PruneJobRuns(context.Background(), j.ID, RunsKeptPerJob)
	}()

	return run, nil
}

// Cancel stops a currently running job.
func (e *Engine) Cancel(jobID string) bool {
	e.mu.Lock()
	cancel, ok := e.running[jobID]
	e.mu.Unlock()
	if ok {
		cancel()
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
	host driver.Host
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
	plan, err := d.host.PlanStorageOp(ctx, domain.StorageOpRequest{
		Action:     "scrub_pool",
		Kind:       s.Kind,
		Pool:       s.Pool,
		Mountpoint: s.Mountpoint,
	})
	if err != nil {
		return "", err
	}
	res := &resultLines{w: logOut}
	if err := d.host.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{
		PlanID:        plan.PlanID,
		ConfirmPhrase: plan.ConfirmPhrase,
	}, res); err != nil {
		return "", err
	}
	if res.last == "" {
		return fmt.Sprintf("Scrubbed %s pool %s", s.Kind, s.Pool), nil
	}
	return fmt.Sprintf("Scrubbed %s pool %s: %s", s.Kind, s.Pool, res.last), nil
}

// resultLines passes a storage run's log through and keeps its last
// "Result: " line, which says what a scrub or check found.
type resultLines struct {
	w    io.Writer
	buf  []byte
	last string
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
		r.buf = r.buf[i+1:]
	}
	if r.w == nil {
		return len(p), nil
	}
	return r.w.Write(p)
}

type snapraidSyncDriver struct {
	host driver.Host
}

func (d *snapraidSyncDriver) Kind() string { return "maint.snapraid.sync" }

func (d *snapraidSyncDriver) Validate(_ json.RawMessage) error { return nil }

func (d *snapraidSyncDriver) Run(ctx context.Context, _ string, _ json.RawMessage, logOut io.Writer) (string, error) {
	plan, err := d.host.PlanStorageOp(ctx, domain.StorageOpRequest{
		Action: "sync_array", Kind: "snapraid", Pool: "snapraid",
	})
	if err != nil {
		return "", err
	}
	if err := d.host.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{
		PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase,
	}, logOut); err != nil {
		return "", err
	}
	return "SnapRAID parity sync completed", nil
}
