package app

// Cloud mirrors and remotes set on the page, kept in settings.json's
// "mirrors" and "mirror_remotes" sections in the config's own shape, so the
// config's validation checks them. The config file's "mirrors" win by name.
//
// What the page may not set: an env file or a heartbeat (written in the
// config file), a folder outside the shares, a new mirror in mirror mode,
// and a switch to mirror mode without a check of what it would delete.
// Remotes set here are B2 and S3-compatible storage only, defined to rclone
// by RCLONE_CONFIG_<NAME>_* variables in a secrets env file; remotes that
// sign in through a browser are made with "rclone config".

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"diskyard/internal/backup"
	"diskyard/internal/mirror"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

const (
	sectionMirrors       = "mirrors"
	sectionMirrorRemotes = "mirror_remotes"
)

var mirrorSettings = settingsKind{
	demo:  "This demo sends nothing anywhere and keeps no keys, so cloud mirrors cannot be set up here.",
	event: EventBackups,
}

// mirrorsInForce is every mirror in force (the config's, then the page's
// whose name the config does not use) and the page's remotes.
type mirrorsInForce struct {
	list     []system.MirrorConfig
	page     map[string]bool
	shadowed []system.MirrorConfig
	remotes  []system.MirrorRemote
}

// pageMirrorsIn reads the page's two sections, checked as the config's would
// be.
func (a *App) pageMirrorsIn(d settingsDoc) ([]system.MirrorConfig, []system.MirrorRemote, error) {
	var list []system.MirrorConfig
	if _, err := a.section(d, sectionMirrors, &list); err != nil {
		return nil, nil, err
	}
	var remotes []system.MirrorRemote
	if _, err := a.section(d, sectionMirrorRemotes, &remotes); err != nil {
		return nil, nil, err
	}
	if err := system.ValidateMirrors(list); err != nil {
		return nil, nil, a.settingsError("is damaged", fmt.Errorf("%s: %w", a.SettingsPath(), err))
	}
	for _, m := range list {
		if m.EnvFile != "" || m.Heartbeat != nil {
			return nil, nil, a.settingsError("is damaged", fmt.Errorf("%s: mirror %q has an env file or heartbeat, which are set in the config file only", a.SettingsPath(), m.Name))
		}
	}
	if err := system.ValidateMirrorRemotes(remotes); err != nil {
		return nil, nil, a.settingsError("is damaged", fmt.Errorf("%s: %w", a.SettingsPath(), err))
	}
	for _, r := range remotes {
		if r.EnvFile == "" {
			return nil, nil, a.settingsError("is damaged", fmt.Errorf("%s: remote %q has no keys file", a.SettingsPath(), r.Name))
		}
	}
	return list, remotes, nil
}

func (a *App) mergeMirrors(page []system.MirrorConfig, remotes []system.MirrorRemote) mirrorsInForce {
	f := mirrorsInForce{list: append([]system.MirrorConfig(nil), a.Sys.Cfg.Mirrors...), page: map[string]bool{}, remotes: remotes}
	inCfg := map[string]bool{}
	for _, m := range a.Sys.Cfg.Mirrors {
		inCfg[strings.ToLower(m.Name)] = true
	}
	for _, m := range page {
		if inCfg[strings.ToLower(m.Name)] {
			f.shadowed = append(f.shadowed, m)
			continue
		}
		f.list = append(f.list, m)
		f.page[strings.ToLower(m.Name)] = true
	}
	return f
}

// mirrors returns the mirrors in force, read from settings.json at every
// call. With a damaged settings.json the config's are returned, with the
// error.
func (a *App) mirrors() (mirrorsInForce, error) {
	d, err := a.loadSettings()
	if err != nil {
		return a.mergeMirrors(nil, nil), err
	}
	page, remotes, err := a.pageMirrorsIn(d)
	if err != nil {
		return a.mergeMirrors(nil, nil), err
	}
	return a.mergeMirrors(page, remotes), nil
}

func findMirror(list []system.MirrorConfig, name string) int {
	return slices.IndexFunc(list, func(m system.MirrorConfig) bool { return strings.EqualFold(m.Name, name) })
}

