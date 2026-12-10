// Package app holds the operations the UI offers. Every change goes through
// the same steps: lock, check revision, validate, check the host, apply, save.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"

	"diskyard/internal/clients"
	"diskyard/internal/model"
	"diskyard/internal/render"
	"diskyard/internal/storage"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// Error codes the web layer turns into HTTP statuses (see DESIGN.md).
const (
	CodeInvalid  = "invalid"
	CodeStale    = "stale"
	CodeInUse    = "in_use"
	CodeNotFound = "not_found"
	CodeInternal = "internal"
	// CodeBusy means another process held the change lock too long.
	CodeBusy = "busy"
)

// Error is a failure whose message is safe to show to the admin as is.
type Error struct {
	Code string
	Msg  string
	// Detail is an optional machine-readable hint for the client, such as
	// {"missingFolder": "/mnt/new"}; nil for none.
	Detail any
}

func (e *Error) Error() string { return e.Msg }

func invalid(format string, a ...any) error {
	return &Error{Code: CodeInvalid, Msg: fmt.Sprintf(format, a...)}
}

var errStale = &Error{Code: CodeStale, Msg: "The shares were changed somewhere else since they were read. Load them again and retry."}

var errBusy = &Error{Code: CodeBusy, Msg: "Another diskyard command is making changes. Try again in a moment."}

// latest is the revision the command line passes: it reads the revision
// itself, under the lock, so there is nothing stale to refuse. It is never
// accepted from outside; the exported methods that take a revision refuse a
// negative one as stale, so a client cannot send it to skip the check.
const latest = -1

// App serialises changes twice: mu within this process, and the store's file
// lock between processes, so the web server, the command line and the MCP
// server can run at once against one state file.
type App struct {
	mu    sync.Mutex
	Sys   *system.System
	Store *store.Store
	// Limits caps how many shares and share users there may be. Only demo
	// mode sets it; zero means no limit.
	Limits Limits
	// Log receives warnings, such as an audit line that could not be
	// written; nil means stderr.
	Log *log.Logger

	health  healthState
	alerts  alertState
	monitor monitorState
	jobs    jobState
	maint   maintState
	cloud   mirrorState
	smart   smartState
	touches keyTouches
	events  broker
	push    pushState
	vols    volumeState
	remotes remoteState
	repl    replState
	hist    historyState
	// restores serialises starting restores from snapshots (restore.go).
	restores restoreState
	// brestores serialises starting restores from backups and holds how to
	// stop the ones this process runs (backuprestore.go).
	brestores backupRestoreState
	// permRun is the change to everything inside a folder going on now
	// (perms.go).
	permRun permRunState
	// VolumeHelper makes dataset, subvolume and snapshot changes go
	// through diskyard-volume@.service and waits for it. "diskyard serve"
	// sets it on a real host: the web service has neither the privilege
	// nor the host's mount namespace to make them. The command line runs
	// as root and makes them itself.
	VolumeHelper bool
	// Serving is set by a long-running server ("diskyard serve", the
	// demo): a restore it makes itself (the fake host) runs in the
	// background instead of holding the request.
	Serving bool
	// PushOff turns Web Push notifications off: no key is made, nothing is
	// sent and subscribing is refused. Demo mode sets it.
	PushOff bool
	// NoOutbound refuses every setting that would make the server send
	// something somewhere (alert destinations, the heartbeat) and their
	// tests. Demo mode sets it.
	NoOutbound bool
	// PushClient, when set, replaces the HTTP client that posts to push
	// services (tests).
	PushClient *http.Client
}

// Limits are caps on what can be created. Zero means no limit.
type Limits struct {
	Shares int
	Users  int
	// Folders caps the folders created through diskyard (counted on the
	// fake host only).
	Folders int
	// Restores caps the restores from snapshots into each share until its
	// snapshot state is cleared (the demo's reset).
	Restores int
}

