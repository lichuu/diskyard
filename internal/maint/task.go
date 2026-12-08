package maint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Exec runs a program; system.MaintExec on a host, a fake in tests.
type Exec interface {
	Path(tool string) string
	Run(ctx context.Context, c system.JobCommand) (int, error)
}

// Task is one operation on one pool. Kind, Name and Op have been validated
// (system.ParseMaintInstance, or the storage report).
type Task struct {
	Kind, Name, Op string
	// Entry is the pool's "maintenance" entry for Op, or the defaults when
	// it has none.
	Entry system.MaintenanceConfig
	// StateDir is diskyard's state directory.
	StateDir string
	// Root is the host root ("" on a real host); /sys and the SnapRAID
	// configuration are read under it.
	Root string
	Exec Exec
	// Unit is the systemd unit running the task, "" in a terminal.
	Unit string
	// By and Force are for a run started in a terminal: who, and "sync
	// anyway". A run started by the daemon takes them from its request.
	By    string
	Force bool
	// Out, when set, gets every log line (the command line's output).
	Out io.Writer

	// Seams for tests; nil is the real thing.
	Now func() time.Time
	// Poll is how long to wait between reads of a running scrub or check;
	// zero is 30 seconds (the first read comes after a sixth of it).
	Poll time.Duration
	// SameDevice reports whether two paths are on one filesystem (a data
	// disk that is not mounted is a directory on its parent's).
	SameDevice func(a, b string) (bool, error)
}

func (t *Task) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Task) poll() time.Duration {
	if t.Poll > 0 {
		return t.Poll
	}
	return 30 * time.Second
}

// Dir is the pool's state directory.
func (t *Task) Dir() string { return Dir(t.StateDir, t.Kind, t.Name) }

// Label names the operation in a sentence: "Scrub", "Check", "Sync".
func Label(op string) string {
	switch op {
	case system.OpScrub:
		return "Scrub"
	case system.OpCheck:
		return "Check"
	case system.OpSync:
		return "Sync"
	}
	return op
}

// run is one run in progress.
type run struct {
	t     *Task
	dir   string
	rec   Record
	log   *sched.Log
	mu    sync.Mutex
	saved time.Time
}

func (r *run) save() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saved = r.t.now()
	if err := WriteRecord(r.dir, r.rec); err != nil {
		r.log.Line("could not save the record: %v", err)
	}
}

// progress sets the step and percent and saves the record when they
// changed, at most every ten seconds unless the step changed.
func (r *run) progress(step string, percent *float64) {
	r.mu.Lock()
	stepChanged := step != r.rec.Step
	firstPct := percent != nil && r.rec.Percent == nil
	pctChanged := (percent == nil) != (r.rec.Percent == nil) || (percent != nil && r.rec.Percent != nil && int(*percent) != int(*r.rec.Percent))
	if stepChanged {
		r.log.Line("step: %s", step)
	}
	r.rec.Step = step
	r.rec.Percent = percent
	// The first percent is saved at once, so the page shows one; after
	// that a whole-percent move at most every 5 s.
	due := stepChanged || firstPct || (pctChanged && r.t.now().Sub(r.saved) >= 5*time.Second)
	r.mu.Unlock()
	if due {
		r.save()
	}
}

func (r *run) end(outcome, result string) {
	r.rec.Outcome = outcome
	r.rec.Result = sched.Cut(result, maxResultLen)
}

