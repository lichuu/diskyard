package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"diskyard/internal/cronspec"
	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// How runs start, end and survive the process that runs them.
//
// Every run of a job (scheduled, caught up, manual, a restore) starts
// through Engine.start: it claims the job in this process and in the store,
// so two runs of one job never overlap, whether started here, by the command
// line in another process, or before a restart. A run in progress keeps its
// output and a heartbeat in the store. A run whose process is gone is closed
// as interrupted (failed, which raises the job's failure alert) when the
// web service starts, every 30 seconds after, and when its job is started.

// processOwner marks the runs this process runs.
var processOwner = store.RunOwner{Token: randomID(), PID: os.Getpid()}

// processRuns holds the ids of the runs in progress in this process, for
// every engine in it.
var processRuns sync.Map

const (
	// progressEvery is how often a running run's output and heartbeat are
	// saved to the store.
	progressEvery = 2 * time.Second
	// staleAfter is how old a heartbeat may get before its run counts as
	// abandoned although a process with its pid exists (a hung process, or
	// the pid taken by another one).
	staleAfter = 2 * time.Minute
	// stopWait bounds how long Stop waits for runs to stop. The tools stop
	// within the agent's grace period; systemd's TimeoutStopSec is longer.
	stopWait = 60 * time.Second
	// A run's end that cannot be written is tried again every recordEndEvery
	// for recordEndFor.
	recordEndEvery = time.Second
	recordEndFor   = 10 * time.Minute
	// catchUpGrace lets the scheduler start a run on time before a missed
	// time counts as missed.
	catchUpGrace = time.Minute

	// A run's log keeps its first logHeadBytes and its last logTailBytes.
	logHeadBytes = 64 << 10
	logTailBytes = 960 << 10
)

// errShutdown is the cause given to runs stopped because the service stops.
var errShutdown = errors.New("the Diskyard service is stopping")

const (
	interruptedPrefix = "Interrupted: "

	summaryStopped = interruptedPrefix + "the Diskyard service stopped during this run. Run it again, or wait for its next scheduled time."
	summaryLost    = interruptedPrefix + "Diskyard stopped before this run finished (a restart, a crash or a power cut). Run it again, or wait for its next scheduled time."
)

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// runFunc is the work of one run. Its output goes to logOut.
type runFunc func(ctx context.Context, logOut io.Writer) (summary string, err error)

// start claims the job, records a run of it and runs it in the background.
// prepare reads the claimed job and says what the run is: its kind (the
// job's own, or backup.restore) and its work, or why it cannot start.
func (e *Engine) start(ctx context.Context, jobID, trigger, note string, prepare func(domain.Job) (string, runFunc, error)) (domain.JobRun, error) {
	// Claim the job before reading it, so an edit (WhileIdle) either
	// finishes first or waits for this run.
	e.mu.Lock()
	if e.stopping {
		e.mu.Unlock()
		return domain.JobRun{}, errShutdown
	}
	if _, busy := e.running[jobID]; busy {
		e.mu.Unlock()
		return domain.JobRun{}, ErrJobRunning
	}
	runCtx, cancel := context.WithCancelCause(context.Background())
	e.running[jobID] = cancel
	e.runs.Add(1)
	e.mu.Unlock()
	release := func() {
		cancel(nil)
		e.mu.Lock()
		delete(e.running, jobID)
		e.mu.Unlock()
		e.runs.Done()
	}

	j, err := e.store.GetJob(ctx, jobID)
	if err != nil {
		release()
		return domain.JobRun{}, err
	}
	kind, fn, err := prepare(j)
	if err != nil {
		release()
		return domain.JobRun{}, err
	}
	started := time.Now().UTC()
	run := domain.JobRun{
		ID: randomID(), JobID: j.ID, JobName: j.Name, Kind: kind,
		Trigger: trigger, Status: "running", StartedAt: started.Format(time.RFC3339Nano),
	}
	processRuns.Store(run.ID, struct{}{})
	if err := e.claim(ctx, run, j.UpdatedAt); err != nil {
		processRuns.Delete(run.ID)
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
			processRuns.Delete(run.ID)
			cancel(nil)
			e.runs.Done()
			e.notify("jobs")
		}()
		stopProgress := e.saveProgress(run.ID, logBuf)
		if kind == j.Kind {
			_, _ = fmt.Fprintf(logBuf, "[%s] Starting job %q (%s, trigger=%s)\n", started.Format(time.RFC3339), j.Name, j.Kind, trigger)
		} else {
			_, _ = fmt.Fprintf(logBuf, "[%s] Starting %s of job %q (trigger=%s)\n", started.Format(time.RFC3339), kind, j.Name, trigger)
		}
		if note != "" {
			_, _ = fmt.Fprintln(logBuf, note)
		}
		summary, runErr := fn(runCtx, logBuf)
		status := "ok"
		switch {
		case runErr == nil:
		case errors.Is(context.Cause(runCtx), errShutdown):
			status, summary = "failed", summaryStopped
		case runCtx.Err() != nil:
			status, summary = "canceled", "Canceled by user"
		default:
			status, summary = "failed", runErr.Error()
		}
		if status == "ok" {
			_, _ = fmt.Fprintf(logBuf, "[%s] Completed: %s\n", time.Now().UTC().Format(time.RFC3339), summary)
		} else {
			_, _ = fmt.Fprintf(logBuf, "[%s] Finished with status=%s: %s\n", time.Now().UTC().Format(time.RFC3339), status, summary)
		}
		if kind == j.Kind && !errors.Is(context.Cause(runCtx), errShutdown) {
			e.sendReport(j, status, summary, time.Since(started), logBuf)
		}
		stopProgress()
		e.recordEnd(run.ID, jobID, status, summary, logBuf, time.Since(started).Milliseconds())
		_ = e.store.PruneJobRuns(context.Background(), j.ID, RunsKeptPerJob)
	}()
	return run, nil
}

