package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

// Folder permissions (DESIGN.md, "Folder permissions"): read a folder's
// owner, group, mode and access lists with what the shares it is in make of
// them; check a change and say in words what it will do; make it, on the
// folder alone or on everything inside too.

// PermChoices are the people a change may name, picked from lists: the
// share users, the host's ordinary accounts and its ordinary groups.
type PermChoices struct {
	Users       []string `json:"users"`
	Groups      []string `json:"groups"`
	UsersError  string   `json:"usersError"`
	GroupsError string   `json:"groupsError"`
}

// FolderPermsView is GET /api/folders/permissions.
type FolderPermsView struct {
	system.FolderPerms
	// Shares are the shares whose folder this is or holds it.
	Shares []string `json:"shares"`
	// Notes say in one sentence each what a share's own settings mean
	// for these permissions.
	Notes []string `json:"notes"`
	// Warnings name people a share lets in whom this folder does not.
	Warnings []string    `json:"warnings"`
	Choices  PermChoices `json:"choices"`
	// Run is the latest change to everything inside a folder, when it is
	// this one; RunError says why the record of it could not be read.
	Run      *PermRun `json:"run"`
	RunError string   `json:"runError"`
	// Limit is the most entries a change to everything inside may touch.
	Limit int `json:"limit"`
}

// PermPreview is what a change will do (POST /api/folders/permissions/preview).
type PermPreview struct {
	Before  system.FolderPerms  `json:"before"`
	After   system.FolderPerms  `json:"after"`
	Changes []string            `json:"changes"`
	Notes   []string            `json:"notes"`
	Warn    []string            `json:"warnings"`
	Inside  *system.InsideCount `json:"inside"`
	// Undo is set for a change to everything inside: it says that it
	// cannot be undone as a whole.
	Undo string `json:"undo"`
}

// PermRequest is one change (PUT /api/folders/permissions).
type PermRequest struct {
	Path string `json:"path"`
	// Version is what the page read (FolderPerms.Version); a folder that
	// changed since is refused. Empty skips the check (the command line,
	// which reads and changes at once).
	Version   string           `json:"version"`
	Change    model.PermChange `json:"change"`
	Recursive bool             `json:"recursive"`
	// HardLinks also changes files inside that have another name somewhere
	// else on the disk, which changes them under that name too.
	HardLinks bool `json:"hardLinks"`
}

// PermResult is what a change did.
type PermResult struct {
	Changes []string           `json:"changes"`
	After   system.FolderPerms `json:"after"`
	// Run is the change to everything inside, when one was asked for:
	// running in the web service, ended on the command line.
	Run *PermRun `json:"run"`
	// before is the folder as it was, in words, for the run's record.
	before string
}

// Outcomes of a change to everything inside.
const (
	PermRunning     = "running"
	PermDone        = "done"
	PermStopped     = "stopped"
	PermFailed      = "failed"
	PermInterrupted = "interrupted"
)

// PermRun is a change to everything inside a folder: kept in memory while
// it runs and in folder-perms.json beside the state file, so it can be
// read after a restart.
type PermRun struct {
	Path     string                `json:"path"`
	By       string                `json:"by"`
	Started  time.Time             `json:"started"`
	Updated  time.Time             `json:"updated"`
	Finished *time.Time            `json:"finished"`
	Outcome  string                `json:"outcome"`
	Total    int                   `json:"total"`
	Progress system.InsideProgress `json:"progress"`
	// Changes are the change in words; Before the folder as it was.
	Changes []string `json:"changes"`
	Before  string   `json:"before"`
	Message string   `json:"message"`
}

type permRunState struct {
	mu sync.Mutex
	// reserved is set from the moment a change to everything inside is
	// asked for, before the folder itself is changed, until it ends: one at
	// a time.
	reserved bool
	cur      *PermRun
	cancel   context.CancelFunc
	// done is closed when the run in cur ends.
	done chan struct{}
}

const permRunFile = "folder-perms.json"

// permRunStale is how long a record may say running without an update
// before another process reads it as cut off. A run saves its record every
// permRunSave, on a timer and as it goes, so a slow entry does not make a
// healthy run look cut off.
const (
	permRunStale = 2 * time.Minute
	permRunSave  = 20 * time.Second
)

