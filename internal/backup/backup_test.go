package backup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/system"
)

// Both runners must satisfy the interface the prober uses.
var _ Runner = system.ExecRunner{}
var _ Runner = (*fakeRunner)(nil)

type call struct {
	Tool     string
	Args     []string
	EnvNames []string
}

// fakeRunner answers by tool and records each call with only the names of
// the environment variables, never their values.
type fakeRunner struct {
	mu        sync.Mutex
	installed map[string]bool
	results   map[string]system.Result
	errs      map[string]error
	calls     []call
	delay     time.Duration
}

func newFake() *fakeRunner {
	return &fakeRunner{
		installed: map[string]bool{"restic": true, "borg": true, "proxmox-backup-client": true, "kopia": true},
		results:   map[string]system.Result{}, errs: map[string]error{},
	}
}

func (f *fakeRunner) Has(tool string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.installed[tool]
}

func (f *fakeRunner) RunEnv(ctx context.Context, tool string, args []string, env []string, timeout time.Duration) (system.Result, error) {
	var names []string
	for _, kv := range env {
		n, _, _ := strings.Cut(kv, "=")
		names = append(names, n)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call{Tool: tool, Args: append([]string(nil), args...), EnvNames: names})
	res, err, delay := f.results[tool], f.errs[tool], f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return system.Result{}, ctx.Err()
		}
	}
	return res, err
}

func (f *fakeRunner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fixtureText is fixture for a table built outside a test function.
func fixtureText(name string) string {
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		panic(err)
	}
	return string(b)
}

var fixedNow = time.Date(2026, 1, 9, 12, 0, 0, 0, time.UTC)

func newProber(f *fakeRunner, now time.Time) *Prober {
	return &Prober{Runner: f, CacheDir: "/var/lib/diskyard/cache/restic", BorgDir: "/var/lib/diskyard/borg",
		KopiaDir: "/var/lib/diskyard/kopia", Now: func() time.Time { return now }}
}

// kopiaConfig is a stand-in for the config file "kopia repository connect"
// writes; the prober checks that it is there before running kopia.
var kopiaConfig string

func cfg(kind string) Config {
	c := Config{Name: "b-" + kind, Kind: kind, MaxAgeHours: 36}
	switch kind {
	case KindRestic:
		c.Repository = "s3:https://s3.example.com/bucket/host"
	case KindBorg:
		c.Repository = "/mnt/backup/borg"
	case KindPBS:
		c.Repository = "backup@pbs!diskyard@pbs.example.com:store"
	case KindKopia:
		c.Repository = kopiaConfig
	}
	return c
}

func writeEnv(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "backup.env")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMain(m *testing.M) {
	// borg prints local time; pin it so the borg fixtures read the same
	// everywhere.
	time.Local = time.UTC
	dir, err := os.MkdirTemp("", "diskyard-kopia")
	if err != nil {
		panic(err)
	}
	kopiaConfig = filepath.Join(dir, "nas.kopia.config")
	if err := os.WriteFile(kopiaConfig, []byte(`{"storage":{"type":"filesystem"}}`), 0o600); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestCheckOK(t *testing.T) {
	size := func(n int64) *int64 { return &n }
	cases := []struct {
		kind, fixture string
		want          Snapshot
		count         int
		coverage      bool
		summary       string
	}{
		{KindRestic, "restic_snapshots.json", Snapshot{ID: "7d2c9e4f", Time: time.Date(2026, 1, 9, 1, 0, 3, 100000000, time.UTC),
			Host: "nas.example.com", Paths: []string{"/mnt/media", "/srv/documents"}, SizeBytes: size(73015492608)}, 3, true,
			"Last backup 10 hours ago; expected within 36 hours."},
		{KindRestic, "restic_snapshots_pre017.json", Snapshot{ID: "01234567", Time: time.Date(2026, 1, 9, 1, 0, 0, 123456789, time.UTC),
			Host: "nas.example.com", Paths: []string{"/srv/documents"}}, 1, true,
			"Last backup 10 hours ago; expected within 36 hours."},
		{KindBorg, "borg_list.json", Snapshot{ID: "f0e1d2c3", Time: time.Date(2026, 1, 9, 3, 0, 2, 0, time.UTC), Paths: []string{}}, 2, false,
			"Last backup 8 hours ago; expected within 36 hours."},
		{KindPBS, "pbs_snapshots.json", Snapshot{ID: "host/nas/2026-01-09T02:00:00Z", Time: time.Date(2026, 1, 9, 2, 0, 0, 0, time.UTC),
			Host: "nas", Paths: []string{}, SizeBytes: size(73015574620)}, 3, false,
			"Last backup 10 hours ago; expected within 36 hours."},
		// Every host counts without a host filter; the incomplete snapshot
		// of /mnt/photos does not, and /srv/old, last backed up months
		// before the newest snapshot, is not among the paths.
		{KindKopia, "kopia_snapshots.json", Snapshot{ID: "5a9a1d2a", Time: time.Date(2026, 1, 9, 9, 0, 0, 0, time.UTC),
			Host: "laptop.example.com", Paths: []string{"/home/alice", "/mnt/media", "/srv/documents"}, SizeBytes: size(21474836480)}, 5, true,
			"Last backup 3 hours ago; expected within 36 hours."},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			f := newFake()
			f.results[toolFor[tc.kind]] = system.Result{Stdout: fixture(t, tc.fixture)}
			s := newProber(f, fixedNow).Check(context.Background(), cfg(tc.kind))
			if s.State != StateOK || s.Error != "" {
				t.Fatalf("state %q error %q", s.State, s.Error)
			}
			got := *s.LastSnapshot
			got.full = ""
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("snapshot\n got %+v\nwant %+v", got, tc.want)
			}
			if s.SnapshotCount != tc.count || s.CoverageKnown != tc.coverage || s.Summary != tc.summary {
				t.Errorf("count %d coverage %v summary %q", s.SnapshotCount, s.CoverageKnown, s.Summary)
			}
			if s.CheckedAt == nil || !s.CheckedAt.Equal(fixedNow) {
				t.Errorf("checkedAt %v", s.CheckedAt)
			}
		})
	}
}

func TestCheckStale(t *testing.T) {
	later := fixedNow.Add(72 * time.Hour)
	for kind, fx := range map[string]string{KindRestic: "restic_snapshots.json", KindBorg: "borg_list.json", KindPBS: "pbs_snapshots.json", KindKopia: "kopia_snapshots.json"} {
		f := newFake()
		f.results[toolFor[kind]] = system.Result{Stdout: fixture(t, fx)}
		s := newProber(f, later).Check(context.Background(), cfg(kind))
		if s.State != StateStale || !strings.HasPrefix(s.Summary, "Last backup 3 days ago; expected within 36 hours.") {
			t.Errorf("%s: state %q summary %q", kind, s.State, s.Summary)
		}
		if s.LastSnapshot == nil {
			t.Errorf("%s: a stale backup still reports its last snapshot", kind)
		}
	}
}

func TestCheckNever(t *testing.T) {
	for kind, fx := range map[string]string{KindRestic: "restic_empty.json", KindBorg: "borg_empty.json", KindPBS: "pbs_empty.json", KindKopia: "kopia_empty.json"} {
		f := newFake()
		f.results[toolFor[kind]] = system.Result{Stdout: fixture(t, fx)}
		s := newProber(f, fixedNow).Check(context.Background(), cfg(kind))
		if s.State != StateNever || s.LastSnapshot != nil || s.SnapshotCount != 0 || s.CoverageKnown {
			t.Errorf("%s: %+v", kind, s)
		}
	}
}

