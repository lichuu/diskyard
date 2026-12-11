package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/clients"
	"diskyard/internal/job"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// Storage and backup status: both read-only, both owned here so the web
// server, the command line and the MCP server report the same thing.

const (
	// storageMaxAge is how long a storage report is reused: a probe runs
	// smartctl once per disk and can take seconds.
	storageMaxAge = 60 * time.Second
	// storageMinAge is how soon a forced refresh may probe again.
	storageMinAge = 10 * time.Second
	// storageDeadline bounds one probe; what was read by then is kept.
	storageDeadline = 45 * time.Second
)

// StorageView is the last storage report and when it was read.
type StorageView struct {
	storage.Report
	// Pools are the report's pools with their maintenance; in JSON they
	// replace the report's own "pools".
	Pools     []PoolView `json:"pools"`
	CheckedAt time.Time  `json:"checkedAt"`
}

// healthState is App's share of storage and backup status.
type healthState struct {
	// clock and probe are replaced by tests.
	clock func() time.Time
	probe func(ctx context.Context) storage.Report

	storage shared[storage.Report]
	clients shared[clients.Report]
	// clientsProbe is replaced by tests.
	clientsProbe func(ctx context.Context) clients.Report

	backupsMu sync.Mutex
	checker   *backup.Checker
	running   bool // Run was started (serve, demo)
}

func (a *App) now() time.Time {
	if a.health.clock != nil {
		return a.health.clock()
	}
	return time.Now()
}

// hostFS reads storage's files through the host root, so the fake host's
// DIR/proc/mdstat stands in for /proc/mdstat.
type hostFS struct{ sys *system.System }

func (h hostFS) ReadFile(name string) ([]byte, error) { return h.sys.ReadLimited(name, 1<<20) }

func (h hostFS) ReadDir(name string) ([]string, error) { return h.sys.ReadDirNames(name) }

// hostFS is a storage.Kernel on a real host only: the fake host's folders
// are on the developer's own disk, which says nothing about the pools.

func (h hostFS) BtrfsDevices(mountpoint string, devids []int64) (map[int64]string, error) {
	if h.sys.Root != "" {
		return nil, errors.ErrUnsupported
	}
	return storage.OSFS{}.BtrfsDevices(mountpoint, devids)
}

func (h hostFS) Xattr(path, name string) (string, error) {
	if h.sys.Root != "" {
		return "", errors.ErrUnsupported
	}
	return storage.OSFS{}.Xattr(path, name)
}

func (h hostFS) Space(path string) (size, used, free int64, err error) {
	if h.sys.Root != "" {
		return 0, 0, 0, errors.ErrUnsupported
	}
	return storage.OSFS{}.Space(path)
}

func (h hostFS) Device(path string) (uint64, error) {
	if h.sys.Root != "" {
		return 0, errors.ErrUnsupported
	}
	return storage.OSFS{}.Device(path)
}

// runProbe reads the disks and pools. Disks whose device node this process
// cannot see are read through the disk health reader (smart.go), which this
// read starts when start is set.
func (a *App) runProbe(ctx context.Context, start bool) storage.Report {
	if a.health.probe != nil {
		return a.health.probe(ctx)
	}
	return storage.ProbeWith(ctx, a.Sys.Runner, hostFS{a.Sys}, a.storageOptions(start))
}

// readStorage is one full storage read: the probe, the fake host's root
// removed from messages, and what maintenance records add.
func (a *App) readStorage(ctx context.Context, start bool) storage.Report {
	return a.patchStorage(a.scrubStorage(a.runProbe(ctx, start)))
}

// Storage returns the last storage report, probing when it is older than 60
// seconds, or with refresh when it is older than 10. Concurrent callers share
// one probe, which runs on its own 45-second deadline so a caller that gives
// up does not cut it short for the others. The error is only ever ctx's.
func (a *App) Storage(ctx context.Context, refresh bool) (StorageView, error) {
	fresh := func(age time.Duration) bool { return age < storageMinAge || (!refresh && age < storageMaxAge) }
	rep, at, err := a.health.storage.get(ctx, a.now, fresh, storageDeadline, func(ctx context.Context) storage.Report {
		return a.readStorage(ctx, true)
	})
	if err != nil {
		return StorageView{}, err
	}
	return StorageView{Report: rep, Pools: a.poolViews(rep), CheckedAt: at}, nil
}

// shared holds the last result of a slow read that callers share: one read
// runs at a time, on its own deadline, and every caller waiting gets its
// result.
type shared[T any] struct {
	mu      sync.Mutex
	val     *T
	at      time.Time
	running chan struct{} // closed when the running read is done
	// replaced, when set, is called after a read has replaced the value
	// (prev is nil for the first), before the callers waiting are told.
	replaced func(prev *T, next T)
}