// checkLimits is the one place the caps are enforced: called with the state
// a new share would join, or with addUser for a new share user.
func (a *App) checkLimits(ctx context.Context, st *model.State, addUser bool) error {
	if st != nil && a.Limits.Shares > 0 && len(st.Shares) >= a.Limits.Shares {
		return invalid("This demo allows at most %d shares. Delete one to add another.", a.Limits.Shares)
	}
	if addUser && a.Limits.Users > 0 {
		users, err := a.Sys.ListUsers(ctx)
		if err != nil {
			return hostError(err)
		}
		if len(users) >= a.Limits.Users {
			return invalid("This demo allows at most %d share users. Remove one to add another.", a.Limits.Users)
		}
	}
	return nil
}

func New(sys *system.System, st *store.Store) *App {
	a := &App{Sys: sys, Store: st}
	// A fresh read of the disks or the clients that differs from the last
	// one is published, so an open page fetches it.
	a.health.storage.replaced = func(prev *storage.Report, next storage.Report) {
		if prev == nil || !sameJSON(*prev, next) {
			a.Publish(EventStorage, nil)
		}
	}
	a.health.clients.replaced = func(prev *clients.Report, next clients.Report) {
		if prev == nil || !sameJSON(*prev, next) {
			a.Publish(EventClients, nil)
		}
	}
	return a
}

// sameJSON reports whether a and b encode to the same JSON.
func sameJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

// Result is what a successful share change returns.
type Result struct {
	Revision int      `json:"revision"`
	Warnings []string `json:"warnings"`
	// Disconnect says what happened to the people connected to the share,
	// when the change asked for them to be disconnected; absent otherwise.
	Disconnect *DisconnectResult `json:"disconnect,omitempty"`
}

// hostError turns an error from the system layer into an app error. The system
// layer builds its messages to be shown, with at most a short stderr excerpt.
func hostError(err error) error {
	var in *system.InputError
	switch {
	case errors.As(err, &in):
		return &Error{Code: CodeInvalid, Msg: in.Msg}
	case errors.Is(err, system.ErrNoSamba):
		return &Error{Code: CodeInvalid, Msg: err.Error()}
	case errors.Is(err, system.ErrNotFound):
		return &Error{Code: CodeNotFound, Msg: "No such share user."}
	}
	return &Error{Code: CodeInternal, Msg: err.Error()}
}

// lock takes the cross-process lock, then the in-process mutex. The file lock
// comes first so that a change waiting on another process does not hold mu,
// which Read and Preview also take. Waiting honours ctx; once both are held,
// callers detach from ctx because a change, once started, runs to the end.
func (a *App) lock(ctx context.Context) (unlock func(), err error) {
	release, err := a.Store.Lock(ctx)
	if errors.Is(err, store.ErrBusy) {
		return nil, errBusy
	}
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: "The lock file beside the stored shares could not be used: " + a.Sys.Scrub(err.Error())}
	}
	a.mu.Lock()
	return func() {
		a.mu.Unlock()
		release()
	}, nil
}

// checkRevision refuses a revision that is not the stored one. latest passes:
// the caller read nothing earlier, so it cannot be acting on a stale copy.
func checkRevision(revision int, cur model.State) error {
	if revision != latest && revision != cur.Revision {
		return errStale
	}
	return nil
}

// fromClient guards the exported methods that take a revision from a client:
// a negative number is never a stored revision, and must not reach mutate as
// latest.
func fromClient(revision int) int {
	if revision < 0 {
		return -2
	}
	return revision
}

func (a *App) load() (model.State, error) {
	st, err := a.Store.Load()
	if err != nil {
		// The path and parse position help the admin fix the file and say
		// nothing about anything else.
		return st, &Error{Code: CodeInternal, Msg: "The stored shares could not be read: " + a.Sys.Scrub(err.Error())}
	}
	return st, nil
}