func TestCheckFailedBadPassword(t *testing.T) {
	cases := map[string]struct{ fixture, want string }{
		KindRestic:       {"restic_wrong_password.stderr", "restic exited with status 12: Fatal: wrong password or no key found"},
		KindBorg:         {"borg_wrong_passphrase.stderr", "borg exited with status 12: passphrase supplied in BORG_PASSPHRASE"},
		KindPBS:          {"pbs_auth_failed.stderr", "proxmox-backup-client exited with status 12: Error: authentication failed - invalid credentials"},
		"restic-json-17": {"restic_wrong_password_json.stderr", "restic exited with status 12: Fatal: wrong password or no key found"},
		KindKopia:        {"kopia_wrong_password.stderr", "kopia exited with status 12: open repository: unable to open repository: unable to create format manager: invalid repository password. The password does not open this repository"},
	}
	for name, tc := range cases {
		kind := strings.TrimSuffix(name, "-json-17")
		f := newFake()
		f.results[toolFor[kind]] = system.Result{Stderr: fixture(t, tc.fixture), Code: 12}
		s := newProber(f, fixedNow).Check(context.Background(), cfg(kind))
		if s.State != StateFailed || !strings.HasPrefix(s.Error, tc.want) {
			t.Errorf("%s: state %q error %q", name, s.State, s.Error)
		}
		if !strings.HasPrefix(s.Summary, "Could not check this backup: ") {
			t.Errorf("%s: summary %q", name, s.Summary)
		}
		p := Report{Backups: []Status{s}}.Problems()
		if len(p) != 1 || p[0].Key != "backup:"+s.Name+":failed" {
			t.Errorf("%s: problems %+v", name, p)
		}
	}
}

func TestCheckRunnerError(t *testing.T) {
	f := newFake()
	f.errs["restic"] = errors.New("restic did not finish within 3m0s")
	s := newProber(f, fixedNow).Check(context.Background(), cfg(KindRestic))
	if s.State != StateFailed || s.Error != "restic did not finish within 3m0s" {
		t.Errorf("%+v", s)
	}
}

// resticRetries is what restic 0.18.1 wrote on stderr in 100 seconds of
// "snapshots" against an S3 server (versitygw) given the wrong secret key;
// it was still retrying when it was stopped.
const resticRetries = "Stat(<config/>) returned error, retrying after 1.328789827s: Stat: The request signature we calculated does not match the signature you provided. Check your key and signing method.\n" +
	"Stat(<config/>) returned error, retrying after 2.737433737s: Stat: The request signature we calculated does not match the signature you provided. Check your key and signing method.\n" +
	"Stat(<config/>) returned error, retrying after 1m20.252245767s: Stat: The request signature we calculated does not match the signature you provided. Check your key and signing method.\n"

// A check stopped at the timeout says what the tool last printed, with the
// env file's values redacted.
func TestCheckTimeoutSaysWhy(t *testing.T) {
	f := newFake()
	f.errs["restic"] = errors.New("restic did not finish within 3m0s")
	f.results["restic"] = system.Result{Stderr: "\x1b[2K" + resticRetries + "using key s3cr3t-value\n"}
	c := cfg(KindRestic)
	c.EnvFile = writeEnv(t, "AWS_SECRET_ACCESS_KEY=s3cr3t-value\n", 0o600)
	s := newProber(f, fixedNow).Check(context.Background(), c)
	for _, want := range []string{"restic did not finish within 3m0s. The last it printed: Stat(<config/>) returned error, retrying after 1m20.252245767s: Stat: The request signature we calculated does not match",
		"using key [redacted]", "check the credentials and address in this backup's env file"} {
		if !strings.Contains(s.Error, want) {
			t.Errorf("error lacks %q: %q", want, s.Error)
		}
	}
	if strings.Contains(s.Error, "s3cr3t") || strings.Contains(s.Error, "\x1b") || strings.Contains(s.Error, "1.328789827s") {
		t.Errorf("error %q", s.Error)
	}
	// Nothing printed: the timeout alone, as before.
	f.results["restic"] = system.Result{}
	if s := newProber(f, fixedNow).Check(context.Background(), cfg(KindRestic)); s.Error != "restic did not finish within 3m0s" {
		t.Errorf("%q", s.Error)
	}
}

func TestCheckToolMissing(t *testing.T) {
	for _, kind := range []string{KindRestic, KindBorg, KindPBS, KindKopia} {
		f := newFake()
		f.installed = map[string]bool{}
		s := newProber(f, fixedNow).Check(context.Background(), cfg(kind))
		if s.State != StateUnknown || !strings.Contains(s.Summary, toolFor[kind]+" is not installed") {
			t.Errorf("%s: %+v", kind, s)
		}
		if f.callCount() != 0 {
			t.Errorf("%s: ran a missing tool", kind)
		}
		want := []Problem{{Key: "backup:b-" + kind + ":unchecked",
			Message: "Backup b-" + kind + " cannot be checked: " + toolFor[kind] + " is not installed on this server."}}
		if got := (Report{Backups: []Status{s}}).Problems(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: problems %#v", kind, got)
		}
		// Through the Checker, as the app reads it.
		c, err := NewChecker([]Config{cfg(kind)}, newProber(f, fixedNow))
		if err != nil {
			t.Fatal(err)
		}
		c.checkAll(context.Background())
		if got := c.Current().Problems(); !reflect.DeepEqual(got, want) || c.Current().Backups[0].State != StateUnknown {
			t.Errorf("%s: checker problems %#v", kind, got)
		}
	}
}

// The complete set of commands this package can run, with every argument and
// the names of the variables passed.
func TestCommands(t *testing.T) {
	env := writeEnv(t, "# keys\nRESTIC_PASSWORD_FILE=/etc/diskyard/pw\n\nB2_ACCOUNT_ID=id\nB2_ACCOUNT_KEY=key\n", 0o600)
	f := newFake()
	for _, tool := range []string{"restic", "borg", "proxmox-backup-client"} {
		f.results[tool] = system.Result{Stdout: "[]"}
	}
	f.results["borg"] = system.Result{Stdout: `{"archives":[]}`}
	p := newProber(f, fixedNow)
	r := cfg(KindRestic)
	r.EnvFile = env
	p.Check(context.Background(), r)
	p.Check(context.Background(), cfg(KindBorg))
	p.Check(context.Background(), cfg(KindPBS))
	ns := cfg(KindPBS)
	ns.Namespace = "site/nas"
	p.Check(context.Background(), ns)
	host := cfg(KindRestic)
	host.Host = "nas.example.com"
	p.Check(context.Background(), host)
	group := cfg(KindPBS)
	group.BackupID = "host/nas"
	p.Check(context.Background(), group)
	k := cfg(KindKopia)
	k.EnvFile = writeEnv(t, "KOPIA_PASSWORD=secret\n", 0o600)
	k.Host = "nas.example.com"
	p.Check(context.Background(), k)
	want := []call{
		{"restic", []string{"--repo", "s3:https://s3.example.com/bucket/host", "--no-lock", "--json", "snapshots"},
			[]string{"RESTIC_PASSWORD_FILE", "B2_ACCOUNT_ID", "B2_ACCOUNT_KEY", "RESTIC_CACHE_DIR"}},
		{"borg", []string{"list", "--json", "--bypass-lock", "--lock-wait", "1", "--last", "50", "--", "/mnt/backup/borg"},
			[]string{"BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK", "BORG_RELOCATED_REPO_ACCESS_IS_OK", "BORG_BASE_DIR"}},
		{"proxmox-backup-client", []string{"snapshot", "list", "--output-format", "json", "--repository", "backup@pbs!diskyard@pbs.example.com:store"}, nil},
		{"proxmox-backup-client", []string{"snapshot", "list", "--output-format", "json", "--repository", "backup@pbs!diskyard@pbs.example.com:store", "--ns", "site/nas"}, nil},
		{"restic", []string{"--repo", "s3:https://s3.example.com/bucket/host", "--no-lock", "--json", "snapshots", "--host", "nas.example.com"},
			[]string{"RESTIC_CACHE_DIR"}},
		// backup_id filters the parsed list; it is not passed to the tool.
		{"proxmox-backup-client", []string{"snapshot", "list", "--output-format", "json", "--repository", "backup@pbs!diskyard@pbs.example.com:store"}, nil},
		// host filters the parsed list; it is not passed to the tool.
		{"kopia", []string{"--config-file", kopiaConfig, "snapshot", "list", "--all", "--json"},
			[]string{"KOPIA_PASSWORD", "KOPIA_CHECK_FOR_UPDATES", "KOPIA_USE_KEYRING", "KOPIA_PERSIST_CREDENTIALS_ON_CONNECT",
				"KOPIA_SEND_ERROR_NOTIFICATIONS", "KOPIA_DISABLE_REPOSITORY_LOG", "KOPIA_DISABLE_COLOR", "KOPIA_CACHE_DIRECTORY",
				"KOPIA_LOG_DIR", "KOPIA_LOG_DIR_MAX_FILES", "KOPIA_CONTENT_LOG_DIR_MAX_FILES"}},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls\n got %#v\nwant %#v", f.calls, want)
	}
	// Every tool named here must be on the runner's allowlist.
	for _, c := range want {
		if !strings.Contains(fixtureRunner(t), `"`+c.Tool+`": true`) {
			t.Errorf("%s is not in allowedTools", c.Tool)
		}
	}
}

