package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Getting a file or folder back from a restic backup (DESIGN.md, "Restoring
// from a backup"): browse a backup's snapshots and folders, and restore one
// file or folder into a folder of a share, never over anything. It is the
// snapshot restore's twin: the web service checks the request, leaves it in
// a file and starts diskyard-backup-restore@NAME.service without waiting
// (restic may take hours, and the web service is sandboxed and may
// restart); the command line, the stdio MCP server and the fake host
// restore in their own process. One restore per backup at a time, under
// the backup's restore lock; the latest is kept in restore.json for the
// page. restic restores into a private folder inside the destination, and
// system.RestoreFromBackup puts the result in place with the same
// no-replace rename as the snapshot restore.

// BackupRestoreRecord is the latest restore from a backup, as the page
// shows it.
type BackupRestoreRecord struct {
	Backup string `json:"backup"`
	// Snapshot is the full id restic was given; ShortID its first 8.
	Snapshot string     `json:"snapshot"`
	ShortID  string     `json:"shortId"`
	Taken    *time.Time `json:"taken"`
	// Path is what was restored, as the backup holds it.
	Path string `json:"path"`
	// Kind is file, folder or link once known.
	Kind string `json:"kind"`
	// To is the folder it went into (as the host sees it), in Share.
	To    string `json:"to"`
	Share string `json:"share"`
	// Name is the name it was given there; "" until it is in place.
	Name string `json:"name"`
	// Bytes is how much it takes, from the listing; null until measured.
	Bytes *int64 `json:"bytes"`
	// Progress is what restic last said while restoring; null before.
	Progress *backup.RestoreProgress `json:"progress"`
	By       string                  `json:"by"`
	Unit     string                  `json:"unit"`
	Started  time.Time               `json:"started"`
	Finished *time.Time              `json:"finished"`
	// Outcome is running, ok or failed; Result says it in a sentence.
	Outcome string `json:"outcome"`
	Result  string `json:"result"`
	// Leftover is the private folder (its full path) a restore that was
	// killed left behind, which the next one removes; Staging is this
	// one's. Neither is shown by the API.
	Leftover string `json:"leftover,omitempty"`
	Staging  string `json:"staging,omitempty"`
	// Count is how many restores this backup has had since its restore
	// state was last cleared (the demo's limit).
	Count int `json:"count,omitempty"`
}

// backupRestoreRequest is what the web service leaves for
// diskyard-backup-restore@NAME.service.
type backupRestoreRequest struct {
	Snapshot string    `json:"snapshot"`
	Path     string    `json:"path"`
	To       string    `json:"to"`
	Actor    string    `json:"actor"`
	Via      string    `json:"via"`
	At       time.Time `json:"at"`
}

// backupStop is who asked to stop the running restore, for its result.
type backupStop struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

const backupStopFile = "stop.json"

// backupRestoreState is App's share of the restores from backups that run
// in this process (the fake host): how to stop each.
type backupRestoreState struct {
	mu     sync.Mutex
	cancel map[string]context.CancelFunc
}

// BackupRestoreUnit is the unit that restores from a backup for the web
// service.
func BackupRestoreUnit(name string) string { return "diskyard-backup-restore@" + name + ".service" }

// backupRestoreDir holds a backup's restore record, request and lock,
// beside the job's own files (and apart from verify's restore/ folder).
func (a *App) backupRestoreDir(name string) string {
	return filepath.Join(a.jobDir(name), "restore-files")
}

// byHand is what to run for each backup tool diskyard does not restore
// from, for the refusal.
var byHand = map[string]string{
	backup.KindBorg:  "borg extract (run it in an empty folder: borg extract REPOSITORY::ARCHIVE PATH)",
	backup.KindKopia: "kopia restore (kopia snapshot restore SNAPSHOT-ID TARGET)",
	backup.KindPBS:   "proxmox-backup-client restore (or the file browser in the Proxmox Backup Server web interface)",
}

var kindNames = map[string]string{backup.KindBorg: "Borg", backup.KindKopia: "Kopia", backup.KindPBS: "Proxmox Backup Server"}

// resticBackup finds a restic backup in force by name, ignoring case.
func (a *App) resticBackup(name string) (system.BackupConfig, error) {
	f, ferr := a.backups()
	for _, b := range f.list {
		if !strings.EqualFold(b.Name, name) {
			continue
		}
		if b.Kind != backup.KindRestic {
			return b, invalid("%s is a %s backup; diskyard gets files back from restic backups only. Use %s; Help has the steps.", b.Name, kindNames[b.Kind], byHand[b.Kind])
		}
		return b, nil
	}
	if ferr != nil {
		return system.BackupConfig{}, ferr
	}
	return system.BackupConfig{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no backup called %q.", name)}
}

// resticEnv is restic's environment for b and the secrets to redact.
func (a *App) resticEnv(b system.BackupConfig) (env, secrets []string, err error) {
	if err := a.makeToolDirs(b.Kind); err != nil {
		return nil, nil, err
	}
	envFile := ""
	if b.EnvFile != "" {
		envFile = a.Sys.HostPath(b.EnvFile)
	}
	env, secrets, err = backup.ResticEnv(b, envFile, filepath.Join(a.stateDir(), "cache", "restic"))
	if err != nil {
		return nil, nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return env, secrets, nil
}

// resticFailure words a restic command that did not succeed: its message,
// what to do when restic says it could not open the repository, with every
// secret of the env file redacted.
func (a *App) resticFailure(what string, res system.Result, err error, secrets []string) error {
	var msg string
	if err != nil {
		msg = strings.TrimSuffix(err.Error(), ".")
	} else {
		var lines []string
		for _, l := range strings.Split(res.Stderr, "\n") {
			if l = backup.ResticMessage(l); l != "" && len(lines) < 3 {
				lines = append(lines, strings.TrimSuffix(l, "."))
			}
		}
		if len(lines) == 0 {
			lines = []string{"no message"}
		}
		msg = fmt.Sprintf("restic %s exited with status %d: %s", what, res.Code, strings.Join(lines, "; "))
		if advice := backup.ResticAdvice(res.Stderr); advice != "" {
			msg += ". " + advice
		}
	}
	msg = sched.Cut(backup.Redact(a.Sys.Scrub(msg), secrets), 600)
	return &Error{Code: CodeInternal, Msg: "Could not read the backup: " + msg + "."}
}

// BackupSnapshotsView is GET /api/backups/{name}/snapshots.
type BackupSnapshotsView struct {
	Backup    string                  `json:"backup"`
	Snapshots []backup.ResticSnapshot `json:"snapshots"`
	// Restore is the backup's latest restore; null when none.
	Restore *BackupRestoreRecord `json:"restore"`
}

func (a *App) resticSnapshots(ctx context.Context, b system.BackupConfig) ([]backup.ResticSnapshot, []string, error) {
	env, secrets, err := a.resticEnv(b)
	if err != nil {
		return nil, nil, err
	}
	res, err := a.Sys.ResticRead(ctx, system.ResticSnapshotsArgs(b.Repository), env)
	if err != nil || res.Code != 0 {
		return nil, secrets, a.resticFailure("snapshots", res, err, secrets)
	}
	list, err := backup.ParseResticSnapshots(res.Stdout)
	if err != nil {
		return nil, secrets, &Error{Code: CodeInternal, Msg: "Could not read restic's list of snapshots: " + backup.Redact(err.Error(), secrets) + "."}
	}
	for i := range list {
		list[i].Host = backup.Redact(list[i].Host, secrets)
		for j := range list[i].Paths {
			list[i].Paths[j] = backup.Redact(list[i].Paths[j], secrets)
		}
	}
	return list, secrets, nil
}

// BackupSnapshots lists a restic backup's snapshots, newest first.
func (a *App) BackupSnapshots(ctx context.Context, name string) (BackupSnapshotsView, error) {
	b, err := a.resticBackup(name)
	if err != nil {
		return BackupSnapshotsView{}, err
	}
	list, _, err := a.resticSnapshots(ctx, b)
	if err != nil {
		return BackupSnapshotsView{}, err
	}
	rec, _ := a.LatestBackupRestore(ctx, b.Name)
	return BackupSnapshotsView{Backup: b.Name, Snapshots: list, Restore: rec}, nil
}

// OriginalFolder is where something in a backup came from, when that
// folder is still in a share: the default place to restore it to.
type OriginalFolder struct {
	Path  string `json:"path"`
	Share string `json:"share"`
}

// BackupFilesView is GET /api/backups/{name}/snapshots/{snapshot}/files.
type BackupFilesView struct {
	Backup   string     `json:"backup"`
	Snapshot string     `json:"snapshot"`
	ShortID  string     `json:"shortId"`
	Taken    *time.Time `json:"taken"`
	// Path is the folder listed, as the backup holds it.
	Path    string                 `json:"path"`
	Entries []system.SnapshotEntry `json:"entries"`
	Total   int                    `json:"total"`
	More    bool                   `json:"more"`
	// Original is this folder in the share it came from, when it is still
	// there: what is restored from here goes back to it unless another
	// folder is chosen. Null when it is not in any share now.
	Original *OriginalFolder `json:"original"`
	// Restore is the backup's latest restore; null when none.
	Restore *BackupRestoreRecord `json:"restore"`
}

// checkSnapshotID refuses anything but restic's hex ids.
func checkSnapshotID(id string) error {
	if !system.ValidResticID(id) {
		return invalid("%q is not a restic snapshot id; give one as the list of snapshots shows it.", id)
	}
	return nil
}

// BackupFiles lists one folder of one snapshot of a restic backup: folders
// first, then files, at most system.MaxSnapshotEntries.
func (a *App) BackupFiles(ctx context.Context, name, snapshot, dir string) (BackupFilesView, error) {
	b, err := a.resticBackup(name)
	if err != nil {
		return BackupFilesView{}, err
	}
	if err := checkSnapshotID(snapshot); err != nil {
		return BackupFilesView{}, err
	}
	if dir == "" {
		dir = "/"
	}
	if err := system.CheckBackupPath(dir); err != nil {
		return BackupFilesView{}, hostError(err)
	}
	env, secrets, err := a.resticEnv(b)
	if err != nil {
		return BackupFilesView{}, err
	}
	res, err := a.Sys.ResticRead(ctx, system.ResticLsArgs(b.Repository, snapshot, dir, false), env)
	if err != nil || res.Code != 0 {
		return BackupFilesView{}, a.resticFailure("ls", res, err, secrets)
	}
	ls := backup.NewLsFolder(dir)
	for _, l := range strings.Split(res.Stdout, "\n") {
		ls.Line(l)
	}
	folder, err := ls.Result()
	switch {
	case err != nil:
		return BackupFilesView{}, &Error{Code: CodeInternal, Msg: "Could not read restic's listing: " + backup.Redact(err.Error(), secrets) + "."}
	case !ls.Found:
		return BackupFilesView{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("%s is not in this snapshot of %s.", dir, b.Name)}
	case ls.Kind != system.EntryFolder:
		return BackupFilesView{}, invalid("%s is not a folder in this snapshot.", dir)
	}
	for i := range folder.Entries {
		folder.Entries[i].Name = backup.Redact(folder.Entries[i].Name, secrets)
	}
	v := BackupFilesView{Backup: b.Name, Snapshot: snapshot, ShortID: snapshot[:8], Taken: ls.Taken, Path: dir,
		Entries: folder.Entries, Total: folder.Total, More: folder.More}
	if o, ok := a.originalFolder(dir); ok {
		v.Original = &o
	}
	v.Restore, _ = a.LatestBackupRestore(ctx, b.Name)
	return v, nil
}

// shareHolding finds the share whose folder is dir or holds it, compared by
// whole components.
func (a *App) shareHolding(dir string) (string, string, bool) {
	st, err := a.load()
	if err != nil {
		return "", "", false
	}
	best, bestPath := "", ""
	for _, sh := range st.Shares {
		p := strings.TrimSuffix(sh.Path, "/")
		if (dir == p || strings.HasPrefix(dir, p+"/")) && len(p) > len(bestPath) {
			best, bestPath = sh.Name, p
		}
	}
	return best, bestPath, best != ""
}

// originalFolder is dir as a folder of a share, when a share holds it and it
// is there now, reached without a link.
func (a *App) originalFolder(dir string) (OriginalFolder, bool) {
	share, _, ok := a.shareHolding(dir)
	if !ok || a.Sys.CheckRestoreFolder(dir) != nil {
		return OriginalFolder{}, false
	}
	return OriginalFolder{Path: dir, Share: share}, true
}

// restoreDestination checks where a restore goes: to, or when empty the
// folder path came from, which must then be in a share and there now. The
// folder must be a share's folder or inside one, under the share roots, and
// reached from / without a link.
func (a *App) restoreDestination(p, to string) (OriginalFolder, error) {
	if to == "" {
		if o, ok := a.originalFolder(path.Dir(p)); ok {
			return o, nil
		}
		return OriginalFolder{}, invalid("%s is not in any share now, so %s has nowhere to go back to; choose a folder in a share to put it in.", path.Dir(p), path.Base(p))
	}
	if !strings.HasPrefix(to, "/") || filepath.Clean(to) != to || strings.ContainsRune(to, 0) || len(to) > system.MaxBackupPath {
		return OriginalFolder{}, invalid("%q is not a folder path; give a full path such as /mnt/documents.", to)
	}
	inRoots := false
	for _, r := range a.Sys.Cfg.ShareRoots {
		inRoots = inRoots || to == r || strings.HasPrefix(to, strings.TrimSuffix(r, "/")+"/")
	}
	share, _, ok := a.shareHolding(to)
	if !inRoots || !ok {
		return OriginalFolder{}, invalid("%s is not in a share; choose a folder of one of the shares to put it in.", to)
	}
	if err := a.Sys.CheckRestoreFolder(to); err != nil {
		return OriginalFolder{}, hostError(err)
	}
	return OriginalFolder{Path: to, Share: share}, nil
}

func readBackupRestore(dir string) (*BackupRestoreRecord, error) {
	p := filepath.Join(dir, restoreRecordFile)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r BackupRestoreRecord
	if err := sched.StrictJSON(data, &r); err != nil {
		return nil, fmt.Errorf("%s is damaged: %v", p, err)
	}
	return &r, nil
}

func writeBackupRestore(dir string, r BackupRestoreRecord) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, restoreRecordFile), r)
}