func findMirrorRemote(list []system.MirrorRemote, name string) int {
	return slices.IndexFunc(list, func(r system.MirrorRemote) bool { return strings.EqualFold(r.Name, name) })
}

// --- the page's shapes ---

// MirrorInput is a mirror as the page sends it.
type MirrorInput struct {
	Name        string        `json:"name"`
	Folder      string        `json:"folder"`
	Destination string        `json:"destination"`
	Mode        string        `json:"mode"`
	Schedule    ScheduleInput `json:"schedule"`
	// MaxDelete is the delete limit in mirror mode; null for the default.
	MaxDelete      *int     `json:"maxDelete"`
	LimitUploadKiB int      `json:"limitUploadKiB"`
	Excludes       []string `json:"excludes"`
}

// MirrorSetting is a mirror set on the page, as the page edits it.
type MirrorSetting struct {
	MirrorInput
	// Shadowed is set when the config has a mirror of the same name.
	Shadowed bool `json:"shadowed"`
}

// MirrorRemoteInput is a remote as the page sends it. Keys holds what was typed:
// keyId and applicationKey for B2, accessKeyId and secretAccessKey for S3.
// A key not sent keeps what is stored, while the kind stays the same.
type MirrorRemoteInput struct {
	Name     string            `json:"name"`
	Kind     string            `json:"kind"`
	Provider string            `json:"provider"`
	Endpoint string            `json:"endpoint"`
	Region   string            `json:"region"`
	Keys     map[string]string `json:"keys"`
}

// RemoteSetting is a remote set on the page, with which keys are stored and
// never their values.
type RemoteSetting struct {
	Name     string          `json:"name"`
	Kind     string          `json:"kind"`
	Provider string          `json:"provider"`
	Endpoint string          `json:"endpoint"`
	Region   string          `json:"region"`
	Keys     map[string]bool `json:"keys"`
}

// MirrorSettings is GET /api/settings/mirrors.
type MirrorSettings struct {
	Mirrors []MirrorSetting `json:"mirrors"`
	Remotes []RemoteSetting `json:"remotes"`
	// ConfigNames are the mirrors set in the config file.
	ConfigNames []string `json:"configNames"`
	ShareRoots  []string `json:"shareRoots"`
	S3Providers []string `json:"s3Providers"`
	// DefaultMaxDelete is the delete limit when none is set.
	DefaultMaxDelete int `json:"defaultMaxDelete"`
}

// remoteKeyTable maps the page's key names to rclone's options, by kind.
var remoteKeyTable = map[string]map[string]string{
	system.RemoteB2: {"keyId": "ACCOUNT", "applicationKey": "KEY"},
	system.RemoteS3: {"accessKeyId": "ACCESS_KEY_ID", "secretAccessKey": "SECRET_ACCESS_KEY"},
}

var remoteKeyLabels = map[string]string{
	"keyId": "key ID", "applicationKey": "application key", "accessKeyId": "access key ID", "secretAccessKey": "secret access key",
}

func mirrorInput(m system.MirrorConfig) MirrorInput {
	in := MirrorInput{Name: m.Name, Folder: m.Source, Destination: m.Destination, Mode: m.EffectiveMode(),
		Schedule: scheduleIn(m.Schedule), LimitUploadKiB: m.LimitUploadKiB, Excludes: append([]string{}, m.Excludes...)}
	if m.MaxDelete != nil {
		n := *m.MaxDelete
		in.MaxDelete = &n
	}
	return in
}

// readRemoteKeys reads a page remote's keys file: rclone's option (ACCOUNT,
// KEY, ...) to value, secret ones only.
func (a *App) readRemoteKeys(r system.MirrorRemote) (map[string]string, error) {
	vars, err := backup.ReadEnvFile(a.Sys.HostPath(r.EnvFile))
	if err != nil {
		return nil, a.settingsError("keys of remote "+r.Name+" could not be read", err)
	}
	out := map[string]string{}
	for _, v := range vars {
		for _, opt := range remoteKeyTable[r.Kind] {
			if v.Name == system.RemoteEnvName(r.Name, opt) {
				out[opt] = v.Value
			}
		}
	}
	return out, nil
}

