package app

// Cloud mirrors: a copy of one folder kept at a cloud provider with rclone,
// on a schedule. Like the backup jobs, the web service never runs one: it
// reads the state files the runner writes (internal/mirror), leaves a
// request and starts diskyard-mirror@NAME.service when a run is due or
// asked for, and turns failed and stale mirrors into problems for the
// alerts. On the fake host a run happens in this process, with the fake
// rclone. See DESIGN.md, "Cloud mirrors".

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/job"
	"diskyard/internal/mirror"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// RemotesInstance is the instance of diskyard-mirror@.service that lists
// root's rclone remotes. A mirror's name cannot start with "_".
const RemotesInstance = "_remotes"

// MirrorUnit names the unit that runs a mirror (or, for RemotesInstance,
// lists the remotes).
func MirrorUnit(name string) string { return "diskyard-mirror@" + name + ".service" }

// mirrorState is App's share of the cloud mirrors.
type mirrorState struct {
	mu sync.Mutex
	// cancel stops the runs this process makes (the fake host).
	cancel map[string]context.CancelFunc
	// seen is what the scheduler last saw of each mirror, so it can publish
	// an event when a run starts, moves or ends.
	seen        map[string]string
	running     bool
	settingsErr string
	// listed is set once the scheduler has asked for the remotes.
	listed bool
	tick   time.Duration
}

func (a *App) mirrorDir(name string) string { return mirror.Dir(a.stateDir(), name) }

// rcloneConfig is rclone's --config: the config file's rclone_config, as
// this process opens it; "" for rclone's default.
func (a *App) rcloneConfig() string {
	if a.Sys.Cfg.RcloneConfig == "" {
		return ""
	}
	return a.Sys.HostPath(a.Sys.Cfg.RcloneConfig)
}

// mirrorEntry finds a mirror in force by name, ignoring case.
func (a *App) mirrorEntry(name string) (system.MirrorConfig, mirrorsInForce, error) {
	f, ferr := a.mirrors()
	for _, m := range f.list {
		if strings.EqualFold(m.Name, name) {
			return m, f, nil
		}
	}
	if ferr != nil {
		return system.MirrorConfig{}, f, ferr
	}
	return system.MirrorConfig{}, f, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no cloud mirror called %q.", name)}
}

// HasMirrors reports whether any mirror is in force.
func (a *App) HasMirrors() bool {
	f, _ := a.mirrors()
	return len(f.list) > 0
}

// pageRemote is the page's remote a destination names, if any.
func (f mirrorsInForce) pageRemote(destination string) (system.MirrorRemote, bool) {
	remote, _, err := system.ParseDestination(destination)
	if err != nil {
		return system.MirrorRemote{}, false
	}
	for _, r := range f.remotes {
		if strings.EqualFold(r.Name, remote) {
			return r, true
		}
	}
	return system.MirrorRemote{}, false
}

// secretKeys are the rclone options whose values are secrets.
var secretKeys = []string{"ACCOUNT", "KEY", "ACCESS_KEY_ID", "SECRET_ACCESS_KEY"}

func isSecretVar(name string) bool {
	for _, k := range secretKeys {
		if strings.HasSuffix(name, "_"+k) {
			return true
		}
	}
	return false
}

// mirrorEnv is what rclone and the heartbeat are given for e: the page
// remote's variables when the destination names one, and a config mirror's
// env file (its RCLONE_CONFIG_* variables for rclone, the rest for the
// heartbeat). secrets are every secret value, to redact.
func (a *App) mirrorEnv(e system.MirrorConfig, f mirrorsInForce) (env, secrets []string, hb map[string]string, err error) {
	hb = map[string]string{}
	if r, ok := f.pageRemote(e.Destination); ok {
		vars, err := backup.ReadEnvFile(a.Sys.HostPath(r.EnvFile))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("the keys of remote %s could not be read: %v; set them again on the Backups page", r.Name, err)
		}
		for _, v := range vars {
			if !system.RemoteEnvAllowed(r.Name, r.Kind, v.Name) {
				return nil, nil, nil, fmt.Errorf("the keys file of remote %s sets %s, which is not one of its own; set the remote again on the Backups page", r.Name, v.Name)
			}
			env = append(env, v.Name+"="+v.Value)
			if isSecretVar(v.Name) {
				secrets = append(secrets, v.Value)
			}
		}
	}
	if e.EnvFile != "" {
		vars, err := backup.ReadEnvFile(a.Sys.HostPath(e.EnvFile))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("the env file of mirror %s could not be read: %v", e.Name, err)
		}
		for _, v := range vars {
			switch {
			case system.RcloneEnvOK(v.Name):
				env = append(env, v.Name+"="+v.Value)
				if isSecretVar(v.Name) {
					secrets = append(secrets, v.Value)
				}
			case strings.HasPrefix(v.Name, "RCLONE_"):
				return nil, nil, nil, fmt.Errorf("the env file of mirror %s sets %s; a mirror gives rclone only RCLONE_CONFIG_<REMOTE>_<TYPE, ACCOUNT, KEY, PROVIDER, ENDPOINT, REGION, ACCESS_KEY_ID or SECRET_ACCESS_KEY>. Set other options with rclone config", e.Name, v.Name)
			default:
				hb[v.Name] = v.Value
				secrets = append(secrets, v.Value)
			}
		}
	}
	return env, secrets, hb, nil
}

