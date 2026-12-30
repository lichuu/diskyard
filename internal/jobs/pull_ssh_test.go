package jobs

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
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
	drv := NewPullSSHDriver(st, nil)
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
	drv := NewPullSSHDriver(openPullTestStore(t, []string{root}), nil)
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

// A throwaway ed25519 public key and the fingerprint `ssh-keygen -lf` prints for it.
const (
	vecEd25519Key = "AAAAC3NzaC1lZDI1NTE5AAAAIBveot9mkiAmDG6zUF0jNMGgkd0IjObGoljjjn/eFh3w"
	vecEd25519FP  = "SHA256:Bdhw47Xl3wzUBP3yaysJQ7aaFUituz+eBjuNs1k6YhI"
)

// testHostKey builds a well-formed SSH public key blob of keyType.
func testHostKey(t *testing.T, keyType string) (b64, fingerprint string) {
	t.Helper()
	body := make([]byte, 32)
	if _, err := rand.Read(body); err != nil {
		t.Fatal(err)
	}
	var blob []byte
	blob = binary.BigEndian.AppendUint32(blob, uint32(len(keyType)))
	blob = append(blob, keyType...)
	blob = binary.BigEndian.AppendUint32(blob, uint32(len(body)))
	blob = append(blob, body...)
	sum := sha256.Sum256(blob)
	return base64.StdEncoding.EncodeToString(blob), "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

func hashedKnownHost(t *testing.T, pattern string) string {
	t.Helper()
	salt := make([]byte, 20)
	if _, err := rand.Read(salt); err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(pattern))
	return "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestScanSSHHostKey(t *testing.T) {
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	t.Setenv(KnownHostsEnv, knownHosts)
	rsaKey, rsaFP := testHostKey(t, "ssh-rsa")
	ecKey, _ := testHostKey(t, "ecdsa-sha2-nistp256")
	// The RSA key is already pinned; the others are new.
	if err := os.WriteFile(knownHosts, []byte("[nas.local]:2222 ssh-rsa "+rsaKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []struct {
		host string
		port int
	}{{"-oProxyCommand=id", 22}, {"nas.local;id", 22}, {"nas.local", 70000}, {"", 22}} {
		called := false
		runner := func(context.Context, string, []string) ([]byte, []byte, error) {
			called = true
			return nil, nil, nil
		}
		_, err := scanSSHHostKeyWithRunner(context.Background(), runner, bad.host, bad.port)
		if !errors.Is(err, ErrInvalidSSHHostKeyRequest) || called {
			t.Fatalf("scan %q:%d: err=%v called=%v, want validation error before running", bad.host, bad.port, err, called)
		}
	}

	var gotBinary string
	var gotArgs []string
	keyscanOut := strings.Join([]string{
		"# nas.local:2222 SSH-2.0-OpenSSH_9.6",
		"[nas.local]:2222 ssh-rsa " + rsaKey,
		"[nas.local]:2222 ssh-ed25519 " + vecEd25519Key,
		"[nas.local]:2222 ssh-ed25519 " + vecEd25519Key, // duplicate
		"[nas.local]:2222 ecdsa-sha2-nistp256 " + ecKey,
		"[nas.local]:2222 ssh-dss AAAAB3NzaC1kc3M=", // refused type
		"garbage line",
		"",
	}, "\n")
	runner := func(_ context.Context, binary string, args []string) ([]byte, []byte, error) {
		gotBinary, gotArgs = binary, append([]string(nil), args...)
		return []byte(keyscanOut), nil, nil
	}
	keys, err := scanSSHHostKeyWithRunner(context.Background(), runner, "backup@NAS.local", 2222)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if gotBinary != "ssh-keyscan" || !slices.Equal(gotArgs, []string{"-T", "10", "-p", "2222", "--", "nas.local"}) {
		t.Fatalf("ran %s %v", gotBinary, gotArgs)
	}
	if len(keys) != 3 {
		t.Fatalf("got %d keys, want 3: %+v", len(keys), keys)
	}
	if keys[0].KeyType != "ssh-ed25519" || keys[1].KeyType != "ecdsa-sha2-nistp256" || keys[2].KeyType != "ssh-rsa" {
		t.Fatalf("keys not ordered by preference: %+v", keys)
	}
	ed := keys[0]
	if ed.Host != "nas.local" || ed.Port != 2222 || ed.Fingerprint != vecEd25519FP || ed.PublicKey != vecEd25519Key ||
		ed.Line != "[nas.local]:2222 ssh-ed25519 "+vecEd25519Key || ed.Trusted {
		t.Fatalf("unexpected ed25519 entry: %+v", ed)
	}
	if !keys[2].Trusted || keys[2].Fingerprint != rsaFP {
		t.Fatalf("pinned RSA key not reported as trusted: %+v", keys[2])
	}

	// Port 22 IPv6 hosts are written bare, as ssh looks them up.
	keys, err = scanSSHHostKeyWithRunner(context.Background(), func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		gotArgs = args
		return []byte("2001:db8::5 ssh-ed25519 " + vecEd25519Key + "\n"), nil, nil
	}, "ops@[2001:db8::5]", 0)
	if err != nil || len(keys) != 1 || keys[0].Line != "2001:db8::5 ssh-ed25519 "+vecEd25519Key || gotArgs[len(gotArgs)-1] != "2001:db8::5" {
		t.Fatalf("ipv6 scan: %v %+v %v", err, keys, gotArgs)
	}

	_, err = scanSSHHostKeyWithRunner(context.Background(), func(context.Context, string, []string) ([]byte, []byte, error) {
		return nil, []byte("# nas.local:22 SSH-2.0\nnas.local: Connection refused\n"), errors.New("exit status 1")
	}, "nas.local", 22)
	if err == nil || !strings.Contains(err.Error(), "Connection refused") || errors.Is(err, ErrInvalidSSHHostKeyRequest) {
		t.Fatalf("unreachable host: %v", err)
	}
}

func TestTrustSSHHostKey(t *testing.T) {
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")
	oldEd, _ := testHostKey(t, "ssh-ed25519")
	rsaKey, _ := testHostKey(t, "ssh-rsa")
	otherKey, _ := testHostKey(t, "ssh-ed25519")
	initial := strings.Join([]string{
		"# managed by diskyard",
		"other.host ssh-ed25519 " + otherKey,
		"[nas.local]:2222 ssh-ed25519 " + oldEd,
		"[nas.local]:2222,other.host ssh-ed25519 " + oldEd,
		hashedKnownHost(t, "[nas.local]:2222") + " ssh-ed25519 " + oldEd,
		"[nas.local]:2222 ssh-rsa " + rsaKey,
		"@revoked [nas.local]:2222 ssh-ed25519 " + otherKey,
	}, "\n") + "\n"
	if err := os.WriteFile(knownHosts, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	// Mismatched fingerprints never touch the file.
	_, wrongFP := testHostKey(t, "ssh-ed25519")
	_, err := TrustSSHHostKey(knownHosts, "nas.local", 2222, "ssh-ed25519 "+vecEd25519Key, wrongFP)
	if !errors.Is(err, ErrHostKeyFingerprintMismatch) || !errors.Is(err, ErrInvalidSSHHostKeyRequest) {
		t.Fatalf("mismatch: %v", err)
	}
	if b, _ := os.ReadFile(knownHosts); string(b) != initial {
		t.Fatal("known_hosts changed on fingerprint mismatch")
	}

	injections := []string{
		"ssh-ed25519 " + vecEd25519Key + "\n* ssh-ed25519 " + vecEd25519Key,
		"ssh-ed25519 " + vecEd25519Key[:10] + "\r" + vecEd25519Key[10:],
		"@cert-authority * ssh-ed25519 " + vecEd25519Key,
		"* ssh-ed25519 " + vecEd25519Key,
		"nas.local,evil.host ssh-ed25519 " + vecEd25519Key,
		"[nas.local]:2222 ssh-ed25519 " + vecEd25519Key + " comment",
		"ssh-rsa " + vecEd25519Key, // blob is not an RSA key
		"ssh-dss " + vecEd25519Key,
		"ssh-ed25519 not*base64",
		"ssh-ed25519\t" + vecEd25519Key,
		"",
	}
	for _, line := range injections {
		if _, err := TrustSSHHostKey(knownHosts, "nas.local", 2222, line, vecEd25519FP); !errors.Is(err, ErrInvalidSSHHostKeyRequest) {
			t.Fatalf("key line %q accepted: %v", line, err)
		}
	}
	for _, p := range []string{"known_hosts", "/tmp/a b", "/tmp/x'y", "/tmp/../etc/passwd"} {
		if _, err := TrustSSHHostKey(p, "nas.local", 2222, "ssh-ed25519 "+vecEd25519Key, vecEd25519FP); !errors.Is(err, ErrInvalidSSHHostKeyRequest) {
			t.Fatalf("known_hosts path %q accepted: %v", p, err)
		}
	}
	if _, err := TrustSSHHostKey(knownHosts, "-oProxyCommand=id", 22, "ssh-ed25519 "+vecEd25519Key, vecEd25519FP); !errors.Is(err, ErrInvalidSSHHostKeyRequest) {
		t.Fatalf("injection host accepted: %v", err)
	}
	if b, _ := os.ReadFile(knownHosts); string(b) != initial {
		t.Fatal("known_hosts changed by a rejected request")
	}

	// The fingerprint may be given without its SHA256: prefix, and the line
	// may carry the scanned host field.
	entry, err := TrustSSHHostKey(knownHosts, "backup@NAS.local", 2222, "[nas.local]:2222 ssh-ed25519 "+vecEd25519Key, strings.TrimPrefix(vecEd25519FP, "SHA256:"))
	if err != nil {
		t.Fatalf("trust: %v", err)
	}
	if entry.Fingerprint != vecEd25519FP || entry.Line != "[nas.local]:2222 ssh-ed25519 "+vecEd25519Key || !entry.Trusted {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	b, err := os.ReadFile(knownHosts)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"# managed by diskyard",
		"other.host ssh-ed25519 " + otherKey,
		"other.host ssh-ed25519 " + oldEd,
		"[nas.local]:2222 ssh-rsa " + rsaKey,
		"@revoked [nas.local]:2222 ssh-ed25519 " + otherKey,
		"[nas.local]:2222 ssh-ed25519 " + vecEd25519Key,
	}, "\n") + "\n"
	if string(b) != want {
		t.Fatalf("known_hosts =\n%s\nwant\n%s", b, want)
	}
	st, err := os.Stat(knownHosts)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("known_hosts mode: %v %v", st.Mode(), err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("temporary files left behind: %v", ents)
	}

	// Re-trusting the same key is idempotent; a fresh file is created 0600.
	if _, err := TrustSSHHostKey(knownHosts, "nas.local", 2222, "ssh-ed25519 "+vecEd25519Key, vecEd25519FP); err != nil {
		t.Fatal(err)
	}
	if b2, _ := os.ReadFile(knownHosts); string(b2) != want {
		t.Fatalf("re-trust changed file:\n%s", b2)
	}
	fresh := filepath.Join(dir, "sub", "known_hosts")
	if _, err := TrustSSHHostKey(fresh, "10.0.0.5", 22, "ssh-ed25519 "+vecEd25519Key, vecEd25519FP); err != nil {
		t.Fatal(err)
	}
	if b3, _ := os.ReadFile(fresh); string(b3) != "10.0.0.5 ssh-ed25519 "+vecEd25519Key+"\n" {
		t.Fatalf("fresh known_hosts = %q", b3)
	}
}

func TestSSHCommandsPinHostKeys(t *testing.T) {
	root := t.TempDir()
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	t.Setenv(KnownHostsEnv, knownHosts)
	st := openPullTestStore(t, []string{root})

	var transport string
	d := &pullSSHDriver{store: st, mkdirAll: os.MkdirAll, runCmd: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		transport = args[slices.Index(args, "-e")+1]
		return nil, nil, nil
	}}
	spec := mustSpecJSON(t, PullSSHSpec{SSHHost: "nas.local", RemotePath: "/srv", DestPath: filepath.Join(root, "nas")})
	if _, err := d.Run(context.Background(), "j1", spec, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-o StrictHostKeyChecking=yes", "-o 'UserKnownHostsFile=" + knownHosts + " ~/.ssh/known_hosts'"} {
		if !strings.Contains(transport, want) {
			t.Fatalf("rsync transport %q missing %q", transport, want)
		}
	}

	var sshArgs []string
	_, err := testSSHConnectionWithRunner(context.Background(), func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		sshArgs = args
		return []byte("OK\n"), nil, nil
	}, "nas.local", 22, "/srv", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(sshArgs, "StrictHostKeyChecking=yes") || !slices.Contains(sshArgs, "UserKnownHostsFile="+knownHosts+" ~/.ssh/known_hosts") {
		t.Fatalf("ssh test args do not pin host keys: %v", sshArgs)
	}

	t.Setenv(KnownHostsEnv, "/tmp/bad path")
	if _, err := ResolveKnownHostsPath(); err == nil {
		t.Fatal("unsafe known_hosts override accepted")
	}
}