// MirrorSettings describes the mirrors and remotes set on the page.
func (a *App) MirrorSettings() (MirrorSettings, error) {
	v := MirrorSettings{Mirrors: []MirrorSetting{}, Remotes: []RemoteSetting{}, ConfigNames: []string{},
		ShareRoots: append([]string{}, a.Sys.Cfg.ShareRoots...), S3Providers: system.S3Providers, DefaultMaxDelete: system.DefaultMaxDelete}
	for _, m := range a.Sys.Cfg.Mirrors {
		v.ConfigNames = append(v.ConfigNames, m.Name)
	}
	d, err := a.loadSettings()
	if err != nil {
		return v, err
	}
	page, remotes, err := a.pageMirrorsIn(d)
	if err != nil {
		return v, err
	}
	f := a.mergeMirrors(page, remotes)
	for _, m := range page {
		v.Mirrors = append(v.Mirrors, MirrorSetting{MirrorInput: mirrorInput(m), Shadowed: !f.page[strings.ToLower(m.Name)]})
	}
	for _, r := range remotes {
		s := RemoteSetting{Name: r.Name, Kind: r.Kind, Provider: r.Provider, Endpoint: r.Endpoint, Region: r.Region, Keys: map[string]bool{}}
		keys, err := a.readRemoteKeys(r)
		if err != nil {
			return v, err
		}
		for page, opt := range remoteKeyTable[r.Kind] {
			s.Keys[page] = keys[opt] != ""
		}
		v.Remotes = append(v.Remotes, s)
	}
	return v, nil
}

// --- mirrors ---

func errMirrorInConfig(name string) error {
	return invalid("Mirror %s is set in the config file, so it cannot be changed here. To set it here instead, remove it from the \"mirrors\" list in the config, restart diskyard, then add it on this page.", name)
}

// mirrorWords turns a validation error from the config's rules into the
// page's words.
func mirrorWords(msg string) string {
	if i := strings.Index(msg, "\": "); strings.HasPrefix(msg, "config: mirror \"") && i > 0 {
		msg = msg[i+3:]
	}
	msg = strings.TrimPrefix(msg, "config: ")
	r := strings.NewReplacer("source:", "folder:", "max_delete", "the delete limit", "limit_upload_kib", "the upload limit")
	msg = r.Replace(msg)
	if msg != "" {
		msg = strings.ToUpper(msg[:1]) + msg[1:]
	}
	return strings.TrimSuffix(msg, ".") + "."
}

// buildMirror checks a mirror as the page sends it.
func (a *App) buildMirror(in MirrorInput, f mirrorsInForce) (system.MirrorConfig, error) {
	m := system.MirrorConfig{Name: strings.TrimSpace(in.Name), Source: strings.TrimSpace(in.Folder), Destination: strings.TrimSpace(in.Destination),
		Mode: in.Mode, Schedule: scheduleOf(in.Schedule), LimitUploadKiB: in.LimitUploadKiB}
	if m.Mode == "" {
		m.Mode = system.MirrorCopy
	}
	if m.Name == "" {
		return m, invalid("Type a name for the mirror.")
	}
	if m.Source == "" {
		return m, invalid("Choose the folder to mirror.")
	}
	if m.Destination == "" {
		return m, invalid("Type where the copy goes, as REMOTE:path, such as b2:my-bucket/photos.")
	}
	for _, e := range in.Excludes {
		if e = strings.TrimSpace(e); e != "" {
			m.Excludes = append(m.Excludes, e)
		}
	}
	if m.Mode == system.MirrorMirror && in.MaxDelete != nil {
		n := *in.MaxDelete
		m.MaxDelete = &n
	}
	if err := system.ValidateMirrors([]system.MirrorConfig{m}); err != nil {
		return m, invalid("%s", mirrorWords(err.Error()))
	}
	// The folder: a share's folder or one inside it, reached without a link.
	if err := a.Sys.CheckPath(m.Source); err != nil {
		return m, invalid("The folder %s cannot be mirrored from here: %s. A mirror set here takes a folder inside the share roots (%s); others are set in the config file.",
			m.Source, strings.TrimSuffix(a.Sys.Scrub(err.Error()), "."), strings.Join(a.Sys.Cfg.ShareRoots, ", "))
	}
	if _, _, ok := a.shareHolding(m.Source); !ok {
		return m, invalid("The folder %s is not in a share. Choose a share's folder, or a folder inside one.", m.Source)
	}
	if _, ok := a.originalFolder(m.Source); !ok {
		return m, invalid("The folder %s is not there, or is reached through a link. Choose a folder that is there now.", m.Source)
	}
	// The remote: one set here, or one rclone knows.
	remote, _, _ := system.ParseDestination(m.Destination)
	if _, ok := f.pageRemote(m.Destination); !ok {
		if r, err := mirror.ReadRemotes(a.stateDir()); err == nil && r != nil && r.Error == "" &&
			!slices.ContainsFunc(r.Names, func(n string) bool { return n == remote }) {
			return m, invalid("rclone has no remote called %s. Add it here (B2 or S3), or make it with rclone config on the server and choose Look again.", remote)
		}
	}
	return m, nil
}

