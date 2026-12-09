package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/maint"
	"diskyard/internal/sched"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// Pool maintenance: the web service never scrubs, checks or syncs. It
// reads the state files the runner writes, starts and stops the runner's
// systemd unit (diskyard-maintenance@KIND-OPERATION-POOL.service) when an
// operation is due or asked for, and turns failed or refused runs and
// errors found into problems. The runner is "diskyard pool run"
// (internal/maint), outside the sandbox: the service has no /dev/zfs and no
// CAP_SYS_ADMIN, which zpool scrub and the md sysfs write need.

// MaintUnit names the unit that runs op on a pool.
func MaintUnit(kind, op, name string) string {
	return "diskyard-maintenance@" + system.MaintInstance(kind, op, name) + ".service"
}

// maintState is App's share of pool maintenance.
type maintState struct {
	mu sync.Mutex
	// fake holds the runs pretended on the fake host, by pool key, and
	// fakeTime how long one takes (tests shorten it).
	fake     map[string]string
	fakeTime time.Duration
	// seen is the scheduler's last look at each pool's records, so it
	// publishes a storage event when a run starts, moves or ends, and
	// asks for a storage probe when one ended.
	seen    map[string]string
	running bool
	tick    time.Duration
	// tool finds zpool or snapraid; nil is system.MaintExec. Tests set it.
	tool func(string) string
}

func (a *App) maintTool(name string) string {
	if a.maint.tool != nil {
		return a.maint.tool(name)
	}
	return system.MaintExec{}.Path(name)
}

func poolKey(kind, name string) string { return kind + "-" + name }

func (a *App) maintDir(kind, name string) string { return maint.Dir(a.stateDir(), kind, name) }

// maintEntry is the "maintenance" entry for op on a pool, if any.
func (a *App) maintEntry(name, op string) (system.MaintenanceConfig, bool) {
	for _, m := range a.Sys.Cfg.Maintenance {
		if m.Pool == name && m.Operation == op {
			return m, true
		}
	}
	return system.MaintenanceConfig{Pool: name, Operation: op}, false
}

// HasMaintenance reports whether any pool maintenance is scheduled.
func (a *App) HasMaintenance() bool { return len(a.Sys.Cfg.Maintenance) > 0 }

// maintainable reports whether diskyard can maintain a pool of that kind
// with that name: the kind offers operations and the name is valid.
func maintainable(p storage.Pool) bool {
	return len(system.PoolOperations(p.Kind)) > 0 && system.ValidPoolName(p.Kind, p.Name)
}

// OperationView is one operation a pool offers, in GET /api/storage.
type OperationView struct {
	// Name is scrub, check or sync; Label says it for a button.
	Name  string `json:"name"`
	Label string `json:"label"`
	// CanStart says whether it can be started now; Reason says why not.
	CanStart bool   `json:"canStart"`
	Reason   string `json:"reason"`
	// Schedule is the "maintenance" entry's, null when it has none.
	Schedule *ScheduleView `json:"schedule"`
	NextRun  *time.Time    `json:"nextRun"`
	// NextRuns are the next three scheduled runs, NextRun first; empty
	// without a schedule.
	NextRuns []time.Time `json:"nextRuns"`
	// LastRun is the latest run, finished or not.
	LastRun *maint.Record `json:"lastRun"`
	// StartError says why diskyard could not start the last run.
	StartError string `json:"startError"`
	// Options are a SnapRAID scrub's and sync's settings, as they apply
	// (the entry's or the defaults); null for other operations.
	Options *OperationOptions `json:"options"`
}

// OperationOptions are a SnapRAID operation's settings.
type OperationOptions struct {
	ScrubPercent       *int `json:"scrubPercent,omitempty"`
	ScrubOlderThanDays *int `json:"scrubOlderThanDays,omitempty"`
	MaxDeleted         *int `json:"maxDeleted,omitempty"`
	MaxUpdated         *int `json:"maxUpdated,omitempty"`
}

// RunningView is the operation diskyard is running on a pool.
type RunningView struct {
	Operation string    `json:"operation"`
	Started   time.Time `json:"started"`
	Percent   *float64  `json:"percent"`
	Step      string    `json:"step"`
	Trigger   string    `json:"trigger"`
	By        string    `json:"by"`
	// CanStop says diskyard can stop it (it runs in its unit); StopReason
	// says how to stop it otherwise.
	CanStop    bool   `json:"canStop"`
	StopReason string `json:"stopReason"`
}