// A pull backup fills a folder on this machine. When the disk that holds it
// is not mounted, the folder is an empty directory on the root filesystem:
// the run must be refused, not copy the whole remote onto the root disk.
// And with delete on, an empty remote folder would remove every file pulled
// so far.
func TestPullSSHRefusesAMissingDestinationDiskOrAnEmptyRemote(t *testing.T) {
	root := t.TempDir()
	st := openPullTestStore(t, []string{root})
	dest := filepath.Join(root, "nas")
	host := driver.NewMock()
	var rsyncRuns int
	remoteListing := "drwxr-xr-x          4,096 2026/12/12 10:00:00 .\n-rw-r--r--             12 2026/12/12 10:00:00 a.txt\n"
	d := &pullSSHDriver{store: st, host: host, mkdirAll: os.MkdirAll, runCmd: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		if slices.Contains(args, "--list-only") {
			return []byte(remoteListing), nil, nil
		}
		rsyncRuns++
		return []byte("Number of regular files transferred: 1\n"), nil, nil
	}}
	spec := mustSpecJSON(t, PullSSHSpec{SSHHost: "nas.local", RemotePath: "/srv/data", DestPath: dest, Delete: true})
	ctx := context.Background()

	onDisk := domain.SourceState{Exists: true, IsDir: true, MountPoint: root, FSType: "ext4"}
	host.SetSourceState(dest, domain.SourceState{Exists: true, IsDir: true, Empty: true, MountPoint: root, FSType: "ext4"})
	if _, err := d.Run(ctx, "j1", spec, &bytes.Buffer{}); err != nil {
		t.Fatalf("first pull into an empty folder: %v", err)
	}
	host.SetSourceState(dest, onDisk)
	if _, err := d.Run(ctx, "j1", spec, &bytes.Buffer{}); err != nil {
		t.Fatalf("second pull: %v", err)
	}
	runs := rsyncRuns

	host.SetSourceState(dest, domain.SourceState{Exists: true, IsDir: true, Empty: true, MountPoint: "/", FSType: "ext4"})
	if _, err := d.Run(ctx, "j1", spec, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "is not mounted") {
		t.Fatalf("a pull into a folder whose disk is gone must be refused, got %v", err)
	}
	if rsyncRuns != runs {
		t.Fatal("rsync ran into a folder whose disk is gone")
	}

	host.SetSourceState(dest, onDisk)
	remoteListing = "drwxr-xr-x          4,096 2026/12/12 10:00:00 .\n"
	if _, err := d.Run(ctx, "j1", spec, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "remote folder") {
		t.Fatalf("a pull with delete from an empty remote folder must be refused, got %v", err)
	}
	if rsyncRuns != runs {
		t.Fatal("rsync --delete ran from an empty remote folder")
	}

	// A new disk mounted over there holds nothing but lost+found.
	remoteListing += "drwx------         16,384 2026/12/12 10:00:00 lost+found\ndrwx------             40 2026/12/12 10:00:00 .recycle\n"
	if _, err := d.Run(ctx, "j1", spec, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "holds nothing to pull") {
		t.Fatalf("a pull with delete from a new, empty disk must be refused, got %v", err)
	}
	if rsyncRuns != runs {
		t.Fatal("rsync --delete ran from a new, empty disk")
	}
	remoteListing += "-rw-r--r--             12 2026/12/12 10:00:00 lost+found.txt\n"
	if _, err := d.Run(ctx, "j1", spec, &bytes.Buffer{}); err != nil {
		t.Fatalf("a pull of one file: %v", err)
	}
}