func (a *App) permRunPath() string {
	return filepath.Join(filepath.Dir(a.Store.Path), permRunFile)
}

func (a *App) savePermRun(r PermRun) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err == nil {
		err = fileutil.WriteAtomic(a.permRunPath(), append(data, '\n'), 0o600)
	}
	if err != nil {
		a.logger().Printf("folder permissions: could not save %s: %s", permRunFile, a.Sys.Scrub(err.Error()))
	}
}

// LatestPermRun is the latest change to everything inside a folder, or nil
// when there has been none. A record left running by a process that
// stopped reads as interrupted.
func (a *App) LatestPermRun() (*PermRun, error) {
	a.permRun.mu.Lock()
	if a.permRun.cur != nil {
		r := *a.permRun.cur
		a.permRun.mu.Unlock()
		return &r, nil
	}
	a.permRun.mu.Unlock()
	data, err := os.ReadFile(a.permRunPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: "The record of the last change to everything inside a folder could not be read: " + a.Sys.Scrub(err.Error())}
	}
	var r PermRun
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, &Error{Code: CodeInternal, Msg: "The record of the last change to everything inside a folder is damaged: " + err.Error()}
	}
	if r.Outcome == PermRunning && a.now().Sub(r.Updated) > permRunStale {
		r.Outcome = PermInterrupted
		r.Message = fmt.Sprintf("It was cut off part way, when diskyard stopped: %s. Look at the folder and run it again to finish.", progressWords(r.Progress, r.Total))
	}
	return &r, nil
}

// progressWords says how far a run got.
func progressWords(p system.InsideProgress, total int) string {
	s := fmt.Sprintf("%d of %d files and folders looked at, %d changed", p.Done, total, p.Changed)
	if p.Failed > 0 {
		s += fmt.Sprintf(", %d could not be changed", p.Failed)
		if p.Partly > 0 {
			s += fmt.Sprintf(" (%d of them partly changed)", p.Partly)
		}
	}
	if p.HardLinks > 0 && !p.HardLinksIncluded {
		s += fmt.Sprintf(", %d %s another name elsewhere on the disk (hard links) and %s", p.HardLinks, plural(p.HardLinks, "file has", "files have"), plural(p.HardLinks, "was left as it was", "were left as they were"))
	}
	if p.Skipped > 0 {
		s += fmt.Sprintf(", %d %s (links, special files, snapshot folders or folders on other filesystems) left as %s", p.Skipped, plural(p.Skipped, "entry", "entries"), plural(p.Skipped, "it was", "they were"))
	}
	return s
}

// auditNames starts the part of an audit detail that names files inside a
// folder, which only admins read (HideAuditNames).
const auditNames = " Inside: "

// namesDetail is the paths a run kept, for the audit detail.
func namesDetail(c system.InsideCount) string {
	var parts []string
	if len(c.Failures) > 0 {
		parts = append(parts, "not changed: "+strings.Join(c.Failures, "; "))
	}
	if len(c.HardLinkNames) > 0 && !c.HardLinksIncluded {
		parts = append(parts, "hard links left as they are: "+strings.Join(c.HardLinkNames, "; "))
	}
	if len(c.SkippedNames) > 0 {
		parts = append(parts, "left as they are: "+strings.Join(c.SkippedNames, "; "))
	}
	if len(parts) == 0 {
		return ""
	}
	return auditNames + strings.Join(parts, ". ") + "."
}

// HideNames drops the paths inside the folder from a run's record: a
// viewer sees folder names only.
func (r *PermRun) HideNames() { r.Progress.HideNames() }

// HideNames drops the paths inside the folder from the view.
func (v *FolderPermsView) HideNames() {
	if v.Run != nil {
		r := *v.Run
		r.HideNames()
		v.Run = &r
	}
}

// HideAuditNames drops from audit details the paths of files inside a
// folder (a change to everything inside), for readers who see folder names
// only.
func HideAuditNames(entries []AuditEntry) []AuditEntry {
	out := make([]AuditEntry, len(entries))
	for i, e := range entries {
		if before, _, ok := strings.Cut(e.Detail, auditNames); ok && e.Action == "folder.perms.inside" {
			e.Detail = before + " (the files are named to admins)"
		}
		out[i] = e
	}
	return out
}

