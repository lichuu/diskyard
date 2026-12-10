package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/model"
	"diskyard/internal/render"
	"diskyard/internal/sched"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// Folders from other servers (DESIGN.md, "Folders from other servers"). The
// record of the folders diskyard made is remotes.json beside the state
// file; a folder's password is in a credentials file under secrets/. The
// units, the folder here and the mount are made by the system layer: in
// the web service through diskyard-remote@.service (remoteDo), from the
// command line in its own process.

const (
	remotesFile    = "remotes.json"
	remotesVersion = 1
	// RemoteUnitTemplate is the helper unit the web service starts.
	RemoteUnitTemplate = "diskyard-remote@.service"
	// remotesMaxAge is how long one look at the folders is reused by a
	// page; the monitor looks every minute.
	remotesMaxAge = 30 * time.Second
	// remoteSecret is the section name of a credentials file.
	remoteSecret = "remote"
	// maxRemotes caps the record.
	maxRemotes = 64
)

// demoRemotes is the demo's refusal.
const demoRemotes = "This demo connects to no other server, so folders from other servers cannot be added, changed or removed here."

// storedRemote is one entry of remotes.json.
type storedRemote struct {
	model.Remote
	// Credentials is an SMB folder's credentials file under secrets/.
	Credentials string `json:"credentials,omitempty"`
	// MadeFolder is set when diskyard made the folder here, which it then
	// removes with the remote folder.
	MadeFolder bool      `json:"madeFolder"`
	Added      time.Time `json:"added"`
}

type remotesDoc struct {
	Version int            `json:"version"`
	Remotes []storedRemote `json:"remotes"`
}

// remoteState is App's share of the remote folders.
type remoteState struct {
	cache shared[remotesReport]
	mu    sync.Mutex
}

// remotesReport is one look at every remote folder.
type remotesReport struct {
	view RemotesView
	err  string
}

// RemoteView is one folder from another server: GET /api/remotes.
type RemoteView struct {
	// ID names the folder in the API: its units' name, systemd's escaping
	// of the folder here.
	ID string `json:"id"`
	model.Remote
	// Source is //server/share or server:/export.
	Source string `json:"source"`
	// Units are the units diskyard wrote for it.
	Units []string `json:"units"`
	// State is connected, waiting (used on demand, not opened since), down,
	// not-answering or other (something else is mounted there).
	State string `json:"state"`
	// Problem says what is wrong in a sentence; "" when nothing is.
	Problem   string `json:"problem"`
	SizeBytes *int64 `json:"sizeBytes"`
	UsedBytes *int64 `json:"usedBytes"`
	FreeBytes *int64 `json:"freeBytes"`
	// Shares are the shares whose folder is on it.
	Shares []string `json:"shares"`
	// Secrets says which secrets are set: {"password": true} for SMB.
	Secrets    map[string]bool `json:"secrets"`
	MadeFolder bool            `json:"madeFolder"`
}

// RemotesView is GET /api/remotes.
type RemotesView struct {
	Remotes []RemoteView `json:"remotes"`
	// Outside are SMB and NFS mounts diskyard did not make, read-only.
	Outside      []system.OutsideMount `json:"outside"`
	OutsideError string                `json:"outsideError"`
	// Tools says whether each protocol's mount helper is installed.
	Tools map[string]system.RemoteTool `json:"tools"`
	// Helper says whether the page can make changes: false when the web
	// service needs diskyard-remote@.service and it is not installed.
	Helper RemoteHelperView `json:"helper"`
	// Owners and Groups are what an SMB folder's files may appear to
	// belong to: the share users and nobody, and every group but root.
	Owners []string `json:"owners"`
	Groups []string `json:"groups"`
	// ChoicesError says why Owners or Groups could not be read; the form
	// then cannot add an SMB folder.
	ChoicesError string    `json:"choicesError"`
	Versions     any       `json:"versions"`
	CheckedAt    time.Time `json:"checkedAt"`
	// Error says why the folders could not be read; Remotes is then null.
	Error string `json:"error"`
}

// RemoteHelperView says whether the page can change remote folders.
type RemoteHelperView struct {
	Installed bool `json:"installed"`
	// Message says what to do when it is not.
	Message string `json:"message"`
}

// RemoteInput is a remote folder as the page and the command line send it.
type RemoteInput struct {
	model.Remote
	// Password is an SMB folder's password: required when adding; on a
	// change, absent keeps the stored one (only while the server stays the
	// same) and a value replaces it.
	Password *string `json:"password"`
}

// --- the record ---

func (a *App) remotesPath() string { return filepath.Join(filepath.Dir(a.Store.Path), remotesFile) }

func (a *App) remotesError(what string, err error) error {
	return &Error{Code: CodeInternal, Msg: "The list of folders from other servers " + what + ": " + a.Sys.Scrub(err.Error())}
}