// effectiveBackupRestore reads a record whose restore is no longer going
// on as failed, as effectiveRestore does for a snapshot.
func (a *App) effectiveBackupRestore(dir string, r *BackupRestoreRecord) *BackupRestoreRecord {
	if r == nil || r.Outcome != RestoreRunning || sched.Held(dir) || a.now().Sub(r.Started) < restoreStartGrace {
		return r
	}
	c := *r
	c.Outcome = RestoreFailed
	c.Result = "The restore ended without finishing: diskyard or the server stopped while it ran. Nothing was put in place; restore it again."
	return &c
}

func (r *BackupRestoreRecord) public() *BackupRestoreRecord {
	if r == nil {
		return nil
	}
	c := *r
	c.Leftover, c.Staging = "", ""
	return &c
}

// LatestBackupRestore is the backup's latest restore; nil when there was
// none.
func (a *App) LatestBackupRestore(ctx context.Context, name string) (*BackupRestoreRecord, error) {
	b, err := a.resticBackup(name)
	if err != nil {
		return nil, err
	}
	dir := a.backupRestoreDir(b.Name)
	r, err := readBackupRestore(dir)
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return a.effectiveBackupRestore(dir, r).public(), nil
}

// backupRestoreTarget is the audit target: which backup, which snapshot,
// what, and where it went (the folder, or what it was put in place as).
func backupRestoreTarget(name, snapshot, p, to string) string {
	if len(snapshot) > 8 {
		snapshot = snapshot[:8]
	}
	return name + "@" + snapshot + ":" + p + " -> " + to
}