// permError turns a system error into an app error.
func permError(err error) error {
	if errors.Is(err, system.ErrPermsChanged) {
		return &Error{Code: CodeStale, Msg: "The folder's permissions were changed somewhere else since they were read. Look at them again, then make the change."}
	}
	return hostError(err)
}

// sharesOf are the shares whose folder is path or holds it.
func sharesOf(st model.State, path string) []model.Share {
	var out []model.Share
	for _, sh := range st.Shares {
		if path == sh.Path || strings.HasPrefix(path, sh.Path+"/") {
			out = append(out, sh)
		}
	}
	return out
}

// shareNotes says in one sentence each what the shares' own settings mean
// for the folder's permissions.
func shareNotes(shares []model.Share) []string {
	var out []string
	for _, sh := range shares {
		if sh.SMB.Enabled {
			switch {
			case sh.SMB.ForceUser != "":
				out = append(out, fmt.Sprintf("Share %s connects everyone as %s, so through it only what %s may do here counts, whoever signs in.", sh.Name, sh.SMB.ForceUser, sh.SMB.ForceUser))
			case sh.SMB.ForceGroup != "":
				out = append(out, fmt.Sprintf("Share %s makes everyone who connects act as a member of group %s, so what %s may do here counts for all of them.", sh.Name, sh.SMB.ForceGroup, sh.SMB.ForceGroup))
			}
			if sh.SMB.WindowsACLs {
				out = append(out, fmt.Sprintf("Share %s uses Windows permissions: Windows shows and changes an access list kept beside these, Samba checks that one too, and a person needs both to allow them.", sh.Name))
			}
			if sh.SMB.Access == model.AccessPublic {
				out = append(out, fmt.Sprintf("Share %s lets anyone in without a password, as the guest account: what everyone else may do here is what they get.", sh.Name))
			}
		}
		if sh.NFS.Enabled {
			out = append(out, fmt.Sprintf("Share %s is also exported over NFS: there these permissions are checked against the user and group numbers each client sends.", sh.Name))
		}
	}
	return out
}

// reachWarnings names the people an SMB share lets in whom the folder
// would not, for the plain cases: no forced user or group, no Windows
// permissions, not a public share.
func (a *App) reachWarnings(ctx context.Context, shares []model.Share, path string, t interface{}) []string {
	out := []string{}
	for _, sh := range shares {
		s := sh.SMB
		if !s.Enabled || s.ForceUser != "" || s.ForceGroup != "" || s.WindowsACLs || s.Access == model.AccessPublic || len(s.Users) == 0 {
			continue
		}
		var w []string
		switch v := t.(type) {
		case system.FolderPermsRead:
			w = a.Sys.ReachWarnings(ctx, sh.Name, sh.Path, path, v, s.Users)
		case system.PermPlan:
			w = a.Sys.ReachWarnings(ctx, sh.Name, sh.Path, path, v, s.Users)
		}
		out = append(out, w...)
	}
	return out
}

func (a *App) permChoices(ctx context.Context) PermChoices {
	c := PermChoices{Users: []string{}, Groups: []string{}}
	users, shareErr, err := a.Sys.PermOwners(ctx)
	switch {
	case err != nil:
		c.UsersError = "The accounts could not be read: " + a.Sys.Scrub(err.Error())
	case shareErr != nil && len(users) == 0:
		c.UsersError = "The share users could not be read: " + a.Sys.Scrub(shareErr.Error())
	}
	if users != nil {
		c.Users = users
	}
	groups, err := a.Sys.PermGroups(ctx)
	if err != nil {
		c.GroupsError = "The groups could not be read: " + a.Sys.Scrub(err.Error())
	} else {
		c.Groups = groups
	}
	return c
}

