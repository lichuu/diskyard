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

	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Restoring from a snapshot (DESIGN.md, "Restoring from a snapshot"):
// browse a snapshot's folders and copy one file or folder back into the
// live share, at the same place, never over anything. A copy can take
// hours, so the web service, which is sandboxed and may restart, never
// makes it: it leaves a request and starts diskyard-restore@SHARE.service
// without waiting. The command line, the stdio MCP server and the fake
// host make it themselves. One restore per share at a time, under the
// share's restore lock; the latest is kept in restore.json for the page.

// Outcomes of a restore.
const (
	RestoreRunning = "running"
	RestoreOK      = "ok"
	RestoreFailed  = "failed"
)

// RestoreRecord is the latest restore of a share, as the page shows it.
type RestoreRecord struct {
	Share    string `json:"share"`
	Snapshot string `json:"snapshot"`
	// Taken is when the snapshot was taken; null when not known.
	Taken *time.Time `json:"taken"`
	// Path is what was restored, relative to the snapshot's top.
	Path string `json:"path"`
	// Kind is file, folder or link.
	Kind string `json:"kind"`
	// Into is the folder in the share it went back to, relative to the
	// share's folder ("" for its top).
	Into string `json:"into"`
	// Name is the name it was given there; "" until it is in place.
	Name string `json:"name"`
	// Bytes is what was copied; null until it is measured.
	Bytes *int64 `json:"bytes"`
	// By is who asked for it.
	By       string     `json:"by"`
	Unit     string     `json:"unit"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished"`
	// Outcome is running, ok or failed; Result says it in a sentence.
	Outcome string `json:"outcome"`
	Result  string `json:"result"`
	// Leftover is the private folder (relative to the share's folder) a
	// restore that was killed left behind, which the next one removes;
	// Staging is this one's. Neither is shown by the API.
	Leftover string `json:"leftover,omitempty"`
	Staging  string `json:"staging,omitempty"`
	// Count is how many restores this share has had since its state was
	// last cleared (the demo's limit).
	Count int `json:"count,omitempty"`
}

// restoreRequest is what the web service leaves for diskyard-restore@.
type restoreRequest struct {
	Snapshot string    `json:"snapshot"`
	Path     string    `json:"path"`
	Actor    string    `json:"actor"`
	Via      string    `json:"via"`
	At       time.Time `json:"at"`
}

const (
	restoreRecordFile  = "restore.json"
	restoreRequestFile = "request.json"
	// restoreStartGrace is how long a restore that was asked for may take
	// to take its lock before its record reads as failed.
	restoreStartGrace = time.Minute
)

// restoreState is App's share of the restores.
type restoreState struct {
	mu sync.Mutex
}

// RestoreUnit is the unit that makes a share's restore for the web service.
func RestoreUnit(share string) string { return "diskyard-restore@" + snapKey(share) + ".service" }

// restoreDir holds a share's restore record, request and lock.
func (a *App) restoreDir(share string) string { return filepath.Join(a.snapDir(share), "restore") }

func readRestore(dir string) (*RestoreRecord, error) {
	p := filepath.Join(dir, restoreRecordFile)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r RestoreRecord
	if err := sched.StrictJSON(data, &r); err != nil {
		return nil, fmt.Errorf("%s is damaged: %v", p, err)
	}
	return &r, nil
}

func writeRestore(dir string, r RestoreRecord) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, restoreRecordFile), r)
}

// effectiveRestore reads a record whose restore is no longer going on
// (nobody holds the lock, and it was asked for a while ago) as failed.
func (a *App) effectiveRestore(dir string, r *RestoreRecord) *RestoreRecord {
	if r == nil || r.Outcome != RestoreRunning || sched.Held(dir) || a.now().Sub(r.Started) < restoreStartGrace {
		return r
	}
	c := *r
	c.Outcome = RestoreFailed
	c.Result = "The restore was interrupted, and nothing was restored. Start it again."
	return &c
}

// public is the record as the API shows it.
func (r *RestoreRecord) public() *RestoreRecord {
	if r == nil {
		return nil
	}
	c := *r
	c.Leftover, c.Staging = "", ""
	return &c
}

// LatestRestore is the share's latest restore; nil when there was none.
func (a *App) LatestRestore(ctx context.Context, name string) (*RestoreRecord, error) {
	sh, err := a.findShare(name)
	if err != nil {
		return nil, err
	}
	dir := a.restoreDir(sh.Name)
	r, err := readRestore(dir)
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return a.effectiveRestore(dir, r).public(), nil
}

// restoreRunning reports whether a restore from snapshot (any, when "")
// of the share is going on.
func (a *App) restoreRunning(share, snapshot string) bool {
	dir := a.restoreDir(share)
	r, err := readRestore(dir)
	if err != nil || r == nil {
		return false
	}
	r = a.effectiveRestore(dir, r)
	return r.Outcome == RestoreRunning && (snapshot == "" || r.Snapshot == snapshot)
}