func fixtureRunner(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../system/runner.go")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ExecRunner.RunEnv refuses, before looking for the tool, environment entries
// that would override its base environment or change what the program loads,
// and never puts a value in its error.
func TestExecRunnerRunEnvRefusals(t *testing.T) {
	var r system.ExecRunner
	for _, env := range [][]string{{"LD_PRELOAD=/tmp/x.so"}, {"PATH=/tmp"}, {"LC_ALL=de_DE"}, {"=value-secret"}, {"no-equals-secret"}, {"A=b\x00c"}} {
		_, err := r.RunEnv(context.Background(), "restic", []string{"version"}, env, time.Second)
		if err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("%q: %v", env, err)
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "/tmp") {
			t.Errorf("%q: value in error %q", env, err)
		}
	}
	if _, err := r.RunEnv(context.Background(), "sh", []string{"-c", "true"}, nil, time.Second); err == nil {
		t.Error("ran a tool that is not on the allowlist")
	}
}

func TestResticNeedsCacheDir(t *testing.T) {
	f := newFake()
	p := newProber(f, fixedNow)
	p.CacheDir = ""
	s := p.Check(context.Background(), cfg(KindRestic))
	if s.State != StateFailed || f.callCount() != 0 {
		t.Errorf("%+v", s)
	}
}

func TestBorgNeedsItsDir(t *testing.T) {
	f := newFake()
	p := newProber(f, fixedNow)
	p.BorgDir = "relative"
	s := p.Check(context.Background(), cfg(KindBorg))
	if s.State != StateFailed || f.callCount() != 0 {
		t.Errorf("%+v", s)
	}
}

// envRunner records the environment values too, for tests that need the
// order borg sees: the last of a repeated name wins.
type envRunner struct {
	*fakeRunner
	env []string
}

func (r *envRunner) RunEnv(ctx context.Context, tool string, args []string, env []string, timeout time.Duration) (system.Result, error) {
	r.env = append([]string(nil), env...)
	return r.fakeRunner.RunEnv(ctx, tool, args, env, timeout)
}

// borg's home is diskyard's, whatever the env file says; its two questions
// are answered no unless the env file answers them.
func TestBorgEnvironment(t *testing.T) {
	last := func(env []string, name string) string {
		v := ""
		for _, kv := range env {
			if n, val, _ := strings.Cut(kv, "="); n == name {
				v = val
			}
		}
		return v
	}
	for _, tt := range []struct {
		envFile            string
		unknown, relocated string
	}{
		{"", "no", "no"},
		{"BORG_BASE_DIR=/root\nBORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes\n", "yes", "no"},
		{"BORG_RELOCATED_REPO_ACCESS_IS_OK=yes\n", "no", "yes"},
	} {
		r := &envRunner{fakeRunner: newFake()}
		r.results["borg"] = system.Result{Stdout: `{"archives":[]}`}
		c := cfg(KindBorg)
		if tt.envFile != "" {
			c.EnvFile = writeEnv(t, tt.envFile, 0o600)
		}
		p := newProber(r.fakeRunner, fixedNow)
		p.Runner = r
		if s := p.Check(context.Background(), c); s.State != StateNever {
			t.Fatalf("%+v", s)
		}
		if got := last(r.env, "BORG_BASE_DIR"); got != "/var/lib/diskyard/borg" {
			t.Errorf("%q: BORG_BASE_DIR %q", tt.envFile, got)
		}
		if got := last(r.env, "BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK"); got != tt.unknown {
			t.Errorf("%q: unknown unencrypted %q", tt.envFile, got)
		}
		if got := last(r.env, "BORG_RELOCATED_REPO_ACCESS_IS_OK"); got != tt.relocated {
			t.Errorf("%q: relocated %q", tt.envFile, got)
		}
	}
}

// Refusals the tools explain badly get a sentence saying what to do, after
// the tool's own message.
func TestRefusalAdvice(t *testing.T) {
	for _, tt := range []struct {
		kind, stderr, want string
	}{
		{KindBorg, "Warning: Attempting to access a previously unknown unencrypted repository!\nDo you want to continue? [yN] no (from BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK)\nCache initialization aborted\n",
			"add BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes to this backup's env file"},
		{KindBorg, "Warning: The repository at location ssh://backup@backup.example.com/./borg was previously located at ssh://backup@old.example.com/./borg\nDo you want to continue? [yN] no (from BORG_RELOCATED_REPO_ACCESS_IS_OK)\nRepository access aborted\n",
			"add BORG_RELOCATED_REPO_ACCESS_IS_OK=yes to this backup's env file until a check passes, then remove it"},
		{KindBorg, "No key file for repository 0123abcd found in /var/lib/diskyard/borg/.config/borg/keys.\n",
			"diskyard's borg directory (/var/lib/diskyard/borg) has none"},
		{KindPBS, "Error: error trying to connect: certificate validation failed - Certificate fingerprint was not confirmed.\n",
			"Set PBS_FINGERPRINT to the server's certificate fingerprint in this backup's env file"},
		{KindKopia, fixtureText("kopia_wrong_password.stderr"),
			"The password does not open this repository. Set KOPIA_PASSWORD in this backup's env file to the repository's password"},
		{KindKopia, fixtureText("kopia_no_password.stderr"),
			"kopia was given no password and cannot ask for one. Set KOPIA_PASSWORD in this backup's env file"},
		{KindKopia, fixtureText("kopia_not_connected.stderr"),
			"There is no Kopia connection at " + kopiaConfig + ". Connect the repository once with kopia repository connect, adding --config-file " + kopiaConfig + ", then check again"},
		{KindKopia, "open repository: not connected to a repository, use 'kopia connect'\n", "There is no Kopia connection at "},
		{KindKopia, "open repository: unable to open repository: error loading config file: open " + kopiaConfig + ": permission denied\n",
			"kopia could not read " + kopiaConfig + " as its config file"},
		{KindKopia, "open repository: unable to open repository: error decoding config json: invalid character 'x'\n",
			"kopia could not read " + kopiaConfig + " as its config file"},
	} {
		f := newFake()
		f.results[toolFor[tt.kind]] = system.Result{Code: 2, Stderr: tt.stderr}
		s := newProber(f, fixedNow).Check(context.Background(), cfg(tt.kind))
		if s.State != StateFailed || !strings.Contains(s.Error, tt.want) || !strings.HasPrefix(s.Error, toolFor[tt.kind]+" exited with status 2: ") {
			t.Errorf("%s: %q", tt.kind, s.Error)
		}
		if !strings.HasSuffix(s.Summary, ".") || strings.HasSuffix(s.Summary, "..") {
			t.Errorf("summary %q", s.Summary)
		}
	}
	// Other failures get no advice.
	fk := newFake()
	fk.results["kopia"] = system.Result{Code: 1, Stderr: "open repository: unable to open repository: cannot open storage: directory not found\n"}
	if s := newProber(fk, fixedNow).Check(context.Background(), cfg(KindKopia)); s.Error != "kopia exited with status 1: open repository: unable to open repository: cannot open storage: directory not found" {
		t.Errorf("%q", s.Error)
	}
	f := newFake()
	f.results["borg"] = system.Result{Code: 2, Stderr: "Repository /mnt/backup/borg does not exist.\n"}
	if s := newProber(f, fixedNow).Check(context.Background(), cfg(KindBorg)); s.Error != "borg exited with status 2: Repository /mnt/backup/borg does not exist" {
		t.Errorf("%q", s.Error)
	}
}