// shellQuote quotes s for a person to paste into a shell.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// StartBackupRestore restores p (a file, folder or link, as the backup
// holds it) out of snapshot (an id, or "latest") of a restic backup into
// the folder to of a share, or with to empty into the folder it came from
// when that is still in a share. Under its own name when that is free,
// else beside what is there under a name that says where it came from.
// Nothing in the share is replaced, merged into or removed.
//
// The checks are made here and refused at once. Then the web service
// starts diskyard-backup-restore@NAME.service and returns the record as
// running; the fake host restores in the background; the command line and
// stdio MCP restore before returning, with the record as it ended. The
// audit line (backup.restore) is written when it ends, or here when it is
// refused.
func (a *App) StartBackupRestore(ctx context.Context, name, snapshot, p, to string) (*BackupRestoreRecord, error) {
	rec, req, err := a.prepareBackupRestore(ctx, name, snapshot, p, to)
	if err != nil {
		backupName, where := name, to
		if rec != nil {
			backupName = rec.Backup
			if rec.To != "" {
				where = rec.To
			}
		}
		a.audit(ctx, "backup.restore", backupRestoreTarget(backupName, snapshot, p, where), err)
		return nil, err
	}
	dir := a.backupRestoreDir(rec.Backup)
	switch {
	case a.viaHelper():
		if err := sched.WriteJSON(filepath.Join(dir, restoreRequestFile), req); err != nil {
			return nil, a.failBackupStart(ctx, dir, *rec, fmt.Errorf("could not prepare the restore: %s", a.Sys.Scrub(err.Error())))
		}
		if err := a.systemctlStart(ctx, BackupRestoreUnit(rec.Backup)); err != nil {
			_ = os.Remove(filepath.Join(dir, restoreRequestFile))
			var se *unitStartError
			if errors.As(err, &se) && se.notInstalled {
				err = &unitStartError{msg: se.msg + " Or restore from a terminal on the server, as root: diskyard backup restore " +
					shellQuote(rec.Backup) + " " + rec.ShortID + " " + shellQuote(rec.Path) + " --to " + shellQuote(rec.To), notInstalled: true}
			}
			return nil, a.failBackupStart(ctx, dir, *rec, err)
		}
		a.Publish(EventBackups, map[string]string{"name": rec.Backup})
		return rec.public(), nil
	case a.Serving:
		rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		a.brestores.mu.Lock()
		if a.brestores.cancel == nil {
			a.brestores.cancel = map[string]context.CancelFunc{}
		}
		a.brestores.cancel[rec.Backup] = cancel
		a.brestores.mu.Unlock()
		go func() {
			defer func() {
				a.brestores.mu.Lock()
				delete(a.brestores.cancel, rec.Backup)
				a.brestores.mu.Unlock()
				cancel()
			}()
			_, _ = a.runBackupRestore(rctx, rec.Backup, req)
		}()
		return rec.public(), nil
	}
	done, err := a.runBackupRestore(ctx, rec.Backup, req)
	if err != nil {
		return done.public(), err
	}
	return done.public(), nil
}

