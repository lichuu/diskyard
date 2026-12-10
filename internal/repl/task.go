package repl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/sched"
	"diskyard/internal/snap"
	"diskyard/internal/system"
)

// Host is what a run needs of this server's volumes; *system.System is
// one.
type Host interface {
	InspectFolder(ctx context.Context, path string) (system.Volume, error)
	ListSnapshots(ctx context.Context, v system.Volume) ([]system.VolumeSnapshot, error)
	TakeSnapshot(ctx context.Context, v system.Volume, name string) error
	RemoveSnapshot(ctx context.Context, v system.Volume, name string) error
}

// Task is one run of one share's replication.
type Task struct {
	Share string
	// Path is the share's folder; "" when the share no longer exists.
	Path  string
	Entry system.ReplicationConfig
	// Scheduled is set when the share has a snapshot schedule: the run
	// sends its snapshots. Without one the run takes a snapshot first.
	Scheduled bool
	StateDir  string
	Host      Host
	Exec      Exec
	Keys      Keys
	// Unit is the systemd unit running the task, "" otherwise.
	Unit string
	// Out, when set, gets every log line.
	Out io.Writer
	// Now is a seam for tests; nil is the clock.
	Now func() time.Time
	// SaveEvery is how often progress is written; 0 is 2 seconds.
	SaveEvery time.Duration
}

func (t *Task) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// Dir is the replication's state directory.
func (t *Task) Dir() string { return Dir(t.StateDir, t.Share) }

// ErrBusy means another run of the share's replication holds its lock.
var ErrBusy = errors.New("busy")

// farTimeout is how long one copy-side command other than a receive may
// take.
const farTimeout = 2 * time.Minute

// WaysOut is what a person can do when the copy has changed or has
// snapshots the share lacks; the help page says more.
const WaysOut = "Two ways out: on the copy's server, roll the copy back to the last snapshot both have (this throws away what was written there since), or give this replication a new target, which diskyard then fills with a new full copy. See Help, Replication, \"The copy has changed\"."

// Run sends what the copy lacks, under the replication's lock, keeping the
// record, the copy's state and the history. err is set only when the run
// could not start at all; every other ending is in the record.
func (t *Task) Run(ctx context.Context) (Record, error) {
	if !model.ValidName(t.Share) {
		return Record{}, fmt.Errorf("%q is not a share name", t.Share)
	}
	dir := t.Dir()
	unlock, err := sched.Lock(ctx, dir)
	if errors.Is(err, sched.ErrRunning) {
		return Record{}, fmt.Errorf("%w: the replication of %s is running already (it holds %s); wait for it to finish", ErrBusy, t.Share, filepath.Join(dir, sched.LockFile))
	}
	if err != nil {
		return Record{}, fmt.Errorf("could not take the lock: %w", err)
	}
	defer unlock()
	now := t.now()
	req := sched.TakeRequest(dir, RequestKind, now)
	rec := Record{Trigger: req.Trigger, Unit: t.Unit, Started: now.UTC(), Outcome: OutcomeRunning, Step: StepLook,
		Target: t.Entry.Target.String(), Sent: []string{}, Removed: []string{}}
	log, err := sched.OpenLog(filepath.Join(dir, LogFile), t.now)
	if err != nil {
		return Record{}, fmt.Errorf("could not open the log: %w", err)
	}
	defer log.Close()
	log.Echo = t.Out
	r := &run{t: t, rec: &rec, log: log, dir: dir}
	r.save()
	log.Line("replication of %s to %s started (%s)", t.Share, rec.Target, rec.Trigger)

	r.go_(ctx)

	if rec.Outcome == OutcomeRunning {
		rec.Outcome, rec.Result = OutcomeOK, "The copy is up to date."
	}
	end := t.now()
	fin := end.UTC()
	rec.Finished = &fin
	rec.DurationSeconds = int64(end.Sub(rec.Started) / time.Second)
	rec.Result = sched.Cut(rec.Result, maxResult)
	if rec.Outcome == OutcomeOK || rec.Outcome == OutcomeWarning {
		rec.Step, rec.Sending = "", ""
	}
	log.Line("finished: %s. %s", rec.Outcome, rec.Result)
	r.save()
	if err := AppendHistory(dir, rec); err != nil {
		log.Line("could not save the history: %v", err)
	}
	return rec, nil
}

// run is one run's working state.
type run struct {
	t        *Task
	rec      *Record
	log      *sched.Log
	dir      string
	cp       Copy
	lastSave time.Time
	// sentBefore is what earlier sends of this run moved, for progress.
	sentBefore int64
	warnings   []string
	// marks are diskyard's bookmarks on the share's dataset; nil until
	// the first is made in this run.
	marks []string
}

func (r *run) save() {
	if err := WriteRecord(r.dir, *r.rec); err != nil {
		r.log.Line("could not save the record: %v", err)
	}
	r.lastSave = time.Now()
}