// mutate runs one share change. build gets a copy of the loaded state and
// returns the new one plus the share whose path and users need checking, if
// any.
//
// The context is detached from the caller's cancellation: once a change has
// started on the host it must run to the end, including its rollback, even if
// the browser goes away. Every command still has the runner's own timeout.
func (a *App) mutate(ctx context.Context, action, target string, revision int, build func(st model.State) (model.State, *model.Share, error)) (Result, error) {
	return a.change(ctx, action, target, true, func(ctx context.Context) (Result, error) {
		return a.mutateLocked(ctx, revision, build)
	})
}

func (a *App) mutateLocked(ctx context.Context, revision int, build func(st model.State) (model.State, *model.Share, error)) (Result, error) {
	cur, err := a.load()
	if err != nil {
		return Result{}, err
	}
	if err := checkRevision(revision, cur); err != nil {
		return Result{}, err
	}
	cur.Shares = append([]model.Share(nil), cur.Shares...)
	next, check, err := build(cur)
	if err != nil {
		return Result{}, err
	}
	if check != nil {
		if err := a.fillVersions(ctx, check); err != nil {
			return Result{}, err
		}
		if i := next.Find(check.Name); i >= 0 {
			next.Shares[i].SMB.PreviousVersionsFrom = check.SMB.PreviousVersionsFrom
			next.Shares[i].NFS.SnapshotsFrom = check.NFS.SnapshotsFrom
		}
	}
	if err := next.Validate(); err != nil {
		return Result{}, invalid("%s", err)
	}
	if check != nil {
		if err := a.checkShare(ctx, check, false); err != nil {
			return Result{}, err
		}
	}
	warnings, err := a.Sys.Apply(ctx, &next)
	if err != nil {
		return Result{}, hostError(err)
	}
	if check != nil {
		warnings = append(warnings, a.shareWarnings(check)...)
		warnings = append(warnings, a.timeMachineWarnings(&cur, check)...)
	}
	next.Revision = cur.Revision + 1
	if err := a.Store.Save(next); err != nil {
		// The files are now ahead of the state; Status shows that as drift
		// and Re-apply puts the files back in line with what is stored.
		return Result{}, &Error{Code: CodeInternal, Msg: "The change was applied to the host but could not be saved (" + a.Sys.Scrub(err.Error()) + "); the files now differ from the stored shares; write them again (Write the files again in the web console, or diskyard apply)."}
	}
	if warnings == nil {
		warnings = []string{}
	}
	return Result{Revision: next.Revision, Warnings: warnings}, nil
}

// checkShare checks what validation cannot: the directory on disk, and for
// SMB the accounts the share names and the sections already in smb.conf. It
// only reads, so Preview can use it too. adopting is set by the import,
// whose share is the hand-written section of the same name.
func (a *App) checkShare(ctx context.Context, sh *model.Share, adopting bool) error {
	if err := a.Sys.CheckPath(sh.Path); err != nil {
		return pathError(sh, err)
	}
	if err := a.remoteShareRefusal(sh); err != nil {
		return err
	}
	if !sh.SMB.Enabled {
		return nil
	}
	if err := a.Sys.CheckVFSModules(sh.SMB.VFSModules()); err != nil {
		return hostError(err)
	}
	clash, err := a.Sys.HandWrittenSection(sh.Name)
	if err != nil {
		return &Error{Code: CodeInternal, Msg: err.Error()}
	}
	if clash != "" && !adopting {
		return invalid("%s already has a section [%s] that diskyard did not write; pick another name or remove that section.", a.Sys.Cfg.SambaMain, clash)
	}
	if err := a.checkExtraAccounts(ctx, sh); err != nil {
		return err
	}
	if u := sh.SMB.ForceUser; u != "" {
		ok, err := a.Sys.UserExists(ctx, u)
		if err != nil {
			return hostError(err)
		}
		if !ok {
			return invalid("Share %q: force user %q is not an account on this host.", sh.Name, u)
		}
	}
	if g := sh.SMB.ForceGroup; g != "" {
		ok, err := a.Sys.GroupExists(ctx, g)
		if err != nil {
			return hostError(err)
		}
		if !ok {
			return invalid("Share %q: force group %q is not a group on this host.", sh.Name, g)
		}
	}
	if len(sh.SMB.Users) == 0 {
		return nil
	}
	users, err := a.Sys.ListUsers(ctx)
	if err != nil {
		return hostError(err)
	}
	have := map[string]bool{}
	for _, u := range users {
		have[u.Name] = true
	}
	for _, u := range sh.SMB.UsersOf("") {
		if !have[u] {
			return invalid("Share %q: %q is not a share user; add the user first.", sh.Name, u)
		}
	}
	return nil
}