// failBackupStart records a restore whose unit could not be started.
func (a *App) failBackupStart(ctx context.Context, dir string, rec BackupRestoreRecord, err error) error {
	code := CodeInternal
	var se *unitStartError
	if errors.As(err, &se) {
		code = CodeStartFailed
	}
	fin := a.now().UTC()
	rec.Finished, rec.Outcome, rec.Result = &fin, RestoreFailed, err.Error()
	if werr := writeBackupRestore(dir, rec); werr != nil {
		a.logger().Printf("restore from %s: could not save restore.json: %s", rec.Backup, a.Sys.Scrub(werr.Error()))
	}
	e := &Error{Code: code, Msg: err.Error()}
	a.audit(ctx, "backup.restore", backupRestoreTarget(rec.Backup, rec.Snapshot, rec.Path, rec.To), e)
	return e
}

// prepareBackupRestore checks a restore as a client's input and, when it
// may start, saves its record as running. rec carries the backup's name
// (and where it would go) even when refused, once they were found.
func (a *App) prepareBackupRestore(ctx context.Context, name, snapshot, p, to string) (*BackupRestoreRecord, backupRestoreRequest, error) {
	actor := ActorFrom(ctx)
	req := backupRestoreRequest{Snapshot: snapshot, Path: p, To: to, Actor: actor.Name, Via: actor.Via, At: a.now().UTC()}
	b, err := a.resticBackup(name)
	if err != nil {
		if b.Name == "" {
			return nil, req, err
		}
		return &BackupRestoreRecord{Backup: b.Name}, req, err
	}
	rec := &BackupRestoreRecord{Backup: b.Name, Snapshot: snapshot, Path: p, By: actor.Name}
	if err := system.CheckBackupPath(p); err != nil {
		return rec, req, hostError(err)
	}
	if p == "/" {
		return rec, req, invalid("Choose a file or folder in the backup to restore, not the whole backup.")
	}
	if !backup.Restorable(path.Base(p)) {
		return rec, req, invalid("The name %s is not valid UTF-8, so it cannot be restored by itself; restore the folder that holds it.", path.Base(p))
	}
	if snapshot == "latest" {
		list, _, err := a.resticSnapshots(ctx, b)
		if err != nil {
			return rec, req, err
		}
		if len(list) == 0 {
			return rec, req, invalid("%s has no snapshots yet.", b.Name)
		}
		snapshot = list[0].ID
		rec.Snapshot, req.Snapshot = snapshot, snapshot
	}
	if err := checkSnapshotID(snapshot); err != nil {
		return rec, req, err
	}
	rec.ShortID = snapshot[:8]
	dest, err := a.restoreDestination(p, to)
	if err != nil {
		return rec, req, err
	}
	rec.To, rec.Share, req.To = dest.Path, dest.Share, dest.Path
	// What is restored must be in the snapshot, and be a file, folder or
	// link: one listing of it.
	env, secrets, err := a.resticEnv(b)
	if err != nil {
		return rec, req, err
	}
	res, err := a.Sys.ResticRead(ctx, system.ResticLsArgs(b.Repository, snapshot, p, false), env)
	if err != nil || res.Code != 0 {
		return rec, req, a.resticFailure("ls", res, err, secrets)
	}
	var item backup.LsTotal
	item.Path = p
	for _, l := range strings.Split(res.Stdout, "\n") {
		item.Line(l)
	}
	switch {
	case item.Err() != nil:
		return rec, req, &Error{Code: CodeInternal, Msg: "Could not read restic's listing: " + backup.Redact(item.Err().Error(), secrets) + "."}
	case !item.Found:
		return rec, req, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("%s is not in this snapshot of %s.", p, b.Name)}
	case item.Kind == system.EntryOther:
		return rec, req, invalid("%s is not a file, folder or link (a device, pipe or socket); diskyard restores only those.", p)
	}
	rec.Kind, rec.Taken = item.Kind, item.Taken
	a.brestores.mu.Lock()
	defer a.brestores.mu.Unlock()
	dir := a.backupRestoreDir(b.Name)
	old, err := readBackupRestore(dir)
	if err != nil {
		return rec, req, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	eff := a.effectiveBackupRestore(dir, old)
	// A restore that has saved its end still holds the lock for a moment
	// while it returns; give it that moment rather than refuse.
	for i := 0; i < 40 && (eff == nil || eff.Outcome != RestoreRunning) && sched.Held(dir); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if eff != nil && eff.Outcome == RestoreRunning || sched.Held(dir) {
		return rec, req, &Error{Code: CodeRunning, Msg: fmt.Sprintf("A restore from %s is going on; wait for it to finish, or stop it, then restore again.", b.Name)}
	}
	if old != nil {
		rec.Count = old.Count
		if old.Outcome == RestoreRunning && old.Staging != "" {
			rec.Leftover = old.Staging
		} else {
			rec.Leftover = old.Leftover
		}
	}
	if a.Limits.Restores > 0 && rec.Count >= a.Limits.Restores {
		return rec, req, invalid("This demo allows %d restores from %s until the next reset.", a.Limits.Restores, b.Name)
	}
	rec.Count++
	rec.Started, rec.Outcome = a.now().UTC(), RestoreRunning
	rec.Result = fmt.Sprintf("Restoring %s from the backup.", path.Base(p))
	if a.viaHelper() {
		rec.Unit = BackupRestoreUnit(b.Name)
	}
	_ = os.Remove(filepath.Join(dir, backupStopFile))
	if err := writeBackupRestore(dir, *rec); err != nil {
		return rec, req, &Error{Code: CodeInternal, Msg: "Could not save the restore's record: " + a.Sys.Scrub(err.Error())}
	}
	return rec, req, nil
}