func (r *run) saveCopy() {
	if err := WriteCopy(r.dir, r.cp); err != nil {
		r.log.Line("could not save copy.json: %v", err)
		r.warnings = append(r.warnings, "diskyard could not save what it knows of the copy ("+err.Error()+")")
	}
}

func (r *run) fail(format string, a ...any) {
	r.rec.Outcome, r.rec.Result = OutcomeFailed, fmt.Sprintf(format, a...)
}

func (r *run) stopped(ctx context.Context) bool {
	if ctx.Err() == nil {
		return false
	}
	if r.rec.Outcome == OutcomeRunning || r.rec.Outcome == OutcomeFailed {
		r.rec.Outcome = OutcomeStopped
		if r.rec.Sending != "" {
			r.rec.Result = fmt.Sprintf("Stopped while sending %s. The next run goes on from where it stopped.", r.rec.Sending)
		} else {
			r.rec.Result = "Stopped. The next run goes on from where it stopped."
		}
	}
	return true
}

// output runs a command on this server.
func (r *run) output(ctx context.Context, c Cmd) (Out, error) {
	r.log.Line("run: %s", c)
	return r.t.Exec.Output(ctx, c, farTimeout)
}

// far runs a copy-side command, here or over SSH. err is set when ssh
// itself failed (exit 255) or the command could not run at all, worded
// for a person; any other exit is the caller's to read.
func (r *run) far(ctx context.Context, argv []string) (Out, error) {
	tg := r.t.Entry.Target
	c := Far(tg, r.t.Keys, argv)
	r.log.Line("run: %s", c)
	out, err := r.t.Exec.Output(ctx, c, farTimeout)
	if err != nil {
		return out, err
	}
	if !tg.Local() && out.Code == 255 {
		return out, errors.New(r.sshFailure(out.Stderr))
	}
	if out.Code == 127 || strings.Contains(out.Stderr, "command not found") || strings.Contains(out.Stderr, "No such file or directory") && strings.Contains(out.Stderr, "env:") {
		return out, fmt.Errorf("%s is not installed on %s, or not where diskyard looks (%s).", argv[0], tg.Server(), strings.TrimPrefix(FarPath, "PATH="))
	}
	return out, nil
}

func (r *run) sshFailure(stderr string) string {
	tg := r.t.Entry.Target
	keys, _ := Trusted(r.t.Keys, tg.Host, tg.SSHPort())
	return SSHFailure(tg, stderr, len(keys) > 0)
}

func (r *run) go_(ctx context.Context) {
	t := r.t
	if t.Path == "" {
		r.fail("Share %s no longer exists; remove its replication, or give the replication the share's new name.", t.Share)
		return
	}
	tg := t.Entry.Target
	if err := system.ValidateTarget(tg); err != nil {
		r.fail("The replication's target is not valid: %s.", strings.TrimSuffix(err.Error(), "."))
		return
	}
	v, err := t.Host.InspectFolder(ctx, t.Path)
	if err != nil {
		r.fail("Could not look at %s: %s.", t.Path, strings.TrimSuffix(err.Error(), "."))
		return
	}
	if why := NotReplicable(v); why != "" {
		r.fail("%s", why)
		return
	}
	if why := TargetMismatch(v, tg); why != "" {
		r.fail("%s", why)
		return
	}
	r.rec.Kind = "zfs"
	if v.Kind == system.KindSubvolume {
		r.rec.Kind = "btrfs"
	}
	if r.cp, err = ReadCopy(r.dir, tg.String()); err != nil {
		r.fail("Could not read what diskyard knows of the copy: %s.", err)
		return
	}
	if !t.Scheduled {
		if !r.takeOwn(ctx, v) {
			return
		}
	}
	if v.Kind == system.KindDataset {
		r.zfs(ctx, v)
	} else {
		r.btrfs(ctx, v)
	}
	if r.stopped(ctx) || r.rec.Outcome != OutcomeRunning {
		return
	}
	r.pruneOwn(ctx, v)
	r.finish()
}

// NotReplicable says why a share's folder cannot be replicated; "" when
// it can.
func NotReplicable(v system.Volume) string {
	if v.Snapshottable() {
		return ""
	}
	return fmt.Sprintf("%s is not a ZFS dataset or Btrfs subvolume of its own, so it has no snapshots to send. Replication needs one; to keep a copy of a plain folder elsewhere, add a backup instead.", v.Path)
}