// loadRemotes reads remotes.json. A missing file is no folders; a damaged
// one is an error, never an empty list.
func (a *App) loadRemotes() ([]storedRemote, error) {
	data, err := os.ReadFile(a.remotesPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, a.remotesError("could not be read", err)
	}
	var doc remotesDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, a.remotesError("is damaged", fmt.Errorf("%s: %w", a.remotesPath(), err))
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, a.remotesError("is damaged", fmt.Errorf("%s: unexpected data after the JSON value", a.remotesPath()))
	}
	if doc.Version < 1 || doc.Version > remotesVersion {
		return nil, a.remotesError("has a version this diskyard cannot read", fmt.Errorf("%s: version %d", a.remotesPath(), doc.Version))
	}
	seen := map[string]bool{}
	for _, r := range doc.Remotes {
		if err := r.Validate(); err != nil {
			return nil, a.remotesError("is damaged", fmt.Errorf("%s: %s: %w", a.remotesPath(), r.MountPoint, err))
		}
		if seen[r.MountPoint] {
			return nil, a.remotesError("is damaged", fmt.Errorf("%s: %s is listed twice", a.remotesPath(), r.MountPoint))
		}
		seen[r.MountPoint] = true
	}
	return doc.Remotes, nil
}

func (a *App) saveRemotes(list []storedRemote) error {
	sort.Slice(list, func(i, j int) bool { return list[i].MountPoint < list[j].MountPoint })
	if list == nil {
		list = []storedRemote{}
	}
	data, err := json.MarshalIndent(remotesDoc{Version: remotesVersion, Remotes: list}, "", "  ")
	if err != nil {
		return a.remotesError("could not be written", err)
	}
	if err := fileutil.WriteAtomic(a.remotesPath(), append(data, '\n'), 0o600); err != nil {
		return a.remotesError("could not be written", err)
	}
	return nil
}

// SeedRemotes replaces the record beside st's state file: the demo's
// sample folders, recorded as made by diskyard and without passwords.
func SeedRemotes(sys *system.System, st *store.Store, list []model.Remote, at time.Time) error {
	out := []storedRemote{}
	for _, r := range list {
		if err := r.Validate(); err != nil {
			return err
		}
		out = append(out, storedRemote{Remote: r, Added: at, MadeFolder: true})
	}
	return (&App{Sys: sys, Store: st}).saveRemotes(out)
}

func findRemote(list []storedRemote, id string) int {
	for i, r := range list {
		if r.UnitName() == id {
			return i
		}
	}
	return -1
}

func notFoundRemote(id string) error {
	return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no folder from another server called %q.", id)}
}

// RemoteID is the id of the remote folder at a folder here, for the
// command line, which names folders by where they are.
func RemoteID(mountPoint string) string { return model.EscapeSystemdPath(filepath.Clean(mountPoint)) }

// RemoteSettings is one remote folder's settings as recorded, without its
// password: what "diskyard remote set" starts from.
func (a *App) RemoteSettings(id string) (model.Remote, error) {
	list, err := a.loadRemotes()
	if err != nil {
		return model.Remote{}, err
	}
	i := findRemote(list, id)
	if i < 0 {
		return model.Remote{}, notFoundRemote(id)
	}
	return list[i].Remote, nil
}

// --- reading ---

// Remotes reads every remote folder: from a look up to 30 seconds old
// unless refresh is set.
func (a *App) Remotes(ctx context.Context, refresh bool) (RemotesView, error) {
	fresh := func(age time.Duration) bool { return !refresh && age < remotesMaxAge }
	rep, _, err := a.remotes.cache.get(ctx, a.now, fresh, time.Minute, a.readRemotes)
	if err != nil {
		return RemotesView{}, &Error{Code: CodeInternal, Msg: "Reading the folders from other servers took too long."}
	}
	if rep.err != "" {
		return rep.view, &Error{Code: CodeInternal, Msg: rep.err}
	}
	return rep.view, nil
}

func (a *App) forgetRemotes() { a.remotes.cache.forget() }

func (a *App) readRemotes(ctx context.Context) remotesReport {
	v := RemotesView{Tools: a.Sys.RemoteTools(), Helper: a.remoteHelper(), CheckedAt: a.now().UTC(),
		Outside: []system.OutsideMount{}, Owners: []string{}, Groups: []string{}, Versions: model.RemoteVersions}
	list, err := a.loadRemotes()
	if err != nil {
		v.Error = err.Error()
		return remotesReport{view: v, err: v.Error}
	}
	plain := make([]model.Remote, len(list))
	for i, r := range list {
		plain[i] = r.Remote
	}
	states, err := a.Sys.RemoteStates(ctx, plain)
	if err != nil {
		v.Error = a.Sys.Scrub(err.Error())
		return remotesReport{view: v, err: v.Error}
	}
	shares := map[string][]string{}
	if st, err := a.load(); err == nil {
		for _, sh := range st.Shares {
			if r := remoteOf(plain, sh.Path); r != nil {
				shares[r.MountPoint] = append(shares[r.MountPoint], sh.Name)
			}
		}
	}
	v.Remotes = []RemoteView{}
	for i, r := range list {
		rv := remoteView(r)
		rv.State, rv.Problem = states[i].State, a.Sys.Scrub(states[i].Problem)
		if sp := states[i].Space; sp != nil {
			size, free := int64(sp.Size), int64(sp.Avail)
			used := int64(sp.Size - sp.Free)
			rv.SizeBytes, rv.FreeBytes, rv.UsedBytes = &size, &free, &used
		}
		rv.Shares = append([]string{}, shares[r.MountPoint]...)
		sort.Strings(rv.Shares)
		v.Remotes = append(v.Remotes, rv)
	}
	if out, err := a.Sys.OutsideRemotes(plain); err != nil {
		v.OutsideError = a.Sys.Scrub(err.Error())
	} else {
		v.Outside = out
	}
	users, err := a.Sys.ListUsers(ctx)
	if err != nil {
		v.ChoicesError = "The users could not be read, so a folder from a Windows or Samba server cannot be added now: " + a.Sys.Scrub(err.Error())
	}
	for _, u := range users {
		if !u.Unsupported && u.Name != "root" {
			v.Owners = append(v.Owners, u.Name)
		}
	}
	v.Owners = append(v.Owners, "nobody")
	if groups, err := a.Sys.RemoteGroups(ctx); err != nil {
		v.ChoicesError = "The groups could not be read, so a folder from a Windows or Samba server cannot be added now: " + a.Sys.Scrub(err.Error())
	} else {
		v.Groups = groups
	}
	return remotesReport{view: v}
}

