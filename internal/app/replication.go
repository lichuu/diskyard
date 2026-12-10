package app

// Replication: a share's snapshots sent to another pool or another server
// (DESIGN.md, "Replication to another server"). The web service never runs
// one. It reads the state files the run writes, starts
// diskyard-replicate@SHARE.service when a run is due or asked for, stops
// it, and turns failed runs and copies that fall behind into problems. The
// run is "diskyard replicate run-unit SHARE" (internal/repl). On the fake
// host the run happens in this process, against the fake far servers.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/repl"
	"diskyard/internal/sched"
	"diskyard/internal/snap"
	"diskyard/internal/system"
)

// replState is App's share of the replications.
type replState struct {
	mu      sync.Mutex
	running bool
	// tick is replaced by tests.
	tick time.Duration
	// settingsErr is the last settings.json error the scheduler logged.
	settingsErr string
	// fake are the runs going on in this process on the fake host, by
	// share in lower case, with how to stop each.
	fake map[string]context.CancelFunc
	// seen is what the scheduler last saw of each run, so it can publish
	// an event when one starts, moves on or ends.
	seen map[string]string
	// exec replaces the commands' runner in tests.
	exec repl.Exec
}

// replDefaultDaily is when a replication without a schedule of its own
// runs, for a share without a snapshot schedule to follow.
var replDefaultDaily = system.JobSchedule{At: "03:00"}

// ReplicationUnit is the unit that runs a share's replication.
func ReplicationUnit(share string) string {
	return "diskyard-replicate@" + strings.ToLower(share) + ".service"
}

func (a *App) replDir(share string) string { return repl.Dir(a.stateDir(), share) }

// ReplKeys are diskyard's own SSH key and known hosts, in the secrets
// directory. The fake host keeps its pretend ones beside the fake far
// servers instead, so the demo makes no secrets directory.
func (a *App) ReplKeys() repl.Keys {
	if a.Sys.Root != "" {
		return repl.Keys{Dir: FakeReplKeysDir(a.Sys.Root)}
	}
	return repl.Keys{Dir: a.SecretsPath()}
}

// FakeReplKeysDir is where the fake host keeps the replication's keys.
func FakeReplKeysDir(root string) string { return filepath.Join(root, "replication-keys") }

// replExec runs the replication's commands: the real programs, or on the
// fake host the fake far servers in replication.json.
func (a *App) replExec() repl.Exec {
	if a.repl.exec != nil {
		return a.repl.exec
	}
	if a.Sys.Root != "" {
		fv, _ := a.Sys.Volumes.(*system.FakeVolumes)
		return &repl.FakeExec{File: filepath.Join(a.Sys.Root, "replication.json"), Volumes: fv, Keys: a.ReplKeys()}
	}
	return repl.HostExec{Keys: a.ReplKeys()}
}

// replWhen is when a replication runs: after each scheduled snapshot of
// the share, or at its own times (its schedule, or daily at 03:00 for a
// share with no snapshot schedule to follow).
type replWhen struct {
	afterSnapshots bool
	snapEntry      system.SnapshotConfig
	schedule       system.JobSchedule
	// own is set when the run takes its own snapshot (the share has no
	// snapshot schedule).
	own bool
}

func (a *App) replWhen(e system.ReplicationConfig) replWhen {
	se, _, hasSnaps := a.snapshotEntry(e.Share)
	w := replWhen{snapEntry: se, own: !hasSnaps}
	switch {
	case e.Schedule != nil:
		w.schedule = *e.Schedule
	case hasSnaps && snap.Smallest(se) != "":
		w.afterSnapshots = true
	default:
		w.schedule = replDefaultDaily
	}
	return w
}

// periodLength is about how long a snapshot period is.
func periodLength(p string) time.Duration {
	switch p {
	case model.SnapFrequent:
		return 15 * time.Minute
	case model.SnapHourly:
		return time.Hour
	case model.SnapDaily:
		return 24 * time.Hour
	case model.SnapWeekly:
		return 7 * 24 * time.Hour
	}
	return 31 * 24 * time.Hour
}