// PoolView is a pool in GET /api/storage with its maintenance.
type PoolView struct {
	storage.Pool
	// Operations are what the pool offers, in order; empty for mergerfs.
	Operations []OperationView `json:"operations"`
	// Running is the operation diskyard runs now; null when none.
	Running *RunningView `json:"running"`
	// LastRun is the newest finished run of any operation.
	LastRun *maint.Record `json:"lastRun"`
	// MaintenanceError says why the pool's maintenance state could not be
	// read; "" when it could.
	MaintenanceError string `json:"maintenanceError"`
	// Guidance says which disk guidance the Storage page offers: the
	// members to replace (failed, failing, missing) and whether it can
	// write out adding a disk.
	Guidance GuidanceOffer `json:"guidance"`
}

// GuidanceOffer is the disk guidance a pool offers.
type GuidanceOffer struct {
	Replace []string `json:"replace"` // member names; never null
	Add     bool     `json:"add"`
}

// poolState is what diskyard knows of one pool's runs.
type poolState struct {
	dir     string
	records map[string]*maint.Record // effective, by operation
	sched   maint.SchedulerState
	running string // the operation running, "" for none
	// held: a run holds the pool's lock (it may not have written its
	// record yet, so running can still be "").
	held bool
	errs []string
}

// readPool reads a pool's records. A run is running while its lock is
// held (on the fake host, while it is pretended).
func (a *App) readPool(kind, name string) poolState {
	st := poolState{dir: a.maintDir(kind, name), records: map[string]*maint.Record{}}
	var held bool
	if a.Sys.Root != "" {
		a.maint.mu.Lock()
		st.running = strings.TrimPrefix(a.maint.fake[poolKey(kind, name)], "stop:")
		a.maint.mu.Unlock()
		held = st.running != ""
	} else {
		held = sched.Held(st.dir)
	}
	var newest time.Time
	for _, op := range system.PoolOperations(kind) {
		r, err := maint.ReadRecord(st.dir, op)
		if err != nil {
			st.errs = append(st.errs, a.Sys.Scrub(err.Error()))
			continue
		}
		if r == nil {
			continue
		}
		if a.Sys.Root == "" && held && r.Outcome == maint.OutcomeRunning && r.Started.After(newest) {
			newest, st.running = r.Started, op
		}
		st.records[op] = r
	}
	for op, r := range st.records {
		st.records[op] = maint.Effective(r, held && op == st.running)
	}
	st.held = held
	s, err := maint.ReadScheduler(st.dir)
	if err != nil {
		st.errs = append(st.errs, a.Sys.Scrub(err.Error()))
	}
	st.sched = s
	return st
}

// poolViews adds each pool's maintenance to the report's pools.
func (a *App) poolViews(rep storage.Report) []PoolView {
	// The report may be minutes old; a run that ended since shows now.
	rep = a.patchStorage(rep)
	out := make([]PoolView, 0, len(rep.Pools))
	for _, p := range rep.Pools {
		v := a.poolView(p)
		v.Guidance = guidanceOffer(rep, p)
		out = append(out, v)
	}
	return out
}

func guidanceOffer(rep storage.Report, p storage.Pool) GuidanceOffer {
	g := GuidanceOffer{Replace: []string{}}
	for _, m := range p.Members {
		if storage.ReplaceNeeded(rep, p, m) && !slices.Contains(g.Replace, m.Name) {
			g.Replace = append(g.Replace, m.Name)
		}
	}
	switch p.Kind {
	case "zfs", "mdadm", "snapraid", "mergerfs":
		g.Add = true
	case "btrfs":
		g.Add = p.Mountpoint != ""
	}
	return g
}

func (a *App) poolView(p storage.Pool) PoolView {
	v := PoolView{Pool: p, Operations: []OperationView{}}
	if !maintainable(p) {
		return v
	}
	st := a.readPool(p.Kind, p.Name)
	v.MaintenanceError = strings.Join(st.errs, "; ")
	now := a.now()
	for _, op := range system.PoolOperations(p.Kind) {
		o := OperationView{Name: op, Label: maint.Label(op), LastRun: st.records[op], NextRuns: []time.Time{}}
		if e, ok := a.maintEntry(p.Name, op); ok {
			sv := scheduleView(e.Schedule)
			o.Schedule = &sv
			if t := sched.Next(e.Schedule, now.Local()); !t.IsZero() {
				o.NextRun = &t
			}
			o.NextRuns = sched.NextN(e.Schedule, now.Local(), 3)
		}
		e, _ := a.maintEntry(p.Name, op)
		switch {
		case p.Kind == system.PoolSnapRAID && op == system.OpScrub:
			pct, older := e.Percent(), e.OlderThanDays()
			o.Options = &OperationOptions{ScrubPercent: &pct, ScrubOlderThanDays: &older}
		case op == system.OpSync:
			del, upd := e.Deleted(), e.Updated()
			o.Options = &OperationOptions{MaxDeleted: &del, MaxUpdated: &upd}
		}
		o.StartError = a.Sys.Scrub(st.sched.Operations[op].StartError)
		o.Reason = a.cannotStart(p, op, st)
		o.CanStart = o.Reason == ""
		v.Operations = append(v.Operations, o)
	}
	if st.running != "" {
		if r := st.records[st.running]; r != nil {
			rv := &RunningView{Operation: st.running, Started: r.Started, Percent: r.Percent, Step: r.Step, Trigger: r.Trigger, By: r.By}
			rv.StopReason = stopReason(p, st.running, r, a.Sys.Root != "")
			rv.CanStop = rv.StopReason == ""
			v.Running = rv
		}
	}
	for _, r := range st.records {
		if r.Finished != nil && (v.LastRun == nil || r.Finished.After(*v.LastRun.Finished)) {
			v.LastRun = r
		}
	}
	return v
}

