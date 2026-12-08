package job

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/heartbeat"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Exec runs the job's programs. system.JobExec is the real one.
type Exec interface {
	// Path is the absolute path of an allowed tool, "" when not installed.
	Path(tool string) string
	Run(ctx context.Context, c system.JobCommand) (int, error)
}

// Job is one configured backup job and what it needs from the host.
type Job struct {
	// Entry is the validated "backups" entry; Entry.Job is set.
	Entry system.BackupConfig
	// StateDir is diskyard's state directory (the state file's); the job's
	// files are under StateDir/backup/<name>, restic's cache, shared with
	// the status check, is StateDir/cache/restic.
	StateDir string
	Exec     Exec
	// Client sends heartbeats; nil means a default client.
	Client *http.Client
	// Out, when set, gets every log line as it is written (the command
	// line shows the run as it goes). Redacted like the log.
	Out io.Writer

	// Seams for tests; nil means the real thing.
	Now      func() time.Time
	Hostname func() (string, error)
	Mounted  func(path string) (bool, error)
	ReadEnv  func(path string) ([]backup.EnvVar, error)
	Rand     func(n int64) int64
}

func (j *Job) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

func (j *Job) cfg() *system.BackupJob { return j.Entry.Job }

// Dir is the job's own directory.
func (j *Job) Dir() string { return Dir(j.StateDir, j.Entry.Name) }

func (j *Job) cacheDir() string { return filepath.Join(j.StateDir, "cache", "restic") }

func (j *Job) restoreDir() string { return filepath.Join(j.Dir(), "restore") }

// mountDir is where an LVM snapshot is mounted.
func (j *Job) mountDir(s system.JobSource) string {
	if s.Mount != "" {
		return s.Mount
	}
	_, lv := system.SplitLV(s.LVMSnapshot)
	return filepath.Join(j.Dir(), "snap", lv)
}

// intoDir is where the n-th pull source (from 1) is copied to.
func (j *Job) intoDir(s system.JobSource, n int) string {
	if s.Into != "" {
		return s.Into
	}
	return filepath.Join(j.Dir(), "pull", strconv.Itoa(n))
}

// source is one configured source with the directory restic backs up.
type source struct {
	system.JobSource
	dir string
	// For LVM: the volume group, the volume and the snapshot's name.
	vg, lv, snap string
}

func (j *Job) sources() []source {
	var out []source
	pulls := 0
	for _, s := range j.cfg().Sources {
		src := source{JobSource: s}
		switch s.Kind() {
		case system.SourcePath:
			src.dir = s.Path
		case system.SourceLVM:
			src.vg, src.lv = system.SplitLV(s.LVMSnapshot)
			src.snap = system.SnapshotLVName(j.Entry.Name, src.lv)
			src.dir = j.mountDir(s)
		case system.SourcePull:
			pulls++
			src.dir = j.intoDir(s, pulls)
		}
		out = append(out, src)
	}
	return out
}

// Label names a source for a person: the path, the volume, or the remote.
func Label(s system.JobSource) string {
	switch s.Kind() {
	case system.SourceLVM:
		return s.LVMSnapshot
	case system.SourcePull:
		if s.Pick == "latest" {
			return s.Pull + " (newest match)"
		}
		return s.Pull
	}
	return s.Path
}

// --- argument lists: the complete set of commands a job runs ---

func (j *Job) restic(args ...string) []string {
	return append([]string{"restic", "--repo", j.Entry.Repository}, args...)
}

// tagArg is restic's --tag value: the job's tags, comma-separated. For
// backup that adds every tag; for forget and ls it selects snapshots that
// have all of them.
func (j *Job) tagArgs() []string {
	if len(j.cfg().Tags) == 0 {
		return nil
	}
	return []string{"--tag", strings.Join(j.cfg().Tags, ",")}
}

func (j *Job) backupArgs(host string) []string {
	c := j.cfg()
	a := []string{"backup", "--json", "--host", host}
	a = append(a, j.tagArgs()...)
	if c.LimitUploadKiB > 0 {
		a = append(a, "--limit-upload", strconv.Itoa(c.LimitUploadKiB))
	}
	if c.ExcludeFile != "" {
		a = append(a, "--exclude-file="+c.ExcludeFile)
	}
	for _, e := range c.Excludes {
		a = append(a, "--exclude="+e)
	}
	a = append(a, "--")
	for _, s := range j.sources() {
		a = append(a, s.dir)
	}
	return j.restic(a...)
}