// interval is how long the copy may normally be behind: the share's
// smallest snapshot period, or the longest gap between the next runs.
func (w replWhen) interval(now time.Time) time.Duration {
	if w.afterSnapshots {
		return periodLength(snap.Smallest(w.snapEntry))
	}
	times := sched.NextN(w.schedule, now, 8)
	var gap time.Duration
	for i := 1; i < len(times); i++ {
		gap = max(gap, times[i].Sub(times[i-1]))
	}
	if gap == 0 {
		return 24 * time.Hour
	}
	return gap
}

func (w replWhen) text() string {
	switch {
	case w.afterSnapshots:
		names := map[string]string{model.SnapFrequent: "every 15 minutes", model.SnapHourly: "hourly", model.SnapDaily: "daily",
			model.SnapWeekly: "weekly", model.SnapMonthly: "monthly"}
		var ps []string
		for _, p := range w.snapEntry.Periods() {
			ps = append(ps, names[p])
		}
		if len(ps) > 1 {
			ps = append(ps[:len(ps)-2], ps[len(ps)-2]+" and "+ps[len(ps)-1])
		}
		return "After each scheduled snapshot, " + strings.Join(ps, ", ")
	case w.own:
		return sched.Describe(w.schedule) + ", taking a snapshot first, since the share has no snapshot schedule"
	}
	return sched.Describe(w.schedule)
}

func (w replWhen) next(now time.Time) *time.Time {
	var t time.Time
	if w.afterSnapshots {
		t = snap.NextRun(w.snapEntry, now)
	} else {
		t = sched.Next(w.schedule, now)
	}
	if t.IsZero() {
		return nil
	}
	return &t
}

// --- views ---

// ReplicationScheduleView is when a replication runs.
type ReplicationScheduleView struct {
	// AfterSnapshots: it runs after each scheduled snapshot of the share.
	AfterSnapshots bool `json:"afterSnapshots"`
	// Own is set when the replication has a schedule of its own; At, Days
	// and DayOfMonth are it.
	Own        bool     `json:"own"`
	At         string   `json:"at"`
	Days       []string `json:"days"`
	DayOfMonth int      `json:"dayOfMonth"`
	// TakesSnapshot: the share has no snapshot schedule, so each run
	// takes a snapshot to send.
	TakesSnapshot bool   `json:"takesSnapshot"`
	Text          string `json:"text"`
}

// SnapshotPoint is a snapshot and when it was taken.
type SnapshotPoint struct {
	Name string     `json:"name"`
	Time *time.Time `json:"time"`
}

// ReplicationView is one replication: GET /api/replications.
type ReplicationView struct {
	Share string `json:"share"`
	// Source is "config" or "page".
	Source string                   `json:"source"`
	Target system.ReplicationTarget `json:"target"`
	// TargetText names the copy (diskyard@backup.example.com:tank/copies/media);
	// Server the far server alone, or "this server".
	TargetText string `json:"targetText"`
	Server     string `json:"server"`
	// Kind is zfs or btrfs; "" when the share's folder could not be read
	// or cannot be replicated.
	Kind     string                  `json:"kind"`
	Schedule ReplicationScheduleView `json:"schedule"`
	LimitKiB int                     `json:"limitKiB"`
	Keep     *system.SnapshotKeep    `json:"keep"`
	// LastRun is the latest run; while Running it is the run going on,
	// with its progress.
	LastRun *repl.Record `json:"lastRun"`
	Running bool         `json:"running"`
	NextRun *time.Time   `json:"nextRun"`
	// Here is the newest snapshot of the share that the copy should have;
	// There the newest snapshot on the copy at the end of the last run.
	Here  *SnapshotPoint `json:"here"`
	There *SnapshotPoint `json:"there"`
	// BehindSeconds is how far the copy is behind the share; null when
	// not known.
	BehindSeconds *int64 `json:"behindSeconds"`
	// Behind is set when that is more than twice the interval: a problem.
	Behind bool `json:"behind"`
	// Encrypted: the share is encrypted, so the copy is sent raw and
	// cannot be opened without the share's key.
	Encrypted bool `json:"encrypted"`
	// Trusted says whether the far server's host key is trusted; always
	// true for a copy on this server.
	Trusted bool `json:"trusted"`
	// StartError says why diskyard could not start the last run.
	StartError string `json:"startError"`
	// Reason says why the share cannot be replicated; "" when it can.
	Reason string `json:"reason"`
	// Problems are the replication's problems, as the alerts say them.
	Problems []string `json:"problems"`
}