// BackupRestoreRun is "diskyard backup restore-run NAME", what
// diskyard-backup-restore@NAME.service runs: it takes the request the web
// service left and restores here.
func (a *App) BackupRestoreRun(ctx context.Context, name string) (*BackupRestoreRecord, error) {
	b, err := a.resticBackup(name)
	if err != nil {
		return nil, err
	}
	p := filepath.Join(a.backupRestoreDir(b.Name), restoreRequestFile)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("there is no restore to make from %s: %w", b.Name, err)
	}
	_ = os.Remove(p) // taken; a request is never made twice
	var req backupRestoreRequest
	if err := sched.StrictJSON(data, &req); err != nil {
		return nil, fmt.Errorf("the restore request is damaged: %w", err)
	}
	r, err := a.runBackupRestore(ctx, b.Name, req)
	return r.public(), err
}

// progressEvery is how often a running restore saves restic's progress.
const progressEvery = 2 * time.Second

// runBackupRestore makes one restore under the backup's restore lock,
// checking it again as a client's input, keeps its record and writes the
// audit line. The returned error is the restore's failure, also in the
// record.
func (a *App) runBackupRestore(ctx context.Context, name string, req backupRestoreRequest) (*BackupRestoreRecord, error) {
	b, err := a.resticBackup(name)
	if err != nil {
		return nil, err
	}
	dir := a.backupRestoreDir(b.Name)
	actx := WithActor(ctx, Actor{Name: req.Actor, Via: req.Via})
	unlock, err := sched.Lock(ctx, dir)
	if errors.Is(err, sched.ErrRunning) {
		return nil, &Error{Code: CodeRunning, Msg: fmt.Sprintf("A restore from %s is going on; wait for it to finish, or stop it, then restore again.", b.Name)}
	}
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: "Could not take the restore lock: " + a.Sys.Scrub(err.Error())}
	}
	defer unlock()
	defer a.Publish(EventBackups, map[string]string{"name": b.Name})
	rec := BackupRestoreRecord{Backup: b.Name, Snapshot: req.Snapshot, Path: req.Path, To: req.To, By: req.Actor, Started: a.now().UTC(), Outcome: RestoreRunning}
	if len(req.Snapshot) >= 8 {
		rec.ShortID = req.Snapshot[:8]
	}
	if old, err := readBackupRestore(dir); err == nil && old != nil {
		rec.Count, rec.Leftover, rec.Unit, rec.Share, rec.Kind, rec.Taken = old.Count, old.Leftover, old.Unit, old.Share, old.Kind, old.Taken
		if old.Outcome == RestoreRunning && old.Path == req.Path && old.Snapshot == req.Snapshot {
			rec.Started = old.Started
		}
	}
	if os.Getenv("INVOCATION_ID") != "" && a.Sys.Root == "" {
		rec.Unit = BackupRestoreUnit(b.Name)
	}
	var secrets []string
	var lastSave time.Time
	save := func() {
		lastSave = a.now()
		if err := writeBackupRestore(dir, rec); err != nil {
			a.logger().Printf("restore from %s: could not save restore.json: %s", b.Name, a.Sys.Scrub(err.Error()))
		}
	}
	finish := func(err error, placed string) (*BackupRestoreRecord, error) {
		fin := a.now().UTC()
		rec.Finished, rec.Staging = &fin, ""
		where := rec.To
		if placed != "" {
			where = placed
		}
		if err != nil {
			rec.Outcome = RestoreFailed
			var ae *Error
			errors.As(a.restoreError(err), &ae) // always an *Error
			code, msg := ae.Code, ae.Msg
			if ctx.Err() != nil {
				code, msg = CodeInternal, "The restore was stopped before it finished. Nothing was put in place."
				if st, rerr := readStop(dir); rerr == nil && st != nil && st.By != "" {
					msg = fmt.Sprintf("The restore was stopped by %s before it finished. Nothing was put in place.", st.By)
				}
			}
			rec.Result = backup.Redact(a.Sys.Scrub(msg), secrets)
			err = &Error{Code: code, Msg: rec.Result}
		}
		_ = os.Remove(filepath.Join(dir, backupStopFile))
		// The audit line first: once the record says the restore has
		// ended, its line is in the audit log.
		a.audit(actx, "backup.restore", backupRestoreTarget(b.Name, req.Snapshot, req.Path, where), err)
		save()
		a.forgetVolumes()
		return &rec, err
	}
	if err := checkSnapshotID(req.Snapshot); err != nil {
		return finish(err, "")
	}
	if err := system.CheckBackupPath(req.Path); err != nil || req.Path == "/" {
		if err == nil {
			err = invalid("Choose a file or folder in the backup to restore, not the whole backup.")
		}
		return finish(err, "")
	}
	dest, err := a.restoreDestination(req.Path, req.To)
	if err != nil {
		return finish(err, "")
	}
	rec.To, rec.Share = dest.Path, dest.Share
	if rec.Leftover != "" {
		folder, staging := filepath.Split(rec.Leftover)
		var gone *system.RestoreNotFound
		if err := a.Sys.RemoveRestoreLeftover(strings.TrimSuffix(folder, "/"), "", staging); err == nil || errors.As(err, &gone) {
			rec.Leftover = ""
		} else {
			a.logger().Printf("restore from %s: could not remove %s, which a stopped restore left: %s", b.Name, rec.Leftover, a.Sys.Scrub(err.Error()))
		}
	}
	save()
	env, secrets, err := a.resticEnv(b)
	if err != nil {
		return finish(err, "")
	}
	// How much it takes: every entry below it, from restic's listing.
	total := backup.LsTotal{Path: req.Path}
	var errLines []string
	keep := func(l string) {
		if l = backup.ResticMessage(l); l != "" {
			errLines = append(errLines, l)
			if len(errLines) > 3 {
				errLines = errLines[len(errLines)-3:]
			}
		}
	}
	code, err := a.Sys.ResticStream(ctx, system.ResticLsArgs(b.Repository, req.Snapshot, req.Path, true), env, nil, total.Line, keep)
	if err != nil || code != 0 {
		return finish(a.resticFailure("ls", system.Result{Code: code, Stderr: strings.Join(errLines, "\n")}, err, secrets), "")
	}
	switch {
	case total.Err() != nil:
		return finish(fmt.Errorf("could not read restic's listing: %w", total.Err()), "")
	case !total.Found:
		return finish(&Error{Code: CodeNotFound, Msg: fmt.Sprintf("%s is not in this snapshot of %s.", req.Path, b.Name)}, "")
	}
	rec.Kind, rec.Taken = total.Kind, total.Taken
	need := total.Bytes
	rec.Bytes = &need
	rec.Progress = &backup.RestoreProgress{BytesTotal: need, FilesTotal: total.Entries}
	save()
	a.Publish(EventBackups, map[string]string{"name": b.Name})
	var prog backup.RestoreProgress
	errLines = nil
	spec := system.BackupRestoreSpec{Folder: dest.Path, Path: req.Path, Need: need, Taken: total.Taken,
		OnStaging: func(staging string) {
			rec.Staging = filepath.Join(dest.Path, staging)
			save()
		},
		Extract: func(ctx context.Context, stage *os.File) error {
			code, err := a.Sys.ResticStream(ctx, system.ResticRestoreArgs(b.Repository, req.Snapshot, req.Path), env, []*os.File{stage},
				func(l string) {
					if prog.Line(l) {
						c := prog
						rec.Progress = &c
						// The page polls while a restore runs; no event.
						if a.now().Sub(lastSave) >= progressEvery {
							save()
						}
					}
				}, keep)
			if err != nil {
				return err
			}
			if code != 0 {
				lines := errLines
				if len(lines) == 0 && len(prog.FirstErrors) > 0 {
					lines = prog.FirstErrors
				}
				return a.resticFailure("restore", system.Result{Code: code, Stderr: strings.Join(lines, "\n")}, nil, secrets)
			}
			return nil
		}}
	if v, err := a.Sys.InspectFolder(ctx, dest.Path); err == nil {
		spec.Volume = v
	}
	done, err := a.Sys.RestoreFromBackup(ctx, spec)
	if done.Kind != "" {
		rec.Kind = done.Kind
	}
	if err != nil {
		return finish(err, "")
	}
	rec.Name, rec.Outcome = done.Final, RestoreOK
	base := path.Base(req.Path)
	if done.Final == base {
		rec.Result = fmt.Sprintf("Put %s back in %s.", base, dest.Path)
	} else {
		rec.Result = fmt.Sprintf("Put %s back in %s as %s, beside the one there now.", base, dest.Path, done.Final)
	}
	rec.Result = backup.Redact(rec.Result, secrets)
	return finish(nil, filepath.Join(dest.Path, done.Final))
}

