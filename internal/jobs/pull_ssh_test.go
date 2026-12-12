package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

func openPullTestStore(t *testing.T, shareRoots []string) *store.Store {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if len(shareRoots) > 0 {
		cfg := domain.DefaultConfig()
		cfg.ShareRoots = shareRoots
		if err := st.SaveConfig(context.Background(), cfg); err != nil {
			t.Fatalf("save config: %v", err)
		}
	}
	return st
}

func mustSpecJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPullSSHDriverValidate(t *testing.T) {
	root := t.TempDir()
	st := openPullTestStore(t, []string{root})
	drv := NewPullSSHDriver(st)
	if drv.Kind() != "backup.pull.ssh" {
		t.Fatalf("unexpected kind %q", drv.Kind())
	}

	validCases := []PullSSHSpec{
		{SSHHost: "backup@nas.example.com", RemotePath: "/srv/data", DestPath: filepath.Join(root, "nas")},
		{SSHHost: "192.168.1.25", RemotePath: "/mnt/pool/", DestPath: filepath.Join(root, "pool"), Port: 2222, Delete: true, BandwidthKbps: 5000, Excludes: []string{"*.tmp", ".cache/"}},
		{SSHHost: "ops@[2001:db8::10]", RemotePath: "/var/backups", DestPath: filepath.Join(root, "v6")},
		{SSHHost: "2001:db8::10", RemotePath: "/", DestPath: filepath.Join(root, "rootcopy")},
	}
	for i, tc := range validCases {
		if err := drv.Validate(mustSpecJSON(t, tc)); err != nil {
			t.Fatalf("valid case %d (%+v) rejected: %v", i, tc, err)
		}
	}

	badHosts := []string{
		"",
		"-oProxyCommand=id",
		"user@-oProxyCommand=id",
		"-user@example.com",
		"user@example.com -oProxyCommand=id",
		"example.com;id",
		"example.com$(id)",
		"*.example.com",
		"fe80::1%eth0",
		"a@b@c.com",
		"user@",
		"@example.com",
		"example.com\nfoo",
		"[127.0.0.1]",
	}
	for _, h := range badHosts {
		err := drv.Validate(mustSpecJSON(t, PullSSHSpec{
			SSHHost:    h,
			RemotePath: "/srv/data",
			DestPath:   filepath.Join(root, "out"),
		}))
		if err == nil {
			t.Fatalf("expected invalid sshHost %q to be rejected", h)
		}
	}

	badRemotePaths := []string{
		"",
		"//",
		"relative/path",
		"/srv/../etc",
		"/srv/./data",
		"/srv//data",
		"/srv/data;rm -rf /",
		"/srv/data && id",
		"/srv/data|cat",
		"/srv/data`id`",
		"/srv/data$(id)",
		"/srv/data'test",
		`/srv/data"test`,
		"/srv/data\nid",
		"/srv/data with spaces",
		"/srv/data*",
	}
	for _, rp := range badRemotePaths {
		err := drv.Validate(mustSpecJSON(t, PullSSHSpec{
			SSHHost:    "backup@nas.local",
			RemotePath: rp,
			DestPath:   filepath.Join(root, "out"),
		}))
		if err == nil {
			t.Fatalf("expected invalid remotePath %q to be rejected", rp)
		}
	}

	badDests := []string{
		"",
		"relative/dest",
		root, // share root itself is not allowed as pull target
		"/etc/shadow",
		filepath.Join(root, "../outside"),
		filepath.Join(root, "sub\nline"),
	}
	for _, dp := range badDests {
		err := drv.Validate(mustSpecJSON(t, PullSSHSpec{
			SSHHost:    "backup@nas.local",
			RemotePath: "/srv/data",
			DestPath:   dp,
		}))
		if err == nil {
			t.Fatalf("expected invalid destPath %q to be rejected", dp)
		}
	}

	// Ports, bandwidth, excludes
	if err := drv.Validate(mustSpecJSON(t, PullSSHSpec{SSHHost: "h", RemotePath: "/a", DestPath: filepath.Join(root, "d"), Port: -1})); err == nil {
		t.Fatal("negative port accepted")
	}
	if err := drv.Validate(mustSpecJSON(t, PullSSHSpec{SSHHost: "h", RemotePath: "/a", DestPath: filepath.Join(root, "d"), Port: 65536})); err == nil {
		t.Fatal("port > 65535 accepted")
	}
	if err := drv.Validate(mustSpecJSON(t, PullSSHSpec{SSHHost: "h", RemotePath: "/a", DestPath: filepath.Join(root, "d"), BandwidthKbps: -5})); err == nil {
		t.Fatal("negative bandwidth accepted")
	}
	for _, badEx := range []string{"", " ", "-e", "--rsh=sh", "foo\nbar", "foo\rbar", "foo\x00bar"} {
		if err := drv.Validate(mustSpecJSON(t, PullSSHSpec{SSHHost: "h", RemotePath: "/a", DestPath: filepath.Join(root, "d"), Excludes: []string{badEx}})); err == nil {
			t.Fatalf("bad exclude %q accepted", badEx)
		}
	}
}

