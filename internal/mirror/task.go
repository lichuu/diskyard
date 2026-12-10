package mirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/heartbeat"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Exec runs rclone: system.System.Rclone on a host (the real program, or the
// fake host's), a fake in tests. args and env have been built here and are
// checked again there.
type Exec func(ctx context.Context, args, env []string, stdout, stderr func(string)) (int, error)

// Task is one run or check of one mirror. Entry has been validated.
type Task struct {
	Entry    system.MirrorConfig
	StateDir string
	Rclone   Exec
	// Env defines the destination's remote when it was set on the page:
	// its RCLONE_CONFIG_<NAME>_* variables, and nothing else.
	Env []string
	// Secrets are redacted from the log, the record and every error.
	Secrets []string
	// Config is rclone's --config, from the config file's rclone_config.
	Config string
	// CheckSource refuses a source folder that could empty the copy
	// (system.System.CheckMirrorSourceReady).
	CheckSource func(ctx context.Context, path string) error
	// Unit is the systemd unit running the task, "" in a terminal.
	Unit string
	// Kind, Mode, By and AllowDeletes are for a task started without a
	// request (a terminal, the fake host); a request the web service left
	// wins.
	Kind         string
	Mode         string
	By           string
	AllowDeletes int
	// Heartbeat is where a run (not a check) reports; HeartbeatError says
	// why it could not be worked out.
	Heartbeat      *heartbeat.Target
	HeartbeatError string
	Client         *http.Client
	// Out, when set, gets every log line.
	Out io.Writer
	Now func() time.Time
}

func (t *Task) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// Dir is the mirror's state directory.
func (t *Task) Dir() string { return Dir(t.StateDir, t.Entry.Name) }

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

func (r *run) redact(s string) string { return backup.Redact(s, r.t.Secrets) }

func (r *run) end(outcome, result string) {
	r.rec.Outcome = outcome
	r.rec.Result = sched.Cut(r.redact(result), maxResultLen)
}

// ErrRunning is a run refused because another holds the mirror's lock.
var ErrRunning = errors.New("already running")

// Run runs or checks the mirror to its end under its lock (one at a time),
// recording it as it goes and keeping it in the history. A stop (ctx) stops
// rclone. err is set only when the run could not start at all (the lock is
// held, the state directory is unusable); every other ending is in the
// record.
func (t *Task) Run(ctx context.Context) (Record, error) {
	if !system.ValidMirrorName(t.Entry.Name) {
		return Record{}, fmt.Errorf("%q is not a mirror name", t.Entry.Name)
	}
	dir := t.Dir()
	unlock, err := sched.Lock(ctx, dir)
	if errors.Is(err, sched.ErrRunning) {
		return Record{}, fmt.Errorf("mirror %s is already running; wait for it to finish or stop it: %w", t.Entry.Name, ErrRunning)
	}
	if err != nil {
		return Record{}, fmt.Errorf("could not take the lock: %w", err)
	}
	defer unlock()
	now := t.now()
	req, ok := takeRequest(dir, now)
	if !ok {
		req = Request{Kind: t.Kind, Trigger: sched.TriggerManual, At: now, By: t.By, AllowDeletes: t.AllowDeletes, Mode: t.Mode}
		if req.Kind == "" {
			req.Kind = KindRun
		}
	}
	e := t.Entry
	mode := e.EffectiveMode()
	if req.Kind == KindCheck && req.Mode != "" {
		mode = req.Mode
	}
	checked := e
	checked.Mode = mode
	if mode != system.MirrorMirror {
		checked.MaxDelete = nil
	}
	r := &run{t: t, dir: dir, rec: Record{Kind: req.Kind, Trigger: req.Trigger, By: req.By, Unit: t.Unit, Mode: mode,
		Source: e.Source, Destination: e.Destination, Started: now.UTC(), Outcome: OutcomeRunning, Step: "starting", Items: []Item{}}}
	if mode == system.MirrorMirror {
		r.rec.MaxDelete = checked.MaxDeletes()
		if req.Kind == KindRun && req.AllowDeletes > r.rec.MaxDelete {
			r.rec.AllowDeletes = req.AllowDeletes
		}
	}
	if req.Kind == KindCheck {
		r.rec.Fingerprint = Fingerprint(checked)
	}
	r.log, err = sched.OpenLog(filepath.Join(dir, LogFile(req.Kind)), t.now)
	if err != nil {
		return Record{}, fmt.Errorf("could not open the log: %w", err)
	}
	defer r.log.Close()
	r.log.Redact = r.redact
	r.log.Echo = t.Out
	who := r.rec.Trigger
	if r.rec.By != "" {
		who += " by " + r.rec.By
	}
	what := "run"
	if req.Kind == KindCheck {
		what = "check (nothing is changed)"
	}
	r.log.Line("%s of mirror %s started (%s): %s %s to %s", what, e.Name, who, mode, e.Source, e.Destination)
	if r.rec.AllowDeletes > 0 {
		r.log.Line("this run may delete up to %d files at the destination (allowed once; the mirror's limit is %d)", r.rec.AllowDeletes, r.rec.MaxDelete)
	}
	r.save()

	t.work(ctx, r, req, checked)

	if r.rec.Outcome == OutcomeRunning {
		r.end(OutcomeFailed, "The run ended without a result; read its log.")
	}
	end := t.now()
	fin := end.UTC()
	r.rec.Finished = &fin
	r.rec.DurationSeconds = int64(end.Sub(r.rec.Started) / time.Second)
	if r.rec.Outcome != OutcomeRunning {
		r.rec.Progress = nil
	}
	r.log.Line("finished: %s. %s", r.rec.Outcome, r.rec.Result)
	if r.rec.Kind == KindRun {
		t.beat(ctx, r, end)
	}
	r.save()
	if err := AppendHistory(dir, r.rec); err != nil {
		r.log.Line("could not save the history: %v", err)
	}
	return r.rec, nil
}