// pathError words a share folder that CheckPath refused.
func pathError(sh *model.Share, err error) error {
	var missing *system.MissingPathError
	if errors.As(err, &missing) {
		return &Error{Code: CodeInvalid,
			Msg:    fmt.Sprintf("Share %q: the folder %s does not exist; create it first.", sh.Name, missing.Path),
			Detail: map[string]string{"missingFolder": missing.Path}}
	}
	return invalid("Share %q: %s", sh.Name, err)
}

func (a *App) CreateShare(ctx context.Context, revision int, sh model.Share) (Result, error) {
	return a.createShare(ctx, fromClient(revision), sh)
}

// CreateShareLatest is CreateShare for the command line, which takes the
// revision as it is when the lock is held.
func (a *App) CreateShareLatest(ctx context.Context, sh model.Share) (Result, error) {
	return a.createShare(ctx, latest, sh)
}

func (a *App) createShare(ctx context.Context, revision int, sh model.Share) (Result, error) {
	return a.mutate(ctx, "share.create", sh.Name, revision, func(st model.State) (model.State, *model.Share, error) {
		if st.Find(sh.Name) >= 0 {
			return st, nil, invalid("A share named %q already exists (names are case-insensitive).", sh.Name)
		}
		if err := a.checkLimits(ctx, &st, false); err != nil {
			return st, nil, err
		}
		st.Shares = append(st.Shares, sh)
		return st, &sh, nil
	})
}

// ChangeOptions are what a share change may also be asked to do.
type ChangeOptions struct {
	// Disconnect closes every SMB connection to the share once the files
	// are written and reloaded (smbcontrol smbd close-share), so people
	// lose access now rather than when they next connect.
	Disconnect bool
}

func optionsOf(opts []ChangeOptions) ChangeOptions {
	if len(opts) > 0 {
		return opts[0]
	}
	return ChangeOptions{}
}

// UpdateShare replaces the share called name; sh.Name may differ, which renames it.
func (a *App) UpdateShare(ctx context.Context, revision int, name string, sh model.Share, opts ...ChangeOptions) (Result, error) {
	return a.updateShare(ctx, fromClient(revision), name, func(model.Share) (model.Share, error) { return sh, nil }, optionsOf(opts))
}

// UpdateShareLatest is UpdateShare for the command line (see CreateShareLatest).
func (a *App) UpdateShareLatest(ctx context.Context, name string, sh model.Share, opts ...ChangeOptions) (Result, error) {
	return a.updateShare(ctx, latest, name, func(model.Share) (model.Share, error) { return sh, nil }, optionsOf(opts))
}

// EditShare changes the share called name by calling edit on the stored copy,
// all under the lock, so a change made by another process between reading the
// share and saving it is never overwritten. The command line uses it to change
// only the fields it was given.
func (a *App) EditShare(ctx context.Context, name string, edit func(cur model.Share) (model.Share, error), opts ...ChangeOptions) (Result, error) {
	return a.updateShare(ctx, latest, name, edit, optionsOf(opts))
}