func (j *Job) forgetArgs(host string) []string {
	r := j.cfg().Retention
	a := []string{"forget", "--host", host}
	a = append(a, j.tagArgs()...)
	for _, k := range []struct {
		flag string
		n    int
	}{{"--keep-last", r.KeepLast}, {"--keep-daily", r.KeepDaily}, {"--keep-weekly", r.KeepWeekly}, {"--keep-monthly", r.KeepMonthly}, {"--keep-yearly", r.KeepYearly}} {
		if k.n > 0 {
			a = append(a, k.flag, strconv.Itoa(k.n))
		}
	}
	return j.restic(a...)
}

func (j *Job) pruneArgs() []string {
	mu := j.cfg().Retention.MaxUnused
	if mu == "" {
		mu = "10%"
	}
	return j.restic("prune", "--max-unused", mu)
}

func (j *Job) checkArgs() []string {
	a := []string{"check"}
	if v := j.cfg().Verify; v != nil && v.ReadDataSubset != "" {
		a = append(a, "--read-data-subset="+v.ReadDataSubset)
	}
	return j.restic(a...)
}

func (j *Job) lsArgs(host string) []string {
	a := []string{"ls", "--json", "--host", host}
	a = append(a, j.tagArgs()...)
	return j.restic(append(a, "latest")...)
}

func (j *Job) restoreArgs(snapshot, file string) []string {
	return j.restic("restore", snapshot, "--target", j.restoreDir(), "--include="+includePattern(file))
}

var sshOptions = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}

func lvcreateArgs(s source) []string {
	return []string{"lvcreate", "-qq", "-s", "-n", s.snap, s.vg + "/" + s.lv}
}
func lvchangeArgs(s source) []string {
	return []string{"lvchange", "-qq", "-ay", "-K", s.vg + "/" + s.snap}
}
func mountArgs(s source) []string {
	opts := s.MountOptions
	if opts == "" {
		opts = "ro,noload"
	}
	return []string{"mount", "-o", opts, "/dev/" + s.vg + "/" + s.snap, s.dir}
}
func umountArgs(s source) []string { return []string{"umount", s.dir} }
func lvsArgs(s source) []string {
	return []string{"lvs", "--noheadings", "-o", "lv_name", s.vg + "/" + s.snap}
}
func lvremoveArgs(s source) []string { return []string{"lvremove", "-fy", s.vg + "/" + s.snap} }

func lsRemoteArgs(s source) []string {
	dest, p := system.SplitPull(s.Pull)
	// -p marks a directory with a trailing slash.
	return append(append([]string{"ssh"}, sshOptions...), "--", dest, "ls", "-1dp", "--", p)
}

// rsyncArgs copies from (a remote path) into the source's directory; ssh is
// the ssh program rsync is to run. A directory (from ends in a slash) is
// mirrored: the source's directory holds exactly its contents. A single file
// is copied from its directory with filters that take only it, and
// --delete-excluded removes whatever else is there, such as the file an
// earlier run picked.
func rsyncArgs(s source, from, ssh string) []string {
	dest, _ := system.SplitPull(s.Pull)
	a := []string{"rsync", "-a", "--delete"}
	if !strings.HasSuffix(from, "/") && s.Pick == "latest" {
		dir, name := path.Split(from)
		a = append(a, "--delete-excluded", "--include=/"+name, "--exclude=*")
		from = dir
	}
	return append(a, "-e", ssh+" "+strings.Join(sshOptions, " "), dest+":"+from, s.dir+"/")
}

// --- a run ---

// run is one run in progress.
type run struct {
	j       *Job
	rec     Record
	log     *sched.Log
	dir     string
	env     []string          // restic's environment: the env file, less the heartbeat's
	vars    map[string]string // every env file variable
	secrets []string
	host    string
	failed  bool
	// failStep is the step that failed; the record names it at the end.
	failStep string
}