// takeRequest is TakeRequest that says whether there was one.
func takeRequest(dir string, now time.Time) (Request, bool) {
	if !requestExists(dir) {
		return Request{}, false
	}
	return TakeRequest(dir, now), true
}

func (t *Task) step(r *run, s string) {
	r.rec.Step = s
	r.log.Line("step: %s", s)
	r.save()
}

func (t *Task) work(ctx context.Context, r *run, req Request, m system.MirrorConfig) {
	label := "Run"
	if req.Kind == KindCheck {
		label = "Check"
	}
	// rclone itself, and a version it can be trusted with.
	t.step(r, "rclone")
	var version string
	code, err := t.Rclone(ctx, system.VersionArgs(), nil, func(s string) {
		if version == "" && strings.HasPrefix(s, "rclone ") {
			version = s
		}
	}, nil)
	switch {
	case err != nil && ctx.Err() != nil:
		r.end(OutcomeStopped, label+" stopped before it began.")
		return
	case err != nil || code != 0:
		msg := "rclone could not be run"
		if err != nil {
			msg += ": " + err.Error()
		}
		r.end(OutcomeFailed, msg+". Install rclone (see Help, Cloud mirrors), then start the mirror again.")
		return
	case !VersionOK(version):
		r.end(OutcomeRefused, fmt.Sprintf("%s is older than %s, the oldest diskyard works with; install a newer rclone, then start the mirror again.", version, MinVersion))
		return
	}
	r.log.Line("%s", version)

	// The source: never mirror a missing, empty or unmounted folder.
	t.step(r, "checking the folder")
	if t.CheckSource != nil {
		if err := t.CheckSource(ctx, m.Source); err != nil {
			if ctx.Err() != nil {
				r.end(OutcomeStopped, label+" stopped before it began.")
				return
			}
			r.end(OutcomeRefused, fmt.Sprintf("%s refused, and nothing was sent: %s.", label, strings.TrimSuffix(err.Error(), ".")))
			return
		}
	}

	maxDelete := m.MaxDeletes()
	if r.rec.AllowDeletes > 0 {
		maxDelete = r.rec.AllowDeletes
	}
	dry := req.Kind == KindCheck
	args := system.RcloneArgs(system.RcloneRun{Mode: m.EffectiveMode(), Source: m.Source, Destination: m.Destination, DryRun: dry, Debug: dry,
		MaxDelete: maxDelete, LimitUploadKiB: m.LimitUploadKiB, Excludes: m.Excludes, Config: t.Config})
	step := "copying"
	switch {
	case dry:
		step = "checking what would change"
	case m.EffectiveMode() == system.MirrorMirror:
		step = "mirroring"
	}
	t.step(r, step)
	r.log.Line("rclone %s", strings.Join(args, " "))
	tl := newTally(dry)
	var mu sync.Mutex
	feed := func(s string) {
		mu.Lock()
		out := tl.line(s)
		var p *Progress
		if tl.progress {
			tl.progress = false
			p = tl.currentProgress()
		}
		mu.Unlock()
		if out != "" {
			r.log.Line("%s", out)
		}
		if p != nil {
			r.mu.Lock()
			r.rec.Progress = p
			due := r.t.now().Sub(r.saved) >= 5*time.Second
			r.mu.Unlock()
			if due {
				r.save()
			}
		}
	}
	code, err = t.Rclone(ctx, args, t.Env, feed, feed)
	mu.Lock()
	hit := tl.thresholdHits
	mu.Unlock()
	remaining, counted := int64(0), false
	if !dry && hit > 0 && err == nil && ctx.Err() == nil {
		remaining, counted = t.countDeletes(ctx, r, m)
	}
	mu.Lock()
	defer mu.Unlock()
	c := tl.counts
	if !dry && tl.stats != nil {
		c.Bytes = tl.stats.Bytes
	}
	if tl.stats != nil {
		c.Errors = tl.stats.Errors
	}
	c.DeletesRefused = tl.thresholdHits
	if counted && remaining > 0 {
		c.DeletesRefused = remaining
	}
	r.rec.Counts = &c
	if dry {
		r.rec.Items, r.rec.MoreItems = tl.items, tl.more
	}
	errText := r.redact(tl.errorText())
	r.rec.Error = sched.Cut(errText, maxResultLen)
	switch {
	case err != nil && ctx.Err() != nil:
		r.end(OutcomeStopped, fmt.Sprintf("%s stopped: %s so far.", label, doneSoFar(c)))
	case err != nil:
		r.end(OutcomeFailed, fmt.Sprintf("%s failed: %s.", label, strings.TrimSuffix(err.Error(), ".")))
	case tl.thresholdHits > 0:
		want := c.Deleted + c.DeletesRefused
		r.end(OutcomeFailed, fmt.Sprintf("The run stopped at the delete limit: rclone deleted %s at the destination and refused %s more, because one run may delete at most %d. "+
			"If those files were meant to go, allow them once: diskyard mirror run %s --allow-deletes %d, or Run now on the Backups page and allow %d deletions. "+
			"If not, check the folder %s first: something emptied it.",
			files(c.Deleted), files(c.DeletesRefused), maxDelete, m.Name, want, want, m.Source))
	case code != 0:
		why := errText
		if why == "" {
			why = fmt.Sprintf("rclone exited with status %d.", code)
		}
		r.end(OutcomeFailed, fmt.Sprintf("%s failed: %s", label, why))
	case dry:
		r.end(OutcomeOK, checkSentence(c, m.EffectiveMode()))
	default:
		r.end(OutcomeOK, runSentence(c, m.EffectiveMode()))
	}
}