// MirrorTask is a run of the named mirror as this process makes it: the CLI
// in a terminal, the unit, and the fake host's background runs. out, when
// set, gets every log line.
func (a *App) MirrorTask(name string, out io.Writer) (*mirror.Task, error) {
	e, f, err := a.mirrorEntry(name)
	if err != nil {
		return nil, err
	}
	t := &mirror.Task{Entry: e, StateDir: a.stateDir(), Rclone: a.Sys.Rclone, Config: a.rcloneConfig(),
		CheckSource: a.Sys.CheckMirrorSourceReady, Out: out, Now: a.now}
	env, secrets, hb, err := a.mirrorEnv(e, f)
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	t.Env, t.Secrets = env, secrets
	if e.Heartbeat != nil {
		target, err := job.HeartbeatTarget(e.Heartbeat, hb)
		if err != nil {
			t.HeartbeatError = err.Error()
		}
		t.Heartbeat = target
	}
	return t, nil
}

// MirrorRunUnit is "diskyard mirror run-unit NAME", what
// diskyard-mirror@NAME.service runs: the run or check the web service asked
// for (its request), or a scheduled run. RemotesInstance lists the remotes.
func (a *App) MirrorRunUnit(ctx context.Context, name string, out io.Writer) (*mirror.Record, error) {
	if name == RemotesInstance {
		r, err := mirror.ListRemotes(ctx, a.Sys.Rclone, a.stateDir(), a.rcloneConfig(), a.now())
		if err != nil {
			return nil, err
		}
		if r.Error != "" {
			return nil, errors.New(r.Error)
		}
		fmt.Fprintf(out, "%s; remotes: %s\n", r.Version, strings.Join(r.Names, ", "))
		return nil, nil
	}
	t, err := a.MirrorTask(name, out)
	if err != nil {
		return nil, err
	}
	if os.Getenv("INVOCATION_ID") != "" && a.Sys.Root == "" {
		t.Unit = MirrorUnit(t.Entry.Name)
	}
	rec, err := t.Run(ctx)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// --- what the page and the API show ---

// MirrorView is one mirror as GET /api/mirrors shows it. No secret, env
// value or URL is in it.
type MirrorView struct {
	Name string `json:"name"`
	// Origin is "config" or "page".
	Origin      string       `json:"origin"`
	Mode        string       `json:"mode"`
	Folder      string       `json:"folder"`
	Destination string       `json:"destination"`
	Remote      string       `json:"remote"`
	Schedule    ScheduleView `json:"schedule"`
	NextRun     *time.Time   `json:"nextRun"`
	// MaxDelete is the delete limit of a mirror-mode mirror, null for copy.
	MaxDelete      *int           `json:"maxDelete"`
	LimitUploadKiB int            `json:"limitUploadKiB"`
	Excludes       []string       `json:"excludes"`
	Heartbeat      *HeartbeatView `json:"heartbeat"`
	Running        bool           `json:"running"`
	// RunningKind is run or check while Running.
	RunningKind string         `json:"runningKind"`
	LastRun     *mirror.Record `json:"lastRun"`
	LastCheck   *mirror.Record `json:"lastCheck"`
	// CheckCurrent is whether LastCheck finished well for the settings in
	// force (as copy, or as they would be in mirror mode), so a switch to
	// mirror mode may use it.
	CheckCurrent bool `json:"checkCurrent"`
	// LastOK is when the last successful run finished.
	LastOK *time.Time `json:"lastOk"`
	// Stale: no successful run within twice the schedule's interval.
	Stale      bool   `json:"stale"`
	StartError string `json:"startError"`
	// Error says why the mirror's state could not be read.
	Error string `json:"error"`
}

// RcloneView is rclone on this server, as the last listing found it.
type RcloneView struct {
	Installed  bool   `json:"installed"`
	Version    string `json:"version"`
	MinVersion string `json:"minVersion"`
	// Remotes are root's rclone config's remotes.
	Remotes   []string   `json:"remotes"`
	CheckedAt *time.Time `json:"checkedAt"`
	// Error says why the last listing failed.
	Error string `json:"error"`
}

// MirrorRemoteView is a remote set on the page, without its keys.
type MirrorRemoteView struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	// UsedBy names the mirrors that send to it.
	UsedBy []string `json:"usedBy"`
}