// Run runs the operation to its end: it takes the pool's lock (one
// operation per pool), records the run as it goes and keeps it in the
// history. A stop (ctx) stops the operation: zpool scrub -s, idle to
// sync_action, SIGTERM to snapraid. err is set only when the run could not
// start at all (the lock is held, the state directory is unusable); every
// other ending is in the record.
func (t *Task) Run(ctx context.Context) (Record, error) {
	if !system.ValidPoolName(t.Kind, t.Name) || !system.OperationFits(t.Kind, t.Op) {
		return Record{}, fmt.Errorf("%s is not something diskyard can do to %s pool %q", t.Op, t.Kind, t.Name)
	}
	dir := t.Dir()
	unlock, err := sched.Lock(ctx, dir)
	if errors.Is(err, sched.ErrRunning) {
		return Record{}, fmt.Errorf("another operation on %s is running (it holds %s); wait for it to finish or stop it", t.Name, filepath.Join(dir, sched.LockFile))
	}
	if err != nil {
		return Record{}, fmt.Errorf("could not take the lock: %w", err)
	}
	defer unlock()
	now := t.now()
	req := sched.TakeRequest(dir, t.Op, now)
	if req.Trigger == sched.TriggerManual && req.By == "" {
		req.By, req.Force = t.By, req.Force || t.Force
	}
	r := &run{t: t, dir: dir, rec: Record{Operation: t.Op, Trigger: req.Trigger, By: req.By,
		Force: req.Force && req.Trigger == sched.TriggerManual, Unit: t.Unit, Started: now.UTC(), Outcome: OutcomeRunning, Step: "starting"}}
	r.log, err = sched.OpenLog(filepath.Join(dir, LogFile(t.Op)), t.now)
	if err != nil {
		return Record{}, fmt.Errorf("could not open the log: %w", err)
	}
	defer r.log.Close()
	r.log.Echo = t.Out
	who := r.rec.Trigger
	if r.rec.By != "" {
		who += " by " + r.rec.By
	}
	if r.rec.Force {
		who += ", sync anyway"
	}
	r.log.Line("%s of %s started (%s)", strings.ToLower(Label(t.Op)), t.Name, who)
	r.save()

	switch {
	case t.Kind == system.PoolZFS:
		t.zfsScrub(ctx, r)
	case t.Kind == system.PoolMD:
		t.mdCheck(ctx, r)
	case t.Op == system.OpSync:
		t.snapraidSync(ctx, r)
	default:
		t.snapraidScrub(ctx, r)
	}
	if r.rec.Outcome == OutcomeRunning {
		r.end(OutcomeFailed, Label(t.Op)+" ended without a result; read the log.")
	}
	end := t.now()
	fin := end.UTC()
	r.rec.Finished = &fin
	r.rec.DurationSeconds = int64(end.Sub(r.rec.Started) / time.Second)
	if r.rec.Outcome == OutcomeOK {
		r.rec.Percent = nil
	}
	r.log.Line("finished: %s. %s", r.rec.Outcome, r.rec.Result)
	r.save()
	if err := AppendHistory(dir, r.rec); err != nil {
		r.log.Line("could not save the history: %v", err)
	}
	return r.rec, nil
}

// wait sleeps d or until ctx ends; false when ctx ended.
func wait(ctx context.Context, d time.Duration) bool {
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-tm.C:
		return true
	}
}

// cleanup is a context for stopping the operation after ctx ended.
func cleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
}

// output runs a command and returns its stdout and stderr lines, each kept
// to a bounded size, logging stderr.
func (t *Task) output(ctx context.Context, r *run, program string, args ...string) (code int, stdout, stderr string, err error) {
	var out, errs strings.Builder
	code, err = t.Exec.Run(ctx, system.JobCommand{Program: program, Args: args, Timeout: 2 * time.Minute,
		Stdout: func(s string) {
			if out.Len() < 1<<20 {
				out.WriteString(s + "\n")
			}
		},
		Stderr: func(s string) {
			r.log.Line("%s: %s", filepath.Base(program), s)
			if errs.Len() < 4096 {
				errs.WriteString(s + "\n")
			}
		}})
	return code, out.String(), strings.TrimSpace(errs.String()), err
}

func sameDevice(a, b string) (bool, error) {
	var sa, sb syscall.Stat_t
	if err := syscall.Stat(a, &sa); err != nil {
		return false, err
	}
	if err := syscall.Stat(b, &sb); err != nil {
		return false, err
	}
	return sa.Dev == sb.Dev, nil
}

func (t *Task) hostPath(p string) string {
	if t.Root == "" {
		return p
	}
	return filepath.Join(t.Root, filepath.Clean("/"+p))
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func i64(n int64) *int64 { return &n }

func plural(n int64, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", one)
	}
	return fmt.Sprintf("%d %s", n, many)
}
