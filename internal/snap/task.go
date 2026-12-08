package snap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Host is what a run needs of the host; *system.System is one.
type Host interface {
	InspectFolder(ctx context.Context, path string) (system.Volume, error)
	ListSnapshots(ctx context.Context, v system.Volume) ([]system.VolumeSnapshot, error)
	TakeSnapshot(ctx context.Context, v system.Volume, name string) error
	RemoveSnapshot(ctx context.Context, v system.Volume, name string) error
}

// Task is one scheduled run for one share.
type Task struct {
	Share string
	// Path is the share's folder; "" when the share no longer exists.
	Path string
	// Entry is the share's "snapshots" entry.
	Entry    system.SnapshotConfig
	StateDir string
	Host     Host
	// Unit is the systemd unit running the task, "" otherwise.
	Unit string
	// Out, when set, gets every log line.
	Out io.Writer
	// Now is a seam for tests; nil is the clock.
	Now func() time.Time
}

func (t *Task) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// Dir is the share's state directory.
func (t *Task) Dir() string { return Dir(t.StateDir, t.Share) }

// ErrBusy means another run, or a snapshot taken or deleted by hand, holds
// the share's lock.
var ErrBusy = errors.New("busy")

// Run takes the snapshot that is due, if any, then prunes by retention,
// under the share's lock, keeping the record and the history. err is set
// only when the run could not start at all (the lock is held, the state
// directory is unusable); every other ending is in the record.
func (t *Task) Run(ctx context.Context) (Record, error) {
	if !model.ValidName(t.Share) {
		return Record{}, fmt.Errorf("%q is not a share name", t.Share)
	}
	dir := t.Dir()
	unlock, err := sched.Lock(ctx, dir)
	if errors.Is(err, sched.ErrRunning) {
		return Record{}, fmt.Errorf("%w: another snapshot run or change for %s is going on (it holds %s); wait for it to finish", ErrBusy, t.Share, filepath.Join(dir, sched.LockFile))
	}
	if err != nil {
		return Record{}, fmt.Errorf("could not take the lock: %w", err)
	}
	defer unlock()
	now := t.now()
	req := sched.TakeRequest(dir, RequestKind, now)
	trigger := req.Trigger
	if trigger == "" || trigger == sched.TriggerManual {
		trigger = sched.TriggerSchedule
	}
	rec := Record{Trigger: trigger, Unit: t.Unit, Started: now.UTC(), Outcome: OutcomeRunning, Removed: []string{}}
	log, err := sched.OpenLog(filepath.Join(dir, LogFile), t.now)
	if err != nil {
		return Record{}, fmt.Errorf("could not open the log: %w", err)
	}
	defer log.Close()
	log.Echo = t.Out
	save := func() {
		if err := WriteRecord(dir, rec); err != nil {
			log.Line("could not save the record: %v", err)
		}
	}
	log.Line("snapshot run for %s started (%s): %s", t.Share, trigger, Describe(t.Entry))
	save()

	t.run(ctx, &rec, log)

	end := t.now()
	fin := end.UTC()
	rec.Finished = &fin
	rec.DurationSeconds = int64(end.Sub(rec.Started) / time.Second)
	rec.Result = sched.Cut(rec.Result, maxResult)
	log.Line("finished: %s. %s", rec.Outcome, rec.Result)
	save()
	if err := AppendHistory(dir, rec); err != nil {
		log.Line("could not save the history: %v", err)
	}
	return rec, nil
}

func (t *Task) run(ctx context.Context, rec *Record, log *sched.Log) {
	fail := func(format string, a ...any) {
		rec.Outcome, rec.Result = OutcomeFailed, fmt.Sprintf(format, a...)
	}
	if t.Path == "" {
		fail("Share %s no longer exists; remove its entry from \"snapshots\" in the config, or give it the share's new name.", t.Share)
		return
	}
	if len(t.Entry.Periods()) == 0 {
		fail("Share %s has no snapshot schedule in the config.", t.Share)
		return
	}
	v, err := t.Host.InspectFolder(ctx, t.Path)
	if err != nil {
		fail("Could not look at %s: %s.", t.Path, strings.TrimSuffix(err.Error(), "."))
		return
	}
	if !v.Snapshottable() {
		fail("%s", system.NotSnapshottable(v))
		return
	}
	list, err := t.Host.ListSnapshots(ctx, v)
	if err != nil {
		fail("Could not list the snapshots of %s: %s.", t.Path, strings.TrimSuffix(err.Error(), "."))
		return
	}
	names := make([]string, 0, len(list)+1)
	for _, s := range list {
		names = append(names, s.Name)
	}
	since := time.Time{}
	if st, err := ReadScheduler(t.Dir()); err == nil {
		since = st.Since
	}
	now := t.now()
	var took string
	if period := Due(t.Entry, Scheduled(names), since, now); period != "" {
		name := model.SnapshotName(period, now)
		log.Line("taking %s", name)
		if err := t.Host.TakeSnapshot(ctx, v, name); err != nil {
			fail("Could not take the %s snapshot of %s: %s. Nothing was pruned.", period, t.Share, strings.TrimSuffix(err.Error(), "."))
			return
		}
		rec.Snapshot, rec.Period, took = name, period, name
		names = append(names, name)
	} else {
		log.Line("no period is due")
	}

	plan := Plan(t.Entry, Scheduled(names), now)
	what := "No snapshot was due."
	if took != "" {
		what = "Took " + took + "."
	}
	if plan.Refused != "" {
		log.Line("pruning refused: %s", plan.Refused)
		rec.Outcome, rec.Result = OutcomeWarning, what+" Pruning was refused: "+plan.Refused
		return
	}
	var failed []string
	for _, name := range plan.Remove {
		log.Line("removing %s", name)
		if err := t.Host.RemoveSnapshot(ctx, v, name); err != nil {
			log.Line("could not remove %s: %v", name, err)
			failed = append(failed, fmt.Sprintf("%s (%s)", name, strings.TrimSuffix(err.Error(), ".")))
			continue
		}
		rec.Removed = append(rec.Removed, name)
	}
	kept := len(plan.Keep)
	switch {
	case len(failed) > 0:
		rec.Outcome = OutcomeWarning
		rec.Result = fmt.Sprintf("%s Removed %d old snapshots, but could not remove %s; they are tried again at the next run.", what, len(rec.Removed), strings.Join(failed, ", "))
	case len(rec.Removed) > 0:
		rec.Outcome = OutcomeOK
		rec.Result = fmt.Sprintf("%s Removed %s; %s.", what, plural(len(rec.Removed), "old snapshot", "old snapshots"), plural(kept, "scheduled snapshot is kept", "scheduled snapshots are kept"))
	default:
		rec.Outcome = OutcomeOK
		rec.Result = fmt.Sprintf("%s %s.", what, upper(plural(kept, "scheduled snapshot is kept", "scheduled snapshots are kept")))
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