func (a *App) updateShare(ctx context.Context, revision int, name string, edit func(cur model.Share) (model.Share, error), opt ChangeOptions) (Result, error) {
	var before, after model.Share
	res, err := a.mutate(ctx, "share.update", name, revision, func(st model.State) (model.State, *model.Share, error) {
		i := st.Find(name)
		if i < 0 {
			return st, nil, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no share named %q.", name)}
		}
		before = st.Shares[i]
		sh, err := edit(st.Shares[i])
		if err != nil {
			return st, nil, err
		}
		if j := st.Find(sh.Name); j >= 0 && j != i {
			return st, nil, invalid("A share named %q already exists (names are case-insensitive).", sh.Name)
		}
		st.Shares[i] = sh
		after = sh
		return st, &sh, nil
	})
	if err == nil {
		a.moveSchedule(ctx, before.Name, after.Name)
		a.moveReplication(ctx, before.Name, after.Name)
	}
	if err == nil && opt.Disconnect {
		res.Disconnect = a.disconnect(ctx, before, &after)
	}
	return res, err
}

func (a *App) DeleteShare(ctx context.Context, revision int, name string, opts ...ChangeOptions) (Result, error) {
	return a.deleteShare(ctx, fromClient(revision), name, optionsOf(opts))
}

// DeleteShareLatest is DeleteShare for the command line (see CreateShareLatest).
func (a *App) DeleteShareLatest(ctx context.Context, name string, opts ...ChangeOptions) (Result, error) {
	return a.deleteShare(ctx, latest, name, optionsOf(opts))
}

func (a *App) deleteShare(ctx context.Context, revision int, name string, opt ChangeOptions) (Result, error) {
	var before model.Share
	res, err := a.mutate(ctx, "share.delete", name, revision, func(st model.State) (model.State, *model.Share, error) {
		i := st.Find(name)
		if i < 0 {
			return st, nil, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no share named %q.", name)}
		}
		before = st.Shares[i]
		st.Shares = append(st.Shares[:i], st.Shares[i+1:]...)
		return st, nil, nil
	})
	if err == nil {
		a.dropSchedule(ctx, before.Name)
		a.dropReplication(ctx, before.Name)
	}
	if err == nil && opt.Disconnect {
		res.Disconnect = a.disconnect(ctx, before, nil)
	}
	return res, err
}

// Reapply writes the files again from the stored state. The shares do not
// change, so the revision does not either.
func (a *App) Reapply(ctx context.Context, revision int) (Result, error) {
	return a.reapply(ctx, fromClient(revision))
}

// ReapplyLatest is Reapply for the command line (see CreateShareLatest).
func (a *App) ReapplyLatest(ctx context.Context) (Result, error) {
	return a.reapply(ctx, latest)
}

func (a *App) reapply(ctx context.Context, revision int) (Result, error) {
	return a.change(ctx, "apply", "", false, func(ctx context.Context) (Result, error) {
		return a.reapplyLocked(ctx, revision)
	})
}

func (a *App) reapplyLocked(ctx context.Context, revision int) (Result, error) {
	cur, err := a.load()
	if err != nil {
		return Result{}, err
	}
	if err := checkRevision(revision, cur); err != nil {
		return Result{}, err
	}
	if err := cur.Validate(); err != nil {
		return Result{}, invalid("The stored shares are not valid, so they were not applied: %s", err)
	}
	warnings, err := a.Sys.Apply(ctx, &cur)
	if err != nil {
		return Result{}, hostError(err)
	}
	if warnings == nil {
		warnings = []string{}
	}
	return Result{Revision: cur.Revision, Warnings: warnings}, nil
}

// Rendered is the two generated files as they are or would be.
type Rendered struct {
	Samba File `json:"samba"`
	NFS   File `json:"nfs"`
	// Warnings are what Preview found that would not stop a save, such
	// as a filesystem without the extended attributes Windows permissions
	// need; absent outside Preview.
	Warnings []string `json:"warnings,omitempty"`
}