// Timeouts. The backup, prune, rsync and check have none: a first upload
// may take a day.
const (
	timeoutUnlock  = 10 * time.Minute
	timeoutLVM     = 2 * time.Minute
	timeoutHook    = time.Hour
	timeoutForget  = time.Hour
	timeoutSSH     = 2 * time.Minute
	timeoutLs      = time.Hour
	timeoutRestore = time.Hour
	timeoutGuard   = 30 * time.Second
	// cleanupBudget bounds the cleanup and heartbeat after a stop.
	cleanupBudget = 3 * time.Minute
)

func (r *run) save() {
	if err := WriteRecord(r.dir, r.rec); err != nil {
		r.log.Line("could not save the run's state: %v", err)
	}
}

func (r *run) step(name string) {
	r.rec.Step = name
	r.log.Line("== %s", name)
	r.save()
}

// fail marks the run failed at the current step. A run stopped by a
// signal says so, whatever the step's own error.
func (r *run) fail(ctx context.Context, msg string) {
	if r.failed {
		return
	}
	r.failed = true
	r.failStep = r.rec.Step
	r.rec.State = StateFailed
	if ctx.Err() != nil {
		msg = "The run was stopped (SIGTERM or SIGINT) during " + r.rec.Step + "."
	}
	r.rec.Error = cut(redactAll(msg, r.secrets), maxErrorLen)
	r.log.Line("failed: %s", msg)
}

func (r *run) ok() bool { return !r.failed }

// display shows an argument list as a person would type it.
func display(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = quoteArg(a)
	}
	return strings.Join(out, " ")
}

var plainArg = regexp.MustCompile(`^[A-Za-z0-9._/:=,%+@-]+$`)