func TestPullSSHDriverRunCommandAndKeyCleanup(t *testing.T) {
	root := t.TempDir()
	st := openPullTestStore(t, []string{root})
	ctx := context.Background()

	const fakePEM = "-----BEGIN OPENSSH PRIVATE KEY-----\nSECRET_KEY_MATERIAL_DO_NOT_LOG\n-----END OPENSSH PRIVATE KEY-----"
	if err := st.PutSecret(ctx, "job:job123", []byte(fakePEM)); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(root, "pulled")
	var gotBinary string
	var gotArgs []string
	var seenKeyPath string
	var seenKeyMode os.FileMode
	var seenKeyContent string

	d := &pullSSHDriver{
		store:    st,
		mkdirAll: os.MkdirAll,
		runCmd: func(_ context.Context, binary string, args []string) ([]byte, []byte, error) {
			gotBinary = binary
			gotArgs = append([]string(nil), args...)
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-e" {
					fields := strings.Fields(args[i+1])
					for j := 0; j < len(fields)-1; j++ {
						if fields[j] == "-i" {
							seenKeyPath = fields[j+1]
							if info, err := os.Stat(seenKeyPath); err == nil {
								seenKeyMode = info.Mode().Perm()
							}
							if b, err := os.ReadFile(seenKeyPath); err == nil {
								seenKeyContent = string(b)
							}
						}
					}
				}
			}
			return []byte("Number of regular files transferred: 12\nTotal transferred file size: 1,024 bytes\n"), nil, nil
		},
	}

	spec := mustSpecJSON(t, PullSSHSpec{
		SSHHost:       "backup@2001:db8::5",
		RemotePath:    "/srv/photos",
		DestPath:      dest,
		Port:          2202,
		Delete:        true,
		BandwidthKbps: 2500,
		Excludes:      []string{"*.tmp", ".DS_Store"},
	})

	var logBuf bytes.Buffer
	summary, err := d.Run(ctx, "job123", spec, &logBuf)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !strings.Contains(summary, "files=12") || !strings.Contains(summary, "1,024 bytes") {
		t.Fatalf("unexpected summary: %q", summary)
	}
	if gotBinary != "rsync" {
		t.Fatalf("expected rsync binary, got %q", gotBinary)
	}

	for _, want := range []string{"-aH", "--numeric-ids", "--stats", "--delete", "--bwlimit=2500", "--exclude=*.tmp", "--exclude=.DS_Store", "--", "backup@[2001:db8::5]:/srv/photos"} {
		if !slices.Contains(gotArgs, want) {
			t.Fatalf("missing rsync arg %q in %v", want, gotArgs)
		}
	}

	// Verify -e transport flags
	eIdx := slices.Index(gotArgs, "-e")
	if eIdx < 0 || eIdx+1 >= len(gotArgs) {
		t.Fatalf("missing -e arg in %v", gotArgs)
	}
	sshTransport := gotArgs[eIdx+1]
	for _, want := range []string{"ssh ", "-o BatchMode=yes", "-o ConnectTimeout=15", "-p 2202", "-o IdentitiesOnly=yes"} {
		if !strings.Contains(sshTransport, want) {
			t.Fatalf("ssh transport %q missing %q", sshTransport, want)
		}
	}

	if seenKeyPath == "" {
		t.Fatal("expected -i <keyFile> in ssh transport")
	}
	if seenKeyMode != 0o600 {
		t.Fatalf("transient key mode = %o, want 0600", seenKeyMode)
	}
	if !strings.Contains(seenKeyContent, "SECRET_KEY_MATERIAL_DO_NOT_LOG") || !strings.HasSuffix(seenKeyContent, "\n") {
		t.Fatalf("transient key content invalid: %q", seenKeyContent)
	}
	if _, err := os.Stat(seenKeyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transient key file %s was not removed after Run: %v", seenKeyPath, err)
	}

	logText := logBuf.String()
	if strings.Contains(logText, "SECRET_KEY_MATERIAL_DO_NOT_LOG") || strings.Contains(logText, seenKeyPath) {
		t.Fatalf("secret or key path leaked into job log: %s", logText)
	}

	// Also verify key cleanup happens on command failure.
	var failKeyPath string
	d.runCmd = func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		if idx := slices.Index(args, "-e"); idx >= 0 {
			fields := strings.Fields(args[idx+1])
			if i := slices.Index(fields, "-i"); i >= 0 && i+1 < len(fields) {
				failKeyPath = fields[i+1]
			}
		}
		return nil, []byte("Permission denied (publickey) using " + failKeyPath), errors.New("exit status 255")
	}
	logBuf.Reset()
	_, err = d.Run(ctx, "job123", spec, &logBuf)
	if err == nil {
		t.Fatal("expected Run error on rsync failure")
	}
	if strings.Contains(err.Error(), failKeyPath) || strings.Contains(logBuf.String(), failKeyPath) {
		t.Fatalf("key path leaked on error: err=%v log=%s", err, logBuf.String())
	}
	if _, statErr := os.Stat(failKeyPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("transient key file %s was not cleaned up on failure: %v", failKeyPath, statErr)
	}
}

func TestPullSSHDriverBlocksSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	escapeLink := filepath.Join(root, "escape")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}
	st := openPullTestStore(t, []string{root})
	d := &pullSSHDriver{
		store:    st,
		mkdirAll: os.MkdirAll,
		runCmd: func(context.Context, string, []string) ([]byte, []byte, error) {
			t.Fatal("rsync should not run when destination escapes share roots")
			return nil, nil, nil
		},
	}
	spec := mustSpecJSON(t, PullSSHSpec{
		SSHHost:    "backup@nas.local",
		RemotePath: "/srv/data",
		DestPath:   filepath.Join(escapeLink, "sub"),
	})
	if _, err := d.Run(context.Background(), "job1", spec, &bytes.Buffer{}); err == nil {
		t.Fatal("expected symlink escape destPath to be rejected")
	}
}

func TestTestSSHConnection(t *testing.T) {
	// Invalid inputs fail fast before running ssh.
	if _, err := TestSSHConnection(context.Background(), "-oProxyCommand=id", 22, "/srv/data", ""); err == nil {
		t.Fatal("option injection accepted")
	}
	if _, err := TestSSHConnection(context.Background(), "backup@nas.local", 70000, "/srv/data", ""); err == nil {
		t.Fatal("invalid port accepted")
	}
	if _, err := TestSSHConnection(context.Background(), "backup@nas.local", 22, "/srv/data;id", ""); err == nil {
		t.Fatal("shell metachar remotePath accepted")
	}

	var gotBinary string
	var gotArgs []string
	var seenKeyPath string
	var seenKeyMode os.FileMode

	runnerOK := func(_ context.Context, binary string, args []string) ([]byte, []byte, error) {
		gotBinary = binary
		gotArgs = append([]string(nil), args...)
		if idx := slices.Index(args, "-i"); idx >= 0 && idx+1 < len(args) {
			seenKeyPath = args[idx+1]
			if info, err := os.Stat(seenKeyPath); err == nil {
				seenKeyMode = info.Mode().Perm()
			}
		}
		return []byte("OK\n"), nil, nil
	}

	res, err := testSSHConnectionWithRunner(context.Background(), runnerOK, "backup@[2001:db8::9]", 0, "/srv/backups", "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.OK || !res.RemoteReadable || res.LatencyMs < 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if gotBinary != "ssh" {
		t.Fatalf("expected ssh binary, got %q", gotBinary)
	}
	wantPrefix := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-p", "22"}
	if len(gotArgs) < len(wantPrefix) || !slices.Equal(gotArgs[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("unexpected ssh args prefix: %v", gotArgs)
	}
	if !slices.Contains(gotArgs, "--") || !slices.Contains(gotArgs, "backup@2001:db8::9") {
		t.Fatalf("missing '--' or normalized host in args: %v", gotArgs)
	}
	lastArg := gotArgs[len(gotArgs)-1]
	if lastArg != "test -d '/srv/backups' && test -r '/srv/backups' && echo OK" {
		t.Fatalf("unexpected remote test command: %q", lastArg)
	}
	if seenKeyMode != 0o600 {
		t.Fatalf("expected 0600 temp key, got %o", seenKeyMode)
	}
	if _, statErr := os.Stat(seenKeyPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("temp key not removed: %v", statErr)
	}

	// Remote failure (e.g. missing dir or auth denied) returns OK=false, RemoteReadable=false, nil err.
	runnerFail := func(_ context.Context, _ string, _ []string) ([]byte, []byte, error) {
		return nil, []byte("Permission denied (publickey)."), errors.New("exit status 255")
	}
	resFail, err := testSSHConnectionWithRunner(context.Background(), runnerFail, "backup@nas.local", 2222, "/srv/missing", "")
	if err != nil {
		t.Fatalf("expected nil error on remote failure, got %v", err)
	}
	if resFail.OK || resFail.RemoteReadable || !strings.Contains(resFail.Detail, "Permission denied") {
		t.Fatalf("unexpected fail result: %+v", resFail)
	}

	if q := shellSingleQuote("/tmp/a'b"); q != `'/tmp/a'\''b'` {
		t.Fatalf("unexpected single-quote escaping: %q", q)
	}
}

func TestPullSSHValidateRejectsForeignSecretName(t *testing.T) {
	root := t.TempDir()
	drv := NewPullSSHDriver(openPullTestStore(t, []string{root}))
	base := PullSSHSpec{SSHHost: "backup@nas.local", RemotePath: "/srv/data", DestPath: filepath.Join(root, "d")}
	for _, name := range []string{"job:abc:secret", "ssh:nas"} {
		s := base
		s.SecretName = name
		if err := drv.Validate(mustSpecJSON(t, s)); err != nil {
			t.Fatalf("secretName %q rejected: %v", name, err)
		}
	}
	for _, name := range []string{"admin_password_hash", "oidc_client_secret", "webpush:vapid_private_key", "alert_route:x", "remote_mount:x"} {
		s := base
		s.SecretName = name
		if err := drv.Validate(mustSpecJSON(t, s)); err == nil {
			t.Fatalf("secretName %q accepted; non-job secrets must not be materialised as SSH keys", name)
		}
	}
}

type fakeExitErr int

func (e fakeExitErr) Error() string { return "exit status " + strconv.Itoa(int(e)) }
func (e fakeExitErr) ExitCode() int { return int(e) }

func TestPullSSHRunHardeningFlagsAndExitCodes(t *testing.T) {
	root := t.TempDir()
	st := openPullTestStore(t, []string{root})
	var gotArgs []string
	var runErr error
	d := &pullSSHDriver{
		store:    st,
		mkdirAll: os.MkdirAll,
		runCmd: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			gotArgs = append([]string(nil), args...)
			return nil, []byte("file has vanished: \"/srv/data/x\""), runErr
		},
	}
	spec := mustSpecJSON(t, PullSSHSpec{SSHHost: "backup@nas.local", RemotePath: "/srv/data", DestPath: filepath.Join(root, "d")})

	runErr = fakeExitErr(rsyncExitVanished)
	var logBuf bytes.Buffer
	if _, err := d.Run(context.Background(), "j1", spec, &logBuf); err != nil {
		t.Fatalf("exit 24 (vanished files) must not fail the backup: %v", err)
	}
	if !strings.Contains(logBuf.String(), "vanished") {
		t.Fatalf("expected vanished warning in log: %s", logBuf.String())
	}
	dashDash := slices.Index(gotArgs, "--")
	for _, want := range []string{"--no-devices", "--no-specials", "--chmod=ug-s"} {
		i := slices.Index(gotArgs, want)
		if i < 0 || i > dashDash {
			t.Fatalf("missing hardening flag %q before '--' in %v", want, gotArgs)
		}
	}
	if e := gotArgs[slices.Index(gotArgs, "-e")+1]; !strings.Contains(e, "-o ServerAliveInterval=30") {
		t.Fatalf("ssh transport lacks keepalive: %q", e)
	}

	runErr = fakeExitErr(23)
	if _, err := d.Run(context.Background(), "j1", spec, &bytes.Buffer{}); err == nil {
		t.Fatal("exit 23 (partial transfer) must fail the backup")
	}
}

func TestWriteTransientSSHKeyNormalizesCRLF(t *testing.T) {
	p, cleanup, err := writeTransientSSHKey("-----BEGIN OPENSSH PRIVATE KEY-----\r\nabc\r\n-----END OPENSSH PRIVATE KEY-----\r\n")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "\r") || !strings.HasSuffix(string(b), "-----END OPENSSH PRIVATE KEY-----\n") {
		t.Fatalf("key not normalised to LF: %q", b)
	}
}