// FolderPermissions reads one folder's permissions, what the shares it is
// in make of them, and who may be named in a change. It only reads.
func (a *App) FolderPermissions(ctx context.Context, path string) (FolderPermsView, error) {
	r, err := a.Sys.ReadFolderPerms(ctx, path)
	if err != nil {
		return FolderPermsView{}, permError(err)
	}
	st, err := a.load()
	if err != nil {
		return FolderPermsView{}, err
	}
	shares := sharesOf(st, path)
	v := FolderPermsView{FolderPerms: r.Perms, Shares: []string{}, Notes: shareNotes(shares),
		Warnings: a.reachWarnings(ctx, shares, path, r), Choices: a.permChoices(ctx), Limit: system.PermLimit}
	for _, sh := range shares {
		v.Shares = append(v.Shares, sh.Name)
	}
	if v.Notes == nil {
		v.Notes = []string{}
	}
	switch run, err := a.LatestPermRun(); {
	case err != nil:
		v.RunError = err.Error()
	case run != nil && run.Path == path:
		v.Run = run
	}
	return v, nil
}

const undoWords = "This cannot be undone as a whole: diskyard keeps what this folder had, in the audit log, but not what each file and folder inside had. It can be stopped part way."

// PreviewFolderPermissions checks a change and says what it will do,
// changing nothing. With recursive it counts what is inside first, and
// refuses past system.PermLimit.
func (a *App) PreviewFolderPermissions(ctx context.Context, path string, c model.PermChange, recursive, hardLinks bool) (PermPreview, error) {
	plan, err := a.Sys.PlanFolderPerms(ctx, path, c, recursive, hardLinks)
	if err != nil {
		return PermPreview{}, permError(err)
	}
	st, err := a.load()
	if err != nil {
		return PermPreview{}, err
	}
	shares := sharesOf(st, path)
	p := PermPreview{Before: plan.Before, After: plan.After, Changes: system.ChangeWords(plan.Before, plan.After),
		Notes: shareNotes(shares), Warn: a.reachWarnings(ctx, shares, path, plan), Inside: plan.Inside}
	if p.Changes == nil {
		p.Changes = []string{}
	}
	if p.Notes == nil {
		p.Notes = []string{}
	}
	if recursive {
		if plan.Inside.Folders+plan.Inside.Files == 0 {
			p.Changes = append(p.Changes, "There is nothing inside to change.")
		} else {
			p.Changes = append(p.Changes, fmt.Sprintf("The same change is made to the %d %s and %d %s inside.",
				plan.Inside.Folders, plural(plan.Inside.Folders, "folder", "folders"), plan.Inside.Files, plural(plan.Inside.Files, "file", "files")))
		}
		if in := plan.Inside; in.HardLinks > 0 {
			if in.HardLinksIncluded {
				p.Changes = append(p.Changes, fmt.Sprintf("%d of the files %s another name somewhere else on this disk (hard links); %s changed under every name, also where that is outside this folder.",
					in.HardLinks, plural(in.HardLinks, "has", "have"), plural(in.HardLinks, "it is", "they are")))
			} else {
				p.Changes = append(p.Changes, fmt.Sprintf("%d %s another name somewhere else on this disk (hard links) and %s.",
					in.HardLinks, plural(in.HardLinks, "file has", "files have"), plural(in.HardLinks, "is left as it is", "are left as they are")))
			}
		}
		if plan.Inside.Skipped > 0 {
			p.Changes = append(p.Changes, fmt.Sprintf("Left as %s inside: %d %s.", plural(plan.Inside.Skipped, "it is", "they are"),
				plan.Inside.Skipped, plural(plan.Inside.Skipped, "entry that is a link, a special file, a snapshot folder or a folder on another filesystem",
					"entries that are links, special files, snapshot folders or folders on other filesystems")))
		}
		if plan.Inside.Failed > 0 {
			p.Changes = append(p.Changes, fmt.Sprintf("%d %s inside could not be looked at, and will not be changed.",
				plan.Inside.Failed, plural(plan.Inside.Failed, "entry", "entries")))
		}
		p.Undo = undoWords
	}
	return p, nil
}