func quoteArg(a string) string {
	if plainArg.MatchString(a) {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}

// command is one program to run with how to treat its output.
type command struct {
	argv    []string
	env     []string
	timeout time.Duration
	// stdout gets each line and says whether to log it; nil logs all.
	stdout func(string) bool
}

// exec runs c, logging the command, its output and its exit status. The
// program is a tool by name, or a hook's absolute path. stderr holds the
// last lines of its error output.
func (r *run) exec(ctx context.Context, c command) (code int, stderr []string, err error) {
	prog := c.argv[0]
	if !filepath.IsAbs(prog) {
		prog = r.j.Exec.Path(c.argv[0])
		if prog == "" {
			return -1, nil, fmt.Errorf("%s is not installed on this host", c.argv[0])
		}
	}
	r.log.Line("$ %s", display(append([]string{prog}, c.argv[1:]...)))
	code, err = r.j.Exec.Run(ctx, system.JobCommand{
		Program: prog, Args: c.argv[1:], Env: c.env, Timeout: c.timeout,
		Stdout: func(line string) {
			if c.stdout == nil || c.stdout(line) {
				r.log.Line("  %s", line)
			}
		},
		Stderr: func(line string) {
			r.log.Line("  %s", line)
			stderr = keepLast(stderr, unwrapResticLine(line), 3)
		},
	})
	if err != nil {
		r.log.Line("  %v", err)
		return code, stderr, err
	}
	r.log.Line("  exit status %d", code)
	return code, stderr, nil
}

// simple runs c and fails unless it exits 0.
func (r *run) simple(ctx context.Context, c command) error {
	code, stderr, err := r.exec(ctx, c)
	if err != nil {
		return err
	}
	if code != 0 {
		msg := strings.Join(stderr, "; ")
		if msg == "" {
			msg = "no message"
		}
		return fmt.Errorf("%s exited with status %d: %s", c.argv[0], code, strings.TrimSuffix(msg, "."))
	}
	return nil
}

// loadEnv reads the env file: restic gets every variable but those the
// heartbeat reads, and its cache unless the env file sets one.
func (r *run) loadEnv() error {
	r.vars = map[string]string{}
	e := r.j.Entry
	if e.EnvFile != "" {
		read := r.j.ReadEnv
		if read == nil {
			read = backup.ReadEnvFile
		}
		vars, err := read(e.EnvFile)
		if err != nil {
			return err
		}
		skip := map[string]bool{}
		for _, n := range r.j.cfg().Heartbeat.Env() {
			skip[n] = true
		}
		for _, v := range vars {
			r.vars[v.Name] = v.Value
			r.secrets = append(r.secrets, v.Value)
			if !skip[v.Name] {
				r.env = append(r.env, v.Name+"="+v.Value)
			}
		}
	}
	if _, ok := r.vars["RESTIC_CACHE_DIR"]; !ok {
		if err := os.MkdirAll(r.j.cacheDir(), 0o700); err != nil {
			return fmt.Errorf("could not make restic's cache directory: %v", err)
		}
		r.env = append(r.env, "RESTIC_CACHE_DIR="+r.j.cacheDir())
	}
	return nil
}

// resolveHost is restic's --host: the job's, the entry's, else this host's.
func (j *Job) resolveHost() (string, error) {
	if h := j.cfg().Host; h != "" {
		return h, nil
	}
	if h := j.Entry.Host; h != "" {
		return h, nil
	}
	name := j.Hostname
	if name == nil {
		name = os.Hostname
	}
	h, err := name()
	if err != nil || h == "" || len(h) > 253 || !hostNameRe.MatchString(h) {
		return "", fmt.Errorf("this host's name %q cannot be used as restic's --host; set host in the job", h)
	}
	return h, nil
}

var hostNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,62}(\.[A-Za-z0-9][A-Za-z0-9-]{0,62})*$`)

func redactAll(s string, secrets []string) string { return backup.Redact(s, secrets) }

// start takes the lock and opens the run: its record, saved as running,
// and its log, the previous one kept as .1.
func (j *Job) start(ctx context.Context, kind string) (*run, func(), error) {
	dir := j.Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	unlock, err := Lock(ctx, dir)
	if errors.Is(err, ErrRunning) {
		return nil, nil, fmt.Errorf("backup %s is already running (a backup or verify run holds %s)", j.Entry.Name, filepath.Join(dir, lockFile))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("could not take the lock: %w", err)
	}
	now := j.now()
	r := &run{j: j, dir: dir, rec: Record{Kind: kind, Trigger: takeRequest(dir, kind, now), Started: now.UTC(), State: StateRunning}}
	r.log, err = sched.OpenLog(filepath.Join(dir, LogFile(kind)), j.now)
	if err != nil {
		unlock()
		return nil, nil, fmt.Errorf("could not open the log: %w", err)
	}
	r.log.Redact = func(s string) string { return redactAll(s, r.secrets) }
	if j.Out != nil {
		r.log.Echo = j.Out
	}
	r.log.Line("%s of %s started (%s)", kind, j.Entry.Name, r.rec.Trigger)
	r.save()
	return r, func() { r.log.Close(); unlock() }, nil
}

// finish records the end of the run, sends the heartbeat and keeps the
// record in the history.
func (r *run) finish(ctx context.Context, summary string) {
	if !r.failed && r.rec.State == StateRunning {
		r.rec.State = StateOK
	}
	end := r.j.now()
	fin := end.UTC()
	r.rec.Finished = &fin
	r.rec.DurationSeconds = int64(end.Sub(r.rec.Started) / time.Second)
	switch r.rec.State {
	case StateOK:
		r.rec.Step = ""
		r.rec.Error = ""
	case StateWarning:
		r.rec.Step = "backup"
	case StateFailed:
		r.rec.Step = r.failStep
	}
	// The heartbeat: after a stop, on its own short deadline.
	hctx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		hctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), cleanupBudget)
		defer cancel()
	}
	t, err := target(r.j.cfg().Heartbeat, r.rec.Kind, r.vars)
	if err == nil && t != nil {
		err = t.Send(hctx, r.j.Client, heartbeat.Beat{OK: r.rec.State == StateOK, Duration: end.Sub(r.rec.Started), Error: r.rec.Error})
		if err == nil {
			r.log.Line("heartbeat sent to %s", t.Where())
		}
	}
	if err != nil {
		r.rec.HeartbeatError = cut(redactAll(err.Error(), r.secrets), maxErrorLen)
		r.log.Line("heartbeat: %s", r.rec.HeartbeatError)
	}
	switch r.rec.State {
	case StateOK:
		r.log.Line("finished: ok after %s. %s", (time.Duration(r.rec.DurationSeconds) * time.Second).String(), summary)
	case StateWarning:
		r.log.Line("finished with a warning: %s", r.rec.Error)
	default:
		r.log.Line("finished: failed at %s: %s", r.rec.Step, r.rec.Error)
	}
	r.save()
	if err := AppendHistory(r.dir, r.rec); err != nil {
		r.log.Line("could not save the history: %v", err)
	}
}

// Run makes one backup: cleans up what a crashed run left, unlocks the
// repository, runs the before commands, takes the snapshots, pulls the
// remote copies, checks the guarded sources, backs up, applies the
// retention, runs the after commands, cleans up (always, also after a
// failure or a stop) and sends the heartbeat. A second run while one holds
// the job's lock fails at once and sends nothing. The error is nil only for
// a run that ended ok.
func (j *Job) Run(ctx context.Context) (Record, error) {
	r, done, err := j.start(ctx, KindBackup)
	if err != nil {
		return Record{}, err
	}
	defer done()
	srcs := j.sources()
	c := j.cfg()
	afterDue := false

	r.step("prepare")
	if err := r.loadEnv(); err != nil {
		r.fail(ctx, err.Error())
	}
	if r.ok() {
		if r.host, err = j.resolveHost(); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	if r.ok() {
		r.step("cleanup-leftovers")
		if err := r.cleanupLVM(ctx, srcs); err != nil {
			r.fail(ctx, "could not clean up after an earlier run: "+err.Error())
		}
		if err := os.RemoveAll(j.restoreDir()); err != nil {
			r.log.Line("could not remove %s: %v", j.restoreDir(), err)
		}
	}
	if r.ok() {
		r.step("unlock")
		if err := r.resticSimple(ctx, "unlock", j.restic("unlock"), timeoutUnlock); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	if r.ok() {
		afterDue = true
		if len(c.Before) > 0 {
			r.step("before")
			if err := r.hooks(ctx, c.Before); err != nil {
				r.fail(ctx, err.Error())
			}
		}
	}
	for _, s := range srcs {
		if !r.ok() || s.Kind() != system.SourceLVM {
			continue
		}
		r.step("snapshot")
		if err := r.snapshot(ctx, s); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	for _, s := range srcs {
		if !r.ok() || s.Kind() != system.SourcePull {
			continue
		}
		r.step("pull")
		if err := r.pull(ctx, s); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	if r.ok() {
		r.step("guard")
		if err := r.guard(ctx, srcs); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	summary := ""
	if r.ok() {
		r.step("backup")
		summary = r.backup(ctx)
	}
	if r.ok() && c.Retention != nil {
		r.step("forget")
		if err := r.resticSimple(ctx, "forget", j.forgetArgs(r.host), timeoutForget); err != nil {
			r.fail(ctx, err.Error())
		}
		if r.ok() && pruneDay(c.Retention.PruneOn, r.rec.Started) {
			r.step("prune")
			if err := r.resticSimple(ctx, "prune", j.pruneArgs(), 0); err != nil {
				r.fail(ctx, err.Error())
			} else {
				r.rec.Pruned = true
			}
		}
	}
	// The after commands run whenever the before step was reached, failure
	// included, so a service a before command stopped is started again.
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	if afterDue && len(c.After) > 0 {
		failed := r.failed
		r.step("after")
		if err := r.hooks(cctx, c.After); err != nil {
			if failed {
				r.rec.Error = cut(r.rec.Error+" The after commands failed too: "+redactAll(err.Error(), r.secrets), maxErrorLen)
				r.log.Line("after: %v", err)
			} else {
				r.fail(ctx, err.Error())
			}
		}
	}
	if hasLVM(srcs) {
		failed := r.failed
		r.step("cleanup")
		if err := r.cleanupLVM(cctx, srcs); err != nil {
			msg := "could not clean up: " + err.Error() + ". Remove the snapshot by hand, or the next run will try again."
			if failed {
				r.rec.Error = cut(r.rec.Error+" "+redactAll(msg, r.secrets), maxErrorLen)
				r.log.Line("%s", msg)
			} else {
				r.fail(ctx, msg)
			}
		}
	}
	r.finish(ctx, summary)
	return r.rec, recordErr(r.rec)
}

func hasLVM(srcs []source) bool {
	for _, s := range srcs {
		if s.Kind() == system.SourceLVM {
			return true
		}
	}
	return false
}

func recordErr(rec Record) error {
	switch rec.State {
	case StateOK:
		return nil
	case StateWarning:
		return fmt.Errorf("%s finished with a warning: %s", rec.Kind, rec.Error)
	}
	return fmt.Errorf("%s failed at %s: %s", rec.Kind, rec.Step, rec.Error)
}

// cleanupContext is the context for the after commands and the cleanup:
// the run's, or after a stop a fresh one with a short deadline, so a stop
// still unmounts and removes the snapshots.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() != nil {
		return context.WithTimeout(context.WithoutCancel(ctx), cleanupBudget)
	}
	return context.WithCancel(ctx)
}

// pruneDay reports whether a run started at t prunes.
func pruneDay(on string, t time.Time) bool {
	switch on {
	case "":
		return false
	case "daily":
		return true
	}
	return system.Weekdays[t.Local().Weekday()] == on
}

func (r *run) resticSimple(ctx context.Context, what string, argv []string, timeout time.Duration) error {
	code, stderr, err := r.exec(ctx, command{argv: argv, env: r.env, timeout: timeout})
	if err != nil {
		return err
	}
	if code != 0 {
		return errors.New(resticFailure(what, code, stderr))
	}
	return nil
}

func (r *run) hooks(ctx context.Context, list [][]string) error {
	for _, h := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.simple(ctx, command{argv: h, env: []string{"DISKYARD_BACKUP=" + r.j.Entry.Name}, timeout: timeoutHook}); err != nil {
			return err
		}
	}
	return nil
}

// cleanupLVM unmounts every snapshot mount and removes every snapshot the
// job could have left, whether this run made them or a crashed one did.
func (r *run) cleanupLVM(ctx context.Context, srcs []source) error {
	var errs []error
	for _, s := range srcs {
		if s.Kind() != system.SourceLVM {
			continue
		}
		mounted, err := r.j.mounted(s.dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if mounted {
			if err := r.simple(ctx, command{argv: umountArgs(s), timeout: timeoutLVM}); err != nil {
				errs = append(errs, err)
				continue // removing a mounted snapshot would fail anyway
			}
		}
		code, _, err := r.exec(ctx, command{argv: lvsArgs(s), timeout: timeoutLVM})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if code == 0 {
			if err := r.simple(ctx, command{argv: lvremoveArgs(s), timeout: timeoutLVM}); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *run) snapshot(ctx context.Context, s source) error {
	for _, c := range []command{
		{argv: lvcreateArgs(s), timeout: timeoutLVM},
		{argv: lvchangeArgs(s), timeout: timeoutLVM},
	} {
		if err := r.simple(ctx, c); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("could not make the mount point: %v", err)
	}
	return r.simple(ctx, command{argv: mountArgs(s), timeout: timeoutLVM})
}

var remoteNameRe = regexp.MustCompile(`^/[A-Za-z0-9._/+@%=,:~-]*$`)

func (r *run) pull(ctx context.Context, s source) error {
	ssh := r.j.Exec.Path("ssh")
	if ssh == "" {
		return errors.New("ssh is not installed on this host")
	}
	_, from := system.SplitPull(s.Pull)
	if s.Pick == "latest" {
		dir, pattern := path.Split(from)
		var found []string
		code, stderr, err := r.exec(ctx, command{argv: lsRemoteArgs(s), timeout: timeoutSSH, stdout: func(line string) bool {
			line = strings.TrimSpace(line)
			name := strings.TrimSuffix(line, "/")
			d, base := path.Split(name)
			if ok, _ := path.Match(pattern, base); ok && d == dir && remoteNameRe.MatchString(name) && len(found) < 100000 {
				found = append(found, line) // a directory keeps its slash
			}
			return true
		}})
		if err != nil {
			return err
		}
		if code != 0 || len(found) == 0 {
			msg := strings.Join(stderr, "; ")
			if msg == "" {
				msg = "nothing matched"
			}
			return fmt.Errorf("no directory matching %s was found on %s: %s", from, s.Pull[:strings.Index(s.Pull, ":")], msg)
		}
		sort.Slice(found, func(a, b int) bool { return strings.TrimSuffix(found[a], "/") < strings.TrimSuffix(found[b], "/") })
		from = found[len(found)-1]
		r.log.Line("newest match: %s", from)
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("could not make %s: %v", s.dir, err)
	}
	return r.simple(ctx, command{argv: rsyncArgs(s, from, ssh)})
}

// guard checks that every source marked require_content answers within 30
// seconds and holds something.
func (r *run) guard(ctx context.Context, srcs []source) error {
	for _, s := range srcs {
		if !s.RequireContent {
			continue
		}
		res := make(chan error, 1)
		go func() { res <- hasContent(s.dir) }()
		select {
		case err := <-res:
			if err != nil {
				return err
			}
			r.log.Line("%s has content", s.dir)
		case <-time.After(timeoutGuard):
			return fmt.Errorf("%s did not answer within 30 seconds (a hung network mount?); nothing was backed up", s.dir)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func hasContent(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("%s cannot be read: %v; nothing was backed up", dir, unwrapPath(err))
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%s cannot be read: %v", dir, unwrapPath(err))
	}
	if !fi.IsDir() {
		if fi.Size() == 0 {
			return fmt.Errorf("%s is empty; nothing was backed up", dir)
		}
		return nil
	}
	names, err := f.Readdirnames(1)
	if errors.Is(err, io.EOF) || (err == nil && len(names) == 0) {
		return fmt.Errorf("%s is empty (an unmounted disk or share?); nothing was backed up, so the snapshot does not look as if everything was deleted", dir)
	}
	if err != nil {
		return fmt.Errorf("%s cannot be read: %v", dir, unwrapPath(err))
	}
	return nil
}

func unwrapPath(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// backup runs restic backup and records its summary; it returns a sentence
// for the log.
func (r *run) backup(ctx context.Context) string {
	var out backupOutput
	code, stderr, err := r.exec(ctx, command{argv: r.j.backupArgs(r.host), env: r.env, stdout: out.stdout})
	if err != nil {
		r.fail(ctx, err.Error())
		return ""
	}
	if out.snapshotID != "" {
		full := out.snapshotID
		if red := redactAll(full, r.secrets); red != full {
			r.rec.SnapshotID = "[redacted]"
		} else {
			r.rec.SnapshotID = shortID(full)
		}
	}
	r.rec.Summary = out.summary
	switch code {
	case 0:
		if out.summary == nil {
			return "restic printed no summary."
		}
		s := out.summary
		return fmt.Sprintf("Snapshot %s: %d new and %d changed files, %d bytes added.", r.rec.SnapshotID, s.FilesNew, s.FilesChanged, s.DataAdded)
	case 3:
		// restic saved a snapshot without the files it could not read.
		r.rec.State = StateWarning
		what := strings.Join(out.firstErrs, "; ")
		if what == "" {
			what = strings.Join(stderr, "; ")
		}
		snap := "a snapshot was saved without them"
		if r.rec.SnapshotID != "" {
			snap = "snapshot " + r.rec.SnapshotID + " was saved without them"
		}
		r.rec.Error = cut(redactAll(fmt.Sprintf("restic could not read %d files (%s); %s.", max(out.errors, 1), what, snap), r.secrets), maxErrorLen)
		r.log.Line("warning: %s", r.rec.Error)
		return ""
	}
	r.fail(ctx, resticFailure("backup", code, stderr))
	return ""
}

// mounted reports whether path is a mount point, from /proc/self/mountinfo.
func (j *Job) mounted(p string) (bool, error) {
	if j.Mounted != nil {
		return j.Mounted(p)
	}
	return isMountPoint("/proc/self/mountinfo", p)
}

func isMountPoint(mountinfo, p string) (bool, error) {
	f, err := os.Open(mountinfo)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 4 && unescapeMount(fields[4]) == p {
			return true, nil
		}
	}
	return false, sc.Err()
}

// unescapeMount undoes the kernel's octal escapes (\040 for a space).
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Verify checks the repository: restic check (with --read-data-subset when
// set), then optionally restores one random file of the newest snapshot
// and checks it, then sends the verify heartbeat. It shares the backup's
// lock, so the two never overlap.
func (j *Job) Verify(ctx context.Context) (Record, error) {
	r, done, err := j.start(ctx, KindVerify)
	if err != nil {
		return Record{}, err
	}
	defer done()
	v := j.cfg().Verify
	r.step("prepare")
	if v == nil {
		r.fail(ctx, "this job has no verify block in the config")
	}
	if r.ok() {
		if err := r.loadEnv(); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	if r.ok() {
		if r.host, err = j.resolveHost(); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	if r.ok() {
		if err := os.RemoveAll(j.restoreDir()); err != nil {
			r.fail(ctx, "could not remove what an earlier verify left: "+err.Error())
		}
	}
	if r.ok() {
		r.step("unlock")
		if err := r.resticSimple(ctx, "unlock", j.restic("unlock"), timeoutUnlock); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	if r.ok() {
		r.step("check")
		if err := r.resticSimple(ctx, "check", j.checkArgs(), 0); err != nil {
			r.fail(ctx, err.Error())
		}
	}
	summary := "restic check passed."
	if r.ok() && v.RestoreSample {
		r.step("sample")
		if err := r.sample(ctx, v); err != nil {
			r.fail(ctx, err.Error())
		} else {
			summary = "restic check passed and " + r.rec.SampledFile + " was restored intact."
		}
		if err := os.RemoveAll(j.restoreDir()); err != nil {
			r.log.Line("could not remove %s: %v", j.restoreDir(), err)
		}
	}
	r.finish(ctx, summary)
	return r.rec, recordErr(r.rec)
}

func (j *Job) random(n int64) int64 {
	if j.Rand != nil {
		return j.Rand(n)
	}
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return 0
	}
	return v.Int64()
}

// sample picks a random file of the newest snapshot and restores it.
func (r *run) sample(ctx context.Context, v *system.JobVerify) error {
	s := &sampler{under: v.SampleUnder, rand: r.j.random}
	code, stderr, err := r.exec(ctx, command{argv: r.j.lsArgs(r.host), env: r.env, timeout: timeoutLs, stdout: func(line string) bool {
		s.line(line)
		return false // one line per file: far too many for the log
	}})
	if err != nil {
		return err
	}
	if code != 0 {
		return errors.New(resticFailure("ls", code, stderr))
	}
	if s.snapshotID == "" {
		return fmt.Errorf("restic ls printed no snapshot for host %s; is there a backup yet?", r.host)
	}
	if s.pick == "" {
		where := ""
		if len(v.SampleUnder) > 0 {
			where = " under " + strings.Join(v.SampleUnder, ", ")
		}
		return fmt.Errorf("the newest snapshot holds no file between 1 kB and 50 MB%s to restore as a sample", where)
	}
	r.rec.SampledFile = redactAll(s.pick, r.secrets)
	r.log.Line("sample: %s (%d bytes) from snapshot %s, one of %d candidates", s.pick, s.size, shortID(s.snapshotID), s.seen)
	if err := os.MkdirAll(r.j.restoreDir(), 0o700); err != nil {
		return err
	}
	if err := r.resticSimple(ctx, "restore", r.j.restoreArgs(s.snapshotID, s.pick), timeoutRestore); err != nil {
		return err
	}
	got := filepath.Join(r.j.restoreDir(), filepath.FromSlash(s.pick))
	fi, err := os.Lstat(got)
	switch {
	case err != nil:
		return fmt.Errorf("restic restored nothing at %s: %v", s.pick, unwrapPath(err))
	case !fi.Mode().IsRegular():
		return fmt.Errorf("the restored %s is not a regular file", s.pick)
	case fi.Size() == 0:
		return fmt.Errorf("the restored %s is empty", s.pick)
	case fi.Size() != s.size:
		return fmt.Errorf("the restored %s has %d bytes; the snapshot lists %d", s.pick, fi.Size(), s.size)
	}
	r.log.Line("restored %s intact (%d bytes)", s.pick, fi.Size())
	return nil
}

var readEnvDefault = backup.ReadEnvFile