// What the job excludes is not pulled, so a remote folder that holds nothing
// else counts as empty: the listing gets the same patterns.
func TestPullSSHListsTheRemoteFolderWithTheExcludes(t *testing.T) {
	root := t.TempDir()
	st := openPullTestStore(t, []string{root})
	dest := filepath.Join(root, "nas")
	host := driver.NewMock()
	host.SetSourceState(dest, domain.SourceState{Exists: true, IsDir: true, MountPoint: root, FSType: "ext4"})
	var listed []string
	d := &pullSSHDriver{store: st, host: host, mkdirAll: os.MkdirAll, runCmd: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		if slices.Contains(args, "--list-only") {
			listed = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return !strings.HasPrefix(a, "--exclude=") })
			return []byte("-rw-r--r--             12 2026/12/12 10:00:00 a.txt\n"), nil, nil
		}
		return nil, nil, nil
	}}
	excludes := []string{"*.tmp", "/cache", "/data/cache", "/data/", "/database/x"}
	for _, tc := range []struct {
		remote string
		want   []string
	}{
		{"/srv/data/", []string{"--exclude=*.tmp", "--exclude=/cache", "--exclude=/data/cache", "--exclude=/data/", "--exclude=/database/x"}},
		// Here the pull's patterns start at "data" itself.
		{"/srv/data", []string{"--exclude=*.tmp", "--exclude=/cache"}},
	} {
		spec := mustSpecJSON(t, PullSSHSpec{SSHHost: "nas.local", RemotePath: tc.remote, DestPath: dest, Delete: true, Excludes: excludes})
		if _, err := d.Run(t.Context(), "j1", spec, nil); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(listed, tc.want) {
			t.Errorf("%s: listed with %q, want %q", tc.remote, listed, tc.want)
		}
	}
}