// get returns the last value when fresh says its age is fine, and otherwise
// waits for a read (starting one if none runs). Only ctx's error is
// returned; the read itself goes on for the other callers.
func (s *shared[T]) get(ctx context.Context, now func() time.Time, fresh func(time.Duration) bool, deadline time.Duration, read func(context.Context) T) (T, time.Time, error) {
	s.mu.Lock()
	if s.val != nil && fresh(now().Sub(s.at)) {
		v, at := *s.val, s.at
		s.mu.Unlock()
		return v, at, nil
	}
	done := s.running
	if done == nil {
		done = make(chan struct{})
		s.running = done
		go func() {
			rctx, cancel := context.WithTimeout(context.Background(), deadline)
			v := read(rctx)
			cancel()
			s.mu.Lock()
			prev := s.val
			s.val, s.at, s.running = &v, now().UTC(), nil
			hook := s.replaced
			s.mu.Unlock()
			if hook != nil {
				hook(prev, v)
			}
			close(done)
		}()
	}
	s.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		var zero T
		return zero, time.Time{}, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.val, s.at, nil
}

// last returns the last value read, however old, without reading; ok is
// false before the first read.
func (s *shared[T]) last() (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.val == nil {
		var zero T
		return zero, false
	}
	return *s.val, true
}

// forget drops the last value, so the next get reads again.
func (s *shared[T]) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.val = nil
}

// peek returns the last value and when it was read, without reading; ok is
// false when nothing has been read yet.
func (s *shared[T]) peek() (v T, at time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.val == nil {
		return v, at, false
	}
	return *s.val, s.at, true
}

// scrubStorage removes the fake host's directory from every message.
func (a *App) scrubStorage(r storage.Report) storage.Report {
	for i := range r.Problems {
		r.Problems[i] = a.Sys.Scrub(r.Problems[i])
	}
	for i := range r.Alerts {
		r.Alerts[i].Text = a.Sys.Scrub(r.Alerts[i].Text)
	}
	for i := range r.Sources {
		r.Sources[i].Error = a.Sys.Scrub(r.Sources[i].Error)
	}
	for i := range r.Disks {
		if h := r.Disks[i].Health; h != nil {
			h.Error = a.Sys.Scrub(h.Error)
			h.Note = a.Sys.Scrub(h.Note)
		}
	}
	for i := range r.Pools {
		r.Pools[i].Summary = a.Sys.Scrub(r.Pools[i].Summary)
	}
	return r
}

// BackupsView is the state of every configured backup, the problems among
// them, and which backups cover each share.
type BackupsView struct {
	// Backups are in config order; each has its job, or null.
	Backups []BackupView `json:"backups"`
	// Checking is true while a check is running.
	Checking bool             `json:"checking"`
	Problems []backup.Problem `json:"problems"`
	Shares   []ShareBackups   `json:"shares"`
}

// ShareBackups says which backups cover one share's path.
type ShareBackups struct {
	Name string `json:"name"`
	Path string `json:"path"`
	// Backups are the backups whose newest snapshot holds the path.
	Backups []string `json:"backups"`
	// CoverageKnown is false when the share is not named by any backup but
	// some backup cannot say what it holds (borg, Proxmox Backup Server, or
	// one not read yet), so it may still be covered.
	CoverageKnown bool `json:"coverageKnown"`
}

// backupChecker returns the Checker for the configured backups, making it
// the first time, with the tools' directories under the state directory
// (mode 0700, made when a backup of that kind is configured): restic's cache
// <dir of state_file>/cache/restic, borg's home <dir of state_file>/borg,
// and kopia's <dir of state_file>/kopia (its caches and logs).
//
// The list is the backups in force (the config's and the page's), read
// again at every call: a backup added, changed or removed on the page is
// handed to the Checker here (SetBackups), which keeps the results of the
// others. Called with backupsMu held.
func (a *App) backupChecker() (*backup.Checker, error) {
	h := &a.health
	f, ferr := a.backups()
	list := append([]system.BackupConfig(nil), f.list...)
	adder, _ := a.Sys.Runner.(interface {
		AddRepo(kind, repository, name string)
	})
	for i, b := range list {
		// On the fake host an env file lives under its directory too.
		if b.EnvFile != "" {
			list[i].EnvFile = a.Sys.HostPath(b.EnvFile)
		}
		if err := a.makeToolDirs(b.Kind); err != nil {
			return nil, err
		}
		if adder != nil && f.page[strings.ToLower(b.Name)] {
			adder.AddRepo(b.Kind, b.Repository, b.Name)
		}
	}
	if h.checker != nil {
		if _, err := h.checker.SetBackups(list); err != nil {
			return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
		}
		return h.checker, ferr
	}
	stateDir := a.stateDir()
	runner, _ := a.Sys.Runner.(backup.Runner)
	if runner == nil {
		runner = noEnvRunner{}
	}
	c, err := backup.NewChecker(list, &backup.Prober{
		Runner: runner, CacheDir: filepath.Join(stateDir, "cache", "restic"), BorgDir: filepath.Join(stateDir, "borg"),
		KopiaDir: filepath.Join(stateDir, "kopia"),
		// The kopia config file is checked on the host (the fake host in dev
		// mode); the tool is given the path as configured.
		HostPath: a.Sys.HostPath,
		Now:      func() time.Time { return a.now().UTC() },
	})
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	c.OnChange = func(name string) { a.Publish(EventBackups, map[string]string{"name": name}) }
	h.checker = c
	return c, ferr
}