// SnapshotFilesView is GET /api/shares/{name}/snapshots/{snapshot}/files.
type SnapshotFilesView struct {
	Share    string     `json:"share"`
	Snapshot string     `json:"snapshot"`
	Taken    *time.Time `json:"taken"`
	// Path is the folder listed, relative to the snapshot's top.
	Path    string                 `json:"path"`
	Entries []system.SnapshotEntry `json:"entries"`
	// Total is how many entries the folder has; Entries are the first
	// ones, folders first. More is set when there are more than could be
	// counted.
	Total int  `json:"total"`
	More  bool `json:"more"`
	// Restore is the share's latest restore; null when none.
	Restore *RestoreRecord `json:"restore"`
}

// snapshotOf finds a share's folder and one of its snapshots.
func (a *App) snapshotOf(ctx context.Context, name, snapshot string) (string, system.Volume, system.VolumeSnapshot, error) {
	sh, err := a.findShare(name)
	if err != nil {
		return "", system.Volume{}, system.VolumeSnapshot{}, err
	}
	v, err := a.Sys.InspectFolder(ctx, sh.Path)
	if err != nil {
		return sh.Name, v, system.VolumeSnapshot{}, hostError(err)
	}
	if !v.Snapshottable() {
		return sh.Name, v, system.VolumeSnapshot{}, invalid("%s", a.Sys.Scrub(system.NotSnapshottable(v)))
	}
	if why := system.SnapshotsHidden(v); why != "" {
		return sh.Name, v, system.VolumeSnapshot{}, invalid("%s", a.Sys.Scrub(why))
	}
	list, err := a.Sys.ListSnapshots(ctx, v)
	if err != nil {
		return sh.Name, v, system.VolumeSnapshot{}, hostError(err)
	}
	for _, s := range list {
		if s.Name == snapshot {
			return sh.Name, v, s, nil
		}
	}
	return sh.Name, v, system.VolumeSnapshot{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("Share %s has no snapshot called %q.", sh.Name, snapshot)}
}

// restoreError maps a host error of a restore to an API error.
func (a *App) restoreError(err error) error {
	var nf *system.RestoreNotFound
	if errors.As(err, &nf) {
		return &Error{Code: CodeNotFound, Msg: a.Sys.Scrub(nf.Msg)}
	}
	var ae *Error
	if errors.As(err, &ae) {
		return err
	}
	return hostError(err)
}

// SnapshotFiles lists the folder path (relative to the snapshot's top, ""
// for the top) of one snapshot of a share: folders first, then files, at
// most system.MaxSnapshotEntries.
func (a *App) SnapshotFiles(ctx context.Context, name, snapshot, path string) (SnapshotFilesView, error) {
	share, v, s, err := a.snapshotOf(ctx, name, snapshot)
	if err != nil {
		return SnapshotFilesView{}, err
	}
	list, err := a.Sys.ListSnapshotFolder(v, snapshot, path)
	if err != nil {
		return SnapshotFilesView{}, a.restoreError(err)
	}
	out := SnapshotFilesView{Share: share, Snapshot: snapshot, Taken: s.Created, Path: path, Entries: list.Entries, Total: list.Total, More: list.More}
	dir := a.restoreDir(share)
	if r, err := readRestore(dir); err == nil {
		out.Restore = a.effectiveRestore(dir, r).public()
	}
	return out, nil
}

// restoreTarget is the audit target of a restore: share@snapshot:path, and
// where it went once it is in place.
func restoreTarget(share, snapshot, path, placed string) string {
	t := share + "@" + snapshot + ":" + path
	if placed != "" {
		t += " -> " + placed
	}
	return t
}