func TestSecretRedacted(t *testing.T) {
	env := writeEnv(t, "BORG_PASSPHRASE=hunter2-correct-horse\nBORG_RSH=ssh -i /root/.ssh/borg_key\n", 0o600)
	f := newFake()
	f.results["borg"] = system.Result{Code: 2, Stderr: "Remote: unexpected passphrase hunter2-correct-horse from ssh -i /root/.ssh/borg_key\n"}
	c := cfg(KindBorg)
	c.EnvFile = env
	s := newProber(f, fixedNow).Check(context.Background(), c)
	b, _ := json.Marshal(Report{Backups: []Status{s}})
	if strings.Contains(string(b), "hunter2") || strings.Contains(string(b), "borg_key") {
		t.Fatalf("secret in report: %s", b)
	}
	if !strings.Contains(s.Error, "unexpected passphrase [redacted] from [redacted]") {
		t.Errorf("error %q", s.Error)
	}
	if !reflect.DeepEqual(f.calls[0].EnvNames, []string{"BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK", "BORG_RELOCATED_REPO_ACCESS_IS_OK", "BORG_PASSPHRASE", "BORG_RSH", "BORG_BASE_DIR"}) {
		t.Errorf("env names %v", f.calls[0].EnvNames)
	}
}

func TestRedactLongestFirst(t *testing.T) {
	got := redact("pw abc and abcdef", []string{"abc", "abcdef", ""})
	if got != "pw [redacted] and [redacted]" {
		t.Errorf("%q", got)
	}
}

func TestEnvFile(t *testing.T) {
	t.Run("ok with comments", func(t *testing.T) {
		p := writeEnv(t, "# offsite\n  # indented comment\n\nPBS_PASSWORD=a=b c#d \nPBS_FINGERPRINT=aa:bb\nEMPTY=\n", 0o600)
		vars, err := readEnvFile(p)
		if err != nil {
			t.Fatal(err)
		}
		want := []envVar{{"PBS_PASSWORD", "a=b c#d "}, {"PBS_FINGERPRINT", "aa:bb"}, {"EMPTY", ""}}
		if !reflect.DeepEqual(vars, want) {
			t.Errorf("%q", vars)
		}
	})
	t.Run("export lines", func(t *testing.T) {
		p := writeEnv(t, "export A=1\nexport\tB=x y\nexport   C=\nD=export E=2\n", 0o600)
		vars, err := readEnvFile(p)
		if err != nil {
			t.Fatal(err)
		}
		want := []envVar{{"A", "1"}, {"B", "x y"}, {"C", ""}, {"D", "export E=2"}}
		if !reflect.DeepEqual(vars, want) {
			t.Errorf("%q", vars)
		}
	})
	t.Run("shell quoting", func(t *testing.T) {
		p := writeEnv(t, "export AWS_SECRET_ACCESS_KEY='a$b\\c\"d e'\n"+
			"RESTIC_PASSWORD=\"x\\\"y\\\\z\\$w\\`v\\n'u\"\n"+
			"export B=''\nC=\"\"\nD='spaced'   \nE=\"x\" # a comment\nF=plain/base64+==\n"+
			"G=pa$$w0rd\nH=a`b`\\c'd\"e $(x) # not a comment\nI=x'\n", 0o600)
		vars, err := readEnvFile(p)
		if err != nil {
			t.Fatal(err)
		}
		want := []envVar{{"AWS_SECRET_ACCESS_KEY", `a$b\c"d e`}, {"RESTIC_PASSWORD", `x"y\z$w` + "`" + `v\n'u`},
			{"B", ""}, {"C", ""}, {"D", "spaced"}, {"E", "x"}, {"F", "plain/base64+=="},
			// Unquoted: literal to the end of the line, as always.
			{"G", "pa$$w0rd"}, {"H", "a`b`\\c'd\"e $(x) # not a comment"}, {"I", "x'"}}
		if !reflect.DeepEqual(vars, want) {
			t.Errorf("%q", vars)
		}
	})
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660} {
		p := writeEnv(t, "A=b\n", mode)
		if _, err := readEnvFile(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
	t.Run("owner", func(t *testing.T) {
		old := ownerOK
		ownerOK = func(uint32) bool { return false }
		defer func() { ownerOK = old }()
		if _, err := readEnvFile(writeEnv(t, "A=b\n", 0o600)); err == nil || !strings.Contains(err.Error(), "owned by root") {
			t.Errorf("%v", err)
		}
	})
	t.Run("not regular", func(t *testing.T) {
		if _, err := readEnvFile(t.TempDir()); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("%v", err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		if _, err := readEnvFile(filepath.Join(t.TempDir(), "nope")); err == nil {
			t.Error("no error")
		}
	})
	t.Run("too big", func(t *testing.T) {
		if _, err := readEnvFile(writeEnv(t, "A="+strings.Repeat("x", maxEnvFileSize), 0o600)); err == nil {
			t.Error("no error")
		}
	})
	const secret = "s3cr3t-value"
	bad := map[string]string{
		"lower":       "restic_password=" + secret,
		"space":       "A = " + secret,
		"export only": "export " + secret,
		"export bad":  "export a=" + secret,
		"no equals":   secret,
		"digit first": "1A=" + secret,
		"crlf":        "A=" + secret + "\r",
		"duplicate":   "A=" + secret + "\nA=" + secret,
		// What needs a shell to read.
		"unclosed single":       "A='" + secret,
		"unclosed double":       "A=\"" + secret,
		"escaped closing quote": "A=\"" + secret + "\\\"",
		"variable in double":    "A=\"" + secret + "$HOME\"",
		"braces in double":      "A=\"${" + secret + "}\"",
		"command in double":     "A=\"$(" + secret + ")\"",
		"backtick in double":    "A=\"`" + secret + "`\"",
		"text after quote":      "A='" + secret + "'tail",
		"two quoted parts":      "A='" + secret + "'\"more\"",
	}
	for _, name := range []string{"PATH", "LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "LD_DEBUG", "HOME", "IFS", "ENV", "BASH_ENV", "LC_ALL"} {
		bad["refused "+name] = name + "=" + secret
	}
	for name, content := range bad {
		_, err := readEnvFile(writeEnv(t, "# c\n"+content+"\n", 0o600))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: secret in error %q", name, err)
		}
		if !strings.Contains(err.Error(), " line ") {
			t.Errorf("%s: error does not name the line: %q", name, err)
		}
	}
}

func TestEnvFileErrorReportedAsFailed(t *testing.T) {
	f := newFake()
	c := cfg(KindRestic)
	c.EnvFile = writeEnv(t, "RESTIC_PASSWORD=x\n", 0o644)
	s := newProber(f, fixedNow).Check(context.Background(), c)
	if s.State != StateFailed || !strings.Contains(s.Error, "chmod 600") || f.callCount() != 0 {
		t.Errorf("%+v", s)
	}
}

func TestValidate(t *testing.T) {
	good := []Config{
		{Name: "offsite", Kind: "restic", Repository: "b2:bucket-name:host", EnvFile: "/etc/diskyard/backup-offsite.env"},
		{Name: "local", Kind: "borg", Repository: "/mnt/backup/borg", MaxAgeHours: 8760},
		{Name: "pbs", Kind: "pbs", Repository: "backup@pbs!diskyard@pbs.example.com:store", Namespace: "a/b/c/d/e/f/g", BackupID: "vm/101"},
		{Name: "one-host", Kind: "restic", Repository: "/r", Host: "nas.example.com"},
		{Name: "pbs-host", Kind: "pbs", Repository: "/r", BackupID: "host/nas_1.example"},
		{Name: "kopia", Kind: "kopia", Repository: "/etc/diskyard/nas.kopia.config", EnvFile: "/etc/diskyard/backup-kopia.env", Host: "nas.example.com"},
	}
	if err := Validate(good); err != nil {
		t.Fatal(err)
	}
	if good[0].MaxAgeHours != DefaultMaxAgeHours {
		t.Errorf("default not applied: %d", good[0].MaxAgeHours)
	}
	base := Config{Name: "x", Kind: "restic", Repository: "/r"}
	bad := map[string]func(*Config){
		"name":           func(c *Config) { c.Name = "-x" },
		"name empty":     func(c *Config) { c.Name = "" },
		"kind":           func(c *Config) { c.Kind = "duplicati" },
		"repo empty":     func(c *Config) { c.Repository = "" },
		"repo dash":      func(c *Config) { c.Repository = "--password-command=sh" },
		"repo dash2":     func(c *Config) { c.Repository = "-r" },
		"repo newline":   func(c *Config) { c.Repository = "/r\n--x" },
		"repo space":     func(c *Config) { c.Repository = " /r" },
		"repo long":      func(c *Config) { c.Repository = "/" + strings.Repeat("r", 1024) },
		"env relative":   func(c *Config) { c.EnvFile = "etc/x.env" },
		"env unclean":    func(c *Config) { c.EnvFile = "/etc/../x.env" },
		"age negative":   func(c *Config) { c.MaxAgeHours = -1 },
		"age big":        func(c *Config) { c.MaxAgeHours = 8761 },
		"ns not pbs":     func(c *Config) { c.Namespace = "a" },
		"ns bad":         func(c *Config) { c.Kind = "pbs"; c.Namespace = "-a" },
		"ns traversal":   func(c *Config) { c.Kind = "pbs"; c.Namespace = "a//b" },
		"ns trailing":    func(c *Config) { c.Kind = "pbs"; c.Namespace = "a/" },
		"ns too deep":    func(c *Config) { c.Kind = "pbs"; c.Namespace = "a/b/c/d/e/f/g/h" },
		"ns control":     func(c *Config) { c.Kind = "pbs"; c.Namespace = "a\tb" },
		"repo control 2": func(c *Config) { c.Repository = "/r\x7f" },
		"host dash":      func(c *Config) { c.Host = "-nas" },
		"host option":    func(c *Config) { c.Host = "--password-command=sh" },
		"host space":     func(c *Config) { c.Host = "nas example" },
		"host empty lbl": func(c *Config) { c.Host = "nas..example.com" },
		"host long": func(c *Config) {
			c.Host = strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 63)
		},
		"host not restic": func(c *Config) { c.Kind = "borg"; c.Host = "nas" },
		"id not pbs":      func(c *Config) { c.BackupID = "host/nas" },
		"id no type":      func(c *Config) { c.Kind = "pbs"; c.BackupID = "nas" },
		"id bad type":     func(c *Config) { c.Kind = "pbs"; c.BackupID = "lxc/101" },
		"id dash":         func(c *Config) { c.Kind = "pbs"; c.BackupID = "vm/-101" },
		"id slash":        func(c *Config) { c.Kind = "pbs"; c.BackupID = "vm/101/x" },
		"kopia relative":  func(c *Config) { c.Kind = "kopia"; c.Repository = "etc/nas.kopia.config" },
		"kopia unclean":   func(c *Config) { c.Kind = "kopia"; c.Repository = "/etc/diskyard/../nas.kopia.config" },
		"kopia trailing":  func(c *Config) { c.Kind = "kopia"; c.Repository = "/etc/diskyard/" },
		"kopia url":       func(c *Config) { c.Kind = "kopia"; c.Repository = "s3:bucket" },
		"kopia ns":        func(c *Config) { c.Kind = "kopia"; c.Namespace = "a" },
		"kopia id":        func(c *Config) { c.Kind = "kopia"; c.BackupID = "host/nas" },
		"kopia host bad":  func(c *Config) { c.Kind = "kopia"; c.Host = "-nas" },
	}
	for name, mut := range bad {
		c := base
		mut(&c)
		if err := Validate([]Config{c}); err == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
	}
	if err := Validate([]Config{base, {Name: "X", Kind: "borg", Repository: "/b"}}); err == nil {
		t.Error("duplicate name (case-insensitive) accepted")
	}
	many := make([]Config, 17)
	for i := range many {
		many[i] = Config{Name: "b" + string(rune('a'+i)), Kind: "borg", Repository: "/b"}
	}
	if err := Validate(many); err == nil {
		t.Error("17 backups accepted")
	}
	if err := Validate(many[:16]); err != nil {
		t.Errorf("16 backups refused: %v", err)
	}
}