// recordEnd records how a run ended and lets go of its job as one: whoever
// sees that the run is over can start the job again at once, and reads the
// saved log. A database that cannot take the end, because another program
// holds it or its disk is full, is asked again for a while: without its end
// the run would later pass for one that Diskyard's stop cut short.
func (e *Engine) recordEnd(runID, jobID, status, summary string, l *liveLog, ms int64) {
	giveUp := time.Now().Add(recordEndFor)
	for {
		e.mu.Lock()
		err := e.store.FinishJobRun(context.Background(), runID, status, summary, l.String(), ms)
		if err == nil || time.Now().After(giveUp) {
			delete(e.running, jobID)
			delete(e.live, runID)
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
		time.Sleep(recordEndEvery)
	}
}

// claim records run as its job's run in progress. A run in the way whose
// process is gone is closed first.
func (e *Engine) claim(ctx context.Context, run domain.JobRun, updatedAt string) error {
	err := e.store.ClaimJobRun(ctx, run, processOwner, updatedAt)
	if errors.Is(err, store.ErrRunInProgress) && e.closeAbandoned(ctx, run.JobID) {
		err = e.store.ClaimJobRun(ctx, run, processOwner, updatedAt)
	}
	if errors.Is(err, store.ErrRunInProgress) {
		return ErrJobRunning
	}
	return err
}

// saveProgress keeps the run's output and heartbeat in the store while it
// runs, until the returned stop is called.
func (e *Engine) saveProgress(runID string, l *liveLog) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(progressEvery)
		defer t.Stop()
		saved := uint64(0)
		savedAt := time.Now()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				text, v := l.snapshot()
				if v == saved && time.Since(savedAt) < staleAfter/4 {
					continue
				}
				if e.store.SaveRunProgress(context.Background(), runID, text) == nil {
					saved, savedAt = v, time.Now()
				}
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// abandoned reports a run recorded as running whose process can no longer
// finish it.
func abandoned(r store.RunningRun, now time.Time) bool {
	switch {
	case r.Owner.Token == "":
		return true // recorded before runs had owners
	case r.Owner.Token == processOwner.Token:
		_, live := processRuns.Load(r.ID)
		return !live
	case r.Owner.PID == processOwner.PID || !pidAlive(r.Owner.PID):
		return true // an earlier process with this pid, or a process that is gone
	}
	hb, err := time.Parse(time.RFC3339Nano, r.HeartbeatAt)
	return err != nil || now.Sub(hb) > staleAfter
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// closeAbandoned closes the abandoned runs of a job, or of every job when
// jobID is empty, as interrupted. It reports whether it closed any.
func (e *Engine) closeAbandoned(ctx context.Context, jobID string) bool {
	list, err := e.store.RunningJobRuns(ctx, jobID)
	if err != nil {
		return false
	}
	now := time.Now()
	closed := false
	for _, r := range list {
		if !abandoned(r, now) {
			continue
		}
		var dur int64
		if t, err := time.Parse(time.RFC3339Nano, r.StartedAt); err == nil {
			dur = max(0, now.Sub(t).Milliseconds())
		}
		note := fmt.Sprintf("\n[%s] %s\n", now.UTC().Format(time.RFC3339), summaryLost)
		if ok, _ := e.store.InterruptAbandonedJobRun(ctx, r, summaryLost, note, dur); ok {
			closed = true
		}
	}
	if closed {
		e.notify("jobs")
	}
	return closed
}

// interruptStuck records the runs still going after Stop gave up waiting
// for them, before the store closes.
func (e *Engine) interruptStuck() {
	e.mu.Lock()
	ids := make([]string, 0, len(e.live))
	logs := make([]*liveLog, 0, len(e.live))
	for id, l := range e.live {
		ids = append(ids, id)
		logs = append(logs, l)
	}
	e.mu.Unlock()
	for i, id := range ids {
		text, _ := logs[i].snapshot()
		_ = e.store.SaveRunProgress(context.Background(), id, text)
		note := fmt.Sprintf("\n[%s] %s\n", time.Now().UTC().Format(time.RFC3339), summaryStopped)
		_, _ = e.store.InterruptJobRun(context.Background(), id, summaryStopped, note, 0)
	}
}

// catchUp starts one run of each job whose scheduled time passed with no run
// since, as systemd's Persistent=true does for a timer: once, however many
// times were missed.
func (e *Engine) catchUp(ctx context.Context) {
	list, err := e.store.ListJobs(ctx)
	if err != nil {
		return
	}
	now := time.Now()
	for _, j := range list {
		at, ok := missedRun(j, now)
		if !ok {
			continue
		}
		note := fmt.Sprintf("Its scheduled run at %s was missed while Diskyard was not running; running it now.", at.Format("2006-01-02 15:04 MST"))
		_, _ = e.trigger(ctx, j.ID, "catch-up", j.Schedule, note)
	}
}

// missedRun is the first scheduled time of j that passed with no run of it
// since: after both its last run and its last change (a job paused over its
// time, or just created, owes nothing). Times that passed while a run was
// still going are skipped, so a backup that takes longer than its interval
// does not start again the moment it ends; a run that was interrupted
// counts only from its start, because its work was not done. A restore is not a run of
// the job. A paused job owes nothing.
func missedRun(j domain.Job, now time.Time) (time.Time, bool) {
	if !j.Enabled || strings.TrimSpace(j.Schedule) == "" {
		return time.Time{}, false
	}
	sched, err := cronspec.Parse(j.Schedule)
	if err != nil {
		return time.Time{}, false
	}
	since, err := time.Parse(time.RFC3339Nano, j.UpdatedAt)
	if err != nil {
		return time.Time{}, false
	}
	if j.LastRun != nil {
		if t, err := time.Parse(time.RFC3339Nano, j.LastRun.StartedAt); err == nil && t.After(since) {
			since = t
		}
		if !strings.HasPrefix(j.LastRun.Summary, interruptedPrefix) {
			if t, err := time.Parse(time.RFC3339Nano, j.LastRun.FinishedAt); err == nil && t.After(since) {
				since = t
			}
		}
	}
	next := sched.Next(since.In(time.Local))
	if next.IsZero() || next.After(now.Add(-catchUpGrace)) {
		return time.Time{}, false
	}
	return next, true
}

// liveLog is a run's output while it runs, readable from other goroutines.
// It keeps the first logHeadBytes and the last logTailBytes and counts what
// it leaves out between them, so a run that prints for days cannot fill
// memory or the database.
type liveLog struct {
	mu      sync.Mutex
	head    []byte
	tail    []byte
	left    int64
	version uint64
}

func (l *liveLog) Write(p []byte) (int, error) {
	n := len(p)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.version++
	if room := logHeadBytes - len(l.head); room > 0 {
		k := min(room, len(p))
		l.head = append(l.head, p[:k]...)
		p = p[k:]
	}
	l.tail = append(l.tail, p...)
	if len(l.tail) > logTailBytes+logTailBytes/4 {
		cut := len(l.tail) - logTailBytes
		// Start the kept part at a line.
		if i := bytes.IndexByte(l.tail[cut:], '\n'); i >= 0 && i < 4096 {
			cut += i + 1
		}
		l.left += int64(cut)
		l.tail = append([]byte(nil), l.tail[cut:]...)
	}
	return n, nil
}

func (l *liveLog) snapshot() (string, uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.left == 0 {
		return string(l.head) + string(l.tail), l.version
	}
	return string(l.head) + fmt.Sprintf("\n[... %d bytes of output left out ...]\n", l.left) + string(l.tail), l.version
}

func (l *liveLog) String() string {
	s, _ := l.snapshot()
	return s
}