func remoteView(r storedRemote) RemoteView {
	rv := RemoteView{ID: r.UnitName(), Remote: r.Remote, Source: r.Source(), Units: []string{r.UnitName() + ".mount"},
		Shares: []string{}, Secrets: map[string]bool{}, MadeFolder: r.MadeFolder}
	if r.OnDemand {
		rv.Units = append(rv.Units, r.UnitName()+".automount")
	}
	if r.Protocol == model.RemoteSMB {
		rv.Secrets["password"] = r.Credentials != ""
	}
	return rv
}

// remoteOf finds the remote folder path is at or inside; nil when none.
func remoteOf(list []model.Remote, path string) *model.Remote {
	for i := range list {
		mp := list[i].MountPoint
		if path == mp || strings.HasPrefix(path, mp+"/") {
			return &list[i]
		}
	}
	return nil
}

// remoteHelper says whether changes made here can be made: the web service
// needs diskyard-remote@.service; the command line makes them itself.
func (a *App) remoteHelper() RemoteHelperView {
	if !a.viaHelper() {
		return RemoteHelperView{Installed: true}
	}
	for _, dir := range []string{"/etc/systemd/system", "/run/systemd/system", "/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"} {
		if _, err := os.Stat(filepath.Join(dir, RemoteUnitTemplate)); err == nil {
			return RemoteHelperView{Installed: true}
		}
	}
	return RemoteHelperView{Message: "The unit " + RemoteUnitTemplate + " is not installed, so this page cannot add, change or remove folders from other servers. " +
		"Copy packaging/" + RemoteUnitTemplate + " to /etc/systemd/system/ and run \"systemctl daemon-reload\"; or make the change in a terminal, as root, with \"diskyard remote add\" (see \"diskyard help\")."}
}

// --- shares on remote folders ---

// remoteShareRefusal refuses what cannot work on a remote folder: an NFS
// export of a folder that is itself mounted from another server.
func (a *App) remoteShareRefusal(sh *model.Share) error {
	if !sh.NFS.Enabled {
		return nil
	}
	list, err := a.loadRemotes()
	if err != nil {
		return err
	}
	plain := plainRemotes(list)
	r := remoteOf(plain, sh.Path)
	if r == nil {
		return nil
	}
	if r.Protocol == model.RemoteNFS {
		return invalid("Share %q: %s is on %s, a folder from another server over NFS. diskyard does not export an NFS mount again over NFS: the kernel needs an fsid or reexport setting for it that diskyard does not write (exports(5)), and clients' file handles and locks do not survive a restart of either server. Let NFS clients mount %s from %s directly, or share it over SMB only.",
			sh.Name, sh.Path, r.MountPoint, r.Export, r.Server)
	}
	return invalid("Share %q: %s is on %s, a folder from another server over SMB, and the kernel's NFS server cannot export an SMB mount. Share it over SMB only, or let NFS clients reach %s directly.",
		sh.Name, sh.Path, r.MountPoint, r.Server)
}

// remoteShareWarnings says what a share on, or around, a remote folder
// means.
func (a *App) remoteShareWarnings(sh *model.Share) []string {
	list, err := a.loadRemotes()
	if err != nil {
		return []string{err.Error()}
	}
	plain := plainRemotes(list)
	var out []string
	if r := remoteOf(plain, sh.Path); r != nil && sh.SMB.Enabled {
		out = append(out, fmt.Sprintf("Share %s is on %s, a folder from %s: every file travels twice over the network, from %s to this server and on to the client, and the share cannot be reached while %s is off.",
			sh.Name, r.MountPoint, r.Server, r.Server, r.Server))
	}
	for _, r := range plain {
		if strings.HasPrefix(r.MountPoint, sh.Path+"/") {
			out = append(out, fmt.Sprintf("Share %s contains %s, a folder from %s: SMB clients reach its files through this server, and NFS clients of the share see it as an empty folder.",
				sh.Name, r.MountPoint, r.Server))
		}
	}
	return out
}

func plainRemotes(list []storedRemote) []model.Remote {
	out := make([]model.Remote, len(list))
	for i, r := range list {
		out[i] = r.Remote
	}
	return out
}

// --- changes ---