// A repository that could pass for an option never reaches a command.
func TestDashRepositoryNeverRuns(t *testing.T) {
	f := newFake()
	if _, err := NewChecker([]Config{{Name: "x", Kind: "restic", Repository: "--no-lock"}}, newProber(f, fixedNow)); err == nil {
		t.Fatal("NewChecker accepted a repository starting with -")
	}
	if f.callCount() != 0 {
		t.Error("ran a command")
	}
}

func TestCovering(t *testing.T) {
	snap := func(paths ...string) *Snapshot { return &Snapshot{Paths: paths} }
	r := Report{Backups: []Status{
		{Name: "media", State: StateOK, CoverageKnown: true, LastSnapshot: snap("/mnt/media")},
		{Name: "docs", State: StateStale, CoverageKnown: true, LastSnapshot: snap("/srv/documents/", "/srv/../srv/photos")},
		{Name: "root", State: StateOK, CoverageKnown: true, LastSnapshot: snap("/")},
		{Name: "relative", State: StateOK, CoverageKnown: true, LastSnapshot: snap("mnt/media")},
		{Name: "borg", State: StateOK, CoverageKnown: false, LastSnapshot: snap("/mnt/media")},
		{Name: "failed", State: StateFailed, CoverageKnown: true},
	}}
	cases := map[string][]string{
		"/mnt/media":             {"media", "root"},
		"/mnt/media/":            {"media", "root"},
		"/mnt/media/films/a.mkv": {"media", "root"},
		"/mnt/media/../media":    {"media", "root"},
		"/mnt/mediaX":            {"root"},
		"/mnt/medi":              {"root"},
		"/mnt":                   {"root"},
		"/srv/documents":         {"docs", "root"},
		"/srv/photos/2026":       {"docs", "root"},
		"/srv/documents2":        {"root"},
		"relative/path":          nil,
		"":                       nil,
	}
	for path, want := range cases {
		if got := r.Covering(path); !reflect.DeepEqual(got, want) {
			t.Errorf("Covering(%q) = %v, want %v", path, got, want)
		}
	}
}

// backup_id counts only that group's snapshots, so a stale machine is not
// hidden by a fresh one sharing the repository.
func TestPBSBackupIDFilter(t *testing.T) {
	out := `[{"backup-type":"host","backup-id":"nas","backup-time":1767000000,"size":10},
{"backup-type":"vm","backup-id":"101","backup-time":1767900000,"size":20},
{"backup-type":"host","backup-id":"nas","backup-time":1767100000,"size":30}]`
	snap, n, err := parsePBS(out, "host/nas")
	if err != nil || n != 2 || snap == nil || snap.Host != "nas" || *snap.SizeBytes != 30 {
		t.Fatalf("filtered: %+v %d %v", snap, n, err)
	}
	snap, n, err = parsePBS(out, "ct/999")
	if err != nil || n != 0 || snap != nil {
		t.Fatalf("no match: %+v %d %v", snap, n, err)
	}
	if _, _, err := parsePBS(`[{"backup-type":"vm","backup-id":"101"}]`, "host/nas"); err == nil {
		t.Error("a malformed entry outside the group was accepted")
	}
	f := newFake()
	f.results["proxmox-backup-client"] = system.Result{Stdout: out}
	c := cfg(KindPBS)
	c.BackupID = "host/nas"
	c.MaxAgeHours = 24 * 30
	s := newProber(f, time.Unix(1767100000, 0).Add(time.Hour)).Check(context.Background(), c)
	if s.State != StateOK || s.SnapshotCount != 2 {
		t.Errorf("check: %+v", s)
	}
}