// ReplicationsView is GET /api/replications.
type ReplicationsView struct {
	Replications []ReplicationView `json:"replications"`
	// SettingsError says why the replications set on the page could not
	// be read; the config's are still listed.
	SettingsError string    `json:"settingsError"`
	CheckedAt     time.Time `json:"checkedAt"`
}

// replicationsInForce is every replication in force: the config's, then
// the page's for shares the config does not name (ignoring case). page
// holds the lower-case share names whose replication is the page's. With a
// damaged settings.json the config's are still returned, with the error.
func (a *App) replicationsInForce() (list []system.ReplicationConfig, page map[string]bool, err error) {
	list = append([]system.ReplicationConfig(nil), a.Sys.Cfg.Replications...)
	page = map[string]bool{}
	d, err := a.loadSettings()
	if err != nil {
		return list, page, err
	}
	mine, err := a.pageReplicationsIn(d)
	if err != nil {
		return list, page, err
	}
	for _, e := range mine {
		if _, inConfig := a.Sys.Cfg.ReplicationEntry(e.Share); inConfig {
			continue
		}
		list = append(list, e)
		page[strings.ToLower(e.Share)] = true
	}
	return list, page, nil
}

// replicationEntry finds the replication in force of a share, ignoring
// case, and says where it is set.
func (a *App) replicationEntry(share string) (system.ReplicationConfig, string, bool) {
	if e, ok := a.Sys.Cfg.ReplicationEntry(share); ok {
		return e, SourceConfig, true
	}
	list, page, _ := a.replicationsInForce() // a damaged settings.json is reported by the alerts and the scheduler
	for _, e := range list {
		if page[strings.ToLower(e.Share)] && strings.EqualFold(e.Share, share) {
			return e, SourcePage, true
		}
	}
	return system.ReplicationConfig{}, "", false
}

// HasReplications reports whether any share has a replication in force.
func (a *App) HasReplications() bool {
	list, _, _ := a.replicationsInForce()
	return len(list) > 0
}

// replRunning reports whether a run of the share's replication is going
// on: its lock is held, or on the fake host it runs in this process.
func (a *App) replRunning(share string) bool {
	if sched.Held(a.replDir(share)) {
		return true
	}
	a.repl.mu.Lock()
	defer a.repl.mu.Unlock()
	_, ok := a.repl.fake[strings.ToLower(share)]
	return ok
}

// replLook is what one look at a replication finds: the share's folder,
// the run, the copy and how far behind it is.
type replLook struct {
	view ReplicationView
	// failed, behind and startError feed the problems.
	failed     *repl.Record
	startError string
	missing    bool
}