// countDeletes asks rclone, with --dry-run and no limit, how many files a
// run stopped at the delete limit still had to delete. rclone gives up at
// the first deletion past the limit, so the run's own log does not say how
// many it refused, and "allow N" must cover them all.
func (t *Task) countDeletes(ctx context.Context, r *run, m system.MirrorConfig) (int64, bool) {
	args := system.RcloneArgs(system.RcloneRun{Mode: system.MirrorMirror, Source: m.Source, Destination: m.Destination, DryRun: true,
		LimitUploadKiB: m.LimitUploadKiB, Excludes: m.Excludes, Config: t.Config})
	r.log.Line("counting the deletions still to make: rclone %s", strings.Join(args, " "))
	tl := newTally(true)
	var mu sync.Mutex
	feed := func(s string) {
		mu.Lock()
		tl.line(s)
		mu.Unlock()
	}
	code, err := t.Rclone(ctx, args, t.Env, feed, feed)
	if err != nil || code != 0 {
		r.log.Line("could not count them: rclone exited with status %d", code)
		return 0, false
	}
	mu.Lock()
	defer mu.Unlock()
	return tl.counts.Deleted, true
}

func (t *Task) beat(ctx context.Context, r *run, end time.Time) {
	if t.HeartbeatError != "" {
		r.rec.HeartbeatError = sched.Cut(r.redact(t.HeartbeatError), 300)
		r.log.Line("heartbeat: %s", r.rec.HeartbeatError)
		return
	}
	if t.Heartbeat == nil {
		return
	}
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	err := t.Heartbeat.Send(hctx, t.Client, heartbeat.Beat{OK: r.rec.Outcome == OutcomeOK, Duration: end.Sub(r.rec.Started), Error: r.rec.Result})
	if err != nil {
		r.rec.HeartbeatError = sched.Cut(r.redact(err.Error()), 300)
		r.log.Line("heartbeat: %s", r.rec.HeartbeatError)
		return
	}
	r.log.Line("heartbeat sent to %s", t.Heartbeat.Where())
}