// TargetMismatch says why a target does not suit the share's folder: a
// ZFS dataset's copy is a dataset, a subvolume's a folder, and a copy on
// this server is never the share itself or inside it.
func TargetMismatch(v system.Volume, tg system.ReplicationTarget) string {
	switch {
	case v.Kind == system.KindDataset && tg.Dataset == "":
		return fmt.Sprintf("%s is ZFS dataset %s, so its copy is a ZFS dataset: give the target a dataset, not a folder.", v.Path, v.Dataset)
	case v.Kind == system.KindSubvolume && tg.Path == "":
		return fmt.Sprintf("%s is a Btrfs subvolume, so its copy goes in a Btrfs folder: give the target a folder, not a dataset.", v.Path)
	}
	if !tg.Local() {
		return ""
	}
	if tg.Dataset != "" && (tg.Dataset == v.Dataset || strings.HasPrefix(tg.Dataset, v.Dataset+"/") || strings.HasPrefix(v.Dataset, tg.Dataset+"/")) {
		return fmt.Sprintf("The copy %s would be the share's own dataset %s, inside it or above it; give a dataset elsewhere, best on another pool.", tg.Dataset, v.Dataset)
	}
	if tg.Path != "" && (tg.Path == v.Path || strings.HasPrefix(tg.Path, v.Path+"/") || strings.HasPrefix(v.Path, tg.Path+"/")) {
		return fmt.Sprintf("The copy's folder %s would be the share's folder %s, inside it or above it; give a folder elsewhere, best on another disk.", tg.Path, v.Path)
	}
	return ""
}

// takeOwn takes a snapshot for a share that has no snapshot schedule,
// named as a daily scheduled one so that the snapshot pruner treats it
// like the others if the share is given a schedule later. It holds the
// share's snapshot lock while it does.
func (r *run) takeOwn(ctx context.Context, v system.Volume) bool {
	r.rec.Step = StepSnap
	r.save()
	unlock, err := sched.Lock(ctx, snap.Dir(r.t.StateDir, r.t.Share))
	if err != nil {
		r.fail("Could not take a snapshot of %s to send: a snapshot is being taken or deleted there now (%v). The next run tries again.", r.t.Share, err)
		return false
	}
	defer unlock()
	name := model.SnapshotName(model.SnapDaily, r.t.now())
	if n := len(r.cp.Taken); n > 0 && r.cp.Taken[n-1] == name {
		// A run in the same second (Run now straight after a stop) took
		// it already; send that one.
		r.log.Line("the share has no snapshot schedule: %s, which the last run took this second, is the one to send", name)
		r.rec.Taken = name
		return true
	}
	r.log.Line("the share has no snapshot schedule: taking %s", name)
	if err := r.t.Host.TakeSnapshot(ctx, v, name); err != nil {
		r.fail("Could not take a snapshot of %s to send: %s.", r.t.Share, strings.TrimSuffix(err.Error(), "."))
		return false
	}
	r.rec.Taken = name
	r.cp.Taken = append(r.cp.Taken, name)
	r.saveCopy()
	return true
}

// pruneOwn removes the snapshots earlier runs took themselves, now that a
// newer one is on the copy (and, on ZFS, a bookmark of it is here). With a
// snapshot schedule they are the pruner's, which treats them like its
// own, and are left alone.
func (r *run) pruneOwn(ctx context.Context, v system.Volume) {
	if r.t.Scheduled {
		if len(r.cp.Taken) > 0 {
			r.cp.Taken = nil
			r.saveCopy()
		}
		return
	}
	if len(r.cp.Taken) < 2 || len(r.rec.Sent) == 0 {
		return
	}
	newest := r.cp.Taken[len(r.cp.Taken)-1]
	if !r.cp.hasName(newest) {
		return
	}
	var keep []string
	for _, name := range r.cp.Taken[:len(r.cp.Taken)-1] {
		r.log.Line("removing %s, which an earlier run took", name)
		if err := r.t.Host.RemoveSnapshot(ctx, v, name); err != nil && !NotFound(err.Error()) {
			r.log.Line("could not remove %s: %v", name, err)
			r.warnings = append(r.warnings, fmt.Sprintf("could not remove %s, which an earlier run took (%s)", name, strings.TrimSuffix(err.Error(), ".")))
			keep = append(keep, name)
		}
	}
	r.cp.Taken = append(keep, newest)
	r.saveCopy()
}

func (c *Copy) hasName(name string) bool {
	for _, s := range c.Sent {
		if s.Name == name {
			return true
		}
	}
	return false
}