// currentChecker is the Checker if this process made one, given the backups
// in force now; nil when none was made (nothing has asked for the backups).
func (a *App) currentChecker() *backup.Checker {
	h := &a.health
	h.backupsMu.Lock()
	defer h.backupsMu.Unlock()
	if h.checker == nil {
		return nil
	}
	if _, err := a.backupChecker(); err != nil {
		a.logger().Printf("backups: %s", a.Sys.Scrub(err.Error()))
	}
	return h.checker
}

// makeToolDirs makes the directory a backup tool of kind keeps its files in
// under the state directory (mode 0700), the first time one is set up:
// restic's cache <dir of state_file>/cache/restic, borg's home
// <dir of state_file>/borg, and kopia's <dir of state_file>/kopia.
func (a *App) makeToolDirs(kind string) error {
	dirs := map[string][2]string{
		backup.KindRestic: {filepath.Join("cache", "restic"), "restic's cache directory"},
		backup.KindBorg:   {"borg", "borg's directory"},
		backup.KindKopia:  {"kopia", "kopia's directory"},
	}
	d, ok := dirs[kind]
	if !ok {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(a.stateDir(), d[0]), 0o700); err != nil {
		return &Error{Code: CodeInternal, Msg: "Couldn't make " + d[1] + ": " + a.Sys.Scrub(err.Error())}
	}
	return nil
}

// noEnvRunner stands in for a runner that cannot pass an environment: every
// backup tool counts as not installed.
type noEnvRunner struct{}

func (noEnvRunner) Has(string) bool { return false }
func (noEnvRunner) RunEnv(context.Context, string, []string, []string, time.Duration) (system.Result, error) {
	return system.Result{}, os.ErrInvalid
}

// RunBackups checks the backups in the background, now and every 30
// minutes, until ctx is done. Only the long-running server and the demo call
// it; a one-shot command checks once in Backups instead.
func (a *App) RunBackups(ctx context.Context) error {
	h := &a.health
	h.backupsMu.Lock()
	defer h.backupsMu.Unlock()
	if h.running {
		return nil
	}
	c, err := a.backupChecker()
	if c == nil {
		return err
	}
	if err != nil {
		// A damaged settings.json: the config's backups are checked, and
		// the page says what is wrong.
		a.logger().Printf("backups: %s", a.Sys.Scrub(err.Error()))
	}
	h.running = true
	go c.Run(ctx)
	return nil
}

// RecheckBackups asks the background check to run again: now, or, within a
// minute of the last check starting, once that minute is up. It does
// nothing without a background check.
func (a *App) RecheckBackups() {
	h := &a.health
	h.backupsMu.Lock()
	c, running := h.checker, h.running
	h.backupsMu.Unlock()
	if running {
		c.Recheck()
	}
}

// RecheckBackup asks the background check to look at the backup called name
// again now, and only at it (a job's run or verify has just finished). It
// does nothing without a background check.
func (a *App) RecheckBackup(name string) {
	h := &a.health
	h.backupsMu.Lock()
	c, running := h.checker, h.running
	h.backupsMu.Unlock()
	if running {
		c.RecheckOne(name)
	}
}

// Backups returns the state of every configured backup. With the
// background check running (RunBackups) it is the latest result at once;
// otherwise this process checks every backup now, which can take minutes,
// unless it did so less than a minute ago.
func (a *App) Backups(ctx context.Context) (BackupsView, error) {
	h := &a.health
	h.backupsMu.Lock()
	c, err := a.backupChecker()
	running := h.running
	h.backupsMu.Unlock()
	if err != nil {
		return BackupsView{}, err
	}
	if !running {
		c.CheckOnce(ctx)
	}
	return a.backupsView(c.Current())
}