func files(n int64) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

func doneSoFar(c Counts) string {
	s := fmt.Sprintf("%s copied", files(c.New+c.Updated))
	if c.Deleted > 0 {
		s += fmt.Sprintf(", %s deleted", files(c.Deleted))
	}
	return s
}

func runSentence(c Counts, mode string) string {
	if c.New+c.Updated+c.Deleted == 0 {
		return "Up to date: nothing had changed."
	}
	s := fmt.Sprintf("Done: %d new and %d changed files copied (%s)", c.New, c.Updated, Bytes(c.Bytes))
	if mode == system.MirrorMirror {
		s += fmt.Sprintf(", %s deleted at the destination", files(c.Deleted))
	}
	return s + "."
}

func checkSentence(c Counts, mode string) string {
	if c.New+c.Updated+c.Deleted == 0 {
		return "Nothing would change: the copy is up to date."
	}
	s := fmt.Sprintf("A run would copy %d new and %d changed files (%s)", c.New, c.Updated, Bytes(c.Bytes))
	if mode == system.MirrorMirror {
		s += fmt.Sprintf(" and delete %s at the destination", files(c.Deleted))
	}
	return s + ". Nothing was changed."
}

// Bytes says a size the way people read it.
func Bytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}

// ListRemotes asks rclone for root's remotes and its version, and keeps
// them in remotes.json. A failed listing keeps the names it had, with the
// error. Only the remotes of root's rclone config are listed: rclone gets no
// RCLONE_CONFIG_* variable here.
func ListRemotes(ctx context.Context, rclone Exec, stateDir, config string, now time.Time) (Remotes, error) {
	prev, _ := ReadRemotes(stateDir)
	out := Remotes{CheckedAt: now.UTC(), Names: []string{}}
	if prev != nil {
		out.Names = prev.Names
	}
	var errLines []string
	code, err := rclone(ctx, system.VersionArgs(), nil, func(s string) {
		if out.Version == "" && strings.HasPrefix(s, "rclone ") {
			out.Version = s
		}
	}, nil)
	if err == nil && code == 0 {
		var names []string
		code, err = rclone(ctx, system.ListRemotesArgs(config), nil, func(s string) {
			n := strings.TrimSuffix(strings.TrimSpace(s), ":")
			if system.ValidRemoteName(n) {
				names = append(names, n)
			}
		}, func(s string) {
			if !strings.Contains(s, "not found - using defaults") && len(errLines) < 3 {
				errLines = append(errLines, plainPrefix.ReplaceAllString(strings.TrimSpace(s), ""))
			}
		})
		if err == nil && code == 0 {
			out.Names = names
			if out.Names == nil {
				out.Names = []string{}
			}
		}
	}
	switch {
	case err != nil:
		out.Error = "rclone could not be run: " + err.Error()
	case code != 0:
		out.Error = fmt.Sprintf("rclone listremotes exited with status %d", code)
		if len(errLines) > 0 {
			out.Error += ": " + strings.Join(errLines, "; ")
		}
	case !VersionOK(out.Version):
		out.Error = fmt.Sprintf("%s is older than %s, the oldest diskyard works with", out.Version, MinVersion)
	}
	if werr := WriteRemotes(stateDir, out); werr != nil {
		return out, werr
	}
	return out, nil
}