// finish words the result of a run that got to the end.
func (r *run) finish() {
	r.saveCopy()
	n := len(r.rec.Sent)
	var what string
	switch {
	case n == 0 && r.rec.Resumed:
		what = "Finished the interrupted send; the copy is up to date."
	case n == 0 && r.rec.Result != "":
		what = r.rec.Result
	case n == 0:
		what = "Nothing new to send; the copy is up to date."
	case n == 1:
		what = "Sent " + r.rec.Sent[0] + "; the copy is up to date."
	default:
		what = fmt.Sprintf("Sent %d snapshots, the newest %s; the copy is up to date.", n, r.rec.Sent[n-1])
	}
	if len(r.rec.Removed) > 0 {
		what += fmt.Sprintf(" Removed %s from the copy.", plural(len(r.rec.Removed), "old snapshot", "old snapshots"))
	}
	if len(r.warnings) > 0 {
		r.rec.Outcome = OutcomeWarning
		what += " But " + strings.Join(r.warnings, "; ") + "."
	} else {
		r.rec.Outcome = OutcomeOK
	}
	r.rec.Result = what
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// progress is the pipe's progress callback.
func (r *run) progress(n int64) {
	r.rec.BytesSent = r.sentBefore + n
	every := r.t.SaveEvery
	if every <= 0 {
		every = 2 * time.Second
	}
	if time.Since(r.lastSave) >= every {
		r.save()
	}
}

// pipe runs one send into the copy.
func (r *run) pipe(ctx context.Context, send Cmd, recvArgv []string) PipeResult {
	recv := Far(r.t.Entry.Target, r.t.Keys, recvArgv)
	r.log.Line("send: %s | %s", send, recv)
	res, err := Pipe(ctx, r.t.Exec, send, recv, r.t.Entry.LimitKiB, r.progress)
	if err != nil && res.CopyErr == "" {
		res.CopyErr = err.Error()
	}
	r.sentBefore += res.Bytes
	r.rec.BytesSent = r.sentBefore
	r.log.Line("moved %d bytes; send exit %d, receive exit %d", res.Bytes, res.SendCode, res.RecvCode)
	for _, l := range strings.Split(res.SendErr, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			r.log.Line("send: %s", l)
		}
	}
	for _, l := range strings.Split(res.RecvErr, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			r.log.Line("receive: %s", l)
		}
	}
	return res
}

// pipeFailure words a failed pipe.
func (r *run) pipeFailure(res PipeResult, what string) string {
	tg := r.t.Entry.Target
	low := strings.ToLower(res.RecvErr)
	switch {
	case !tg.Local() && res.RecvCode == 255:
		return r.sshFailure(res.RecvErr)
	case strings.Contains(low, "has been modified"):
		return fmt.Sprintf("The copy %s was changed on %s since the last snapshot diskyard sent (it was written to, or mounted and changed), so it refused %s and diskyard changed nothing there. %s", tg.Where(), tg.Server(), what, WaysOut)
	case strings.Contains(low, "does not match incremental source") || strings.Contains(low, "most recent snapshot"):
		return fmt.Sprintf("The copy %s on %s has a newer snapshot than the one this send starts from, so it refused %s and diskyard changed nothing there. %s", tg.Where(), tg.Server(), what, WaysOut)
	case strings.Contains(low, "already exists") || strings.Contains(low, "destination") && strings.Contains(low, "exists"):
		return fmt.Sprintf("%s on %s already has something called %s that did not come from this share, so it refused %s and diskyard changed nothing there. %s", tg.Where(), tg.Server(), r.rec.Sending, what, WaysOut)
	case strings.Contains(low, "permission denied") || strings.Contains(low, "permission") && strings.Contains(low, "receive"):
		if tg.Dataset != "" {
			return fmt.Sprintf("The account %s on %s may not receive into %s. Give it the rights with \"zfs allow -u %s create,mount,receive %s\", run on %s, as the set-up steps show.", tg.User, tg.Server(), tg.Where(), tg.User, parentOf(tg.Dataset), tg.Server())
		}
		return fmt.Sprintf("%s on %s refused %s: %s. btrfs receive needs root there.", tg.Where(), tg.Server(), what, firstLine(res.RecvErr, res.RecvCode))
	case strings.Contains(low, "cannot find parent subvolume") || strings.Contains(low, "cannot find parent"):
		return fmt.Sprintf("The copy's folder %s on %s no longer has %s, which this send builds on, so nothing was changed there; the next run looks again and starts from what both sides have.", tg.Where(), tg.Server(), "the snapshot it shared with the share")
	case res.RecvCode != 0 && res.RecvCode != -1:
		return fmt.Sprintf("Receiving %s on %s failed: %s.", what, tg.Server(), strings.TrimSuffix(firstLine(res.RecvErr, res.RecvCode), "."))
	case res.SendCode != 0:
		return fmt.Sprintf("Sending %s failed on this server: %s.", what, strings.TrimSuffix(firstLine(res.SendErr, res.SendCode), "."))
	case res.CopyErr != "":
		return fmt.Sprintf("Sending %s failed: %s.", what, res.CopyErr)
	}
	return fmt.Sprintf("Sending %s failed: the receiving side ended with exit status %d.", what, res.RecvCode)
}

func parentOf(ds string) string {
	if i := strings.LastIndex(ds, "/"); i > 0 {
		return ds[:i]
	}
	return ds
}

// --- ZFS ---