// backupsView adds the problems and each share's coverage to a report.
func (a *App) backupsView(r backup.Report) (BackupsView, error) {
	clean := backupCleaner(a.Sys, r)
	problems := r.Problems()
	for i := range r.Backups {
		r.Backups[i].Repository = redactURLPassword(r.Backups[i].Repository)
		r.Backups[i].Summary = clean(r.Backups[i].Summary)
		r.Backups[i].Error = clean(r.Backups[i].Error)
	}
	v := BackupsView{Backups: []BackupView{}, Checking: r.Checking, Problems: problems, Shares: []ShareBackups{}}
	f, _ := a.backups() // read just now by backupChecker, which reported its error
	for _, b := range r.Backups {
		bv := BackupView{Status: b, Source: f.source(b.Name)}
		for _, e := range f.list {
			if e.Name == b.Name && e.Job != nil {
				bv.Job = a.jobView(e)
			}
		}
		v.Backups = append(v.Backups, bv)
	}
	// Failed job runs are problems of the backup too; a job whose state
	// cannot be read says so in its own error.
	jp, _ := a.jobProblems()
	v.Problems = append(v.Problems, jp...)
	if v.Problems == nil {
		v.Problems = []backup.Problem{}
	}
	for i := range v.Problems {
		v.Problems[i].Message = clean(v.Problems[i].Message)
	}
	allKnown := true
	for _, b := range r.Backups {
		if !b.CoverageKnown {
			allKnown = false
		}
	}
	st, err := a.load()
	if err != nil {
		return BackupsView{}, err
	}
	for _, sh := range st.Shares {
		names := r.Covering(sh.Path)
		if names == nil {
			names = []string{}
		}
		v.Shares = append(v.Shares, ShareBackups{Name: sh.Name, Path: sh.Path, Backups: names,
			CoverageKnown: len(names) > 0 || allKnown})
	}
	return v, nil
}

const (
	// clientsMaxAge is how long a list of connected clients is reused.
	clientsMaxAge = 10 * time.Second
	// clientsDeadline bounds one read of smbstatus and /proc/fs/nfsd.
	clientsDeadline = 15 * time.Second
)

// ClientsView is who is connected now and when that was read.
type ClientsView struct {
	clients.Report
	CheckedAt time.Time `json:"checkedAt"`
}

// clientsFS reads /proc/fs/nfsd through the host root.
type clientsFS struct{ sys *system.System }

func (c clientsFS) ReadDir(name string) ([]string, error) { return c.sys.ReadDirNames(name) }

func (c clientsFS) ReadFile(name string, limit int64) ([]byte, error) {
	data, err := c.sys.ReadLimited(name, limit)
	if int64(len(data)) > limit {
		data = data[:limit]
	}
	return data, err
}

// Clients returns who is connected to the shares, read at most once every 10
// seconds; concurrent callers share one read, which has a 15-second
// deadline. The error is only ever ctx's.
func (a *App) Clients(ctx context.Context) (ClientsView, error) {
	fresh := func(age time.Duration) bool { return age < clientsMaxAge }
	rep, at, err := a.health.clients.get(ctx, a.now, fresh, clientsDeadline, a.probeClients)
	if err != nil {
		return ClientsView{}, err
	}
	return ClientsView{Report: rep, CheckedAt: at}, nil
}

// probeClients reads who is connected now, with the host root scrubbed
// from the messages.
func (a *App) probeClients(ctx context.Context) clients.Report {
	var r clients.Report
	if a.health.clientsProbe != nil {
		r = a.health.clientsProbe(ctx)
	} else {
		r = clients.Probe(ctx, a.Sys.Runner, clientsFS{a.Sys})
	}
	for i := range r.Sources {
		r.Sources[i].Error = a.Sys.Scrub(r.Sources[i].Error)
	}
	for i := range r.Notes {
		r.Notes[i] = a.Sys.Scrub(r.Notes[i])
	}
	return r
}

// redactURLPassword hides the password of a URL-style repository, such as
// restic's rest:https://user:secret@host/, so a page, a tool result or an
// alert never shows it: "rest:https://user:***@host/".
func redactURLPassword(repo string) string { return job.RedactURLPassword(repo) }

// backupCleaner returns a function that scrubs the host root from a message
// about the backups in r and hides any repository password in it.
func backupCleaner(sys *system.System, r backup.Report) func(string) string {
	var pairs []string
	for _, b := range r.Backups {
		if red := redactURLPassword(b.Repository); red != b.Repository {
			pairs = append(pairs, b.Repository, red)
		}
	}
	rep := strings.NewReplacer(pairs...)
	return func(msg string) string { return rep.Replace(sys.Scrub(msg)) }
}