// mirrorChanges lists what changed, for the audit line.
func mirrorChanges(before, after system.MirrorConfig) []string {
	var out []string
	add := func(label string, differ bool) {
		if differ {
			out = append(out, label+" changed")
		}
	}
	add("folder", before.Source != after.Source)
	add("destination", before.Destination != after.Destination)
	if before.EffectiveMode() != after.EffectiveMode() {
		out = append(out, "mode "+before.EffectiveMode()+" to "+after.EffectiveMode())
	}
	add("schedule", sched.Describe(before.Schedule) != sched.Describe(after.Schedule))
	add("delete limit", before.MaxDeletes() != after.MaxDeletes() && after.EffectiveMode() == system.MirrorMirror)
	add("upload limit", before.LimitUploadKiB != after.LimitUploadKiB)
	add("excludes", !slices.Equal(before.Excludes, after.Excludes))
	return out
}

// SaveMirror adds a mirror (name "") or changes the page's mirror called
// name. A new mirror is a copy. A switch to mirror mode needs a check of
// these settings in mirror mode, finished well in the last day, and
// nothing else changed in the same save.
func (a *App) SaveMirror(ctx context.Context, name string, in MirrorInput) (MirrorSetting, error) {
	action, asked := "mirror.settings.add", in.Name
	if name != "" {
		action, asked = "mirror.settings.change", name
	}
	var out MirrorSetting
	err := a.settingsChangeOf(ctx, mirrorSettings, action, asked, func() (string, error) {
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		page, remotes, err := a.pageMirrorsIn(d)
		if err != nil {
			return "", err
		}
		f := a.mergeMirrors(page, remotes)
		at := -1
		var old *system.MirrorConfig
		if name != "" {
			if findMirror(a.Sys.Cfg.Mirrors, name) >= 0 {
				return "", errMirrorInConfig(name)
			}
			if at = findMirror(page, name); at < 0 {
				return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no mirror called %q set on this page.", name)}
			}
			o := page[at]
			old = &o
			if n := strings.TrimSpace(in.Name); n != "" && !strings.EqualFold(n, o.Name) {
				return "", invalid("A mirror's name cannot be changed: its history is kept under it. Add a new mirror instead, then remove this one.")
			}
			in.Name = o.Name
		} else {
			n := strings.TrimSpace(in.Name)
			if findMirror(a.Sys.Cfg.Mirrors, n) >= 0 {
				return "", invalid("There is already a mirror called %s in the config file; choose another name.", n)
			}
			if findMirror(page, n) >= 0 {
				return "", invalid("There is already a mirror called %s; choose another name.", n)
			}
			if len(f.list) >= 64 {
				return "", invalid("There are 64 mirrors already, the most diskyard keeps.")
			}
		}
		m, err := a.buildMirror(in, f)
		if err != nil {
			return "", err
		}
		if m.Mode == system.MirrorMirror {
			switch {
			case old == nil:
				return "", invalid("A new mirror starts as a copy, which never deletes. Save it as a copy, choose Check what would change as a mirror, then switch it.")
			case old.EffectiveMode() != system.MirrorMirror:
				if err := a.mirrorSwitchAllowed(*old, m); err != nil {
					return "", err
				}
			}
		}
		if old != nil && a.mirrorRunning(old.Name) && (old.Source != m.Source || old.Destination != m.Destination || old.EffectiveMode() != m.EffectiveMode()) {
			return "", &Error{Code: CodeRunning, Msg: fmt.Sprintf("Mirror %s is running now; wait for it to finish, or stop it, then change where it copies.", m.Name)}
		}
		next := append([]system.MirrorConfig(nil), page...)
		if at >= 0 {
			next[at] = m
		} else {
			next = append(next, m)
		}
		if err := d.put(sectionMirrors, next); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		out = MirrorSetting{MirrorInput: mirrorInput(m)}
		target := m.Name + " (" + m.EffectiveMode() + " to " + m.Destination + ")"
		if old == nil {
			return target + ": added, runs " + sched.Describe(m.Schedule), nil
		}
		if ch := mirrorChanges(*old, m); len(ch) > 0 {
			target += ": " + strings.Join(ch, ", ")
		}
		return target, nil
	})
	return out, err
}