func (r *run) zfs(ctx context.Context, v system.Volume) {
	tg := r.t.Entry.Target
	ds := v.Dataset
	r.rec.Step = StepLook
	r.save()
	out, err := r.output(ctx, ZFSDataset(ds))
	if err != nil || out.Code != 0 {
		r.fail("Could not read dataset %s: %s.", ds, errText(err, out))
		return
	}
	raw := false
	if f := strings.Split(strings.TrimSpace(out.Stdout), "\t"); len(f) == 2 && f[1] != "off" && f[1] != "-" {
		raw = true
		r.rec.Raw = true
		r.log.Line("%s is encrypted (%s): sending raw; the copy cannot be opened without the key", ds, f[1])
	}
	source, ok := r.sourceList(ctx, ds)
	if !ok {
		return
	}
	probe, err := r.far(ctx, FarZFSProbe(tg.Dataset))
	if err != nil {
		r.fail("%s", err)
		return
	}
	exists := probe.Code == 0
	if !exists && !NotFound(probe.Stderr) {
		r.fail("Could not look at %s on %s: %s.", tg.Dataset, tg.Server(), strings.TrimSuffix(firstLine(probe.Stderr, probe.Code), "."))
		return
	}
	if exists {
		token, err := ParseProbe(probe.Stdout)
		if err != nil {
			r.fail("%s", err)
			return
		}
		if token != "" {
			if !r.resume(ctx, token) {
				return
			}
			if source, ok = r.sourceList(ctx, ds); !ok {
				return
			}
		}
	} else {
		// A first full receive that was interrupted leaves its partial
		// state on the dataset it was making, which then exists: so a
		// missing dataset has nothing to resume.
		r.cp.InFlight = ""
	}
	var far []ZSnap
	if exists {
		if far, ok = r.farList(ctx); !ok {
			return
		}
	}
	plan := PlanZFS(tg.Dataset, source, far, exists)
	if plan.Diverged != "" {
		r.fail("%s %s", plan.Diverged, WaysOut)
		return
	}
	if plan.Common != nil {
		r.log.Line("newest snapshot both sides have: %s", plan.Common.Full)
	}
	if len(plan.Steps) == 0 {
		r.log.Line("nothing to send")
		if len(source) == 0 || !hasMine(source) {
			r.rec.Result = "The share has no snapshot diskyard took yet, so there was nothing to send."
		}
	}
	// What zfs expects to send, for the progress shown.
	for _, s := range plan.Steps {
		if o, err := r.t.Exec.Output(ctx, ZFSSend(raw, s.Base, s.Snap.Full, true), farTimeout); err == nil && o.Code == 0 {
			r.rec.BytesTotal += ParseEstimate(o.Stdout)
		}
	}
	r.rec.Step = StepSend
	for _, s := range plan.Steps {
		r.rec.Sending = s.Snap.Name
		r.cp.InFlight = s.Snap.Name
		r.saveCopy()
		r.save()
		what := s.Snap.Name
		res := r.pipe(ctx, ZFSSend(raw, s.Base, s.Snap.Full, false), FarZFSReceive(tg.Dataset))
		if r.stopped(ctx) {
			return
		}
		if !res.OK() {
			r.fail("%s", r.pipeFailure(res, what))
			return
		}
		r.cp.InFlight = ""
		r.cp.add(Sent{Name: s.Snap.Name, ID: s.Snap.GUID, Created: s.Snap.Created})
		r.rec.Sent = append(r.rec.Sent, s.Snap.Name)
		r.saveCopy()
		r.bookmark(ctx, ds, s.Snap, source)
	}
	r.rec.Sending = ""
	if far, ok = r.farList(ctx); !ok {
		return
	}
	// A snapshot of the copy with the guid of one of diskyard's snapshots
	// here can only have come from it (a resumed receive, or a copy.json
	// that was lost): count it as sent.
	byGUID := map[string]ZSnap{}
	for _, s := range source {
		if !s.Bookmark && mine(s.Name) {
			byGUID[s.GUID] = s
		}
	}
	for _, f := range far {
		if s, ok := byGUID[f.GUID]; ok && s.Name == f.Name {
			r.cp.add(Sent{Name: f.Name, ID: f.GUID, Created: s.Created})
		}
	}
	r.noteNewest(far)
	if r.t.Entry.Keep != nil {
		r.pruneZFS(ctx, far)
	}
}

func hasMine(list []ZSnap) bool {
	for _, s := range list {
		if !s.Bookmark && mine(s.Name) {
			return true
		}
	}
	return false
}

func errText(err error, out Out) string {
	if err != nil {
		return strings.TrimSuffix(err.Error(), ".")
	}
	return strings.TrimSuffix(firstLine(out.Stderr, out.Code), ".")
}