// remoteChange runs one change under the change lock and writes its audit
// line, refusals included; the demo refuses every change.
func (a *App) remoteChange(ctx context.Context, action, asked string, do func(ctx context.Context) (string, error)) error {
	if a.NoOutbound {
		err := invalid("%s", demoRemotes)
		if lerr := a.record(ctx, action, asked, outcome(err), nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
		return err
	}
	unlock, err := a.lock(ctx)
	if err != nil {
		if lerr := a.record(ctx, action, asked, outcome(err), nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
		return err
	}
	defer unlock()
	target, err := do(context.WithoutCancel(ctx))
	if target == "" {
		target = asked
	}
	if lerr := a.record(ctx, action, target, outcome(err), nil, true); lerr != nil {
		a.auditWarning(lerr)
	}
	a.forgetRemotes()
	a.Publish(EventStorage, nil)
	return err
}

// trimRemote tidies what a person typed: spaces around the names, a
// trailing slash on the folders.
func trimRemote(r model.Remote) model.Remote {
	r.Protocol = strings.ToLower(strings.TrimSpace(r.Protocol))
	r.Server = strings.TrimSpace(r.Server)
	r.Share = strings.TrimSpace(r.Share)
	r.Subfolder = strings.Trim(strings.TrimSpace(r.Subfolder), "/")
	r.Export = strings.TrimSpace(r.Export)
	if len(r.Export) > 1 {
		r.Export = strings.TrimRight(r.Export, "/")
	}
	r.MountPoint = strings.TrimSpace(r.MountPoint)
	if len(r.MountPoint) > 1 {
		r.MountPoint = strings.TrimRight(r.MountPoint, "/")
	}
	r.User = strings.TrimSpace(r.User)
	r.Domain = strings.TrimSpace(r.Domain)
	r.Owner = strings.TrimSpace(r.Owner)
	r.Group = strings.TrimSpace(r.Group)
	return r
}

// checkRemotePlace refuses a folder here that is, holds or is inside a
// share's folder, or another remote folder's.
func (a *App) checkRemotePlace(r model.Remote, others []storedRemote) error {
	st, err := a.load()
	if err != nil {
		return err
	}
	mp := r.MountPoint
	for _, sh := range st.Shares {
		switch {
		case sh.Path == mp:
			return invalid("%s is the folder of share %s; a folder from another server needs a folder of its own.", mp, sh.Name)
		case strings.HasPrefix(sh.Path, mp+"/"):
			return invalid("%s holds the folder of share %s, which a folder from another server would hide.", mp, sh.Name)
		case strings.HasPrefix(mp, sh.Path+"/"):
			return invalid("%s is inside the folder of share %s; put a folder from another server beside the shares, then share it on its own if you want to.", mp, sh.Name)
		}
	}
	for _, o := range others {
		switch {
		case o.MountPoint == mp:
			return invalid("%s is already a folder from another server (%s).", mp, o.Source())
		case strings.HasPrefix(mp, o.MountPoint+"/"), strings.HasPrefix(o.MountPoint, mp+"/"):
			return invalid("%s and %s, a folder from %s, would be one inside the other; pick a folder beside it.", mp, o.MountPoint, o.Server)
		}
	}
	return nil
}

// checkTools refuses a protocol whose mount helper is missing, naming the
// package.
func (a *App) checkTools(proto string) error {
	t := a.Sys.RemoteTools()[proto]
	if t.Installed {
		return nil
	}
	name := map[string]string{model.RemoteSMB: "SMB", model.RemoteNFS: "NFS"}[proto]
	if t.Install != "" {
		return invalid("This server cannot mount %s folders yet: install the %s package (%s), then try again.", name, t.Package, t.Install)
	}
	return invalid("This server cannot mount %s folders yet: install the %s package from your distribution, then try again.", name, t.Package)
}

// scrubSecret removes a password and the credentials file from a message.
func (a *App) scrubSecret(err error, password, credentials string) error {
	if err == nil {
		return nil
	}
	clean := func(s string) string {
		if password != "" {
			s = strings.ReplaceAll(s, password, "[redacted]")
		}
		if credentials != "" {
			s = strings.ReplaceAll(s, credentials, "the credentials file")
		}
		return a.Sys.Scrub(s)
	}
	var ae *Error
	if errors.As(err, &ae) {
		return &Error{Code: ae.Code, Msg: clean(ae.Msg), Detail: ae.Detail}
	}
	return &Error{Code: CodeInternal, Msg: clean(err.Error())}
}

// remoteRequestOf is the system layer's request for a stored folder.
func (a *App) remoteRequestOf(ctx context.Context, r storedRemote) (system.RemoteRequest, error) {
	req := system.RemoteRequest{Remote: r.Remote, MadeFolder: r.MadeFolder}
	if r.Protocol == model.RemoteSMB {
		uid, gid, err := a.Sys.RemoteIDs(ctx, r.Owner, r.Group)
		if err != nil {
			return req, hostError(err)
		}
		req.Spec = render.RemoteMountSpec{UID: uid, GID: gid, Credentials: r.Credentials}
	}
	return req, nil
}

// readPassword reads the password back from a stored credentials file.
func (a *App) readPassword(path string) (string, error) {
	if !a.ownSecret(path) {
		return "", &Error{Code: CodeInternal, Msg: "The stored password is not where diskyard keeps it; type it again."}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", &Error{Code: CodeInternal, Msg: "The stored password could not be read (" + a.Sys.Scrub(err.Error()) + "); type it again."}
	}
	for _, line := range strings.Split(string(data), "\n") {
		if pw, ok := strings.CutPrefix(line, "password="); ok {
			return pw, nil
		}
	}
	return "", &Error{Code: CodeInternal, Msg: "The stored password could not be read; type it again."}
}

// AddRemote mounts a folder of another server here and keeps it in the
// record. Audited as remote.add.
func (a *App) AddRemote(ctx context.Context, in RemoteInput) (RemoteView, error) {
	r := trimRemote(in.Remote)
	asked := r.MountPoint + " (" + r.Source() + ")"
	var out RemoteView
	err := a.remoteChange(ctx, "remote.add", asked, func(ctx context.Context) (string, error) {
		if err := r.Validate(); err != nil {
			return "", invalid("%s", upperFirst(err.Error())+".")
		}
		password := ""
		if r.Protocol == model.RemoteSMB {
			if in.Password == nil || *in.Password == "" {
				return "", invalid("Type the password %s signs in with.", r.User)
			}
			password = *in.Password
			if err := model.ValidateRemotePassword(password); err != nil {
				return "", invalid("%s", upperFirst(err.Error())+".")
			}
		} else if in.Password != nil && *in.Password != "" {
			return "", invalid("An NFS folder takes no password.")
		}
		list, err := a.loadRemotes()
		if err != nil {
			return "", err
		}
		if len(list) >= maxRemotes {
			return "", invalid("diskyard keeps at most %d folders from other servers.", maxRemotes)
		}
		if err := a.checkRemotePlace(r, list); err != nil {
			return "", err
		}
		if err := a.checkTools(r.Protocol); err != nil {
			return "", err
		}
		stored := storedRemote{Remote: r, Added: a.now().UTC()}
		if r.Protocol == model.RemoteSMB {
			if _, _, err := a.Sys.RemoteIDs(ctx, r.Owner, r.Group); err != nil {
				return "", hostError(err)
			}
			path, err := a.writeSecretFile(remoteSecret, []byte(render.RemoteCredentials(r.User, password, r.Domain)))
			if err != nil {
				return "", err
			}
			stored.Credentials = path
		}
		fail := func(err error) (string, error) {
			a.removeSecrets(stored.Credentials)
			return "", a.scrubSecret(err, password, stored.Credentials)
		}
		req, err := a.remoteRequestOf(ctx, stored)
		if err != nil {
			return fail(err)
		}
		res, err := a.remoteDo(ctx, remoteRequest{Op: opRemoteAdd, New: &req})
		if err != nil {
			return fail(err)
		}
		stored.MadeFolder = res.MadeFolder
		if err := a.saveRemotes(append(list, stored)); err != nil {
			req.MadeFolder = res.MadeFolder
			if _, uerr := a.remoteDo(ctx, remoteRequest{Op: opRemoteRemove, Old: &req}); uerr != nil {
				err = fmt.Errorf("%w; it was connected, and disconnecting it again failed too (%v), so its units in %s are left behind", err, uerr, system.RemoteUnitDir)
			}
			return fail(err)
		}
		out = remoteView(stored)
		return "", nil
	})
	if err != nil {
		return RemoteView{}, err
	}
	return a.remoteNow(ctx, out), nil
}

// remoteNow is the folder as the page reads it right after a change.
func (a *App) remoteNow(ctx context.Context, fallback RemoteView) RemoteView {
	v, err := a.Remotes(ctx, true)
	if err == nil {
		for _, r := range v.Remotes {
			if r.ID == fallback.ID {
				return r
			}
		}
	}
	return fallback
}

// SetRemote changes a remote folder: everything but the folder here and
// the protocol. It is disconnected and connected again with the new
// settings; if that fails, the old ones are put back. Audited as
// remote.change, naming what changed.
func (a *App) SetRemote(ctx context.Context, id string, in RemoteInput) (RemoteView, error) {
	r := trimRemote(in.Remote)
	var out RemoteView
	err := a.remoteChange(ctx, "remote.change", id, func(ctx context.Context) (string, error) {
		list, err := a.loadRemotes()
		if err != nil {
			return "", err
		}
		i := findRemote(list, id)
		if i < 0 {
			return "", notFoundRemote(id)
		}
		old := list[i]
		target := old.MountPoint
		if r.MountPoint == "" {
			r.MountPoint = old.MountPoint
		}
		if r.Protocol == "" {
			r.Protocol = old.Protocol
		}
		if r.MountPoint != old.MountPoint || r.Protocol != old.Protocol {
			return target, invalid("The folder here and the protocol cannot be changed; remove this folder and add it again.")
		}
		if err := r.Validate(); err != nil {
			return target, invalid("%s", upperFirst(err.Error())+".")
		}
		changed := remoteChanges(old.Remote, r)
		password := ""
		next := storedRemote{Remote: r, Added: old.Added, MadeFolder: old.MadeFolder}
		if r.Protocol == model.RemoteSMB {
			switch {
			case in.Password != nil && *in.Password != "":
				password = *in.Password
				if err := model.ValidateRemotePassword(password); err != nil {
					return target, invalid("%s", upperFirst(err.Error())+".")
				}
				changed = append(changed, "password replaced")
			case !strings.EqualFold(r.Server, old.Server):
				return target, invalid("The server changed, so its password must be typed again: diskyard never sends a stored password to a server it was not typed for.")
			default:
				if password, err = a.readPassword(old.Credentials); err != nil {
					return target, err
				}
			}
			if _, _, err := a.Sys.RemoteIDs(ctx, r.Owner, r.Group); err != nil {
				return target, hostError(err)
			}
			path, err := a.writeSecretFile(remoteSecret, []byte(render.RemoteCredentials(r.User, password, r.Domain)))
			if err != nil {
				return target, err
			}
			next.Credentials = path
		} else if in.Password != nil && *in.Password != "" {
			return target, invalid("An NFS folder takes no password.")
		}
		if len(changed) > 0 {
			target += ": " + strings.Join(changed, ", ")
		}
		fail := func(err error) (string, error) {
			a.removeSecrets(next.Credentials)
			return target, a.scrubSecret(err, password, next.Credentials)
		}
		if len(changed) == 0 {
			a.removeSecrets(next.Credentials)
			out = remoteView(old)
			return target + ": nothing changed", nil
		}
		if err := a.checkTools(r.Protocol); err != nil {
			return fail(err)
		}
		oldReq, err := a.remoteRequestOf(ctx, old)
		if err != nil {
			return fail(err)
		}
		newReq, err := a.remoteRequestOf(ctx, next)
		if err != nil {
			return fail(err)
		}
		if _, err := a.remoteDo(ctx, remoteRequest{Op: opRemoteChange, Old: &oldReq, New: &newReq}); err != nil {
			return fail(err)
		}
		list[i] = next
		if err := a.saveRemotes(list); err != nil {
			// The new units are in place and connected; both credentials
			// files are kept, so neither the units nor the record name a
			// file that is gone.
			return target, &Error{Code: CodeInternal, Msg: err.Error() + " The folder was changed on this server, but diskyard could not record the change; change it again."}
		}
		a.removeSecrets(old.Credentials)
		out = remoteView(next)
		return target, nil
	})
	if err != nil {
		return RemoteView{}, err
	}
	return a.remoteNow(ctx, out), nil
}

// remoteChanges names the fields that differ, never a value.
func remoteChanges(a, b model.Remote) []string {
	var out []string
	add := func(diff bool, name string) {
		if diff {
			out = append(out, name)
		}
	}
	add(a.Server != b.Server, "server")
	add(a.Share != b.Share, "share")
	add(a.Subfolder != b.Subfolder, "sub-folder")
	add(a.Export != b.Export, "export")
	add(a.ReadOnly != b.ReadOnly, "read-only")
	add(a.AllowExec != b.AllowExec, "programs")
	add(a.OnDemand != b.OnDemand, "when to connect")
	add(a.Version != b.Version, "version")
	add(a.User != b.User, "user")
	add(a.Domain != b.Domain, "domain")
	add(a.Owner != b.Owner, "owner")
	add(a.Group != b.Group, "group")
	return out
}

// RemoveRemote disconnects a remote folder and removes its units, its
// credentials and the folder here if diskyard made it. Refused while a
// share or a backup uses it, naming them and who is connected. Audited as
// remote.remove.
func (a *App) RemoveRemote(ctx context.Context, id string) error {
	return a.remoteChange(ctx, "remote.remove", id, func(ctx context.Context) (string, error) {
		list, err := a.loadRemotes()
		if err != nil {
			return "", err
		}
		i := findRemote(list, id)
		if i < 0 {
			return "", notFoundRemote(id)
		}
		r := list[i]
		target := r.MountPoint + " (" + r.Source() + ")"
		if err := a.remoteUsers(ctx, r.Remote); err != nil {
			return target, err
		}
		req, err := a.remoteRequestOf(ctx, r)
		if err != nil {
			// The owner or group is gone; removing uses no ids, so any
			// that pass the check will do.
			req = system.RemoteRequest{Remote: r.Remote, MadeFolder: r.MadeFolder,
				Spec: render.RemoteMountSpec{UID: 65534, GID: 65534, Credentials: r.Credentials}}
		}
		if _, err := a.remoteDo(ctx, remoteRequest{Op: opRemoteRemove, Old: &req}); err != nil {
			return target, a.scrubSecret(err, "", r.Credentials)
		}
		list = append(list[:i], list[i+1:]...)
		if err := a.saveRemotes(list); err != nil {
			return target, err
		}
		a.removeSecrets(r.Credentials)
		return target, nil
	})
}

// remoteUsers refuses while a share or a backup uses the folder, naming
// them and who is connected to those shares now.
func (a *App) remoteUsers(ctx context.Context, r model.Remote) error {
	in := func(p string) bool { return p == r.MountPoint || strings.HasPrefix(p, r.MountPoint+"/") }
	var who []string
	st, err := a.load()
	if err != nil {
		return err
	}
	var shares []string
	for _, sh := range st.Shares {
		if in(sh.Path) {
			shares = append(shares, sh.Name)
			who = append(who, "share "+sh.Name)
		}
	}
	for _, b := range a.backupList() {
		if b.Job == nil {
			continue
		}
		for _, src := range b.Job.Sources {
			if src.Path != "" && in(src.Path) {
				who = append(who, "backup "+b.Name)
				break
			}
		}
	}
	if len(who) == 0 {
		return nil
	}
	msg := fmt.Sprintf("%s is in use by %s; remove or move them first.", r.MountPoint, strings.Join(who, ", "))
	if len(shares) > 0 {
		if v, err := a.Clients(ctx); err == nil {
			var people []string
			for _, name := range shares {
				for _, s := range SessionsOn(v.Report, name) {
					p := s.User
					if p == "" {
						p = "someone"
					}
					people = append(people, p+" from "+s.Address)
				}
			}
			if len(people) > 0 {
				msg += " Connected to those shares now: " + strings.Join(people, ", ") + "."
			}
		}
	}
	return &Error{Code: CodeInUse, Msg: msg}
}

// ConnectRemote tries to connect a remote folder that is down now.
// Audited as remote.connect.
func (a *App) ConnectRemote(ctx context.Context, id string) (RemoteView, error) {
	var out RemoteView
	err := a.remoteChange(ctx, "remote.connect", id, func(ctx context.Context) (string, error) {
		list, err := a.loadRemotes()
		if err != nil {
			return "", err
		}
		i := findRemote(list, id)
		if i < 0 {
			return "", notFoundRemote(id)
		}
		r := list[i]
		target := r.MountPoint + " (" + r.Source() + ")"
		req, err := a.remoteRequestOf(ctx, r)
		if err != nil {
			return target, err
		}
		if _, err := a.remoteDo(ctx, remoteRequest{Op: opRemoteConnect, Old: &req}); err != nil {
			return target, a.scrubSecret(err, "", r.Credentials)
		}
		out = remoteView(r)
		return target, nil
	})
	if err != nil {
		return RemoteView{}, err
	}
	return a.remoteNow(ctx, out), nil
}

// --- the helper unit ---

// The changes a remote request makes.
const (
	opRemoteAdd     = "add"
	opRemoteChange  = "change"
	opRemoteRemove  = "remove"
	opRemoteConnect = "connect"
)

// remoteRequest is one change, as handed to diskyard-remote@.service in
// <state dir>/remote/<id>.json. It names a credentials file, never holds a
// password.
type remoteRequest struct {
	Op  string                `json:"op"`
	Old *system.RemoteRequest `json:"old,omitempty"`
	New *system.RemoteRequest `json:"new,omitempty"`
}

// remoteResult is what the change did, saved as <id>.result.json.
type remoteResult struct {
	OK         bool   `json:"ok"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	MadeFolder bool   `json:"madeFolder"`
}

// RemoteUnit is the helper unit of one request.
func RemoteUnit(id string) string { return "diskyard-remote@" + id + ".service" }

func (a *App) remoteReqDir() string { return filepath.Join(a.stateDir(), "remote") }

// remoteDo makes one change: through the helper unit in the web service,
// else here.
func (a *App) remoteDo(ctx context.Context, req remoteRequest) (remoteResult, error) {
	if !a.viaHelper() {
		res := a.remoteHere(context.WithoutCancel(ctx), req)
		return res, remoteResultError(res)
	}
	id, err := newVolumeID()
	if err != nil {
		return remoteResult{}, &Error{Code: CodeInternal, Msg: "Could not make a request id: " + err.Error()}
	}
	dir := a.remoteReqDir()
	reqFile, resFile := filepath.Join(dir, id+".json"), filepath.Join(dir, id+".result.json")
	defer func() {
		_ = os.Remove(reqFile)
		_ = os.Remove(resFile)
	}()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return remoteResult{}, &Error{Code: CodeInternal, Msg: "Could not prepare the change: " + err.Error()}
	}
	if err := sched.WriteJSON(reqFile, req); err != nil {
		return remoteResult{}, &Error{Code: CodeInternal, Msg: "Could not prepare the change: " + err.Error()}
	}
	unit := RemoteUnit(id)
	// Blocking: the unit is Type=oneshot, so start returns when the change
	// is made. Each mount attempt is bounded to 20 seconds by its unit.
	out, err := a.Sys.Runner.Run(context.WithoutCancel(ctx), "systemctl", []string{"start", "--", unit}, "")
	if err != nil {
		return remoteResult{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("systemctl start %s failed: %s", unit, err)}
	}
	data, rerr := os.ReadFile(resFile)
	switch {
	case errors.Is(rerr, os.ErrNotExist) && out.Code != 0:
		return remoteResult{}, &Error{Code: CodeStartFailed, Msg: startFailure(unit, out) + " Until it is, make the change in a terminal, as root, with \"diskyard remote\"."}
	case errors.Is(rerr, os.ErrNotExist):
		return remoteResult{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("%s finished without saving a result; \"journalctl -u %s\" shows why.", unit, unit)}
	case rerr != nil:
		return remoteResult{}, &Error{Code: CodeInternal, Msg: rerr.Error()}
	}
	var res remoteResult
	if err := sched.StrictJSON(data, &res); err != nil {
		return remoteResult{}, &Error{Code: CodeInternal, Msg: fmt.Sprintf("%s saved a result diskyard cannot read: %v", unit, err)}
	}
	return res, remoteResultError(res)
}

func remoteResultError(r remoteResult) error {
	if r.OK {
		return nil
	}
	code := r.Code
	switch code {
	case CodeInvalid, CodeNotFound, CodeInUse, CodeInternal:
	default:
		code = CodeInternal
	}
	return &Error{Code: code, Msg: r.Message}
}

// RemoteHelperRun is "diskyard remote do ID", what
// diskyard-remote@ID.service runs: it takes the request the web service
// left, checks it as a client's input (and that a folder it changes or
// removes is in the record), makes the change and leaves the result.
func (a *App) RemoteHelperRun(ctx context.Context, id string) error {
	if !volumeIDRe.MatchString(id) {
		return fmt.Errorf("%q is not a request id", id)
	}
	dir := a.remoteReqDir()
	reqFile := filepath.Join(dir, id+".json")
	data, err := os.ReadFile(reqFile)
	if err != nil {
		return fmt.Errorf("could not read the request: %w", err)
	}
	_ = os.Remove(reqFile) // taken; a request is never made twice
	var req remoteRequest
	var res remoteResult
	if err := sched.StrictJSON(data, &req); err != nil {
		res = remoteResult{Code: CodeInvalid, Message: "The request is damaged: " + err.Error()}
	} else if err := a.checkHelperRequest(req); err != nil {
		res = remoteResult{Code: CodeInvalid, Message: err.Error()}
	} else {
		res = a.remoteHere(ctx, req)
	}
	return sched.WriteJSON(filepath.Join(dir, id+".result.json"), res)
}

// checkHelperRequest checks what only the helper can trust: the folder a
// change, removal or connection names is the one the record lists, and a
// credentials file is one diskyard made.
func (a *App) checkHelperRequest(req remoteRequest) error {
	list, err := a.loadRemotes()
	if err != nil {
		return err
	}
	if req.New != nil && req.New.Remote.Protocol == model.RemoteSMB && !a.ownSecret(req.New.Spec.Credentials) {
		return errors.New("the credentials file is not one diskyard made")
	}
	if req.Old != nil {
		i := findRemote(list, req.Old.Remote.UnitName())
		if i < 0 || list[i].Remote != req.Old.Remote || list[i].MadeFolder != req.Old.MadeFolder {
			return errors.New("the folder to change is not the one diskyard's record lists")
		}
		if list[i].Credentials != req.Old.Spec.Credentials {
			return errors.New("the folder's credentials file is not the one diskyard's record lists")
		}
	}
	if req.Op == opRemoteAdd && req.New != nil && findRemote(list, req.New.Remote.UnitName()) >= 0 {
		return errors.New("the folder is in diskyard's record already")
	}
	return nil
}

// remoteHere makes one change in this process.
func (a *App) remoteHere(ctx context.Context, req remoteRequest) remoteResult {
	var res remoteResult
	var err error
	switch {
	case req.Op == opRemoteAdd && req.New != nil && req.Old == nil:
		res.MadeFolder, err = a.Sys.AddRemote(ctx, *req.New)
	case req.Op == opRemoteChange && req.New != nil && req.Old != nil:
		err = a.Sys.ChangeRemote(ctx, *req.Old, *req.New)
	case req.Op == opRemoteRemove && req.Old != nil && req.New == nil:
		err = a.Sys.RemoveRemote(ctx, *req.Old)
	case req.Op == opRemoteConnect && req.Old != nil && req.New == nil:
		err = a.Sys.ConnectRemote(ctx, *req.Old)
	default:
		err = invalid("%q is not a change diskyard makes.", req.Op)
	}
	if err == nil {
		res.OK = true
		return res
	}
	var ae *Error
	var mf *system.MountFailure
	switch {
	case errors.As(err, &ae):
	case errors.As(err, &mf):
		// A mount that did not happen is the input's doing (a password, a
		// name), not the host's; the whole message keeps what was put back.
		ae = &Error{Code: CodeInvalid, Msg: upperFirst(err.Error())}
	default:
		_ = errors.As(hostError(err), &ae)
	}
	res.Code, res.Message = ae.Code, a.Sys.Scrub(ae.Msg)
	return res
}

// --- problems ---

// remoteProblems are the folders that are down, not answering or covered,
// for the health answer and the alerts. A folder a share uses is
// "shares-down" (failed); one nothing shares is "down" (degraded).
func (a *App) remoteProblems(ctx context.Context, cached bool) ([]keyedProblem, string, error) {
	list, err := a.loadRemotes()
	if err != nil || len(list) == 0 {
		return nil, "", err
	}
	var v RemotesView
	if cached {
		rep, _, ok := a.remotes.cache.peek()
		if !ok {
			return nil, "The folders from other servers have not been read yet since diskyard started.", nil
		}
		if rep.err != "" {
			return nil, "", errors.New(rep.err)
		}
		v = rep.view
	} else {
		var err error
		if v, err = a.Remotes(ctx, false); err != nil {
			return nil, "", err
		}
	}
	var out []keyedProblem
	for _, r := range v.Remotes {
		if r.Problem == "" {
			continue
		}
		if len(r.Shares) > 0 {
			out = append(out, keyedProblem{Key: "remote:" + r.ID + ":shares-down",
				Message: r.Problem + " " + plural(len(r.Shares), "Share ", "Shares ") + strings.Join(r.Shares, ", ") + " cannot be reached until it is back."})
			continue
		}
		out = append(out, keyedProblem{Key: "remote:" + r.ID + ":down", Message: r.Problem})
	}
	return out, "", nil
}