// mirrorSwitchAllowed is the rule for switching a copy to mirror mode: the
// last check was of these settings in mirror mode, finished well within a
// day, and nothing but the mode and delete limit changes now.
func (a *App) mirrorSwitchAllowed(old, next system.MirrorConfig) error {
	as := old
	as.Mode = system.MirrorMirror
	if mirror.Fingerprint(as) != mirror.Fingerprint(next) {
		return invalid("Save the other changes first, with the mirror still a copy. Then check what would change as a mirror, and switch it.")
	}
	c, err := mirror.ReadRecord(a.mirrorDir(old.Name), mirror.KindCheck)
	if err != nil {
		return &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	if c == nil || c.Outcome != mirror.OutcomeOK || c.Finished == nil || c.Fingerprint != mirror.Fingerprint(next) || a.now().Sub(*c.Finished) >= checkValidFor {
		return invalid("Before %s can delete at the destination, see what it would delete: choose Check what would change as a mirror, read the result, then switch it. A check is good for a day.", old.Name)
	}
	return nil
}

// RemoveMirror deletes a mirror set on the page. Nothing at the destination
// is touched. Its history is moved aside to <state>/mirror-removed/. Refused
// while it runs.
func (a *App) RemoveMirror(ctx context.Context, name string) error {
	return a.settingsChangeOf(ctx, mirrorSettings, "mirror.settings.remove", name, func() (string, error) {
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		page, _, err := a.pageMirrorsIn(d)
		if err != nil {
			return "", err
		}
		at := findMirror(page, name)
		shadowed := findMirror(a.Sys.Cfg.Mirrors, name) >= 0
		if shadowed && at < 0 {
			return "", errMirrorInConfig(name)
		}
		if at < 0 {
			return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no mirror called %q set on this page.", name)}
		}
		gone := page[at]
		var unlock func()
		dir := a.mirrorDir(gone.Name)
		if !shadowed {
			if a.mirrorCancel(gone.Name) != nil {
				return "", &Error{Code: CodeRunning, Msg: fmt.Sprintf("Mirror %s is running now; wait for it to finish, or stop it, then remove it.", gone.Name)}
			}
			if _, err := os.Stat(dir); err == nil {
				unlock, err = sched.Lock(ctx, dir)
				if errors.Is(err, sched.ErrRunning) {
					return "", &Error{Code: CodeRunning, Msg: fmt.Sprintf("Mirror %s is running now; wait for it to finish, or stop it, then remove it.", gone.Name)}
				}
				if err != nil {
					return "", &Error{Code: CodeInternal, Msg: "The mirror's state could not be locked: " + a.Sys.Scrub(err.Error())}
				}
				defer unlock()
			}
		}
		next := append(append([]system.MirrorConfig(nil), page[:at]...), page[at+1:]...)
		var section any = next
		if len(next) == 0 {
			section = nil
		}
		if err := d.put(sectionMirrors, section); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		target := gone.Name + " (" + gone.Destination + "): removed; nothing at the destination was deleted"
		if shadowed {
			target += "; not in use (the config file's stays)"
		}
		if unlock != nil {
			kept := filepath.Join(a.stateDir(), "mirror-removed", gone.Name+"-"+a.now().UTC().Format("20060102T150405Z"))
			if err := os.MkdirAll(filepath.Dir(kept), 0o700); err == nil {
				err = os.Rename(dir, kept)
			}
			if err != nil {
				a.logger().Printf("warning: the history of the removed mirror %s could not be moved aside: %s", gone.Name, a.Sys.Scrub(err.Error()))
			} else {
				target += "; history kept in " + a.hostVisible(kept)
			}
		}
		return target, nil
	})
}

// --- remotes ---

// writeRemoteKeys writes a remote's whole definition to a new env file
// under secrets/ and reads it back as a run will.
func (a *App) writeRemoteKeys(vars map[string]string) (string, error) {
	names := make([]string, 0, len(vars))
	for n := range vars {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Written by diskyard from its web page. Do not edit; change the remote on the Backups page.\n")
	for _, n := range names {
		b.WriteString(envFileLine(n, vars[n]))
	}
	path, err := a.writeSecretFile(sectionMirrors, []byte(b.String()))
	if err != nil {
		return "", err
	}
	back, err := backup.ReadEnvFile(path)
	ok := err == nil && len(back) == len(vars)
	for _, v := range back {
		ok = ok && vars[v.Name] == v.Value
	}
	if !ok {
		a.removeSecrets(path)
		if err == nil {
			err = errors.New("it does not read back as written")
		}
		return "", a.settingsError("keys could not be written", err)
	}
	return path, nil
}

// SaveMirrorRemote adds a remote (name "") or changes the page's remote
// called name. Its keys are kept in a new env file under secrets/; they are
// never shown, logged or sent back.
func (a *App) SaveMirrorRemote(ctx context.Context, name string, in MirrorRemoteInput) (RemoteSetting, error) {
	action, asked := "mirror.remote.add", in.Name
	if name != "" {
		action, asked = "mirror.remote.change", name
	}
	var out RemoteSetting
	err := a.settingsChangeOf(ctx, mirrorSettings, action, asked, func() (string, error) {
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		page, remotes, err := a.pageMirrorsIn(d)
		if err != nil {
			return "", err
		}
		at := -1
		var old *system.MirrorRemote
		r := system.MirrorRemote{Name: strings.TrimSpace(in.Name), Kind: in.Kind, Provider: strings.TrimSpace(in.Provider),
			Endpoint: strings.TrimSpace(in.Endpoint), Region: strings.TrimSpace(in.Region)}
		if name != "" {
			if at = findMirrorRemote(remotes, name); at < 0 {
				return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no remote called %q set on this page.", name)}
			}
			o := remotes[at]
			old = &o
			if r.Name != "" && !strings.EqualFold(r.Name, o.Name) {
				return "", invalid("A remote's name cannot be changed: mirrors send to it by name. Add a new remote instead.")
			}
			r.Name = o.Name
		} else {
			if r.Name == "" {
				return "", invalid("Type a name for the remote, such as b2 or offsite.")
			}
			if findMirrorRemote(remotes, r.Name) >= 0 {
				return "", invalid("There is already a remote called %s; choose another name.", r.Name)
			}
			if rl, err := mirror.ReadRemotes(a.stateDir()); err == nil && rl != nil &&
				slices.ContainsFunc(rl.Names, func(n string) bool { return strings.EqualFold(n, r.Name) }) {
				return "", invalid("rclone's own config already has a remote called %s; choose another name, or use that one.", r.Name)
			}
		}
		if r.Kind == system.RemoteB2 {
			r.Provider, r.Endpoint, r.Region = "", "", ""
		}
		if err := r.Validate(); err != nil {
			msg := err.Error()
			return "", invalid("%s.", strings.ToUpper(msg[:1])+strings.TrimSuffix(msg[1:], "."))
		}
		for k := range in.Keys {
			if _, ok := remoteKeyTable[r.Kind][k]; !ok {
				return "", invalid("A %s remote has no key called %s.", strings.ToUpper(r.Kind), k)
			}
		}
		var stored map[string]string
		if old != nil && old.Kind == r.Kind {
			if stored, err = a.readRemoteKeys(*old); err != nil {
				return "", err
			}
		}
		keys := map[string]string{}
		for page, opt := range remoteKeyTable[r.Kind] {
			v, typed := in.Keys[page]
			v = strings.TrimSpace(v)
			switch {
			case typed && v != "":
				if err := checkSecretValue(remoteKeyLabels[page], v); err != nil {
					return "", err
				}
				keys[opt] = v
			case stored[opt] != "":
				keys[opt] = stored[opt]
			default:
				return "", invalid("Type the %s.", remoteKeyLabels[page])
			}
		}
		path, err := a.writeRemoteKeys(system.RemoteEnv(r, keys))
		if err != nil {
			return "", err
		}
		r.EnvFile = a.hostVisible(path)
		next := append([]system.MirrorRemote(nil), remotes...)
		if at >= 0 {
			next[at] = r
		} else {
			next = append(next, r)
		}
		if err := system.ValidateMirrorRemotes(next); err != nil {
			a.removeSecrets(path)
			return "", invalid("%s.", err.Error())
		}
		if err := d.put(sectionMirrorRemotes, next); err != nil {
			a.removeSecrets(path)
			return "", err
		}
		_ = page
		if err := a.saveSettings(d); err != nil {
			a.removeSecrets(path)
			return "", err
		}
		if old != nil {
			a.removeSecrets(a.Sys.HostPath(old.EnvFile))
		}
		out = RemoteSetting{Name: r.Name, Kind: r.Kind, Provider: r.Provider, Endpoint: r.Endpoint, Region: r.Region, Keys: map[string]bool{}}
		for page := range remoteKeyTable[r.Kind] {
			out.Keys[page] = true
		}
		target := r.Name + " (" + r.Kind
		if r.Provider != "" {
			target += ", " + r.Provider
		}
		target += ")"
		if old == nil {
			return target + ": added", nil
		}
		var ch []string
		if old.Kind != r.Kind || old.Provider != r.Provider || old.Endpoint != r.Endpoint || old.Region != r.Region {
			ch = append(ch, "settings changed")
		}
		for page := range remoteKeyTable[r.Kind] {
			if v := strings.TrimSpace(in.Keys[page]); v != "" {
				ch = append(ch, remoteKeyLabels[page]+" changed")
			}
		}
		sort.Strings(ch)
		if len(ch) > 0 {
			target += ": " + strings.Join(ch, ", ")
		}
		return target, nil
	})
	return out, err
}

// RemoveMirrorRemote deletes a remote set on the page and its keys file.
// Refused while a mirror in force sends to it.
func (a *App) RemoveMirrorRemote(ctx context.Context, name string) error {
	return a.settingsChangeOf(ctx, mirrorSettings, "mirror.remote.remove", name, func() (string, error) {
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		page, remotes, err := a.pageMirrorsIn(d)
		if err != nil {
			return "", err
		}
		at := findMirrorRemote(remotes, name)
		if at < 0 {
			return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no remote called %q set on this page.", name)}
		}
		gone := remotes[at]
		f := a.mergeMirrors(page, remotes)
		var users []string
		for _, m := range append(f.list, f.shadowed...) {
			if r, ok := f.pageRemote(m.Destination); ok && r.Name == gone.Name {
				users = append(users, m.Name)
			}
		}
		if len(users) > 0 {
			return "", invalid("Remote %s is used by %s. Remove those mirrors, or send them elsewhere, first.", gone.Name, strings.Join(users, ", "))
		}
		next := append(append([]system.MirrorRemote(nil), remotes[:at]...), remotes[at+1:]...)
		var section any = next
		if len(next) == 0 {
			section = nil
		}
		if err := d.put(sectionMirrorRemotes, section); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		a.removeSecrets(a.Sys.HostPath(gone.EnvFile))
		return gone.Name + " (" + gone.Kind + "): removed; nothing in the storage was deleted", nil
	})
}