type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (a *App) rendered(st *model.State) Rendered {
	return Rendered{
		Samba: File{a.Sys.Cfg.SambaInclude, render.Samba(st)},
		NFS:   File{a.Sys.Cfg.NFSExports, render.NFS(st)},
	}
}

// Preview renders the files as they would be with sh saved in place of the
// share called original, or added when original is empty. It refuses what a
// save would refuse, host checks included, so the editor reports a missing
// directory or unknown user before Save. Nothing is written.
func (a *App) Preview(ctx context.Context, sh model.Share, original string) (Rendered, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := a.load()
	if err != nil {
		return Rendered{}, err
	}
	if err := a.fillVersions(ctx, &sh); err != nil {
		return Rendered{}, err
	}
	st.Shares = append([]model.Share(nil), st.Shares...)
	if original == "" {
		st.Shares = append(st.Shares, sh)
	} else {
		i := st.Find(original)
		if i < 0 {
			return Rendered{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no share named %q.", original)}
		}
		st.Shares[i] = sh
	}
	// Rendering an invalid share could show text that would never be
	// written, so the preview refuses exactly what a save would refuse.
	if err := st.Validate(); err != nil {
		return Rendered{}, invalid("%s", err)
	}
	if err := a.checkShare(ctx, &sh, false); err != nil {
		return Rendered{}, err
	}
	r := a.rendered(&st)
	r.Warnings = append([]string{}, a.shareWarnings(&sh)...)
	if sh.SMB.Enabled && sh.SMB.TimeMachine {
		r.Warnings = append(r.Warnings, a.Sys.TimeMachineXattrWarnings(sh.Path)...)
	}
	return r, nil
}

// View is everything GET /api/state returns.
type View struct {
	Revision   int           `json:"revision"`
	Shares     []model.Share `json:"shares"`
	Users      []ListedUser  `json:"users"`
	UsersError string        `json:"usersError"`
	Status     system.Status `json:"status"`
	ShareRoots []string      `json:"shareRoots"`
	Rendered   Rendered      `json:"rendered"`
}

func (a *App) Read(ctx context.Context) (View, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := a.load()
	if err != nil {
		return View{}, err
	}
	v := View{
		Revision:   st.Revision,
		Shares:     st.Sorted(),
		Status:     a.Sys.Status(ctx, &st),
		ShareRoots: append([]string{}, a.Sys.Cfg.ShareRoots...),
		Rendered:   a.rendered(&st),
	}
	users, err := a.listUsers(ctx)
	if err != nil {
		v.UsersError = err.Error()
	} else {
		v.Users = users
	}
	return v, nil
}

// The user operations hold the same locks as share changes so that a user
// cannot be deleted while a share that lists it is being saved, by this
// process or another.

// userChange runs a user operation through change. The audit log gets the
// name only; the password never leaves the function that was given it.
// A warning that the log could not be written goes to stderr only, as these
// operations return no result.
func (a *App) userChange(ctx context.Context, action, name string, do func(ctx context.Context) error) error {
	_, err := a.change(ctx, action, name, false, func(ctx context.Context) (Result, error) {
		return Result{}, do(ctx)
	})
	return err
}

func (a *App) AddUser(ctx context.Context, name, password string) error {
	return a.userChange(ctx, "user.add", name, func(ctx context.Context) error {
		if err := a.checkLimits(ctx, nil, true); err != nil {
			return err
		}
		if err := a.Sys.AddUser(ctx, name, password); err != nil {
			return hostError(err)
		}
		return nil
	})
}

func (a *App) SetPassword(ctx context.Context, name, password string) error {
	return a.userChange(ctx, "user.password", name, func(ctx context.Context) error {
		if err := a.Sys.SetPassword(ctx, name, password); err != nil {
			return hostError(err)
		}
		return nil
	})
}

func (a *App) DeleteUser(ctx context.Context, name string) error {
	return a.userChange(ctx, "user.delete", name, func(ctx context.Context) error {
		st, err := a.load()
		if err != nil {
			return err
		}
		if using := st.SharesUsing(name); len(using) > 0 {
			return &Error{Code: CodeInUse, Msg: fmt.Sprintf("%q is still listed on these shares: %s. Remove the user from them first.", name, strings.Join(using, ", "))}
		}
		if err := a.Sys.DeleteUser(ctx, name); err != nil {
			return hostError(err)
		}
		// Deleting a share user removes its link.
		a.removeLink(ctx, name)
		return nil
	})
}

// The reads below take no lock: the store replaces the state file atomically,
// so each sees one whole state. They serve the command line and the MCP
// server, which need one thing rather than the whole View.

// State returns the stored state, shares ordered by name.
func (a *App) State() (model.State, error) {
	st, err := a.load()
	if err != nil {
		return model.State{}, err
	}
	st.Shares = st.Sorted()
	return st, nil
}

// Shares returns the stored shares ordered by name.
func (a *App) Shares() ([]model.Share, error) {
	st, err := a.State()
	return st.Shares, err
}

// Share returns the share called name (case-insensitive).
func (a *App) Share(name string) (model.Share, error) {
	st, err := a.load()
	if err != nil {
		return model.Share{}, err
	}
	i := st.Find(name)
	if i < 0 {
		return model.Share{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no share named %q.", name)}
	}
	return st.Shares[i], nil
}

// Users returns the share users, each with the person whose account it is
// when one has claimed it. A failed read is an error, never an empty list.
func (a *App) Users(ctx context.Context) ([]ListedUser, error) {
	users, err := a.listUsers(ctx)
	if err != nil {
		return nil, err
	}
	if users == nil {
		users = []ListedUser{}
	}
	return users, nil
}

// Summary is what "diskyard status" and the get_status tool report.
type Summary struct {
	Revision   int `json:"revision"`
	ShareCount int `json:"shareCount"`
	// UserCount is null when the users could not be read; UsersError says why.
	UserCount  *int          `json:"userCount"`
	UsersError string        `json:"usersError"`
	Status     system.Status `json:"status"`
	// ShareRoots are the directories shares must be inside.
	ShareRoots []string `json:"shareRoots"`
}

// Summary is the quick "is file sharing up" answer. It reads the state, asks
// systemd and reads the generated files and smb.conf; it never probes disks
// or backups (see Storage and Backups).
func (a *App) Summary(ctx context.Context) (Summary, error) {
	st, err := a.load()
	if err != nil {
		return Summary{}, err
	}
	sum := Summary{
		Revision:   st.Revision,
		ShareCount: len(st.Shares),
		Status:     a.Sys.Status(ctx, &st),
		ShareRoots: append([]string{}, a.Sys.Cfg.ShareRoots...),
	}
	users, err := a.Sys.ListUsers(ctx)
	if err != nil {
		sum.UsersError = err.Error()
	} else {
		n := len(users)
		sum.UserCount = &n
	}
	return sum, nil
}

// Restore puts the host back to a known state, under the same locks as any
// change. restore is given the revision to save, one more than the stored
// one, so the revision never goes back: a page still holding an older one is
// refused as stale instead of overwriting what restore wrote. Demo mode uses
// it to return to the sample data.
//
// It is logged as action "reset".
func (a *App) Restore(ctx context.Context, restore func(ctx context.Context, revision int) error) (int, error) {
	res, err := a.change(ctx, "reset", "", true, func(ctx context.Context) (Result, error) {
		cur, err := a.load()
		if err != nil {
			return Result{}, err
		}
		next := cur.Revision + 1
		if err := restore(ctx, next); err != nil {
			return Result{}, &Error{Code: CodeInternal, Msg: "Could not restore the host: " + a.Sys.Scrub(err.Error())}
		}
		return Result{Revision: next, Warnings: []string{}}, nil
	})
	return res.Revision, err
}