func (a *App) lookReplication(ctx context.Context, e system.ReplicationConfig, source string, now time.Time) (replLook, error) {
	w := a.replWhen(e)
	v := ReplicationView{Share: e.Share, Source: source, Target: e.Target, TargetText: e.Target.String(), Server: e.Target.Server(),
		LimitKiB: e.LimitKiB, Keep: e.Keep, Trusted: true, Problems: []string{}}
	v.Schedule = ReplicationScheduleView{AfterSnapshots: w.afterSnapshots, TakesSnapshot: w.own, Text: w.text(), Days: []string{}}
	if e.Schedule != nil {
		v.Schedule.Own, v.Schedule.At, v.Schedule.DayOfMonth = true, e.Schedule.At, e.Schedule.DayOfMonth
		v.Schedule.Days = append([]string{}, e.Schedule.Days...)
	}
	look := replLook{}
	dir := a.replDir(e.Share)
	running := a.replRunning(e.Share)
	v.Running = running
	rec, err := repl.ReadRecord(dir)
	if err != nil {
		return look, err
	}
	v.LastRun = repl.Effective(rec, running)
	if v.LastRun != nil {
		v.Encrypted = v.LastRun.Raw
	}
	st, err := repl.ReadScheduler(dir)
	if err != nil {
		return look, err
	}
	v.StartError = a.Sys.Scrub(st.StartError)
	look.startError = v.StartError
	if !e.Target.Local() {
		keys, err := repl.Trusted(a.ReplKeys(), e.Target.Host, e.Target.SSHPort())
		if err != nil {
			return look, err
		}
		v.Trusted = len(keys) > 0
	}
	v.NextRun = w.next(now.Local())
	cp, err := repl.ReadCopy(dir, e.Target.String())
	if err != nil {
		return look, err
	}
	if cp.Newest != "" {
		v.There = &SnapshotPoint{Name: cp.Newest, Time: cp.NewestTime}
	}
	sh, ferr := a.findShare(e.Share)
	if ferr != nil {
		var ae *Error
		if !errors.As(ferr, &ae) || ae.Code != CodeNotFound {
			return look, ferr
		}
		look.missing = true
		v.Reason = fmt.Sprintf("There is no share named %s.", e.Share)
	} else {
		v.Share = sh.Name
		a.lookHere(ctx, sh, w, &v)
	}
	// How far behind: from the newest snapshot here the copy should have
	// (now, for a share whose runs take their own), to the newest there;
	// from when diskyard first saw the replication while the copy has
	// nothing yet.
	var here time.Time
	switch {
	case w.own && v.Reason == "":
		here = now
	case v.Here != nil && v.Here.Time != nil:
		here = *v.Here.Time
	}
	var there time.Time
	switch {
	case v.There != nil && v.There.Time != nil:
		there = *v.There.Time
	case !st.Since.IsZero():
		there = st.Since
	}
	if !here.IsZero() && !there.IsZero() {
		d := max(here.Sub(there), 0)
		secs := int64(d / time.Second)
		v.BehindSeconds = &secs
		v.Behind = !running && d > 2*w.interval(now.Local())
	}
	if v.LastRun != nil && v.LastRun.Outcome == repl.OutcomeFailed {
		look.failed = v.LastRun
	}
	look.view = v
	return look, nil
}

// lookHere fills in the share's side: the kind of copy it makes, or why
// it cannot have one, and its newest scheduled snapshot.
func (a *App) lookHere(ctx context.Context, sh model.Share, w replWhen, v *ReplicationView) {
	vol, err := a.Sys.InspectFolder(ctx, sh.Path)
	if err != nil {
		v.Reason = "The share's folder could not be read: " + a.Sys.Scrub(err.Error())
		return
	}
	if why := repl.NotReplicable(vol); why != "" {
		v.Reason = a.Sys.Scrub(why)
		return
	}
	v.Kind = "zfs"
	if vol.Kind == system.KindSubvolume {
		v.Kind = "btrfs"
	}
	if why := repl.TargetMismatch(vol, v.Target); why != "" {
		v.Reason = a.Sys.Scrub(why)
		return
	}
	if w.own {
		return
	}
	list, err := a.Sys.ListSnapshots(ctx, vol)
	if err != nil {
		v.Reason = "The share's snapshots could not be listed: " + a.Sys.Scrub(err.Error())
		return
	}
	for _, s := range list {
		kind, _, ok := model.ParseSnapshotName(s.Name)
		if !ok || kind == model.SnapManual || s.Created == nil {
			continue
		}
		if v.Here == nil || s.Created.After(*v.Here.Time) {
			t := *s.Created
			v.Here = &SnapshotPoint{Name: s.Name, Time: &t}
		}
	}
}