func (r *run) sourceList(ctx context.Context, ds string) ([]ZSnap, bool) {
	out, err := r.output(ctx, ZFSSourceList(ds))
	if err != nil || out.Code != 0 {
		r.fail("Could not list the snapshots of %s: %s.", ds, errText(err, out))
		return nil, false
	}
	list, err := ParseZFSList(ds, out.Stdout)
	if err != nil {
		r.fail("%s", err)
		return nil, false
	}
	return list, true
}

func (r *run) farList(ctx context.Context) ([]ZSnap, bool) {
	tg := r.t.Entry.Target
	out, err := r.far(ctx, FarZFSList(tg.Dataset))
	if err != nil {
		r.fail("%s", err)
		return nil, false
	}
	if out.Code != 0 {
		r.fail("Could not list the snapshots of %s on %s: %s.", tg.Dataset, tg.Server(), strings.TrimSuffix(firstLine(out.Stderr, out.Code), "."))
		return nil, false
	}
	list, err := ParseZFSList(tg.Dataset, out.Stdout)
	if err != nil {
		r.fail("%s", err)
		return nil, false
	}
	return list, true
}

// resume finishes an interrupted receive from its token. A token the
// share can no longer serve (the snapshot it was sending is gone here) is
// thrown away on the copy's side with zfs receive -A, which removes only
// the partial receive, and the run goes on from what both sides have.
func (r *run) resume(ctx context.Context, token string) bool {
	tg := r.t.Entry.Target
	r.rec.Resumed = true
	r.rec.Step = StepSend
	r.rec.Sending = r.cp.InFlight
	if r.rec.Sending == "" {
		r.rec.Sending = "the interrupted snapshot"
	}
	r.log.Line("the copy has an interrupted receive: going on with it")
	if o, err := r.t.Exec.Output(ctx, ZFSResume(token, true), farTimeout); err == nil && o.Code == 0 {
		r.rec.BytesTotal += ParseEstimate(o.Stdout)
	}
	r.save()
	res := r.pipe(ctx, ZFSResume(token, false), FarZFSReceive(tg.Dataset))
	if r.stopped(ctx) {
		return false
	}
	if res.OK() {
		r.log.Line("the interrupted receive is complete")
		if r.cp.InFlight != "" {
			r.rec.Sent = append(r.rec.Sent, r.cp.InFlight)
		}
		r.cp.InFlight = ""
		r.saveCopy()
		return true
	}
	low := strings.ToLower(res.SendErr)
	if res.SendCode != 0 && (strings.Contains(low, "does not exist") || strings.Contains(low, "resume token") || strings.Contains(low, "no longer")) {
		r.log.Line("the snapshot the interrupted receive was for is gone here: throwing the partial receive away")
		out, err := r.far(ctx, FarZFSAbort(tg.Dataset))
		if err != nil {
			r.fail("%s", err)
			return false
		}
		if out.Code != 0 {
			r.fail("The interrupted receive into %s on %s could not be thrown away: %s.", tg.Dataset, tg.Server(), strings.TrimSuffix(firstLine(out.Stderr, out.Code), "."))
			return false
		}
		r.cp.InFlight = ""
		r.rec.Resumed = false
		r.saveCopy()
		return true
	}
	r.fail("%s", r.pipeFailure(res, "the rest of "+r.rec.Sending))
	return false
}

// bookmark keeps a bookmark of the snapshot just sent and removes
// diskyard's older bookmarks, so the next incremental can start from it
// even after the snapshot pruner deleted the snapshot.
func (r *run) bookmark(ctx context.Context, ds string, s ZSnap, source []ZSnap) {
	out, err := r.output(ctx, ZFSBookmark(s.Full))
	if err != nil || out.Code != 0 && !strings.Contains(out.Stderr, "exists") {
		r.log.Line("could not make a bookmark of %s: %s", s.Full, errText(err, out))
		r.warnings = append(r.warnings, fmt.Sprintf("could not keep a bookmark of %s (%s), so the next run needs that snapshot to still be here", s.Name, errText(err, out)))
		return
	}
	if r.marks == nil {
		r.marks = []string{}
		for _, b := range source {
			if b.Bookmark && mine(b.Name) {
				r.marks = append(r.marks, b.Name)
			}
		}
	}
	var keep []string
	for _, name := range r.marks {
		if name == s.Name {
			continue
		}
		if out, err := r.output(ctx, ZFSDestroy(ds+"#"+name)); err != nil || out.Code != 0 {
			r.log.Line("could not remove the old bookmark %s#%s: %s", ds, name, errText(err, out))
			keep = append(keep, name)
		}
	}
	r.marks = append(keep, s.Name)
}

func (r *run) noteNewest(far []ZSnap) {
	var newest *ZSnap
	for i := range far {
		if r.cp.HasID(far[i].GUID) || mine(far[i].Name) {
			newest = &far[i]
		}
	}
	if newest == nil {
		return
	}
	r.cp.Newest = newest.Name
	t := newest.Created
	if _, nt, ok := model.ParseSnapshotName(newest.Name); ok {
		t = nt
	}
	r.cp.NewestTime = &t
	r.rec.Snapshot, r.rec.SnapshotTime = r.cp.Newest, r.cp.NewestTime
}