// ChangeFolderPermissions makes a change: on the folder, fully or not at
// all; with Recursive, then on everything inside, which a long-running
// server does in the background (one at a time) and the command line
// before returning. Each part has its own audit line: folder.perms with
// the folder before and after, then folder.perms.inside when the rest
// ends.
func (a *App) ChangeFolderPermissions(ctx context.Context, req PermRequest, progress func(system.InsideProgress)) (PermResult, error) {
	var res PermResult
	if req.Recursive {
		// The slot is taken before the folder is changed, so a second
		// request cannot change and audit the folder and then be told one
		// is running.
		if !a.reservePermRun() {
			err := &Error{Code: CodeRunning, Msg: "A change to everything inside a folder is going on; wait for it to finish, or stop it, then try again."}
			a.audit(ctx, "folder.perms", req.Path, err)
			return res, err
		}
		started := false
		defer func() {
			if !started {
				a.releasePermRun()
			}
		}()
		var total int
		plan, err := a.Sys.PlanFolderPerms(ctx, req.Path, req.Change, true, req.HardLinks)
		if err != nil {
			err = permError(err)
			a.audit(ctx, "folder.perms", req.Path, err)
			return res, err
		}
		total = plan.Inside.Folders + plan.Inside.Files
		ident, err := a.changeOneFolder(ctx, req, &res, total)
		if err != nil {
			return res, err
		}
		started = true
		return a.startInside(ctx, req, ident, total, res, progress)
	}
	_, err := a.changeOneFolder(ctx, req, &res, 0)
	return res, err
}

// changeOneFolder changes the folder itself and writes its audit line.
func (a *App) changeOneFolder(ctx context.Context, req PermRequest, res *PermResult, total int) (system.FolderIdent, error) {
	dctx, detail := withAuditDetail(ctx)
	var ident system.FolderIdent
	_, err := a.change(dctx, "folder.perms", req.Path, false, func(ctx context.Context) (Result, error) {
		plan, err := a.Sys.SetFolderPerms(ctx, req.Path, req.Version, req.Change)
		if err != nil {
			if plan.Before.Path != "" && !errors.Is(err, system.ErrPermsChanged) {
				// It may be left part way: the audit keeps what it had.
				detail.text = "before: " + plan.Before.Summary()
			}
			return Result{}, permError(err)
		}
		ident = plan.Ident()
		res.After, res.Changes = plan.After, system.ChangeWords(plan.Before, plan.After)
		res.before = plan.Before.Summary()
		detail.text = "before: " + plan.Before.Summary() + "; after: " + plan.After.Summary()
		if req.Recursive {
			detail.text += fmt.Sprintf("; then everything inside (%d files and folders), which cannot be undone as a whole", total)
		}
		return Result{}, nil
	})
	if res.Changes == nil {
		res.Changes = []string{}
	}
	return ident, err
}

// reservePermRun takes the one slot for a change to everything inside.
func (a *App) reservePermRun() bool {
	a.permRun.mu.Lock()
	defer a.permRun.mu.Unlock()
	if a.permRun.reserved {
		return false
	}
	a.permRun.reserved = true
	a.permRun.done = make(chan struct{})
	return true
}

// releasePermRun gives the slot back when the run never started.
func (a *App) releasePermRun() {
	a.permRun.mu.Lock()
	done := a.permRun.done
	a.permRun.reserved = false
	a.permRun.mu.Unlock()
	close(done)
}

// startInside starts the change to everything inside, in the slot taken.
func (a *App) startInside(ctx context.Context, req PermRequest, ident system.FolderIdent, total int, res PermResult, progress func(system.InsideProgress)) (PermResult, error) {
	actor := ActorFrom(ctx)
	now := a.now().UTC()
	run := &PermRun{Path: req.Path, By: actor.Name, Started: now, Updated: now, Outcome: PermRunning, Total: total,
		Changes: res.Changes, Before: res.before}
	run.Progress.HardLinksIncluded = req.HardLinks
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a.permRun.mu.Lock()
	a.permRun.cur, a.permRun.cancel = run, cancel
	a.permRun.mu.Unlock()
	a.savePermRun(*run)
	if a.Serving {
		go a.runInside(runCtx, cancel, req, ident, progress)
		r := *run
		res.Run = &r
		return res, nil
	}
	done := a.runInside(runCtx, cancel, req, ident, progress)
	res.Run = &done
	return res, nil
}