// Replications is every replication: where it sends, when, how the last
// run went and how far behind the copy is.
func (a *App) Replications(ctx context.Context) (ReplicationsView, error) {
	list, page, ferr := a.replicationsInForce()
	out := ReplicationsView{Replications: []ReplicationView{}, CheckedAt: a.now().UTC()}
	if ferr != nil {
		out.SettingsError = a.Sys.Scrub(ferr.Error())
	}
	now := a.now()
	probs, err := a.replicationProblemsOf(ctx, list, page, now)
	if err != nil {
		return out, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	for _, l := range probs.looks {
		out.Replications = append(out.Replications, l.view)
	}
	return out, nil
}

// Replication is one share's replication.
func (a *App) Replication(ctx context.Context, share string) (ReplicationView, error) {
	e, src, ok := a.replicationEntry(share)
	if !ok {
		return ReplicationView{}, a.noReplication(share)
	}
	l, err := a.lookReplication(ctx, e, src, a.now())
	if err != nil {
		return ReplicationView{}, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	l.view.Problems = problemTexts(a.replProblems(l, src == SourcePage))
	return l.view, nil
}

func (a *App) noReplication(share string) error {
	if _, _, err := a.replicationsInForce(); err != nil {
		return err
	}
	return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("Share %s is not replicated: it has no entry in the config's \"replications\" list or on the Backups page.", share)}
}

// ReplicationHistory is a replication's last 50 runs, newest first.
func (a *App) ReplicationHistory(ctx context.Context, share string) ([]repl.Record, error) {
	e, _, ok := a.replicationEntry(share)
	if !ok {
		return nil, a.noReplication(share)
	}
	list, err := repl.ReadHistory(a.replDir(e.Share))
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return list, nil
}

// ReplicationLogView is GET /api/replications/{share}/log.
type ReplicationLogView struct {
	Share     string `json:"share"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

// ReplicationLog is the end of the latest run's log; empty when none ran.
func (a *App) ReplicationLog(ctx context.Context, share string) (ReplicationLogView, error) {
	e, _, ok := a.replicationEntry(share)
	if !ok {
		return ReplicationLogView{}, a.noReplication(share)
	}
	text, trunc, err := sched.ReadLogTail(filepath.Join(a.replDir(e.Share), repl.LogFile), jobLogTail)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return ReplicationLogView{}, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return ReplicationLogView{Share: e.Share, Text: a.Sys.Scrub(text), Truncated: trunc}, nil
}

// --- runs ---

// ReplicationTask is a run of a share's replication, for "diskyard
// replicate run-unit" (the unit) and the fake host.
func (a *App) ReplicationTask(ctx context.Context, share string) (*repl.Task, error) {
	e, _, ok := a.replicationEntry(share)
	if !ok {
		return nil, a.noReplication(share)
	}
	w := a.replWhen(e)
	t := &repl.Task{Share: e.Share, Entry: e, Scheduled: !w.own, StateDir: a.stateDir(), Host: a.Sys,
		Exec: a.replExec(), Keys: a.ReplKeys(), Now: a.now}
	if sh, err := a.findShare(e.Share); err == nil {
		t.Share, t.Path = sh.Name, sh.Path
	} else {
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != CodeNotFound {
			return nil, err
		}
	}
	return t, nil
}

// AuditReplicationRun records a run started by the schedule or by hand in
// the audit log as replication.finished, by diskyard, with its outcome.
func (a *App) AuditReplicationRun(ctx context.Context, share string, rec repl.Record, err error) {
	result := rec.Outcome
	if err != nil {
		result = outcome(err)
	}
	ctx = WithActor(ctx, Actor{Name: "diskyard", Via: "replication"})
	if lerr := a.record(ctx, "replication.finished", share, result, nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
}

// ReplicationStart is what POST /api/replications/{share}/run started.
type ReplicationStart struct {
	Share string `json:"share"`
	// Unit is the systemd unit started; "" on the fake host.
	Unit string `json:"unit"`
}

// RunReplication starts a run of the share's replication now, through its
// unit, as the scheduler does. It returns at once. Audited as
// replication.run.
func (a *App) RunReplication(ctx context.Context, share string) (ReplicationStart, error) {
	res, err := a.runReplication(ctx, share, sched.TriggerManual)
	if lerr := a.record(ctx, "replication.run", share, outcome(err), nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return res, err
}

func (a *App) runReplication(ctx context.Context, share, trigger string) (ReplicationStart, error) {
	e, _, ok := a.replicationEntry(share)
	if !ok {
		return ReplicationStart{}, a.noReplication(share)
	}
	if a.replRunning(e.Share) {
		return ReplicationStart{}, &Error{Code: CodeRunning, Msg: fmt.Sprintf("The replication of %s is running now; wait for it to finish, or stop it.", e.Share)}
	}
	if err := a.startReplication(ctx, e, trigger, ""); err != nil {
		var se *unitStartError
		if errors.As(err, &se) {
			return ReplicationStart{}, &Error{Code: CodeStartFailed, Msg: se.msg}
		}
		return ReplicationStart{}, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	out := ReplicationStart{Share: e.Share}
	if a.Sys.Root == "" {
		out.Unit = ReplicationUnit(e.Share)
	}
	return out, nil
}

// startReplication starts a run: the unit on a real host, a run in this
// process on the fake host. after is the scheduled snapshot that started
// it, if one did.
func (a *App) startReplication(ctx context.Context, e system.ReplicationConfig, trigger, after string) error {
	dir := a.replDir(e.Share)
	data := map[string]string{"share": e.Share}
	record := func(now time.Time, startErr error) error {
		s, rerr := repl.ReadScheduler(dir)
		if rerr != nil {
			s = repl.SchedulerState{}
		}
		if s.Since.IsZero() {
			s.Since = now.UTC()
		}
		s.LastStart = now.UTC()
		if after != "" {
			s.AfterSnapshot = after
		}
		s.StartError = ""
		if startErr != nil {
			s.StartError = startErr.Error()
		}
		return repl.WriteScheduler(dir, s)
	}
	if a.Sys.Root == "" {
		return a.startUnit(ctx, unitStart{what: "the replication of " + e.Share, dir: dir, kind: repl.RequestKind,
			unit: ReplicationUnit(e.Share), req: sched.Request{Trigger: trigger}, event: EventReplication, data: data, record: record})
	}
	now := a.now()
	if err := sched.WriteRequest(dir, repl.RequestKind, sched.Request{Trigger: trigger, At: now.UTC()}); err != nil {
		return err
	}
	if err := record(now, nil); err != nil {
		return err
	}
	t, err := a.ReplicationTask(ctx, e.Share)
	if err != nil {
		return err
	}
	key := strings.ToLower(e.Share)
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a.repl.mu.Lock()
	if a.repl.fake == nil {
		a.repl.fake = map[string]context.CancelFunc{}
	}
	a.repl.fake[key] = cancel
	a.repl.mu.Unlock()
	a.Publish(EventReplication, data)
	go func() {
		defer func() {
			cancel()
			a.repl.mu.Lock()
			delete(a.repl.fake, key)
			a.repl.mu.Unlock()
			a.forgetVolumes()
			a.Publish(EventReplication, data)
		}()
		rec, err := t.Run(runCtx)
		a.AuditReplicationRun(ctx, e.Share, rec, err)
	}()
	return nil
}

// StopReplication stops the run going on. What the copy received so far
// is kept: the next run goes on from there. Audited as replication.stop.
func (a *App) StopReplication(ctx context.Context, share string) error {
	err := a.stopReplication(ctx, share)
	if lerr := a.record(ctx, "replication.stop", share, outcome(err), nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return err
}

func (a *App) stopReplication(ctx context.Context, share string) error {
	e, _, ok := a.replicationEntry(share)
	if !ok {
		return a.noReplication(share)
	}
	if !a.replRunning(e.Share) {
		return invalid("The replication of %s is not running.", e.Share)
	}
	a.repl.mu.Lock()
	cancel := a.repl.fake[strings.ToLower(e.Share)]
	a.repl.mu.Unlock()
	if cancel != nil {
		cancel()
		return nil
	}
	unit := ReplicationUnit(e.Share)
	res, err := a.Sys.Runner.Run(context.WithoutCancel(ctx), "systemctl", []string{"stop", "--no-block", unit}, "")
	switch {
	case err != nil:
		return &Error{Code: CodeInternal, Msg: fmt.Sprintf("systemctl stop %s failed: %s", unit, a.Sys.Scrub(err.Error()))}
	case res.Code != 0:
		return &Error{Code: CodeStartFailed, Msg: startFailure(unit, res)}
	}
	a.Publish(EventReplication, map[string]string{"share": e.Share})
	return nil
}

// --- the scheduler ---

// RunReplications starts each replication's run when it is due: after a
// scheduled snapshot of the share, or at its own times. On a real host it
// starts diskyard-replicate@SHARE.service; on the fake host the run goes
// on in this process. "diskyard serve" and the demo run it.
func (a *App) RunReplications(ctx context.Context) {
	a.repl.mu.Lock()
	if a.repl.running {
		a.repl.mu.Unlock()
		return
	}
	a.repl.running = true
	tick := a.repl.tick
	a.repl.mu.Unlock()
	if tick <= 0 {
		tick = jobTick
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		a.scheduleReplications(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// scheduleReplications is one look at every replication.
func (a *App) scheduleReplications(ctx context.Context) {
	now := a.now()
	log := a.logger()
	list, _, ferr := a.replicationsInForce()
	msg := ""
	if ferr != nil {
		msg = a.Sys.Scrub(ferr.Error())
	}
	a.repl.mu.Lock()
	repeat := msg == a.repl.settingsErr
	a.repl.settingsErr = msg
	a.repl.mu.Unlock()
	if msg != "" && !repeat {
		log.Printf("replications set on the page are not running: %s", msg)
	}
	for _, e := range list {
		if ctx.Err() != nil {
			return
		}
		dir := a.replDir(e.Share)
		st, err := repl.ReadScheduler(dir)
		if err != nil {
			log.Printf("replication of %s: %s; move it aside to start the schedule again", e.Share, a.Sys.Scrub(err.Error()))
			continue
		}
		running := a.replRunning(e.Share)
		a.noticeReplication(e.Share, running)
		if st.Since.IsZero() {
			st.Since = now.UTC()
			if err := repl.WriteScheduler(dir, st); err != nil {
				log.Printf("replication of %s: could not save scheduler.json: %s", e.Share, a.Sys.Scrub(err.Error()))
			}
			continue
		}
		if running {
			continue
		}
		w := a.replWhen(e)
		trigger, after := "", ""
		if w.afterSnapshots {
			rec, err := snap.ReadRecord(a.snapDir(e.Share))
			if err != nil || rec == nil || rec.Finished == nil || rec.Snapshot == "" {
				continue
			}
			if rec.Outcome != snap.OutcomeOK && rec.Outcome != snap.OutcomeWarning {
				continue
			}
			if rec.Snapshot == st.AfterSnapshot || !rec.Finished.After(st.Since) {
				continue
			}
			trigger, after = repl.TriggerAfterSnapshot, rec.Snapshot
		} else {
			last := st.LastStart
			if rec, _ := repl.ReadRecord(dir); rec != nil && rec.Started.After(last) {
				last = rec.Started
			}
			due, trig := sched.Due(w.schedule, last, st.Since, now.Local())
			if !due {
				continue
			}
			trigger = trig
		}
		if err := a.startReplication(ctx, e, trigger, after); err != nil {
			log.Printf("replication of %s: %s", e.Share, a.Sys.Scrub(err.Error()))
			continue
		}
		log.Printf("replication of %s: started (%s)", e.Share, trigger)
	}
}

// noticeReplication publishes a replication event when a run looks
// different from the scheduler's last look: started, moved to another
// step or snapshot, or ended. Runs happen in another process, so this look
// is where the page learns of them. The first look only remembers.
func (a *App) noticeReplication(share string, running bool) {
	sig := fmt.Sprint(running)
	if r, err := repl.ReadRecord(a.replDir(share)); err == nil && r != nil {
		sig += fmt.Sprintf("|%s %s %s %s %v", r.Outcome, r.Step, r.Sending, r.Started.UTC().Format(time.RFC3339Nano), r.Finished != nil)
	}
	key := strings.ToLower(share)
	a.repl.mu.Lock()
	if a.repl.seen == nil {
		a.repl.seen = map[string]string{}
	}
	prev, ok := a.repl.seen[key]
	a.repl.seen[key] = sig
	a.repl.mu.Unlock()
	if ok && prev != sig {
		a.Publish(EventReplication, map[string]string{"share": share})
	}
}

// --- problems ---

type replProblemSet struct {
	looks    []replLook
	problems []keyedProblem
}

func problemTexts(list []keyedProblem) []string {
	out := []string{}
	for _, p := range list {
		out = append(out, p.Message)
	}
	return out
}

// replProblems are one replication's problems: its share is gone, its last
// run failed, its run could not be started, or the copy is more than twice
// the interval behind. A stopped run is not a problem: someone stopped it,
// and the next run goes on from there.
func (a *App) replProblems(l replLook, page bool) []keyedProblem {
	v := l.view
	var out []keyedProblem
	add := func(kind, msg string) {
		out = append(out, keyedProblem{Key: "replication:" + v.Share + ":" + kind, Message: a.Sys.Scrub(msg)})
	}
	if l.missing {
		if page {
			add("missing", fmt.Sprintf("Share %s is replicated on the page, but there is no such share; remove its replication on the Backups page or with \"diskyard replicate remove %s\".", v.Share, v.Share))
		} else {
			add("missing", fmt.Sprintf("Share %s is replicated in the config, but there is no such share; remove its entry from \"replications\" or give it the share's new name.", v.Share))
		}
		return out
	}
	if l.failed != nil {
		add("failed", fmt.Sprintf("The last replication of %s to %s failed: %s", v.Share, v.TargetText, l.failed.Result))
	}
	if l.startError != "" {
		add("start-failed", fmt.Sprintf("The replication of %s could not be started: %s", v.Share, l.startError))
	}
	if v.Behind && v.BehindSeconds != nil {
		add("behind", fmt.Sprintf("The copy of %s on %s is %s behind the share, more than twice as long as between runs. Look at its last run on the Backups page.", v.Share, v.Server, ageText(time.Duration(*v.BehindSeconds)*time.Second)))
	}
	return out
}

// ageText says a duration in the largest whole unit: 3 days, 5 hours.
func ageText(d time.Duration) string {
	plural := func(n int64, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case d >= 48*time.Hour:
		return plural(int64(d/(24*time.Hour)), "day")
	case d >= 2*time.Hour:
		return plural(int64(d/time.Hour), "hour")
	}
	return plural(int64(d/time.Minute), "minute")
}

func (a *App) replicationProblemsOf(ctx context.Context, list []system.ReplicationConfig, page map[string]bool, now time.Time) (replProblemSet, error) {
	var out replProblemSet
	for _, e := range list {
		src := SourceConfig
		if page[strings.ToLower(e.Share)] {
			src = SourcePage
		}
		l, err := a.lookReplication(ctx, e, src, now)
		if err != nil {
			return out, fmt.Errorf("replication of %s: %w", e.Share, err)
		}
		probs := a.replProblems(l, src == SourcePage)
		l.view.Problems = problemTexts(probs)
		out.looks = append(out.looks, l)
		out.problems = append(out.problems, probs...)
	}
	sort.SliceStable(out.looks, func(i, j int) bool {
		return strings.ToLower(out.looks[i].view.Share) < strings.ToLower(out.looks[j].view.Share)
	})
	return out, nil
}

// replicationProblems are every replication's problems, and a settings.json
// the page's replications cannot be read from.
func (a *App) replicationProblems(ctx context.Context) ([]keyedProblem, error) {
	list, page, ferr := a.replicationsInForce()
	var out []keyedProblem
	if ferr != nil {
		out = append(out, keyedProblem{Key: "replication:settings", Message: a.Sys.Scrub("Replications set on the page are not running: " + ferr.Error())})
	}
	set, err := a.replicationProblemsOf(ctx, list, page, a.now())
	if err != nil {
		return out, err
	}
	out = append(out, set.problems...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}