// MirrorsView is GET /api/mirrors and MCP get_mirrors.
type MirrorsView struct {
	Mirrors     []MirrorView       `json:"mirrors"`
	Rclone      RcloneView         `json:"rclone"`
	PageRemotes []MirrorRemoteView `json:"pageRemotes"`
	// Shadowed names the page's mirrors the config file overrides.
	Shadowed []string         `json:"shadowed"`
	Problems []backup.Problem `json:"problems"`
	// Error says why the page's mirrors could not be read; the config's are
	// listed all the same.
	Error string `json:"error"`
}

// Mirrors lists every mirror in force with its state.
func (a *App) Mirrors() (MirrorsView, error) {
	f, ferr := a.mirrors()
	v := MirrorsView{Mirrors: []MirrorView{}, PageRemotes: []MirrorRemoteView{}, Shadowed: []string{}, Problems: []backup.Problem{}}
	if ferr != nil {
		v.Error = a.Sys.Scrub(ferr.Error())
	}
	for _, m := range f.list {
		v.Mirrors = append(v.Mirrors, a.mirrorView(m, f))
	}
	for _, m := range f.shadowed {
		v.Shadowed = append(v.Shadowed, m.Name)
	}
	for _, r := range f.remotes {
		rv := MirrorRemoteView{Name: r.Name, Kind: r.Kind, Provider: r.Provider, Endpoint: r.Endpoint, Region: r.Region, UsedBy: []string{}}
		for _, m := range f.list {
			if pr, ok := f.pageRemote(m.Destination); ok && pr.Name == r.Name {
				rv.UsedBy = append(rv.UsedBy, m.Name)
			}
		}
		v.PageRemotes = append(v.PageRemotes, rv)
	}
	rv, err := a.rcloneView()
	if err != nil {
		return v, err
	}
	v.Rclone = rv
	for _, mv := range v.Mirrors {
		v.Problems = append(v.Problems, mirrorViewProblems(mv)...)
	}
	return v, nil
}

func (a *App) rcloneView() (RcloneView, error) {
	v := RcloneView{Installed: a.Sys.RcloneInstalled(), MinVersion: mirror.MinVersion, Remotes: []string{}}
	r, err := mirror.ReadRemotes(a.stateDir())
	if err != nil {
		return v, &Error{Code: CodeInternal, Msg: "The list of rclone remotes could not be read: " + a.Sys.Scrub(err.Error())}
	}
	// The fake host has no scheduler to make the first list; make it here.
	if r == nil && v.Installed && a.Sys.Root != "" {
		got, err := mirror.ListRemotes(context.Background(), a.Sys.Rclone, a.stateDir(), a.rcloneConfig(), a.now())
		if err != nil {
			return v, &Error{Code: CodeInternal, Msg: "The list of rclone remotes could not be saved: " + a.Sys.Scrub(err.Error())}
		}
		r = &got
	}
	if r != nil {
		t := r.CheckedAt
		v.CheckedAt, v.Version, v.Remotes, v.Error = &t, r.Version, r.Names, a.Sys.Scrub(r.Error)
	}
	return v, nil
}

func (a *App) mirrorCancel(name string) context.CancelFunc {
	a.cloud.mu.Lock()
	defer a.cloud.mu.Unlock()
	return a.cloud.cancel[strings.ToLower(name)]
}