// stopReason says why diskyard cannot stop a run, "" when it can.
func stopReason(p storage.Pool, op string, r *maint.Record, fake bool) string {
	if fake || r.Unit != "" {
		return ""
	}
	return fmt.Sprintf("This %s of %s was started in a terminal (diskyard pool %s); stop it there with Ctrl-C.", op, p.Name, op)
}

// cannotStart says why op cannot be started on the pool now, "" when it
// can. It reads only what does not wake a disk: the storage report, the
// lock, md's sysfs attributes and whether the tool is installed. What only
// the run can see (SnapRAID's disks and diff) the run checks and refuses.
func (a *App) cannotStart(p storage.Pool, op string, st poolState) string {
	if st.running != "" {
		return fmt.Sprintf("A %s of %s is running; wait for it to finish.", st.running, p.Name)
	}
	if st.held {
		return fmt.Sprintf("Another operation on %s is starting; wait for it to finish.", p.Name)
	}
	fake := a.Sys.Root != ""
	switch p.Kind {
	case system.PoolZFS:
		if !fake && a.maintTool("zpool") == "" {
			return "zpool is not installed."
		}
		if c := p.LastCheck; c != nil && c.InProgress {
			if c.Kind == "rebuild" {
				return fmt.Sprintf("%s is resilvering; start a scrub when the resilver has finished.", p.Name)
			}
			return fmt.Sprintf("A scrub of %s started outside diskyard is running; let it finish, or stop it with zpool scrub -s %s.", p.Name, p.Name)
		}
		if p.State == "failed" {
			return fmt.Sprintf("%s has failed; bring the pool back before scrubbing it.", p.Name)
		}
	case system.PoolMD:
		action, err := system.ReadMDAttr(a.Sys.Root, p.Name, "sync_action")
		switch {
		case errors.Is(err, system.ErrNoMDAttr):
			return fmt.Sprintf("%s has no redundancy to check (raid0 or linear), or is not running.", p.Name)
		case err != nil:
			return "diskyard could not read the array's sync_action: " + a.Sys.Scrub(err.Error())
		case action == "check" || action == "repair":
			return fmt.Sprintf("A %s of %s started outside diskyard is running; let it finish.", action, p.Name)
		case action != "idle":
			return fmt.Sprintf("%s is busy with a %s; start a check when it has finished.", p.Name, action)
		}
		if d, err := system.ReadMDAttr(a.Sys.Root, p.Name, "degraded"); err == nil && d != "0" {
			return fmt.Sprintf("%s is degraded; replace the failed member and let it rebuild before checking it.", p.Name)
		}
	case system.PoolSnapRAID:
		if !fake && a.maintTool("snapraid") == "" {
			return "snapraid is not installed."
		}
	}
	return ""
}