func TestProblems(t *testing.T) {
	r := Report{Backups: []Status{
		{Name: "a", State: StateOK},
		{Name: "b", State: StateStale, Summary: "Last backup 3 days ago; expected within 36 hours."},
		{Name: "c", State: StateFailed, Error: "restic exited with status 1: Fatal: unable to open config file"},
		{Name: "d", State: StateNever},
		{Name: "e", State: StateUnknown},
	}}
	got := r.Problems()
	want := []Problem{
		{"backup:b:stale", "Backup b is stale: Last backup 3 days ago; expected within 36 hours."},
		{"backup:c:failed", "Backup c could not be checked: restic exited with status 1: Fatal: unable to open config file"},
		{"backup:d:never", "Backup d has no snapshots yet; run it once and check again."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v", got)
	}
}

func TestSummaries(t *testing.T) {
	cases := []struct {
		age  time.Duration
		max  int
		st   string
		want string
	}{
		{30 * time.Second, 36, StateOK, "Last backup less than a minute ago; expected within 36 hours."},
		{time.Minute, 36, StateOK, "Last backup 1 minute ago; expected within 36 hours."},
		{90 * time.Minute, 36, StateOK, "Last backup 1 hour ago; expected within 36 hours."},
		{36 * time.Hour, 36, StateOK, "Last backup 36 hours ago; expected within 36 hours."},
		{37 * time.Hour, 36, StateStale, "Last backup 37 hours ago; expected within 36 hours."},
		{50 * time.Hour, 1, StateStale, "Last backup 2 days ago; expected within 1 hours."},
		{-time.Minute, 36, StateOK, "Last backup less than a minute ago; expected within 36 hours."},
		{-2 * time.Hour, 36, StateOK, "Last backup is dated 2 hours in the future; check the clocks on this host and the backed-up one."},
	}
	for _, tc := range cases {
		s := Status{MaxAgeHours: tc.max, LastSnapshot: &Snapshot{Time: fixedNow.Add(-tc.age)}}
		judge(&s, fixedNow)
		if s.State != tc.st || s.Summary != tc.want {
			t.Errorf("age %v: %q %q", tc.age, s.State, s.Summary)
		}
	}
}

// Hostile, truncated and wrongly shaped output is an error, never a panic and
// never an empty list.
func TestHostileOutput(t *testing.T) {
	inputs := []string{
		"", " ", "null", "{}", "[", "]", "[{", `[{"time":`, "[1,2]", `["x"]`, `[null]`, `{"archives":`,
		`[{"time":"yesterday"}]`, `[{"time":"2026-01-01T00:00:00Z"}] trailing`, `[{"time":"2026-01-01T00:00:00Z"}][]`,
		`[{"time":"2026-01-01T00:00:00Z","paths":"notalist"}]`,
		`{"archives":[{"time":"2026-01-01T00:00:00"}],"archives":[]}`, `{"archives":{}}`, `{"repository":{}}`,
		`[{"backup-time":-1}]`, `[{"backup-time":99999999999999}]`, `[{"backup-time":"1767837600"}]`, `[{"backup-time":1.5}]`,
		`[{"backup-type":"host"}]`,
		strings.Repeat("[", 20000) + strings.Repeat("]", 20000),
		`{"archives":` + strings.Repeat("[", 20000),
		"\xff\xfe", `[{"time":"2026-01-01T00:00:00Z","hostname":"\ud800"}`,
	}
	parsers := map[string]func(string) (*Snapshot, int, error){"restic": parseRestic, "borg": parseBorg,
		"pbs":   func(s string) (*Snapshot, int, error) { return parsePBS(s, "") },
		"kopia": func(s string) (*Snapshot, int, error) { return parseKopia(s, "", time.Hour) }}
	for name, parse := range parsers {
		for _, in := range inputs {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("%s panicked on %.40q: %v", name, in, r)
					}
				}()
				if _, _, err := parse(in); err == nil {
					t.Errorf("%s accepted %.60q", name, in)
				}
			}()
		}
	}
	// Truncating a real listing anywhere must fail cleanly too.
	for name, fx := range map[string]string{"restic": "restic_snapshots.json", "borg": "borg_list.json", "pbs": "pbs_snapshots.json", "kopia": "kopia_snapshots.json"} {
		full := strings.TrimSpace(fixture(t, fx))
		for i := 0; i < len(full); i++ {
			if _, _, err := parsers[name](full[:i]); err == nil {
				t.Errorf("%s accepted output truncated at %d", name, i)
			}
		}
	}
}

func TestHostileFieldsClipped(t *testing.T) {
	long := strings.Repeat("h", 5000)
	s, n, err := parseRestic(`[{"time":"2026-01-01T00:00:00Z","hostname":"` + long + `","id":"zz` + long + `","short_id":"not hex!","paths":["/a"],"summary":{"total_bytes_processed":-5}}]`)
	if err != nil || n != 1 {
		t.Fatal(err)
	}
	if len(s.Host) != maxFieldLen || s.ID != "zzhhhhhh" || s.SizeBytes != nil {
		t.Errorf("%d %q %v", len(s.Host), s.ID, s.SizeBytes)
	}
}