// mirrorRunning reports whether a run or check of the mirror is under way:
// one in this process, or one holding its lock.
func (a *App) mirrorRunning(name string) bool {
	return a.mirrorCancel(name) != nil || sched.Held(a.mirrorDir(name))
}

// interval is the time between the schedule's last two times before now;
// zero when it cannot be told.
func interval(s system.JobSchedule, now time.Time) time.Duration {
	p1 := sched.Prev(s, now)
	if p1.IsZero() {
		return 0
	}
	p0 := sched.Prev(s, p1.Add(-time.Second))
	if p0.IsZero() {
		return 0
	}
	return p1.Sub(p0)
}

func (a *App) mirrorView(m system.MirrorConfig, f mirrorsInForce) MirrorView {
	now := a.now()
	dir := a.mirrorDir(m.Name)
	remote, _, _ := system.ParseDestination(m.Destination)
	v := MirrorView{Name: m.Name, Origin: SourceConfig, Mode: m.EffectiveMode(), Folder: m.Source, Destination: m.Destination, Remote: remote,
		Schedule: scheduleView(m.Schedule), LimitUploadKiB: m.LimitUploadKiB, Excludes: append([]string{}, m.Excludes...)}
	if f.page[strings.ToLower(m.Name)] {
		v.Origin = SourcePage
	}
	if t := sched.Next(m.Schedule, now.Local()); !t.IsZero() {
		v.NextRun = &t
	}
	if v.Mode == system.MirrorMirror {
		n := m.MaxDeletes()
		v.MaxDelete = &n
	}
	if h := m.Heartbeat; h != nil {
		v.Heartbeat = &HeartbeatView{Kind: h.Kind}
	}
	var errs []string
	last, err := mirror.ReadRecord(dir, mirror.KindRun)
	if err != nil {
		errs = append(errs, err.Error())
	}
	check, err := mirror.ReadRecord(dir, mirror.KindCheck)
	if err != nil {
		errs = append(errs, err.Error())
	}
	st, err := mirror.ReadScheduler(dir)
	if err != nil {
		errs = append(errs, err.Error())
	}
	hist, err := mirror.ReadHistory(dir)
	if err != nil {
		errs = append(errs, err.Error())
	}
	v.Running = a.mirrorRunning(m.Name)
	runRunning := v.Running && last != nil && last.Outcome == mirror.OutcomeRunning &&
		(check == nil || check.Outcome != mirror.OutcomeRunning || last.Started.After(check.Started))
	v.LastRun = mirror.Effective(last, runRunning)
	v.LastCheck = mirror.Effective(check, v.Running && !runRunning)
	if v.Running {
		v.RunningKind = mirror.KindRun
		if !runRunning && check != nil && check.Outcome == mirror.OutcomeRunning {
			v.RunningKind = mirror.KindCheck
		}
	}
	if c := v.LastCheck; c != nil && c.Outcome == mirror.OutcomeOK && c.Finished != nil {
		as := m
		as.Mode = c.Mode
		v.CheckCurrent = c.Fingerprint == mirror.Fingerprint(as) && now.Sub(*c.Finished) < checkValidFor
	}
	lastOK := func(r *mirror.Record) {
		if r != nil && r.Kind == mirror.KindRun && r.Outcome == mirror.OutcomeOK && r.Finished != nil && (v.LastOK == nil || r.Finished.After(*v.LastOK)) {
			t := *r.Finished
			v.LastOK = &t
		}
	}
	lastOK(last)
	for i := range hist {
		lastOK(&hist[i])
	}
	if iv := interval(m.Schedule, now.Local()); iv > 0 && !v.Running {
		since := st.Since
		if v.LastOK != nil {
			since = *v.LastOK
		}
		v.Stale = !since.IsZero() && now.Sub(since) > 2*iv
	}
	v.StartError = a.Sys.Scrub(st.StartError)
	v.Error = a.Sys.Scrub(strings.Join(errs, "; "))
	return v
}

// checkValidFor is how long a check may be used to switch a mirror to
// mirror mode: the destination may have changed since.
const checkValidFor = 24 * time.Hour