// StartRestore restores path (a file, folder or link, relative to the
// snapshot's top) out of a snapshot of a share into the share, at the
// same place: under its own name when that is free, else beside what is
// there under a name that says where it came from. Nothing in the share
// is replaced, merged into or removed.
//
// The checks are made here and refused at once. Then the web service
// starts diskyard-restore@SHARE.service and returns the record as running;
// the fake host copies in the background; the command line and stdio MCP
// copy before returning, with the record as it ended. The audit line
// (snapshot.restore) is written when it ends, or here when it is refused.
func (a *App) StartRestore(ctx context.Context, name, snapshot, path string) (*RestoreRecord, error) {
	rec, req, err := a.prepareRestore(ctx, name, snapshot, path)
	if err != nil {
		share := name
		if rec != nil {
			share = rec.Share
		}
		a.audit(ctx, "snapshot.restore", restoreTarget(share, snapshot, path, ""), err)
		return nil, err
	}
	share := rec.Share
	dir := a.restoreDir(share)
	switch {
	case a.viaHelper():
		if err := sched.WriteJSON(filepath.Join(dir, restoreRequestFile), req); err != nil {
			return nil, a.failStart(ctx, dir, *rec, fmt.Errorf("couldn't prepare the restore: %s", a.Sys.Scrub(err.Error())))
		}
		if err := a.systemctlStart(ctx, RestoreUnit(share)); err != nil {
			_ = os.Remove(filepath.Join(dir, restoreRequestFile))
			return nil, a.failStart(ctx, dir, *rec, err)
		}
		a.Publish(EventSnapshots, map[string]string{"share": share})
		return rec.public(), nil
	case a.Serving:
		go func() {
			_, _ = a.runRestore(context.WithoutCancel(ctx), share, req)
		}()
		return rec.public(), nil
	}
	done, err := a.runRestore(ctx, share, req)
	if err != nil {
		return nil, err
	}
	return done.public(), nil
}

// failStart records a restore whose unit could not be started.
func (a *App) failStart(ctx context.Context, dir string, rec RestoreRecord, err error) error {
	code := CodeInternal
	var se *unitStartError
	if errors.As(err, &se) {
		code = CodeStartFailed
	}
	fin := a.now().UTC()
	rec.Finished, rec.Outcome, rec.Result = &fin, RestoreFailed, err.Error()
	if werr := writeRestore(dir, rec); werr != nil {
		a.logger().Printf("restore of %s: could not save restore.json: %s", rec.Share, a.Sys.Scrub(werr.Error()))
	}
	e := &Error{Code: code, Msg: err.Error()}
	a.audit(ctx, "snapshot.restore", restoreTarget(rec.Share, rec.Snapshot, rec.Path, ""), e)
	return e
}

// prepareRestore checks a restore as a client's input and, when it may
// start, saves its record as running. rec carries the share's stored name
// even when the restore is refused, once the share was found.
func (a *App) prepareRestore(ctx context.Context, name, snapshot, path string) (*RestoreRecord, restoreRequest, error) {
	actor := ActorFrom(ctx)
	req := restoreRequest{Snapshot: snapshot, Path: path, Actor: actor.Name, Via: actor.Via, At: a.now().UTC()}
	share, v, s, err := a.snapshotOf(ctx, name, snapshot)
	if share == "" {
		return nil, req, err
	}
	rec := &RestoreRecord{Share: share, Snapshot: snapshot, Path: path, Taken: s.Created, By: actor.Name}
	if err != nil {
		return rec, req, err
	}
	if path == "" {
		return rec, req, invalid("Choose a file or folder in the snapshot to restore. A whole share can't be rolled back.")
	}
	plan, err := a.Sys.PlanRestore(system.RestoreSpec{Volume: v, Snapshot: snapshot, Path: path, Taken: s.Created})
	if err != nil {
		return rec, req, a.restoreError(err)
	}
	rec.Kind, rec.Into = plan.Kind, plan.Into
	a.restores.mu.Lock()
	defer a.restores.mu.Unlock()
	dir := a.restoreDir(share)
	old, err := readRestore(dir)
	if err != nil {
		return rec, req, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	eff := a.effectiveRestore(dir, old)
	// A restore that has saved its end still holds the lock for a moment
	// while it returns; give it that moment rather than refuse.
	for i := 0; i < 40 && (eff == nil || eff.Outcome != RestoreRunning) && sched.Held(dir); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if eff != nil && eff.Outcome == RestoreRunning || sched.Held(dir) {
		return rec, req, &Error{Code: CodeRunning, Msg: fmt.Sprintf("A restore into %s is already running. Wait for it to finish.", share)}
	}
	if old != nil {
		rec.Count = old.Count
		// A restore that was killed left its private folder behind;
		// the next run removes it.
		if old.Outcome == RestoreRunning && old.Staging != "" {
			rec.Leftover = old.Staging
		} else {
			rec.Leftover = old.Leftover
		}
	}
	if a.Limits.Restores > 0 && rec.Count >= a.Limits.Restores {
		return rec, req, invalid("This demo allows %d restores into %s until the next reset.", a.Limits.Restores, share)
	}
	rec.Count++
	rec.Started, rec.Outcome = a.now().UTC(), RestoreRunning
	rec.Result = fmt.Sprintf("Restoring %s from the snapshot.", path)
	if a.viaHelper() {
		rec.Unit = RestoreUnit(share)
	}
	if err := writeRestore(dir, *rec); err != nil {
		return rec, req, &Error{Code: CodeInternal, Msg: "Couldn't save the restore record: " + a.Sys.Scrub(err.Error())}
	}
	return rec, req, nil
}

// RestoreRun is "diskyard snapshot restore-run SHARE", what
// diskyard-restore@SHARE.service runs: it takes the request the web
// service left and makes the restore here.
func (a *App) RestoreRun(ctx context.Context, name string) (*RestoreRecord, error) {
	sh, err := a.findShare(name)
	if err != nil {
		return nil, err
	}
	p := filepath.Join(a.restoreDir(sh.Name), restoreRequestFile)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("no restore request for %s: %w", sh.Name, err)
	}
	_ = os.Remove(p) // taken; a request is never made twice
	var req restoreRequest
	if err := sched.StrictJSON(data, &req); err != nil {
		return nil, fmt.Errorf("the restore request is damaged: %w", err)
	}
	r, err := a.runRestore(ctx, sh.Name, req)
	return r.public(), err
}