// The agent is asked in JSON, which cannot carry a name that is not UTF-8.
func TestPullSSHRefusesADestinationThatIsNotUTF8(t *testing.T) {
	root := t.TempDir()
	st := openPullTestStore(t, []string{root})
	if err := os.Mkdir(filepath.Join(root, "caf\xe9"), 0o755); err != nil {
		t.Skip("this filesystem takes only UTF-8 names")
	}
	link := filepath.Join(root, "latin")
	if err := os.Symlink("caf\xe9", link); err != nil {
		t.Fatal(err)
	}
	d := &pullSSHDriver{store: st, host: driver.NewMock(), mkdirAll: os.MkdirAll, runCmd: func(context.Context, string, []string) ([]byte, []byte, error) {
		t.Error("rsync ran")
		return nil, nil, nil
	}}
	spec := mustSpecJSON(t, PullSSHSpec{SSHHost: "nas.local", RemotePath: "/srv/data", DestPath: link, Delete: true})
	if _, err := d.Run(t.Context(), "j1", spec, nil); err == nil || !strings.Contains(err.Error(), "not UTF-8") {
		t.Fatalf("got %v", err)
	}
}

// The default share roots may allow what the saved ones do not.
func TestPullSSHNeedsTheSavedShareRoots(t *testing.T) {
	st := openPullTestStore(t, []string{t.TempDir()})
	d := NewPullSSHDriver(st, driver.NewMock())
	spec := mustSpecJSON(t, PullSSHSpec{SSHHost: "nas.local", RemotePath: "/srv/data", DestPath: "/srv/pulled"})
	if err := d.Validate(spec); err == nil || !strings.Contains(err.Error(), "outside allowed share roots") {
		t.Fatalf("got %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.Validate(spec); err == nil || !strings.Contains(err.Error(), "cannot read the share roots") {
		t.Fatalf("with an unreadable database: %v", err)
	}
}

func TestPullRemembersNewDestinationMountAfterFirstSuccess(t *testing.T) {
	root := t.TempDir()
	st := openPullTestStore(t, []string{root})
	dest := filepath.Join(root, "nas")
	host := driver.NewMock()
	host.SetSourceState(dest, domain.SourceState{MountPoint: root, FSType: "ext4", MountIdentity: "disk-a"})
	var created, copied int
	d := &pullSSHDriver{store: st, host: host, mkdirAll: func(string, os.FileMode) error {
		created++
		return nil
	}, runCmd: func(context.Context, string, []string) ([]byte, []byte, error) {
		copied++
		return nil, nil, nil
	}}
	spec := mustSpecJSON(t, PullSSHSpec{SSHHost: "nas.local", RemotePath: "/srv/data", DestPath: dest})
	if _, err := d.Run(t.Context(), "pull", spec, nil); err != nil {
		t.Fatal(err)
	}
	for _, state := range []domain.SourceState{
		{MountPoint: "/"},
		{Exists: true, IsDir: true, MountPoint: root, FSType: "ext4", MountIdentity: "disk-b"},
	} {
		host.SetSourceState(dest, state)
		if _, err := d.Run(t.Context(), "pull", spec, nil); err == nil {
			t.Errorf("second pull accepted %+v", state)
		}
	}
	if created != 1 || copied != 1 {
		t.Errorf("mkdir calls = %d, copies = %d, want one of each", created, copied)
	}
}

func TestPullRefusesMissingLegacyDestination(t *testing.T) {
	root := t.TempDir()
	st := openPullTestStore(t, []string{root})
	ctx := t.Context()
	if err := st.UpsertJob(ctx, domain.Job{ID: "j", Kind: PullSSHKind, Name: "Pull"}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertJobRun(ctx, domain.JobRun{ID: "previous", JobID: "j", Kind: PullSSHKind, Status: "ok", StartedAt: "2026-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	opt := guardOptions{role: "destination", mayNotExist: true}
	if _, err := judgeSources(ctx, st, "j", []domain.SourceState{{Path: filepath.Join(root, "lost")}}, opt, nil); err == nil {
		t.Fatal("missing destination treated as new after previous successful pull")
	}
}

func TestSourceGuardRejectsNullHistory(t *testing.T) {
	st := openPullTestStore(t, nil)
	if err := st.SetMetaFlag(t.Context(), sourceGuardKeyPrefix+"j", "null"); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSourceRecords(t.Context(), st, "j"); err == nil {
		t.Fatal("null history leaves a nil map that cannot record the next successful run")
	}
}

func TestStoppedPullLeavesNoWriter(t *testing.T) {
	dir := t.TempDir()
	saved := pullToolDirs
	pullToolDirs = []string{dir}
	t.Cleanup(func() { pullToolDirs = saved })
	script := `#!/bin/sh
trap 'exit 130' INT
(sleep 0.5; touch "$0.wrote") </dev/null >/dev/null 2>&1 &
touch "$0.ready"
for i in 1 2 3 4 5 6 7 8 9 10; do sleep 0.05; done
`
	bin := filepath.Join(dir, "rsync")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, _, err := execPullTool(ctx, "rsync", nil); err == nil {
		t.Fatal("stopped pull succeeded")
	}
	if _, err := os.Stat(bin + ".ready"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := os.Stat(bin + ".wrote"); !os.IsNotExist(err) {
		t.Fatal("a stopped pull left a writer running")
	}
}