// runInside changes everything inside, records how far it got and how it
// ended, and writes the audit line.
func (a *App) runInside(ctx context.Context, cancel context.CancelFunc, req PermRequest, ident system.FolderIdent, progress func(system.InsideProgress)) PermRun {
	defer cancel()
	var saveMu sync.Mutex
	lastSave := a.now()
	save := func(force bool) {
		saveMu.Lock()
		defer saveMu.Unlock()
		if !force && a.now().Sub(lastSave) < permRunSave {
			return
		}
		a.permRun.mu.Lock()
		if a.permRun.cur == nil {
			a.permRun.mu.Unlock()
			return
		}
		a.permRun.cur.Updated = a.now().UTC()
		r := *a.permRun.cur
		a.permRun.mu.Unlock()
		lastSave = a.now()
		a.savePermRun(r)
	}
	// The record is saved on a timer too, so one slow entry (a file on a
	// slow disk, a lease) does not make the run look cut off.
	tick := time.NewTicker(permRunSave)
	stopTick := make(chan struct{})
	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		for {
			select {
			case <-tick.C:
				save(true)
			case <-stopTick:
				return
			}
		}
	}()
	got, err := a.Sys.ApplyInside(ctx, req.Path, ident, req.Change, req.HardLinks, func(p system.InsideProgress) {
		a.permRun.mu.Lock()
		a.permRun.cur.Progress = p
		a.permRun.cur.Updated = a.now().UTC()
		a.permRun.mu.Unlock()
		save(false)
		if progress != nil {
			progress(p)
		}
	})
	tick.Stop()
	close(stopTick)
	<-tickDone
	a.permRun.mu.Lock()
	run := a.permRun.cur
	run.Progress = got
	fin := a.now().UTC()
	run.Finished, run.Updated = &fin, fin
	how := progressWords(got, run.Total)
	var outcomeErr error
	switch {
	case errors.Is(err, context.Canceled):
		run.Outcome = PermStopped
		run.Message = "Stopped part way: " + how + ". What was changed stays changed."
		outcomeErr = &Error{Code: "stopped", Msg: run.Message}
	case err != nil:
		run.Outcome = PermFailed
		run.Message = "It ended early: " + strings.TrimSuffix(a.Sys.Scrub(err.Error()), ".") + ". So far: " + how + "."
		outcomeErr = permError(err)
	case got.Failed > 0:
		run.Outcome = PermDone
		run.Message = "Done, except for what could not be changed: " + how + "."
		outcomeErr = &Error{Code: "partial", Msg: run.Message}
	default:
		run.Outcome = PermDone
		run.Message = "Done: " + how + "."
	}
	out := *run
	a.permRun.cur, a.permRun.cancel, a.permRun.reserved = nil, nil, false
	done := a.permRun.done
	a.permRun.mu.Unlock()
	// Waiters learn of the end once it is saved and audited.
	defer close(done)
	a.savePermRun(out)
	dctx, detail := withAuditDetail(ctx)
	detail.text = out.Message + namesDetail(got.InsideCount)
	a.audit(dctx, "folder.perms.inside", req.Path, outcomeErr)
	return out
}

// StopPermRun stops the change to everything inside that is going on in
// this process. What was changed stays changed.
func (a *App) StopPermRun(ctx context.Context) error {
	a.permRun.mu.Lock()
	cancel := a.permRun.cancel
	path := ""
	if a.permRun.cur != nil {
		path = a.permRun.cur.Path
	}
	a.permRun.mu.Unlock()
	if cancel == nil {
		err := &Error{Code: CodeNotFound, Msg: "No change to everything inside a folder is going on."}
		a.audit(ctx, "folder.perms.stop", "", err)
		return err
	}
	cancel()
	a.audit(ctx, "folder.perms.stop", path, nil)
	return nil
}

// WaitPermRun blocks until no change to everything inside is going on in
// this process, or ctx is done; tests use it instead of sleeping.
func (a *App) WaitPermRun(ctx context.Context) error {
	a.permRun.mu.Lock()
	done := a.permRun.done
	busy := a.permRun.reserved
	a.permRun.mu.Unlock()
	if !busy {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}