// mirrorViewProblems are one mirror's problems: a failed or refused last
// run, a mirror with no good run for twice its interval, a run diskyard
// could not start.
func mirrorViewProblems(v MirrorView) []backup.Problem {
	var out []backup.Problem
	if r := v.LastRun; r != nil && (r.Outcome == mirror.OutcomeFailed || r.Outcome == mirror.OutcomeRefused) {
		out = append(out, backup.Problem{Key: "mirror:" + v.Name + ":failed",
			Message: fmt.Sprintf("The last run of cloud mirror %s failed: %s", v.Name, strings.TrimSuffix(r.Result, ".")+".")})
	}
	if v.Stale {
		when := "has never finished a run"
		if v.LastOK != nil {
			when = "last finished a run on " + v.LastOK.Local().Format("2006-01-02 15:04")
		}
		out = append(out, backup.Problem{Key: "mirror:" + v.Name + ":stale",
			Message: fmt.Sprintf("Cloud mirror %s %s, more than twice its schedule (%s) ago, so the copy at %s is out of date.", v.Name, when, v.Schedule.Text, v.Destination)})
	}
	if v.StartError != "" {
		out = append(out, backup.Problem{Key: "mirror:" + v.Name + ":start-failed",
			Message: fmt.Sprintf("diskyard could not start cloud mirror %s: %s", v.Name, v.StartError)})
	}
	return out
}