// runRestore makes one restore under the share's restore lock, checking
// it again as a client's input, keeps its record and writes the audit
// line. The returned error is the restore's failure, also in the record.
func (a *App) runRestore(ctx context.Context, share string, req restoreRequest) (*RestoreRecord, error) {
	dir := a.restoreDir(share)
	actx := WithActor(ctx, Actor{Name: req.Actor, Via: req.Via})
	unlock, err := sched.Lock(ctx, dir)
	if errors.Is(err, sched.ErrRunning) {
		return nil, &Error{Code: CodeRunning, Msg: fmt.Sprintf("A restore into %s is already running. Wait for it to finish.", share)}
	}
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: "Couldn't take the restore lock: " + a.Sys.Scrub(err.Error())}
	}
	defer unlock()
	defer a.Publish(EventSnapshots, map[string]string{"share": share})
	rec := RestoreRecord{Share: share, Snapshot: req.Snapshot, Path: req.Path, By: req.Actor, Started: a.now().UTC(), Outcome: RestoreRunning}
	if old, err := readRestore(dir); err == nil && old != nil {
		rec.Count, rec.Leftover, rec.Unit = old.Count, old.Leftover, old.Unit
		if old.Outcome == RestoreRunning && old.Path == req.Path && old.Snapshot == req.Snapshot {
			rec.Started = old.Started
		}
	}
	if os.Getenv("INVOCATION_ID") != "" && a.Sys.Root == "" {
		rec.Unit = RestoreUnit(share)
	}
	save := func() {
		if err := writeRestore(dir, rec); err != nil {
			a.logger().Printf("restore of %s: could not save restore.json: %s", share, a.Sys.Scrub(err.Error()))
		}
	}
	finish := func(err error, placed string) (*RestoreRecord, error) {
		fin := a.now().UTC()
		rec.Finished, rec.Staging = &fin, ""
		if err != nil {
			rec.Outcome = RestoreFailed
			var ae *Error
			if errors.As(a.restoreError(err), &ae) {
				rec.Result, err = ae.Msg, ae
			}
		}
		save()
		a.audit(actx, "snapshot.restore", restoreTarget(share, req.Snapshot, req.Path, placed), err)
		a.forgetVolumes()
		return &rec, err
	}
	sh, v, s, err := a.snapshotOf(ctx, share, req.Snapshot)
	if err != nil {
		return finish(err, "")
	}
	rec.Share, rec.Taken = sh, s.Created
	if rec.Leftover != "" {
		into, staging := filepath.Split(rec.Leftover)
		var gone *system.RestoreNotFound
		if err := a.Sys.RemoveRestoreLeftover(v.Path, strings.TrimSuffix(into, "/"), staging); err == nil || errors.As(err, &gone) {
			rec.Leftover = ""
		} else {
			a.logger().Printf("restore of %s: could not remove %s, which a stopped restore left: %s", share, rec.Leftover, a.Sys.Scrub(err.Error()))
		}
	}
	save()
	spec := system.RestoreSpec{Volume: v, Snapshot: req.Snapshot, Path: req.Path, Taken: s.Created,
		OnStaging: func(into, staging string) {
			rec.Staging = joinRel(into, staging)
			save()
		}}
	done, err := a.Sys.Restore(ctx, spec, nil)
	rec.Kind, rec.Into = done.Kind, done.Into
	if done.Bytes > 0 || done.Kind != "" {
		b := done.Bytes
		rec.Bytes = &b
	}
	if err != nil {
		return finish(err, "")
	}
	rec.Name, rec.Outcome = done.Final, RestoreOK
	where := "the top of " + sh
	if done.Into != "" {
		where = done.Into
	}
	if done.Final == done.Name {
		rec.Result = fmt.Sprintf("Restored %s to %s.", done.Name, where)
	} else {
		rec.Result = fmt.Sprintf("Restored %s to %s as %s, next to the existing one.", done.Name, where, done.Final)
	}
	return finish(nil, joinRel(done.Into, done.Final))
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}