func TestStderrMessage(t *testing.T) {
	got := stderrMessage("\n\nline one\n  line two  \nline three\nline four\n")
	if got != "line one; line two; line three" {
		t.Errorf("%q", got)
	}
	if got := stderrMessage(strings.Repeat("x", 1000)); len(got) != 403 {
		t.Errorf("not capped: %d", len(got))
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestCheckerBeforeFirstRun(t *testing.T) {
	c, err := NewChecker([]Config{cfg(KindRestic), cfg(KindBorg)}, newProber(newFake(), fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Current()
	if len(r.Backups) != 2 {
		t.Fatal(r)
	}
	for _, s := range r.Backups {
		if s.State != StateUnknown || s.Summary != "Not checked yet." || s.CheckedAt != nil || s.MaxAgeHours != 36 {
			t.Errorf("%+v", s)
		}
	}
	if p := r.Problems(); len(p) != 0 {
		t.Errorf("%v", p)
	}
}

func TestCheckerRunsAndRechecks(t *testing.T) {
	f := newFake()
	f.results["restic"] = system.Result{Stdout: fixture(t, "restic_snapshots.json")}
	f.results["borg"] = system.Result{Stdout: fixture(t, "borg_list.json")}
	var mu sync.Mutex
	now := fixedNow
	p := newProber(f, now)
	p.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	c, err := NewChecker([]Config{cfg(KindRestic), cfg(KindBorg)}, p)
	if err != nil {
		t.Fatal(err)
	}
	c.interval = time.Hour // only Recheck or a short interval may start a run here
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()

	waitFor(t, "first run", func() bool { r := c.Current(); return r.Backups[1].State == StateOK && !r.Checking })
	if f.callCount() != 2 {
		t.Fatalf("calls %d", f.callCount())
	}
	// One backup at a time, in config order.
	if f.calls[0].Tool != "restic" || f.calls[1].Tool != "borg" {
		t.Errorf("order %v", f.calls)
	}
	if c.Recheck() {
		t.Error("recheck accepted within a minute of the last run")
	}
	advance(59 * time.Second)
	if c.Recheck() {
		t.Error("recheck accepted at 59s")
	}
	advance(time.Second)
	if !c.Recheck() {
		t.Error("recheck refused after a minute")
	}
	waitFor(t, "recheck", func() bool { return f.callCount() == 4 })
	waitFor(t, "recheck finished", func() bool { return !c.Current().Checking })
	if got := c.Current().Backups[0].CheckedAt; got == nil || !got.Equal(fixedNow.Add(time.Minute)) {
		t.Errorf("checkedAt %v", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// TestCheckerRecheckOne: a recheck of one backup is taken at once, even
// within a minute of the last check, probes only that backup, and does not
// count as a full check for Recheck's limit.
func TestCheckerRecheckOne(t *testing.T) {
	f := newFake()
	f.results["restic"] = system.Result{Stdout: fixture(t, "restic_empty.json")}
	f.results["borg"] = system.Result{Stdout: fixture(t, "borg_list.json")}
	c, err := NewChecker([]Config{cfg(KindRestic), cfg(KindBorg)}, newProber(f, fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	c.interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, "first run", func() bool { r := c.Current(); return r.Backups[1].State == StateOK && !r.Checking })
	if c.Current().Backups[0].State != StateNever {
		t.Fatalf("%+v", c.Current().Backups[0])
	}
	if c.RecheckOne("no-such-backup") {
		t.Error("an unknown name was accepted")
	}
	f.mu.Lock()
	f.results["restic"] = system.Result{Stdout: fixture(t, "restic_snapshots.json")}
	f.mu.Unlock()
	if !c.RecheckOne("b-restic") {
		t.Fatal("RecheckOne refused within a minute of the last check")
	}
	waitFor(t, "the one backup checked again", func() bool {
		r := c.Current()
		return r.Backups[0].State == StateOK && !r.Checking
	})
	if f.callCount() != 3 || f.calls[2].Tool != "restic" {
		t.Errorf("calls %v", f.calls)
	}
}

// TestCheckerRecheckTooSoonIsDeferred: a recheck asked for within the
// minute is not dropped; it runs once the minute is up.
func TestCheckerRecheckTooSoonIsDeferred(t *testing.T) {
	f := newFake()
	f.results["borg"] = system.Result{Stdout: fixture(t, "borg_list.json")}
	p := newProber(f, fixedNow)
	p.Now = time.Now
	c, err := NewChecker([]Config{cfg(KindBorg)}, p)
	if err != nil {
		t.Fatal(err)
	}
	c.interval = time.Hour
	c.minRecheck = 150 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, "first run", func() bool { return f.callCount() == 1 && !c.Current().Checking })
	if c.Recheck() {
		t.Fatal("a recheck right after a check started at once")
	}
	time.Sleep(50 * time.Millisecond)
	if f.callCount() != 1 {
		t.Fatal("the deferred recheck ran before the minute was up")
	}
	waitFor(t, "the deferred recheck", func() bool { return f.callCount() == 2 })
}

func TestCheckerInterval(t *testing.T) {
	f := newFake()
	f.results["borg"] = system.Result{Stdout: fixture(t, "borg_list.json")}
	c, err := NewChecker([]Config{cfg(KindBorg)}, newProber(f, fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	c.interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, "three runs", func() bool { return f.callCount() >= 3 })
}

func TestCheckerStopMidCheckKeepsLastResult(t *testing.T) {
	f := newFake()
	f.results["borg"] = system.Result{Stdout: fixture(t, "borg_list.json")}
	c, err := NewChecker([]Config{cfg(KindBorg)}, newProber(f, fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	f.delay = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	waitFor(t, "check started", func() bool { return f.callCount() == 1 })
	if !c.Current().Checking {
		t.Error("not marked as checking")
	}
	cancel()
	<-done
	r := c.Current()
	if r.Backups[0].State != StateUnknown || r.Checking {
		t.Errorf("%+v", r)
	}
}

func TestCheckerTimeoutPerBackup(t *testing.T) {
	f := newFake()
	f.delay = time.Hour
	c, err := NewChecker([]Config{cfg(KindBorg), cfg(KindPBS)}, newProber(f, fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	c.timeout = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, "both timed out", func() bool {
		r := c.Current()
		return r.Backups[0].State == StateFailed && r.Backups[1].State == StateFailed
	})
}

// Current is a copy: changing it does not change the Checker.
func TestCurrentIsCopy(t *testing.T) {
	f := newFake()
	f.results["restic"] = system.Result{Stdout: fixture(t, "restic_snapshots.json")}
	c, err := NewChecker([]Config{cfg(KindRestic)}, newProber(f, fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	c.checkAll(context.Background())
	r := c.Current()
	r.Backups[0].LastSnapshot.Paths[0] = "/changed"
	*r.Backups[0].LastSnapshot.SizeBytes = 1
	again := c.Current().Backups[0].LastSnapshot
	if again.Paths[0] != "/mnt/media" || *again.SizeBytes == 1 {
		t.Error("Current shares memory with the Checker")
	}
}

func TestCheckerConcurrentUse(t *testing.T) {
	f := newFake()
	f.results["restic"] = system.Result{Stdout: fixture(t, "restic_snapshots.json")}
	c, err := NewChecker([]Config{cfg(KindRestic)}, newProber(f, fixedNow))
	if err != nil {
		t.Fatal(err)
	}
	c.interval = time.Millisecond
	c.minRecheck = 0
	ctx, cancel := context.WithCancel(context.Background())
	go c.Run(ctx)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = c.Current().Covering("/mnt/media")
				c.Recheck()
			}
		}()
	}
	wg.Wait()
	cancel()
}

// The JSON field names the UI reads.
func TestReportJSON(t *testing.T) {
	n := int64(5)
	at := fixedNow
	b, err := json.Marshal(Report{Backups: []Status{{Name: "a", Kind: "restic", Repository: "/r", State: "ok", Summary: "s",
		LastSnapshot:  &Snapshot{ID: "abcd1234", Time: fixedNow, Host: "h", Paths: []string{"/x"}, SizeBytes: &n},
		SnapshotCount: 1, MaxAgeHours: 36, CoverageKnown: true, CheckedAt: &at}}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	s := m["backups"].([]any)[0].(map[string]any)
	var keys []string
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"checkedAt", "coverageKnown", "error", "kind", "lastSnapshot", "maxAgeHours", "name", "repository", "snapshotCount", "state", "summary"}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("keys %v", keys)
	}
	if !strings.Contains(string(b), `"time":"2026-01-09T12:00:00Z"`) || !strings.Contains(string(b), `"sizeBytes":5`) {
		t.Errorf("%s", b)
	}
}

// kopia's directories, update check, keyring, notifications and repository
// log are diskyard's choice whatever the env file says; the password comes
// from the env file.
func TestKopiaEnvironment(t *testing.T) {
	last := func(env []string, name string) (string, bool) {
		v, found := "", false
		for _, kv := range env {
			if n, val, _ := strings.Cut(kv, "="); n == name {
				v, found = val, true
			}
		}
		return v, found
	}
	r := &envRunner{fakeRunner: newFake()}
	r.results["kopia"] = system.Result{Stdout: "[\n]"}
	c := cfg(KindKopia)
	c.Name = "Offsite"
	c.EnvFile = writeEnv(t, "KOPIA_PASSWORD=hunter2\nKOPIA_CACHE_DIRECTORY=/root/.cache/kopia\nKOPIA_LOG_DIR=/root/.cache/kopia/logs\n"+
		"KOPIA_CHECK_FOR_UPDATES=true\nKOPIA_USE_KEYRING=true\nKOPIA_SEND_ERROR_NOTIFICATIONS=always\nKOPIA_DISABLE_REPOSITORY_LOG=false\n", 0o600)
	p := newProber(r.fakeRunner, fixedNow)
	p.Runner = r
	if s := p.Check(context.Background(), c); s.State != StateNever {
		t.Fatalf("%+v", s)
	}
	for name, want := range map[string]string{
		"KOPIA_PASSWORD":                       "hunter2",
		"KOPIA_CACHE_DIRECTORY":                "/var/lib/diskyard/kopia/cache/offsite",
		"KOPIA_LOG_DIR":                        "/var/lib/diskyard/kopia/logs",
		"KOPIA_CHECK_FOR_UPDATES":              "false",
		"KOPIA_USE_KEYRING":                    "false",
		"KOPIA_PERSIST_CREDENTIALS_ON_CONNECT": "false",
		"KOPIA_SEND_ERROR_NOTIFICATIONS":       "never",
		"KOPIA_DISABLE_REPOSITORY_LOG":         "true",
	} {
		if got, _ := last(r.env, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	// The config file is named on the command line, which kopia prefers to
	// KOPIA_CONFIG_PATH; diskyard does not set the variable.
	if _, found := last(r.env, "KOPIA_CONFIG_PATH"); found {
		t.Error("KOPIA_CONFIG_PATH set")
	}
}

func TestKopiaNeedsItsDir(t *testing.T) {
	f := newFake()
	p := newProber(f, fixedNow)
	p.KopiaDir = ""
	s := p.Check(context.Background(), cfg(KindKopia))
	if s.State != StateFailed || f.callCount() != 0 {
		t.Errorf("%+v", s)
	}
}

// A config file that is missing or not a regular file fails before kopia
// runs, with what to do.
func TestKopiaConfigFile(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo.kopia.config")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.kopia.config")
	for _, tt := range []struct{ repo, want string }{
		{missing, "the Kopia config file " + missing + " does not exist; connect the repository once with kopia repository connect, adding --config-file " + missing},
		{dir, "the Kopia config file " + dir + " is not a regular file"},
		{fifo, "the Kopia config file " + fifo + " is not a regular file"},
		{"/root/no-such-diskyard-test.kopia.config", "the diskyard service cannot see files under /root, /home or /run/user, so keep it in /etc/diskyard"},
	} {
		f := newFake()
		c := cfg(KindKopia)
		c.Repository = tt.repo
		s := newProber(f, fixedNow).Check(context.Background(), c)
		if s.State != StateFailed || !strings.Contains(s.Error, tt.want) || f.callCount() != 0 {
			t.Errorf("%s: %+v", tt.repo, s)
		}
	}
	// HostPath decides where the file is looked for; kopia gets the path as
	// configured.
	f := newFake()
	f.results["kopia"] = system.Result{Stdout: "[\n]"}
	p := newProber(f, fixedNow)
	p.HostPath = func(string) string { return kopiaConfig }
	c := cfg(KindKopia)
	c.Repository = "/etc/diskyard/nas.kopia.config"
	if s := p.Check(context.Background(), c); s.State != StateNever || f.calls[0].Args[1] != "/etc/diskyard/nas.kopia.config" {
		t.Errorf("%+v %v", s, f.calls)
	}
}

// host counts only that host's snapshots, so a stale machine is not hidden
// by a fresh one sharing the repository.
func TestKopiaHostFilter(t *testing.T) {
	size := func(n int64) *int64 { return &n }
	out := fixture(t, "kopia_snapshots.json")
	for _, host := range []string{"nas.example.com", "NAS.Example.com"} {
		snap, n, err := parseKopia(out, host, 36*time.Hour)
		if snap != nil {
			snap.full = ""
		}
		want := &Snapshot{ID: "2d6d8a9d", Time: time.Date(2026, 1, 9, 2, 30, 0, 0, time.UTC), Host: "nas.example.com",
			Paths: []string{"/mnt/media", "/srv/documents"}, SizeBytes: size(5368709120)}
		if err != nil || n != 4 || !reflect.DeepEqual(snap, want) {
			t.Errorf("%s: %+v %d %v", host, snap, n, err)
		}
	}
	snap, n, err := parseKopia(out, "other.example.com", 36*time.Hour)
	if err != nil || n != 0 || snap != nil {
		t.Errorf("no match: %+v %d %v", snap, n, err)
	}
	// The window for paths is max_age_hours: with a year, the retired
	// directory counts again.
	snap, _, _ = parseKopia(out, "nas.example.com", 8760*time.Hour)
	if !reflect.DeepEqual(snap.Paths, []string{"/mnt/media", "/srv/documents", "/srv/old"}) {
		t.Errorf("paths %v", snap.Paths)
	}
	f := newFake()
	f.results["kopia"] = system.Result{Stdout: out}
	c := cfg(KindKopia)
	c.Host = "laptop.example.com"
	s := newProber(f, fixedNow.Add(72*time.Hour)).Check(context.Background(), c)
	if s.State != StateStale || s.SnapshotCount != 1 || !s.CoverageKnown || s.LastSnapshot.Host != "laptop.example.com" {
		t.Errorf("check: %+v", s)
	}
	if got := (Report{Backups: []Status{s}}).Covering("/mnt/media"); got != nil {
		t.Errorf("another host's paths cover: %v", got)
	}
}

// Kopia's listing is read tolerantly: unknown fields are ignored, missing
// sizes and sources are allowed, and an incomplete snapshot is never the
// newest or counted, however it is marked.
func TestKopiaParsing(t *testing.T) {
	cases := []struct {
		name, in string
		count    int
		id       string
		size     *int64
		paths    []string
	}{
		{"minimal", `[{"startTime":"2026-01-09T01:00:00Z"}]`, 1, "", nil, []string{}},
		{"end time only", `[{"id":"abc","endTime":"2026-01-09T01:00:00Z","source":{"path":"/a"}}]`, 1, "abc", nil, []string{"/a"}},
		{"unknown fields", `[{"id":"0123456789","startTime":"2026-01-09T01:00:00Z","future":{"x":[1,2]},"stats":{"totalSize":7,"new":1},"source":{"host":"h","path":"/a","extra":true}}]`,
			1, "01234567", func() *int64 { n := int64(7); return &n }(), []string{"/a"}},
		{"negative size", `[{"startTime":"2026-01-09T01:00:00Z","stats":{"totalSize":-1},"rootEntry":{"summ":{"size":-2}}}]`, 1, "", nil, []string{}},
		{"incomplete reasons", `[{"startTime":"2026-01-09T01:00:00Z","id":"good"},
 {"startTime":"2026-01-09T05:00:00Z","id":"cut","incomplete":"checkpoint"},
 {"startTime":"2026-01-09T06:00:00Z","id":"true","incomplete":true},
 {"startTime":"2026-01-09T07:00:00Z","id":"odd","incomplete":{"why":"?"}},
 {"id":"notime","incomplete":"canceled"},
 {"startTime":"2026-01-09T08:00:00Z","id":"empty","incomplete":""},
 {"startTime":"2026-01-09T09:00:00Z","id":"false","incomplete":false},
 {"startTime":"2026-01-09T10:00:00Z","id":"null","incomplete":null}]`, 4, "null", nil, []string{}},
	}
	for _, tc := range cases {
		snap, n, err := parseKopia(tc.in, "", 36*time.Hour)
		if err != nil || snap == nil || n != tc.count || snap.ID != tc.id || !reflect.DeepEqual(snap.SizeBytes, tc.size) || !reflect.DeepEqual(snap.Paths, tc.paths) {
			t.Errorf("%s: %+v %d %v", tc.name, snap, n, err)
		}
	}
	// Only incomplete snapshots: the repository holds no good backup.
	snap, n, err := parseKopia(`[{"startTime":"2026-01-09T05:00:00Z","incomplete":"checkpoint"}]`, "", time.Hour)
	if err != nil || snap != nil || n != 0 {
		t.Errorf("incomplete only: %+v %d %v", snap, n, err)
	}
	// A complete snapshot without a readable time, from any host, fails.
	for _, in := range []string{`[{"startTime":"yesterday"}]`, `[{"source":{"host":"other"}}]`, `[{"startTime":1767837600}]`} {
		if _, _, err := parseKopia(in, "nas", time.Hour); err == nil {
			t.Errorf("accepted %s", in)
		}
	}
}

// What kopia echoes of the env file never reaches the report.
func TestKopiaSecretRedacted(t *testing.T) {
	f := newFake()
	f.results["kopia"] = system.Result{Code: 1, Stderr: "open repository: unable to open repository: password hunter2-kopia rejected\n"}
	c := cfg(KindKopia)
	c.EnvFile = writeEnv(t, "KOPIA_PASSWORD=hunter2-kopia\n", 0o600)
	s := newProber(f, fixedNow).Check(context.Background(), c)
	b, _ := json.Marshal(Report{Backups: []Status{s}})
	if strings.Contains(string(b), "hunter2") || !strings.Contains(s.Error, "password [redacted] rejected") {
		t.Errorf("report %s", b)
	}
	f = newFake()
	f.results["kopia"] = system.Result{Stdout: `[{"id":"0123abcd","startTime":"2026-01-09T01:00:00Z","source":{"host":"hunter2-kopia","path":"/srv/hunter2-kopia"}}]`}
	s = newProber(f, fixedNow).Check(context.Background(), c)
	b, _ = json.Marshal(Report{Backups: []Status{s}})
	if strings.Contains(string(b), "hunter2") {
		t.Errorf("report %s", b)
	}
}

// A secret echoed as a snapshot id is redacted whole, before the id is cut
// to 8 characters, so not even its first characters reach the report.
func TestSecretIDRedactedBeforeTruncation(t *testing.T) {
	const secret = "deadbeefcafe0123456789"
	outputs := map[string]string{
		KindRestic: `[{"time":"2026-01-09T01:00:00Z","hostname":"h","paths":["/srv"],"id":"` + secret + `","short_id":"zz"}]`,
		KindBorg:   `{"archives":[{"id":"` + secret + `","time":"2026-01-09T01:00:00"}]}`,
		KindKopia:  `[{"id":"` + secret + `","startTime":"2026-01-09T01:00:00Z","source":{"host":"h","path":"/srv"}}]`,
		KindPBS:    `[{"backup-type":"host","backup-id":"` + secret + `","backup-time":1767920400}]`,
	}
	for kind, out := range outputs {
		t.Run(kind, func(t *testing.T) {
			f := newFake()
			f.results[toolFor[kind]] = system.Result{Stdout: out}
			c := cfg(kind)
			c.EnvFile = writeEnv(t, "SECRET_VALUE="+secret+"\n", 0o600)
			s := newProber(f, fixedNow).Check(context.Background(), c)
			if s.LastSnapshot == nil {
				t.Fatalf("%+v", s)
			}
			b, _ := json.Marshal(s)
			if strings.Contains(string(b), secret[:6]) {
				t.Errorf("part of the secret in the report: %s", b)
			}
			if !strings.Contains(s.LastSnapshot.ID, "[redacted]") {
				t.Errorf("id %q", s.LastSnapshot.ID)
			}
		})
	}
}