// mirrorProblems are every mirror's problems, for the alerts. err is set
// when some state could not be read.
func (a *App) mirrorProblems() ([]backup.Problem, error) {
	f, ferr := a.mirrors()
	var out []backup.Problem
	var errs []string
	if ferr != nil {
		errs = append(errs, ferr.Error())
	}
	for _, m := range f.list {
		v := a.mirrorView(m, f)
		if v.Error != "" {
			errs = append(errs, v.Error)
		}
		out = append(out, mirrorViewProblems(v)...)
	}
	if len(errs) > 0 {
		return out, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

// MirrorHistory is the mirror's last 30 runs and checks, newest first.
func (a *App) MirrorHistory(name string) ([]mirror.Record, error) {
	e, _, err := a.mirrorEntry(name)
	if err != nil {
		return nil, err
	}
	h, err := mirror.ReadHistory(a.mirrorDir(e.Name))
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	return h, nil
}

// MirrorLog is the end of the latest run or check log.
func (a *App) MirrorLog(name, which string) (JobLogView, error) {
	switch which {
	case "":
		which = mirror.KindRun
	case mirror.KindRun, mirror.KindCheck:
	default:
		return JobLogView{}, invalid("which must be run or check.")
	}
	e, _, err := a.mirrorEntry(name)
	if err != nil {
		return JobLogView{}, err
	}
	text, trunc, err := sched.ReadLogTail(filepath.Join(a.mirrorDir(e.Name), mirror.LogFile(which)), jobLogTail)
	if err != nil {
		return JobLogView{}, &Error{Code: CodeInternal, Msg: "The log could not be read: " + a.Sys.Scrub(err.Error())}
	}
	return JobLogView{Name: e.Name, Which: which, Text: a.Sys.Scrub(text), Truncated: trunc}, nil
}

// --- starting and stopping ---

// MirrorStart is what starting a run or check returns.
type MirrorStart struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Unit is the systemd unit started; "" on the fake host.
	Unit string `json:"unit"`
}

// RunMirror starts a run of the mirror now. allowDeletes, above the
// mirror's delete limit, raises it for this run alone. Audited as
// mirror.run.
func (a *App) RunMirror(ctx context.Context, name string, allowDeletes int) (MirrorStart, error) {
	target := name
	if allowDeletes > 0 {
		target = fmt.Sprintf("%s (may delete up to %d)", name, allowDeletes)
	}
	res, err := a.startMirror(ctx, name, mirror.Request{Kind: mirror.KindRun, AllowDeletes: allowDeletes})
	a.audit(ctx, "mirror.run", target, err)
	return res, err
}

// CheckMirror starts a check: the run's rclone command with --dry-run, which
// changes nothing. mode "mirror" checks a copy as it would run in mirror
// mode, what switching it needs. Audited as mirror.check.
func (a *App) CheckMirror(ctx context.Context, name, mode string) (MirrorStart, error) {
	target := name
	if mode != "" {
		target += " (as " + mode + ")"
	}
	res, err := a.startMirror(ctx, name, mirror.Request{Kind: mirror.KindCheck, Mode: mode})
	a.audit(ctx, "mirror.check", target, err)
	return res, err
}

func (a *App) startMirror(ctx context.Context, name string, req mirror.Request) (MirrorStart, error) {
	e, _, err := a.mirrorEntry(name)
	if err != nil {
		return MirrorStart{}, err
	}
	if !a.Sys.RcloneInstalled() {
		return MirrorStart{}, invalid("rclone is not installed on this server. Install it (Help, Cloud mirrors, says how), then try again.")
	}
	switch req.Mode {
	case "", system.MirrorCopy, system.MirrorMirror:
	default:
		return MirrorStart{}, invalid("A check runs as copy or mirror.")
	}
	if req.AllowDeletes != 0 {
		switch {
		case e.EffectiveMode() != system.MirrorMirror:
			return MirrorStart{}, invalid("Mirror %s is a copy, which never deletes, so there are no deletions to allow.", e.Name)
		case req.AllowDeletes < 0 || req.AllowDeletes > system.MaxMaxDelete:
			return MirrorStart{}, invalid("Deletions to allow must be 1 to %d.", system.MaxMaxDelete)
		case req.AllowDeletes <= e.MaxDeletes():
			return MirrorStart{}, invalid("Mirror %s may already delete up to %d files in one run; allow more than that, or run it as it is.", e.Name, e.MaxDeletes())
		}
	}
	if a.mirrorRunning(e.Name) {
		return MirrorStart{}, &Error{Code: CodeRunning, Msg: fmt.Sprintf("Mirror %s is running now; wait for it to finish, or stop it.", e.Name)}
	}
	req.Trigger, req.By = sched.TriggerManual, ActorFrom(ctx).Name
	if a.Sys.Root == "" {
		if err := a.startMirrorUnit(ctx, e.Name, req); err != nil {
			var se *unitStartError
			if errors.As(err, &se) {
				msg := se.msg
				if se.notInstalled {
					msg += " Or run it from a terminal on the server, as root: diskyard mirror " + req.Kind + " " + e.Name
				}
				return MirrorStart{}, &Error{Code: CodeStartFailed, Msg: msg}
			}
			return MirrorStart{}, &Error{Code: CodeInternal, Msg: err.Error()}
		}
		return MirrorStart{Name: e.Name, Kind: req.Kind, Unit: MirrorUnit(e.Name)}, nil
	}
	if err := a.runMirrorHere(e.Name, req); err != nil {
		return MirrorStart{}, err
	}
	return MirrorStart{Name: e.Name, Kind: req.Kind}, nil
}

// startMirrorUnit leaves the run its request and starts its unit without
// waiting for it, recording the start (or why it failed).
func (a *App) startMirrorUnit(ctx context.Context, name string, req mirror.Request) error {
	dir := a.mirrorDir(name)
	now := a.now()
	req.At = now.UTC()
	if err := mirror.WriteRequest(dir, req); err != nil {
		return fmt.Errorf("could not prepare the run of mirror %s: %s", name, a.Sys.Scrub(err.Error()))
	}
	startErr := a.systemctlStart(ctx, MirrorUnit(name))
	s, rerr := mirror.ReadScheduler(dir)
	if rerr != nil {
		s = mirror.SchedulerState{}
	}
	if s.Since.IsZero() {
		s.Since = now.UTC()
	}
	if req.Kind == mirror.KindRun {
		s.LastStart = now.UTC()
	}
	s.StartError = ""
	if startErr != nil {
		s.StartError = startErr.Error()
		_ = os.Remove(filepath.Join(dir, "request.json"))
	}
	if werr := mirror.WriteScheduler(dir, s); werr != nil {
		a.logger().Printf("mirror %s: could not save scheduler.json: %s", name, a.Sys.Scrub(werr.Error()))
	}
	a.Publish(EventBackups, map[string]string{"mirror": name})
	return startErr
}

// runMirrorHere runs the mirror in this process, in the background (the
// fake host).
func (a *App) runMirrorHere(name string, req mirror.Request) error {
	t, err := a.MirrorTask(name, nil)
	if err != nil {
		return err
	}
	t.Kind, t.Mode, t.By, t.AllowDeletes = req.Kind, req.Mode, req.By, req.AllowDeletes
	ctx, cancel := context.WithCancel(context.Background())
	key := strings.ToLower(t.Entry.Name)
	a.cloud.mu.Lock()
	if a.cloud.cancel == nil {
		a.cloud.cancel = map[string]context.CancelFunc{}
	}
	if a.cloud.cancel[key] != nil {
		a.cloud.mu.Unlock()
		cancel()
		return &Error{Code: CodeRunning, Msg: fmt.Sprintf("Mirror %s is running now; wait for it to finish, or stop it.", t.Entry.Name)}
	}
	a.cloud.cancel[key] = cancel
	a.cloud.mu.Unlock()
	started := make(chan struct{})
	go func() {
		defer func() {
			a.cloud.mu.Lock()
			delete(a.cloud.cancel, key)
			a.cloud.mu.Unlock()
			cancel()
			a.Publish(EventBackups, map[string]string{"mirror": t.Entry.Name})
		}()
		close(started)
		if _, err := t.Run(ctx); err != nil {
			a.logger().Printf("mirror %s: %s", t.Entry.Name, a.Sys.Scrub(err.Error()))
		}
	}()
	<-started
	a.Publish(EventBackups, map[string]string{"mirror": t.Entry.Name})
	return nil
}

// StopMirror stops the mirror's run or check: through systemd for its unit
// (rclone gets SIGTERM), in this process on the fake host. One started in a
// terminal is stopped there. Audited as mirror.stop.
func (a *App) StopMirror(ctx context.Context, name string) error {
	err := a.stopMirror(ctx, name)
	a.audit(ctx, "mirror.stop", name, err)
	return err
}

func (a *App) stopMirror(ctx context.Context, name string) error {
	e, _, err := a.mirrorEntry(name)
	if err != nil {
		return err
	}
	if cancel := a.mirrorCancel(e.Name); cancel != nil {
		cancel()
		return nil
	}
	dir := a.mirrorDir(e.Name)
	if !sched.Held(dir) {
		return invalid("Mirror %s is not running.", e.Name)
	}
	unit := ""
	for _, k := range []string{mirror.KindRun, mirror.KindCheck} {
		if r, _ := mirror.ReadRecord(dir, k); r != nil && r.Outcome == mirror.OutcomeRunning && r.Unit != "" {
			unit = r.Unit
		}
	}
	if unit == "" || a.Sys.Root != "" {
		return invalid("Mirror %s is running in a terminal on the server; stop it there with Ctrl-C.", e.Name)
	}
	res, err := a.Sys.Runner.Run(context.WithoutCancel(ctx), "systemctl", []string{"stop", "--no-block", MirrorUnit(e.Name)}, "")
	switch {
	case err != nil:
		return &Error{Code: CodeInternal, Msg: fmt.Sprintf("systemctl stop %s failed: %v", MirrorUnit(e.Name), err)}
	case res.Code != 0:
		return &Error{Code: CodeStartFailed, Msg: fmt.Sprintf("systemd would not stop %s: %s", MirrorUnit(e.Name), sched.Cut(strings.Join(strings.Fields(res.Stderr), " "), 300))}
	}
	a.Publish(EventBackups, map[string]string{"mirror": e.Name})
	return nil
}

// RefreshMirrorRemotes asks rclone for root's remotes again: through
// diskyard-mirror@_remotes.service, since the web service cannot read
// root's rclone config; in this process on the fake host and the command
// line.
func (a *App) RefreshMirrorRemotes(ctx context.Context) (RcloneView, error) {
	if !a.Sys.RcloneInstalled() {
		return a.rcloneView()
	}
	if a.viaHelper() {
		if err := a.systemctlStart(ctx, MirrorUnit(RemotesInstance)); err != nil {
			var se *unitStartError
			if errors.As(err, &se) {
				return RcloneView{}, &Error{Code: CodeStartFailed, Msg: se.msg}
			}
			return RcloneView{}, &Error{Code: CodeInternal, Msg: err.Error()}
		}
		return a.rcloneView()
	}
	if _, err := mirror.ListRemotes(ctx, a.Sys.Rclone, a.stateDir(), a.rcloneConfig(), a.now()); err != nil {
		return RcloneView{}, &Error{Code: CodeInternal, Msg: "The list of rclone remotes could not be saved: " + a.Sys.Scrub(err.Error())}
	}
	a.Publish(EventBackups, map[string]string{"mirror": ""})
	return a.rcloneView()
}

// --- the scheduler ---

// RunMirrors is the mirrors' scheduler: every 30 seconds it starts each
// mirror's run that is due, through its unit, and publishes an event when a
// run started elsewhere moves. Only "diskyard serve" calls it, and on the
// fake host it does nothing. A time missed while diskyard was down is run
// once when it starts again.
func (a *App) RunMirrors(ctx context.Context) {
	if a.Sys.Root != "" {
		return
	}
	a.cloud.mu.Lock()
	if a.cloud.running {
		a.cloud.mu.Unlock()
		return
	}
	a.cloud.running = true
	tick := a.cloud.tick
	a.cloud.mu.Unlock()
	if tick <= 0 {
		tick = jobTick
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		a.scheduleMirrors(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) scheduleMirrors(ctx context.Context) {
	now := a.now()
	log := a.logger()
	f, ferr := a.mirrors()
	msg := ""
	if ferr != nil {
		msg = a.Sys.Scrub(ferr.Error())
	}
	a.cloud.mu.Lock()
	repeat := msg == a.cloud.settingsErr
	a.cloud.settingsErr = msg
	listed := a.cloud.listed
	a.cloud.listed = true
	a.cloud.mu.Unlock()
	if msg != "" && !repeat {
		log.Printf("cloud mirrors: %s; only the mirrors in the config file are scheduled until it is fixed", msg)
	}
	if !listed && a.Sys.RcloneInstalled() && a.viaHelper() {
		if r, _ := mirror.ReadRemotes(a.stateDir()); r == nil {
			if err := a.systemctlStart(ctx, MirrorUnit(RemotesInstance)); err != nil {
				log.Printf("cloud mirrors: could not list rclone's remotes: %s", err)
			}
		}
	}
	for _, e := range f.list {
		if ctx.Err() != nil {
			return
		}
		dir := a.mirrorDir(e.Name)
		s, err := mirror.ReadScheduler(dir)
		if err != nil {
			log.Printf("cloud mirror %s: %s; move it aside to start the schedule again", e.Name, a.Sys.Scrub(err.Error()))
			continue
		}
		if s.Since.IsZero() {
			s.Since = now.UTC()
			if err := mirror.WriteScheduler(dir, s); err != nil {
				log.Printf("cloud mirror %s: could not save scheduler.json: %s", e.Name, a.Sys.Scrub(err.Error()))
				continue
			}
		}
		last, err1 := mirror.ReadRecord(dir, mirror.KindRun)
		check, err2 := mirror.ReadRecord(dir, mirror.KindCheck)
		if err := errors.Join(err1, err2); err != nil {
			log.Printf("cloud mirror %s: %s", e.Name, a.Sys.Scrub(err.Error()))
			continue
		}
		held := sched.Held(dir)
		a.noticeMirrorChange(e.Name, held, last, check)
		if held {
			continue
		}
		lastStart := s.LastStart
		if last != nil && last.Started.After(lastStart) {
			lastStart = last.Started
		}
		if due, trig := sched.Due(e.Schedule, lastStart, s.Since, now.Local()); due {
			if err := a.startMirrorUnit(ctx, e.Name, mirror.Request{Kind: mirror.KindRun, Trigger: trig}); err != nil {
				log.Printf("cloud mirror %s: %s", e.Name, err)
				continue
			}
			log.Printf("cloud mirror %s: started %s (%s)", e.Name, MirrorUnit(e.Name), trig)
		}
	}
}

// noticeMirrorChange publishes an event when a mirror's runs look different
// from the scheduler's last look. The first look only remembers.
func (a *App) noticeMirrorChange(name string, held bool, records ...*mirror.Record) {
	sig := fmt.Sprint(held)
	for _, r := range records {
		if r == nil {
			sig += "|-"
			continue
		}
		sig += fmt.Sprintf("|%s %s %s %s %v", r.Kind, r.Outcome, r.Step, r.Started.UTC().Format(time.RFC3339Nano), r.Finished != nil)
	}
	a.cloud.mu.Lock()
	if a.cloud.seen == nil {
		a.cloud.seen = map[string]string{}
	}
	prev, ok := a.cloud.seen[name]
	a.cloud.seen[name] = sig
	a.cloud.mu.Unlock()
	if ok && prev != sig {
		a.Publish(EventBackups, map[string]string{"mirror": name})
	}
}