// findPool finds a pool diskyard can maintain in the storage report by
// name, preferring one that offers op when names are shared across kinds.
func (a *App) findPool(ctx context.Context, name, op string) (storage.Pool, error) {
	v, err := a.Storage(ctx, false)
	if err != nil {
		return storage.Pool{}, &Error{Code: CodeInternal, Msg: "The storage report could not be read: " + err.Error()}
	}
	var found []storage.Pool
	for _, p := range v.Report.Pools {
		if p.Name == name && maintainable(p) {
			found = append(found, p)
		}
	}
	if len(found) == 0 {
		return storage.Pool{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no pool called %q that diskyard can maintain; diskyard pool list shows the ZFS pools, md arrays and SnapRAID it found.", cutName(name))}
	}
	for _, p := range found {
		if op == "" || system.OperationFits(p.Kind, op) {
			return p, nil
		}
	}
	return found[0], nil
}

// readDirNames lists a directory; a missing one is empty.
func readDirNames(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func cutName(s string) string { return sched.Cut(strings.ToValidUTF8(s, "?"), 80) }

// PoolStart is what starting an operation returns.
type PoolStart struct {
	Pool      string `json:"pool"`
	Kind      string `json:"kind"`
	Operation string `json:"operation"`
	Force     bool   `json:"force"`
	// Unit is the systemd unit started; "" on the fake host.
	Unit string `json:"unit"`
}

// StartPoolOperation starts op on the named pool now, through its unit,
// as the scheduler does, and returns at once. force is "sync anyway": only
// for a SnapRAID sync, it lets the sync pass the diff limits (never the
// "every file missing" warning). Audited as pool.scrub, pool.check,
// pool.sync or pool.sync.force. No change lock is taken: shares are not
// touched, and the pool's own lock keeps operations apart.
func (a *App) StartPoolOperation(ctx context.Context, name, op string, force bool) (PoolStart, error) {
	action := "pool." + op
	if force {
		action += ".force"
	}
	switch op {
	case system.OpScrub, system.OpCheck, system.OpSync:
	default:
		action = "pool.start"
	}
	res, err := a.startPoolOperation(ctx, name, op, force)
	if lerr := a.record(ctx, action, name, outcome(err), nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return res, err
}

func (a *App) startPoolOperation(ctx context.Context, name, op string, force bool) (PoolStart, error) {
	switch op {
	case system.OpScrub, system.OpCheck, system.OpSync:
	default:
		return PoolStart{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("%q is not a pool operation; diskyard offers scrub, check and sync.", cutName(op))}
	}
	p, err := a.findPool(ctx, name, op)
	if err != nil {
		return PoolStart{}, err
	}
	if !system.OperationFits(p.Kind, op) {
		return PoolStart{}, invalid("%s offers %s, not %s.", p.Name, strings.Join(system.PoolOperations(p.Kind), " and "), op)
	}
	if force && !(p.Kind == system.PoolSnapRAID && op == system.OpSync) {
		return PoolStart{}, invalid("Sync anyway applies only to a SnapRAID sync.")
	}
	st := a.readPool(p.Kind, p.Name)
	if st.held {
		what := "Another operation"
		if st.running != "" {
			what = "A " + st.running
		}
		return PoolStart{}, &Error{Code: CodeRunning, Msg: fmt.Sprintf("%s on %s is running; wait for it to finish.", what, p.Name)}
	}
	if reason := a.cannotStart(p, op, st); reason != "" {
		return PoolStart{}, invalid("%s", reason)
	}
	res := PoolStart{Pool: p.Name, Kind: p.Kind, Operation: op, Force: force}
	if a.Sys.Root != "" {
		a.fakeMaint(p, op, force, ActorFrom(ctx).Name)
		return res, nil
	}
	if err := a.startMaintUnit(ctx, p.Kind, p.Name, op, sched.Request{Trigger: sched.TriggerManual, By: ActorFrom(ctx).Name, Force: force}); err != nil {
		var se *unitStartError
		if errors.As(err, &se) {
			return PoolStart{}, &Error{Code: CodeStartFailed, Msg: se.msg}
		}
		return PoolStart{}, &Error{Code: CodeInternal, Msg: err.Error()}
	}
	res.Unit = MaintUnit(p.Kind, op, p.Name)
	return res, nil
}

// startMaintUnit starts the operation's unit (startUnit, shared with
// backup jobs) and records the start in the pool's scheduler.json.
func (a *App) startMaintUnit(ctx context.Context, kind, name, op string, req sched.Request) error {
	dir := a.maintDir(kind, name)
	return a.startUnit(ctx, unitStart{what: op + " of " + name, dir: dir, kind: op, unit: MaintUnit(kind, op, name),
		req: req, event: EventStorage, data: map[string]string{"pool": name},
		record: func(now time.Time, startErr error) error {
			s, rerr := maint.ReadScheduler(dir)
			if rerr != nil {
				s = maint.SchedulerState{Operations: map[string]maint.OpSchedule{}}
			}
			o := s.Operations[op]
			if o.Since.IsZero() {
				o.Since = now.UTC()
			}
			o.LastStart = now.UTC()
			o.StartError = ""
			if startErr != nil {
				o.StartError = startErr.Error()
			}
			s.Operations[op] = o
			return maint.WriteScheduler(dir, s)
		}})
}

// PoolStop is what stopping returns.
type PoolStop struct {
	Pool      string `json:"pool"`
	Operation string `json:"operation"`
	Unit      string `json:"unit"`
}

// StopPoolOperation stops the operation diskyard runs on the pool, through
// systemctl stop, which the runner turns into zpool scrub -s, idle to
// sync_action, or SIGTERM to snapraid (which saves its state). It returns
// at once. Audited as pool.stop.
func (a *App) StopPoolOperation(ctx context.Context, name string) (PoolStop, error) {
	res, err := a.stopPoolOperation(ctx, name)
	if lerr := a.record(ctx, "pool.stop", name, outcome(err), nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return res, err
}

func (a *App) stopPoolOperation(ctx context.Context, name string) (PoolStop, error) {
	p, err := a.findPool(ctx, name, "")
	if err != nil {
		return PoolStop{}, err
	}
	st := a.readPool(p.Kind, p.Name)
	if st.running == "" {
		for _, q := range a.samePools(ctx, p) {
			if s := a.readPool(q.Kind, q.Name); s.running != "" {
				p, st = q, s
				break
			}
		}
	}
	if st.running == "" {
		return PoolStop{}, invalid("diskyard is not running anything on %s.", p.Name)
	}
	r := st.records[st.running]
	res := PoolStop{Pool: p.Name, Operation: st.running}
	if a.Sys.Root != "" {
		a.maint.mu.Lock()
		if a.maint.fake[poolKey(p.Kind, p.Name)] == st.running {
			a.maint.fake[poolKey(p.Kind, p.Name)] = "stop:" + st.running
		}
		a.maint.mu.Unlock()
		return res, nil
	}
	if why := stopReason(p, st.running, r, false); why != "" {
		return PoolStop{}, invalid("%s", why)
	}
	unit := MaintUnit(p.Kind, st.running, p.Name)
	out, err := a.Sys.Runner.Run(context.WithoutCancel(ctx), "systemctl", []string{"stop", "--no-block", unit}, "")
	switch {
	case err != nil:
		return PoolStop{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("systemctl stop %s failed: %v", unit, err)}
	case out.Code != 0:
		msg := sched.Cut(strings.Join(strings.Fields(out.Stderr), " "), 300)
		return PoolStop{}, &Error{Code: CodeStartFailed, Msg: fmt.Sprintf("systemd would not stop %s: %s", unit, msg)}
	}
	a.Publish(EventStorage, map[string]string{"pool": p.Name})
	res.Unit = unit
	return res, nil
}

// samePools are the other maintainable pools sharing p's name.
func (a *App) samePools(ctx context.Context, p storage.Pool) []storage.Pool {
	v, err := a.Storage(ctx, false)
	if err != nil {
		return nil
	}
	var out []storage.Pool
	for _, q := range v.Report.Pools {
		if q.Name == p.Name && q.Kind != p.Kind && maintainable(q) {
			out = append(out, q)
		}
	}
	return out
}

// PoolHistory returns the pool's last 50 finished runs of every operation,
// newest first.
func (a *App) PoolHistory(ctx context.Context, name string) ([]maint.Record, error) {
	p, err := a.findPool(ctx, name, "")
	if err != nil {
		return nil, err
	}
	h, err := maint.ReadHistory(a.maintDir(p.Kind, p.Name))
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return h, nil
}

// PoolLogView is the end of an operation's latest log.
type PoolLogView struct {
	Pool      string `json:"pool"`
	Operation string `json:"operation"`
	// Text is the last 64 KiB at most, starting at a line.
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}

// PoolLog returns the end of the latest log of op; with op "", of the
// operation that ran last.
func (a *App) PoolLog(ctx context.Context, name, op string) (PoolLogView, error) {
	p, err := a.findPool(ctx, name, op)
	if err != nil {
		return PoolLogView{}, err
	}
	if op == "" {
		st := a.readPool(p.Kind, p.Name)
		op = system.PoolOperations(p.Kind)[0]
		var newest time.Time
		for o, r := range st.records {
			if r.Started.After(newest) {
				newest, op = r.Started, o
			}
		}
	}
	if !system.OperationFits(p.Kind, op) {
		return PoolLogView{}, invalid("%s offers %s, not %s.", p.Name, strings.Join(system.PoolOperations(p.Kind), " and "), cutName(op))
	}
	text, trunc, err := sched.ReadLogTail(filepath.Join(a.maintDir(p.Kind, p.Name), maint.LogFile(op)), jobLogTail)
	if err != nil {
		return PoolLogView{}, &Error{Code: CodeInternal, Msg: "The log could not be read: " + a.Sys.Scrub(err.Error())}
	}
	return PoolLogView{Pool: p.Name, Operation: op, Text: a.Sys.Scrub(text), Truncated: trunc}, nil
}

// PoolTask returns the runnable task for the command line ("diskyard pool
// scrub|check|sync NAME" in a terminal, "diskyard pool run INSTANCE" in the
// unit). kind "" finds the pool in the storage report.
func (a *App) PoolTask(ctx context.Context, kind, name, op string) (*maint.Task, error) {
	if kind == "" {
		p, err := a.findPool(ctx, name, op)
		if err != nil {
			return nil, err
		}
		if !system.OperationFits(p.Kind, op) {
			return nil, invalid("%s offers %s, not %s.", p.Name, strings.Join(system.PoolOperations(p.Kind), " and "), op)
		}
		kind, name = p.Kind, p.Name
	}
	e, _ := a.maintEntry(name, op)
	return &maint.Task{Kind: kind, Name: name, Op: op, Entry: e, StateDir: a.stateDir(), Root: a.Sys.Root, Exec: system.MaintExec{}}, nil
}

// patchStorage adds what diskyard's own records know to a fresh storage
// report: the last SnapRAID sync (diskyard never runs snapraid status, so
// its runs are all it knows) and the last md check (mdstat shows only one
// that is running), and, for a ZFS pool overdue for a scrub with no
// scheduled scrub, that one can be scheduled. It is applied to every fresh
// report and again to the cached one on each read of the pools
// (poolViews), so it must give the same answer applied twice, and it
// copies what it changes: the cached report is shared.
func (a *App) patchStorage(rep storage.Report) storage.Report {
	rep.Pools = append([]storage.Pool(nil), rep.Pools...)
	rep.Problems = append([]string(nil), rep.Problems...)
	rep.Alerts = append([]storage.Alert(nil), rep.Alerts...)
	for i := range rep.Pools {
		p := &rep.Pools[i]
		if !maintainable(*p) {
			continue
		}
		switch p.Kind {
		case system.PoolSnapRAID:
			st := a.readPool(p.Kind, p.Name)
			a.patchSnapraid(p, st)
		case system.PoolMD:
			if p.LastCheck != nil && p.LastCheck.InProgress {
				continue // mdstat's own view of a running check or rebuild
			}
			st := a.readPool(p.Kind, p.Name)
			if r := st.records[system.OpCheck]; r != nil && r.Finished != nil && r.Outcome != maint.OutcomeRefused {
				p.LastCheck = recordCheck("check", r)
			}
		case system.PoolZFS:
			if _, ok := a.maintEntry(p.Name, system.OpScrub); ok {
				continue
			}
			key := "pool:zfs:" + p.Name + ":scrub-overdue"
			hint := " To have diskyard scrub it every month, add a scrub of " + p.Name + " to maintenance in the config."
			for j := range rep.Alerts {
				if rep.Alerts[j].Key == key && !strings.HasSuffix(rep.Alerts[j].Text, hint) {
					text := rep.Alerts[j].Text + hint
					for k := range rep.Problems {
						if rep.Problems[k] == rep.Alerts[j].Text {
							rep.Problems[k] = text
						}
					}
					rep.Alerts[j].Text = text
				}
			}
		}
	}
	return rep
}

// recordCheck is a finished run as the storage report's last check.
func recordCheck(kind string, r *maint.Record) *storage.Check {
	c := &storage.Check{Kind: kind}
	if r.Outcome == maint.OutcomeRunning {
		c.InProgress, c.PercentDone = true, r.Percent
		return c
	}
	if r.Finished != nil {
		at := r.Finished.Format(time.RFC3339)
		c.FinishedAt = &at
	}
	if n := r.Numbers; n != nil {
		var total int64
		var known bool
		for _, p := range []*int64{n.Errors, n.MismatchCount, n.FileErrors, n.IOErrors, n.DataErrors} {
			if p != nil {
				total += *p
				known = true
			}
		}
		if known {
			c.Errors = &total
		}
	}
	return c
}

func (a *App) patchSnapraid(p *storage.Pool, st poolState) {
	sync, scrub := st.records[system.OpSync], st.records[system.OpScrub]
	done := func(r *maint.Record) bool {
		return r != nil && (r.Outcome == maint.OutcomeOK || r.Outcome == maint.OutcomeErrors)
	}
	if sync != nil && (sync.Outcome == maint.OutcomeRunning || done(sync)) {
		p.LastCheck = recordCheck("sync", sync)
	}
	when := func(r *maint.Record) string { return r.Finished.Local().Format("2006-01-02 15:04") }
	switch {
	case done(sync) && sync.Outcome == maint.OutcomeErrors, done(scrub) && scrub.Outcome == maint.OutcomeErrors:
		p.State = "degraded"
	case done(sync):
		p.State = "healthy"
	}
	var parts []string
	if done(sync) {
		parts = append(parts, "last synced by diskyard on "+when(sync))
	}
	if done(scrub) {
		parts = append(parts, "last scrubbed on "+when(scrub))
	}
	switch {
	case p.State == "degraded":
		p.Summary = "SnapRAID found errors in its last run; read that run's result below and check the disks' SMART health."
	case len(parts) > 0:
		s := strings.Join(parts, "; ")
		p.Summary = strings.ToUpper(s[:1]) + s[1:] + ". diskyard knows only the runs it made; it never runs snapraid status."
	default:
		p.Summary = "diskyard has no record of a sync; it knows only the runs it made and never runs snapraid status. Start a sync, or schedule one in the config's maintenance list."
	}
}

// maintProblems are the problems of pool maintenance: a last run that
// failed or was refused, one that found errors (ZFS scrub errors are the
// storage report's own), a start that failed, and a scheduled operation
// whose pool is missing or does not offer it. rep is the storage report
// (nil while none has been read: then only the records are looked at).
func (a *App) maintProblems(rep *storage.Report) (out []backup.Problem, err error) {
	var errs []string
	type po struct{ kind, name string }
	var pools []po
	// The pools with records, from the state directory, so a run's
	// problems do not wait for the first storage probe. A pool the report
	// (read in full) no longer has is left out: its old runs are history.
	present := map[string]bool{}
	complete := rep != nil && storageComplete(*rep)
	if rep != nil {
		for _, p := range rep.Pools {
			present[poolKey(p.Kind, p.Name)] = true
		}
	}
	names, derr := readDirNames(filepath.Join(a.stateDir(), "maintenance"))
	if derr != nil {
		errs = append(errs, a.Sys.Scrub(derr.Error()))
	}
	for _, n := range names {
		kind, name, ok := strings.Cut(n, "-")
		if !ok || !system.ValidPoolName(kind, name) || (complete && !present[n]) {
			continue
		}
		pools = append(pools, po{kind, name})
	}
	for _, p := range pools {
		st := a.readPool(p.kind, p.name)
		errs = append(errs, st.errs...)
		for _, op := range system.PoolOperations(p.kind) {
			key := "maintenance:" + p.name + ":" + op + ":"
			label := strings.ToLower(maint.Label(op))
			if r := st.records[op]; r != nil {
				switch {
				case r.Outcome == maint.OutcomeFailed || r.Outcome == maint.OutcomeRefused:
					verb := map[string]string{maint.OutcomeFailed: "failed", maint.OutcomeRefused: "was refused"}[r.Outcome]
					out = append(out, backup.Problem{Key: key + "failed",
						Message: fmt.Sprintf("The last %s of %s %s: %s", label, p.name, verb, r.Result)})
				case r.Outcome == maint.OutcomeErrors && p.kind != system.PoolZFS:
					out = append(out, backup.Problem{Key: key + "errors",
						Message: fmt.Sprintf("The last %s of %s found errors: %s", label, p.name, r.Result)})
				}
			}
			if e := st.sched.Operations[op].StartError; e != "" {
				out = append(out, backup.Problem{Key: key + "start-failed",
					Message: fmt.Sprintf("diskyard could not start the %s of %s: %s", label, p.name, a.Sys.Scrub(e))})
			}
		}
	}
	// Scheduled operations, judged only when every pool backend was read.
	if rep != nil && storageComplete(*rep) {
		for _, m := range a.Sys.Cfg.Maintenance {
			var found, fits bool
			kinds := []string{}
			for _, p := range rep.Pools {
				if p.Name == m.Pool && maintainable(p) {
					found = true
					kinds = append(kinds, p.Kind)
					fits = fits || system.OperationFits(p.Kind, m.Operation)
				}
			}
			key := "maintenance:" + m.Pool + ":" + m.Operation + ":"
			switch {
			case !found:
				out = append(out, backup.Problem{Key: key + "missing",
					Message: fmt.Sprintf("A %s of %s is scheduled, but diskyard finds no such pool; import or assemble it, or remove the entry from maintenance in the config.", m.Operation, m.Pool)})
			case !fits:
				out = append(out, backup.Problem{Key: key + "unsupported",
					Message: fmt.Sprintf("A %s of %s is scheduled, but %s is %s, which offers %s; fix the entry in maintenance in the config.", m.Operation, m.Pool, m.Pool, kinds[0], strings.Join(system.PoolOperations(kinds[0]), " and "))})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if len(errs) > 0 {
		return out, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

// storageComplete reports whether every present pool backend was read
// without error, so a pool not in the report is really not there.
func storageComplete(rep storage.Report) bool {
	for _, s := range rep.Sources {
		switch s.Name {
		case "zfs", "mdadm", "snapraid":
			if s.Available && s.Error != "" {
				return false
			}
		}
	}
	return true
}

// cachedStorage is the storage report the daemon holds, nil before the
// first probe; nothing is probed.
func (a *App) cachedStorage() *storage.Report {
	rep, _, ok := a.health.storage.peek()
	if !ok {
		return nil
	}
	return &rep
}

// reprobeStorage reads the storage report again in the background, now,
// so a finished scrub or check shows; the event for a changed report is
// published as for any probe.
func (a *App) reprobeStorage() {
	go a.rereadStorage(true)
}

// rereadStorage reads the storage report again now, whatever its age (or
// waits for the read already running); start says whether the read may
// start the disk health reader.
func (a *App) rereadStorage(start bool) {
	_, _, _ = a.health.storage.get(context.Background(), a.now, func(time.Duration) bool { return false }, storageDeadline,
		func(ctx context.Context) storage.Report { return a.readStorage(ctx, start) })
}

// RunMaintenance is the maintenance scheduler: every 30 seconds it starts
// each scheduled operation that is due, through its unit, and publishes a
// storage event when a run started, moved or ended (asking for a storage
// probe when one ended). It reads the state directory and the storage
// report the daemon already holds, never a disk. Only "diskyard serve"
// calls it; on the fake host it only notices runs.
func (a *App) RunMaintenance(ctx context.Context) {
	a.maint.mu.Lock()
	if a.maint.running {
		a.maint.mu.Unlock()
		return
	}
	a.maint.running = true
	tick := a.maint.tick
	a.maint.mu.Unlock()
	if tick <= 0 {
		tick = jobTick
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		a.scheduleMaintenance(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// scheduleMaintenance is one look at every pool.
func (a *App) scheduleMaintenance(ctx context.Context) {
	rep := a.cachedStorage()
	if rep == nil {
		if a.Sys.Root != "" || !a.HasMaintenance() {
			return
		}
		v, err := a.Storage(ctx, false)
		if err != nil {
			return
		}
		rep = &v.Report
	}
	now := a.now()
	log := a.logger()
	for _, p := range rep.Pools {
		if !maintainable(p) || ctx.Err() != nil {
			continue
		}
		st := a.readPool(p.Kind, p.Name)
		a.noticeMaint(p, st)
		if a.Sys.Root != "" || st.held {
			continue
		}
		for _, op := range system.PoolOperations(p.Kind) {
			e, ok := a.maintEntry(p.Name, op)
			if !ok {
				continue
			}
			o, known := st.sched.Operations[op]
			if !known || o.Since.IsZero() {
				o.Since = now.UTC()
				st.sched.Operations[op] = o
				if err := maint.WriteScheduler(st.dir, st.sched); err != nil {
					log.Printf("%s of %s: could not save scheduler.json: %s", op, p.Name, a.Sys.Scrub(err.Error()))
				}
				continue
			}
			last := o.LastStart
			if r := st.records[op]; r != nil && r.Started.After(last) {
				last = r.Started
			}
			due, trig := sched.Due(e.Schedule, last, o.Since, now.Local())
			if !due {
				continue
			}
			if err := a.startMaintUnit(ctx, p.Kind, p.Name, op, sched.Request{Trigger: trig}); err != nil {
				log.Printf("%s of %s: %s", op, p.Name, err)
			} else {
				log.Printf("%s of %s: started %s (%s)", op, p.Name, MaintUnit(p.Kind, op, p.Name), trig)
			}
			break // one operation per pool
		}
	}
}

// noticeMaint publishes a storage event when a pool's runs look different
// from the last look, and asks for a storage probe when a run ended. The
// first look after start only remembers.
func (a *App) noticeMaint(p storage.Pool, st poolState) {
	sig := st.running
	for _, op := range system.PoolOperations(p.Kind) {
		r := st.records[op]
		if r == nil {
			sig += "|-"
			continue
		}
		pct := -1
		if r.Percent != nil {
			pct = int(*r.Percent)
		}
		sig += fmt.Sprintf("|%s %s %s %d %s", op, r.Outcome, r.Step, pct, r.Started.UTC().Format(time.RFC3339Nano))
	}
	key := poolKey(p.Kind, p.Name)
	a.maint.mu.Lock()
	if a.maint.seen == nil {
		a.maint.seen = map[string]string{}
	}
	prev, ok := a.maint.seen[key]
	a.maint.seen[key] = sig
	a.maint.mu.Unlock()
	if !ok || prev == sig {
		return
	}
	a.Publish(EventStorage, map[string]string{"pool": p.Name})
	// Something changed and nothing runs now: a run ended.
	if st.running == "" {
		a.reprobeStorage()
	}
}

// AuditPoolRun records a run started in a terminal ("diskyard pool scrub,
// check, sync") in the audit log, as pool.<op> (pool.sync.force for sync
// anyway), with the invoker from ctx.
func (a *App) AuditPoolRun(ctx context.Context, name, op string, force bool, err error) {
	action := "pool." + op
	if force {
		action += ".force"
	}
	if lerr := a.record(ctx, action, name, outcome(err), nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
}