func readStop(dir string) (*backupStop, error) {
	data, err := os.ReadFile(filepath.Join(dir, backupStopFile))
	if err != nil {
		return nil, err
	}
	var s backupStop
	if err := sched.StrictJSON(data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// StopBackupRestore stops the backup's running restore: restic is stopped
// and the private folder removed, so nothing of it is left in the share.
// Through systemd in the web service (the unit gets SIGTERM), in this
// process on the fake host.
func (a *App) StopBackupRestore(ctx context.Context, name string) (*BackupRestoreRecord, error) {
	b, err := a.resticBackup(name)
	if err != nil {
		return nil, err
	}
	dir := a.backupRestoreDir(b.Name)
	r, err := readBackupRestore(dir)
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	r = a.effectiveBackupRestore(dir, r)
	target := b.Name
	if r != nil {
		target = backupRestoreTarget(b.Name, r.Snapshot, r.Path, r.To)
	}
	if r == nil || r.Outcome != RestoreRunning {
		err := invalid("Nothing is being restored from %s.", b.Name)
		a.audit(ctx, "backup.restore.stop", target, err)
		return nil, err
	}
	if werr := sched.WriteJSON(filepath.Join(dir, backupStopFile), backupStop{By: ActorFrom(ctx).Name, At: a.now().UTC()}); werr != nil {
		a.logger().Printf("restore from %s: could not save stop.json: %s", b.Name, a.Sys.Scrub(werr.Error()))
	}
	a.brestores.mu.Lock()
	cancel := a.brestores.cancel[b.Name]
	a.brestores.mu.Unlock()
	switch {
	case cancel != nil:
		cancel()
	case a.viaHelper():
		unit := BackupRestoreUnit(b.Name)
		out, err := a.Sys.Runner.Run(context.WithoutCancel(ctx), "systemctl", []string{"stop", "--no-block", unit}, "")
		switch {
		case err != nil:
			err = &Error{Code: CodeInternal, Msg: fmt.Sprintf("systemctl stop %s failed: %v", unit, err)}
			a.audit(ctx, "backup.restore.stop", target, err)
			return nil, err
		case out.Code != 0:
			err := &Error{Code: CodeStartFailed, Msg: fmt.Sprintf("systemd would not stop %s: %s", unit, sched.Cut(strings.Join(strings.Fields(out.Stderr), " "), 300))}
			a.audit(ctx, "backup.restore.stop", target, err)
			return nil, err
		}
	default:
		err := invalid("The restore from %s runs in a terminal on the server; stop it there with Ctrl-C.", b.Name)
		a.audit(ctx, "backup.restore.stop", target, err)
		return nil, err
	}
	a.audit(ctx, "backup.restore.stop", target, nil)
	a.Publish(EventBackups, map[string]string{"name": b.Name})
	return r.public(), nil
}