func (r *run) pruneZFS(ctx context.Context, far []ZSnap) {
	tg := r.t.Entry.Target
	on := map[string]bool{}
	for _, f := range far {
		on[f.GUID] = true
	}
	r.rec.Step = StepPrune
	r.save()
	remove, refused := PruneCopy(*r.t.Entry.Keep, r.cp.Sent, on, r.cp.Newest, r.t.now())
	if refused != "" {
		r.warnings = append(r.warnings, "pruning the copy was refused: "+refused)
		return
	}
	for _, s := range remove {
		// The copy's snapshot of that name must be the one diskyard sent.
		match := false
		for _, f := range far {
			if f.Name == s.Name && f.GUID == s.ID {
				match = true
			}
		}
		if !match {
			continue
		}
		out, err := r.far(ctx, FarZFSDestroy(tg.Dataset+"@"+s.Name))
		if err != nil || out.Code != 0 {
			r.warnings = append(r.warnings, fmt.Sprintf("could not remove %s from the copy (%s)", s.Name, errText(err, out)))
			continue
		}
		r.cp.drop(s.ID)
		r.rec.Removed = append(r.rec.Removed, s.Name)
	}
	r.saveCopy()
}

// --- Btrfs ---

type bsnap struct {
	name    string
	path    string
	created time.Time
	uuid    string
}

func (r *run) btrfs(ctx context.Context, v system.Volume) {
	tg := r.t.Entry.Target
	dir := tg.Path
	r.rec.Step = StepLook
	r.save()
	top, err := r.far(ctx, FarBtrfsShow(dir))
	if err != nil {
		r.fail("%s", err)
		return
	}
	if top.Code != 0 {
		if NotFound(top.Stderr) || strings.Contains(strings.ToLower(top.Stderr), "not a btrfs subvolume") {
			r.fail("%s on %s is not a Btrfs subvolume. Make it one there with \"btrfs subvolume create %s\" (the copies are received into it), as the set-up steps show.", dir, tg.Server(), dir)
			return
		}
		r.fail("Could not look at %s on %s: %s.", dir, tg.Server(), strings.TrimSuffix(firstLine(top.Stderr, top.Code), "."))
		return
	}
	list, err := r.t.Host.ListSnapshots(ctx, v)
	if err != nil {
		r.fail("Could not list the snapshots of %s: %s.", v.Path, strings.TrimSuffix(err.Error(), "."))
		return
	}
	var src []bsnap
	for _, s := range list {
		_, t, ok := model.ParseSnapshotName(s.Name)
		if !ok {
			continue
		}
		src = append(src, bsnap{name: s.Name, path: filepath.Join(v.Path, model.BtrfsSnapDir, s.Name), created: t})
	}
	sort.SliceStable(src, func(i, j int) bool { return src[i].created.Before(src[j].created) })
	if len(src) == 0 {
		r.rec.Result = "The share has no snapshot diskyard took yet, so there was nothing to send."
		return
	}
	uuid := func(s *bsnap) bool {
		if s.uuid != "" {
			return true
		}
		out, err := r.output(ctx, BtrfsShow(s.path))
		if err != nil || out.Code != 0 {
			r.fail("Could not read snapshot %s: %s.", s.path, errText(err, out))
			return false
		}
		info := ParseBtrfsShow(out.Stdout)
		if info.UUID == "" || !info.ReadOnly {
			r.fail("%s is not a read-only snapshot, so it cannot be sent. diskyard makes its snapshots read-only; this one was changed after it was taken.", s.path)
			return false
		}
		s.uuid = info.UUID
		return true
	}
	// The newest snapshot both sides have: probe the copy's folder by
	// name, newest first, and compare its received uuid with the share's
	// snapshot's uuid.
	common := -1
	const maxProbes = 64
	probed := map[int]bool{}
	for i, probes := len(src)-1, 0; i >= 0 && probes < maxProbes; i, probes = i-1, probes+1 {
		s := &src[i]
		state, ok := r.farSubvol(ctx, s, uuid)
		if !ok {
			return
		}
		probed[i] = true
		if state == subvolSame {
			common = i
			break
		}
	}
	if common >= 0 {
		r.log.Line("newest snapshot both sides have: %s", src[common].name)
	}
	r.rec.Step = StepSend
	for i := common + 1; i < len(src); i++ {
		s := &src[i]
		if !uuid(s) {
			return
		}
		if !probed[i] {
			// Older than the 64 newest, which were looked at above.
			state, ok := r.farSubvol(ctx, s, uuid)
			if !ok {
				return
			}
			if state == subvolSame {
				r.cp.add(Sent{Name: s.name, ID: s.uuid, Created: s.created})
				common = i
				continue
			}
		}
		parent := ""
		if common >= 0 {
			parent = src[common].path
		}
		r.rec.Sending = s.name
		r.cp.InFlight = s.name
		r.saveCopy()
		r.save()
		res := r.pipe(ctx, BtrfsSend(parent, s.path), FarBtrfsReceive(dir))
		if r.stopped(ctx) {
			return
		}
		if !res.OK() {
			r.fail("%s", r.pipeFailure(res, s.name))
			return
		}
		r.cp.InFlight = ""
		r.cp.add(Sent{Name: s.name, ID: s.uuid, Created: s.created})
		r.rec.Sent = append(r.rec.Sent, s.name)
		r.saveCopy()
		common = i
	}
	r.rec.Sending = ""
	if common >= 0 {
		t := src[common].created
		r.cp.Newest, r.cp.NewestTime = src[common].name, &t
		r.rec.Snapshot, r.rec.SnapshotTime = r.cp.Newest, r.cp.NewestTime
	}
	if r.t.Entry.Keep != nil && common >= 0 {
		r.pruneBtrfs(ctx, src[common].name)
	}
}

const (
	subvolMissing = iota
	subvolSame
)

// farSubvol looks at DIR/NAME on the copy's side. A subvolume received
// from this snapshot is subvolSame; none is subvolMissing. A partial one
// left by an interrupted run of diskyard's (not read-only, no received
// uuid, the name diskyard was sending) is deleted, and is then missing.
// Anything else there is the copy having changed: the run fails and
// nothing is changed there.
func (r *run) farSubvol(ctx context.Context, s *bsnap, uuid func(*bsnap) bool) (int, bool) {
	tg := r.t.Entry.Target
	p := filepath.Join(tg.Path, s.name)
	out, err := r.far(ctx, FarBtrfsShow(p))
	if err != nil {
		r.fail("%s", err)
		return 0, false
	}
	if out.Code != 0 {
		if NotFound(out.Stderr) {
			return subvolMissing, true
		}
		r.fail("Could not look at %s on %s: %s.", p, tg.Server(), strings.TrimSuffix(firstLine(out.Stderr, out.Code), "."))
		return 0, false
	}
	if !uuid(s) {
		return 0, false
	}
	info := ParseBtrfsShow(out.Stdout)
	if info.ReceivedUUID == s.uuid && info.ReadOnly {
		return subvolSame, true
	}
	if info.ReceivedUUID == "" && !info.ReadOnly && s.name == r.cp.InFlight {
		r.log.Line("%s is what an interrupted run received of %s: deleting it to send it again", p, s.name)
		o, err := r.far(ctx, FarBtrfsDelete(p))
		if err != nil {
			r.fail("%s", err)
			return 0, false
		}
		if o.Code != 0 {
			r.fail("The part of %s an interrupted run received on %s could not be deleted: %s.", s.name, tg.Server(), strings.TrimSuffix(firstLine(o.Stderr, o.Code), "."))
			return 0, false
		}
		return subvolMissing, true
	}
	r.fail("The copy's folder %s on %s has a subvolume %s that was not received from this share's snapshot of that name (it was changed there, or came from somewhere else), so diskyard changed nothing there. %s", tg.Path, tg.Server(), s.name, WaysOut)
	return 0, false
}

func (r *run) pruneBtrfs(ctx context.Context, newest string) {
	tg := r.t.Entry.Target
	r.rec.Step = StepPrune
	r.save()
	on := map[string]bool{}
	for _, s := range r.cp.Sent {
		on[s.ID] = true
	}
	remove, refused := PruneCopy(*r.t.Entry.Keep, r.cp.Sent, on, newest, r.t.now())
	if refused != "" {
		r.warnings = append(r.warnings, "pruning the copy was refused: "+refused)
		return
	}
	for _, s := range remove {
		p := filepath.Join(tg.Path, s.Name)
		out, err := r.far(ctx, FarBtrfsShow(p))
		if err != nil {
			r.warnings = append(r.warnings, fmt.Sprintf("could not look at %s on the copy (%s)", s.Name, err))
			continue
		}
		if out.Code != 0 {
			if NotFound(out.Stderr) {
				r.cp.drop(s.ID)
			}
			continue
		}
		if ParseBtrfsShow(out.Stdout).ReceivedUUID != s.ID {
			continue // not the one diskyard sent: never touched
		}
		o, err := r.far(ctx, FarBtrfsDelete(p))
		if err != nil || o.Code != 0 {
			r.warnings = append(r.warnings, fmt.Sprintf("could not remove %s from the copy (%s)", s.Name, errText(err, o)))
			continue
		}
		r.cp.drop(s.ID)
		r.rec.Removed = append(r.rec.Removed, s.Name)
	}
	r.saveCopy()
}
