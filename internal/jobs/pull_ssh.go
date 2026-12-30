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
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

const (
	PullSSHKind          = "backup.pull.ssh"
	defaultSSHPort       = 22
	sshConnectTimeoutSec = 15
	sshTestTimeoutSec    = 10
	rsyncExitVanished    = 24
	sshTestDeadline      = 45 * time.Second
	sshKeyscanTimeoutSec = 10
	sshKeyscanDeadline   = 30 * time.Second

	// DefaultKnownHostsPath is the diskyard-managed known_hosts file that
	// pinned SSH host keys are written to and that every ssh/rsync invocation
	// checks, so pinning works without editing /root/.ssh.
	DefaultKnownHostsPath = "/var/lib/diskyard/known_hosts"
	// KnownHostsEnv overrides the managed known_hosts location.
	KnownHostsEnv = "DISKYARD_KNOWN_HOSTS"
)

var (
	pullToolDirs = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	pullToolPath = "/usr/bin:/bin:/usr/sbin:/sbin"
	// extraToolDirs may be set at build time via -ldflags (e.g. Nix packaging)
	// to a colon-separated list of trusted absolute directories appended to
	// pullToolDirs and pullToolPath. Never read from runtime env.
	extraToolDirs string
	// KnownHostsPath, when non-empty, takes precedence over KnownHostsEnv and
	// DefaultKnownHostsPath.
	KnownHostsPath string

	knownHostsPathRe = regexp.MustCompile(`^/[A-Za-z0-9._/+@-]+$`)
	knownHostsMu     sync.Mutex

	sshUserRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,63}$`)
	sshHostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

func init() {
	if extraToolDirs == "" {
		return
	}
	pullToolDirs = appendExtraToolDirs(pullToolDirs, extraToolDirs)
	pullToolPath = strings.Join(pullToolDirs, ":")
}

func appendExtraToolDirs(base []string, extra string) []string {
	if extra == "" {
		return base
	}
	seen := make(map[string]bool, len(base))
	out := make([]string, 0, len(base)+2)
	for _, d := range base {
		out = append(out, d)
		seen[d] = true
	}
	for _, raw := range strings.Split(extra, ":") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		d := filepath.Clean(raw)
		if d == "/" || !filepath.IsAbs(d) || seen[d] {
			continue
		}
		out = append(out, d)
		seen[d] = true
	}
	return out
}

// PullSSHSpec configures a pull-based backup over SSH using rsync.
type PullSSHSpec struct {
	SSHHost       string   `json:"sshHost"`
	RemotePath    string   `json:"remotePath"`
	DestPath      string   `json:"destPath"`
	Port          int      `json:"port,omitempty"`
	Delete        bool     `json:"delete,omitempty"`
	BandwidthKbps int      `json:"bandwidthKbps,omitempty"`
	Excludes      []string `json:"excludes,omitempty"`
	SecretName    string   `json:"secretName,omitempty"`
}

// SSHTestResult reports the outcome of testing an SSH pull backup source.
type SSHTestResult struct {
	OK             bool   `json:"ok"`
	LatencyMs      int64  `json:"latencyMs"`
	RemoteReadable bool   `json:"remoteReadable"`
	Detail         string `json:"detail"`
}

type pullCmdFunc func(ctx context.Context, binary string, args []string) (stdout, stderr []byte, err error)

type pullSSHDriver struct {
	store *store.Store
	// host inspects the destination folder as root before a run; nil skips
	// that look (tests only).
	host     driver.Host
	runCmd   pullCmdFunc
	mkdirAll func(path string, perm os.FileMode) error
}

// NewPullSSHDriver constructs the backup.pull.ssh job driver.
func NewPullSSHDriver(st *store.Store, host driver.Host) Driver {
	return &pullSSHDriver{
		store:    st,
		host:     host,
		runCmd:   execPullTool,
		mkdirAll: os.MkdirAll,
	}
}

func (d *pullSSHDriver) Kind() string { return PullSSHKind }

func (d *pullSSHDriver) Validate(spec json.RawMessage) error {
	_, err := d.parseAndValidate(context.Background(), spec)
	return err
}

func (d *pullSSHDriver) parseAndValidate(ctx context.Context, spec json.RawMessage) (PullSSHSpec, error) {
	var s PullSSHSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return PullSSHSpec{}, err
	}
	if _, _, err := parseSSHHost(s.SSHHost); err != nil {
		return PullSSHSpec{}, err
	}
	if err := validateRemotePath(s.RemotePath); err != nil {
		return PullSSHSpec{}, err
	}
	if err := domain.ValidateAbsPath(s.DestPath); err != nil {
		return PullSSHSpec{}, fmt.Errorf("destPath %w", err)
	}
	roots, err := d.shareRoots(ctx)
	if err != nil {
		return PullSSHSpec{}, err
	}
	if !isStrictlyInsideRoots(roots, s.DestPath) {
		return PullSSHSpec{}, fmt.Errorf("destPath %q is outside allowed share roots", s.DestPath)
	}
	if s.Port == 0 {
		s.Port = defaultSSHPort
	}
	if s.Port < 1 || s.Port > 65535 {
		return PullSSHSpec{}, fmt.Errorf("port must be between 1 and 65535, got %d", s.Port)
	}
	if s.BandwidthKbps < 0 {
		return PullSSHSpec{}, errors.New("bandwidthKbps cannot be negative")
	}
	for _, ex := range s.Excludes {
		if err := validateRsyncExclude(ex); err != nil {
			return PullSSHSpec{}, err
		}
	}
	// The secret is materialised as an SSH identity file, so only job-owned or
	// dedicated SSH secrets may be referenced, never auth/OIDC/VAPID rows.
	if s.SecretName != "" && !strings.HasPrefix(s.SecretName, "job:") && !strings.HasPrefix(s.SecretName, "ssh:") {
		return PullSSHSpec{}, errors.New("secretName must reference a job or ssh secret")
	}
	return s, nil
}

// shareRoots are the folders a pull may write below. Settings that cannot be
// read are an error: the default roots may allow what the saved ones do not.
func (d *pullSSHDriver) shareRoots(ctx context.Context) ([]string, error) {
	if d.store == nil {
		return domain.DefaultConfig().ShareRoots, nil
	}
	cfg, err := d.store.GetConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot read the share roots: %w", err)
	}
	return cfg.ShareRoots, nil
}

func (d *pullSSHDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (string, error) {
	s, err := d.parseAndValidate(ctx, spec)
	if err != nil {
		return "", err
	}
	roots, err := d.shareRoots(ctx)
	if err != nil {
		return "", err
	}
	resolvedDest, err := ensureDestInsideRoots(roots, s.DestPath)
	if err != nil {
		return "", err
	}
	// The agent gets the path as JSON, which cannot carry such a name: it would
	// look at another folder than the one rsync fills.
	if !utf8.ValidString(resolvedDest) {
		return "", fmt.Errorf("destPath %q resolves to %q, a name that is not UTF-8. Nothing was pulled", s.DestPath, resolvedDest)
	}
	// The destination must be on the disk it was on before: an unmounted
	// disk leaves an empty folder on the root filesystem, which rsync would
	// fill with a whole new copy.
	var guard *sourceGuard
	destHoldsData := false
	if d.host != nil {
		guard, err = checkSources(ctx, d.store, d.host, jobID, []string{resolvedDest}, guardOptions{
			role: "destination", mayNotExist: true, nothingDone: "Nothing was pulled.",
		}, logOut)
		if err != nil {
			return "", err
		}
		destHoldsData = guard.states[0].Exists && !guard.states[0].Empty
	}
	if d.mkdirAll != nil {
		if err := d.mkdirAll(resolvedDest, 0o755); err != nil {
			return "", fmt.Errorf("create destination directory: %w", err)
		}
	}

	var keyFile string
	if pem := d.lookupSSHKey(ctx, jobID, s.SecretName); pem != "" {
		path, cleanup, err := writeTransientSSHKey(pem)
		if err != nil {
			return "", fmt.Errorf("prepare SSH identity key: %w", err)
		}
		defer cleanup()
		keyFile = path
	}

	// ServerAlive* makes a dead peer fail the job instead of hanging it forever.
	sshOpts := fmt.Sprintf("ssh -o BatchMode=yes -o ConnectTimeout=%d -o ServerAliveInterval=30 -o ServerAliveCountMax=4 -p %d", sshConnectTimeoutSec, s.Port)
	// rsync splits -e on spaces but honours quotes; the path charset is
	// restricted so it cannot break out of the single-quoted value.
	for _, opt := range sshHostKeyOptions() {
		if strings.ContainsRune(opt, ' ') {
			opt = "'" + opt + "'"
		}
		sshOpts += " -o " + opt
	}
	if keyFile != "" {
		sshOpts += fmt.Sprintf(" -i %s -o IdentitiesOnly=yes", keyFile)
	}

	args := []string{
		"-aH",
		"--numeric-ids",
		// The remote is a data source, not a trusted peer: never let it plant
		// device nodes, FIFOs/sockets, or setuid/setgid binaries in a share
		// that is re-exported over SMB/NFS while rsync runs as root.
		"--no-devices",
		"--no-specials",
		"--chmod=ug-s",
		"--stats",
		"-e", sshOpts,
	}
	if s.Delete {
		args = append(args, "--delete")
	}
	if s.BandwidthKbps > 0 {
		args = append(args, fmt.Sprintf("--bwlimit=%d", s.BandwidthKbps))
	}
	for _, ex := range s.Excludes {
		args = append(args, "--exclude="+ex)
	}

	remoteSrc := formatRsyncRemote(s.SSHHost, s.RemotePath)
	args = append(args, "--", remoteSrc, resolvedDest)

	runner := d.runCmd
	if runner == nil {
		runner = execPullTool
	}
	// With delete on, a remote folder with nothing to pull (its disk not
	// mounted over there, or a new one) would remove every file pulled so far.
	if s.Delete && destHoldsData {
		empty, err := remoteFolderEmpty(ctx, runner, sshOpts, remoteSrc, keyFile, s)
		if err != nil {
			return "", err
		}
		if empty {
			return "", fmt.Errorf("the remote folder %s holds nothing to pull, and with delete on that would remove everything in %s. If its disk is not mounted over there, mount it. Nothing was pulled", remoteSrc, resolvedDest)
		}
	}

	if logOut != nil {
		_, _ = fmt.Fprintf(logOut, "Pulling %s -> %s (port=%d, delete=%t)\n", remoteSrc, resolvedDest, s.Port, s.Delete)
	}

	stdout, stderr, err := runner(ctx, "rsync", args)
	if logOut != nil {
		writeSanitizedLog(logOut, stdout, keyFile)
		writeSanitizedLog(logOut, stderr, keyFile)
	}
	// Exit 24 ("some source files vanished") is routine when pulling from a
	// live system; everything else that existed was transferred.
	var exitErr interface{ ExitCode() int }
	if err != nil && ctx.Err() == nil && errors.As(err, &exitErr) && exitErr.ExitCode() == rsyncExitVanished {
		if logOut != nil {
			_, _ = io.WriteString(logOut, "warning: some source files vanished during transfer\n")
		}
		err = nil
	}
	if err != nil {
		detail := strings.TrimSpace(string(stderr))
		if keyFile != "" {
			detail = strings.ReplaceAll(detail, keyFile, "<ssh-key>")
		}
		if len(detail) > 400 {
			detail = detail[:400] + "..."
		}
		if detail != "" {
			return "", fmt.Errorf("rsync pull failed: %w (%s)", err, detail)
		}
		return "", fmt.Errorf("rsync pull failed: %w", err)
	}

	guard.succeeded(ctx, logOut)
	return summarizeRsyncStats(stdout, remoteSrc, resolvedDest), nil
}

// remoteFolderEmpty lists the remote folder, one level, with rsync over the
// job's own ssh transport. What the job excludes, and what every new
// filesystem has, does not count.
func remoteFolderEmpty(ctx context.Context, runner pullCmdFunc, sshOpts, remoteSrc, keyFile string, s PullSSHSpec) (bool, error) {
	args := []string{"--list-only", "-e", sshOpts}
	for _, ex := range s.Excludes {
		// Without a slash at the end of the remote path, the pull's patterns
		// start above the folder; the listing always starts in it.
		if strings.HasPrefix(ex, "/") && !strings.HasSuffix(s.RemotePath, "/") {
			below, ok := strings.CutPrefix(ex, "/"+path.Base(s.RemotePath)+"/")
			if !ok || below == "" {
				continue
			}
			ex = "/" + below
		}
		args = append(args, "--exclude="+ex)
	}
	args = append(args, "--", strings.TrimSuffix(remoteSrc, "/")+"/")
	stdout, stderr, err := runner(ctx, "rsync", args)
	if err != nil {
		detail := strings.TrimSpace(string(stderr))
		if keyFile != "" {
			detail = strings.ReplaceAll(detail, keyFile, "<ssh-key>")
		}
		if len(detail) > 400 {
			detail = detail[:400] + "..."
		}
		return false, fmt.Errorf("cannot list the remote folder %s before pulling with delete on: %w (%s). Nothing was pulled", remoteSrc, err, detail)
	}
	for _, line := range strings.Split(string(stdout), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		if name := strings.Join(f[4:], " "); name != "." && !domain.IsFilesystemsOwnName(name) {
			return false, nil
		}
	}
	return true, nil
}

func (d *pullSSHDriver) lookupSSHKey(ctx context.Context, jobID, secretName string) string {
	if d.store == nil {
		return ""
	}
	var candidates []string
	if secretName != "" {
		candidates = append(candidates, secretName)
	}
	if jobID != "" {
		candidates = append(candidates, "job:"+jobID, "job:"+jobID+":secret")
	}
	for _, name := range candidates {
		if b, err := d.store.GetSecret(ctx, name); err == nil && len(bytes.TrimSpace(b)) > 0 {
			return string(b)
		}
	}
	return ""
}

// TestSSHConnection validates sshHost, port, and remotePath, then runs a
// non-interactive SSH probe to verify connectivity and remote directory readability.
func TestSSHConnection(ctx context.Context, sshHost string, port int, remotePath string, privateKeyPEM string) (SSHTestResult, error) {
	return testSSHConnectionWithRunner(ctx, execPullTool, sshHost, port, remotePath, privateKeyPEM)
}

func testSSHConnectionWithRunner(ctx context.Context, runner pullCmdFunc, sshHost string, port int, remotePath string, privateKeyPEM string) (SSHTestResult, error) {
	normalizedHost, _, err := parseSSHHost(sshHost)
	if err != nil {
		return SSHTestResult{OK: false, Detail: err.Error()}, err
	}
	if err := validateRemotePath(remotePath); err != nil {
		return SSHTestResult{OK: false, Detail: err.Error()}, err
	}
	if port == 0 {
		port = defaultSSHPort
	}
	if port < 1 || port > 65535 {
		err := fmt.Errorf("port must be between 1 and 65535, got %d", port)
		return SSHTestResult{OK: false, Detail: err.Error()}, err
	}

	var keyFile string
	if strings.TrimSpace(privateKeyPEM) != "" {
		path, cleanup, err := writeTransientSSHKey(privateKeyPEM)
		if err != nil {
			return SSHTestResult{OK: false, Detail: err.Error()}, fmt.Errorf("prepare SSH key: %w", err)
		}
		defer cleanup()
		keyFile = path
	}

	quotedPath := shellSingleQuote(remotePath)
	remoteCmd := fmt.Sprintf("test -d %s && test -r %s && echo OK", quotedPath, quotedPath)

	args := []string{
		"-o", "BatchMode=yes",
		"-o", fmt.Sprintf("ConnectTimeout=%d", sshTestTimeoutSec),
		"-p", strconv.Itoa(port),
	}
	for _, opt := range sshHostKeyOptions() {
		args = append(args, "-o", opt)
	}
	if keyFile != "" {
		args = append(args, "-i", keyFile, "-o", "IdentitiesOnly=yes")
	}
	args = append(args, "--", normalizedHost, remoteCmd)

	if runner == nil {
		runner = execPullTool
	}
	// Bound the probe: ConnectTimeout only covers the TCP connect, not a peer
	// that accepts and then stalls the HTTP request indefinitely.
	ctx, cancel := context.WithTimeout(ctx, sshTestDeadline)
	defer cancel()
	start := time.Now()
	stdout, stderr, err := runner(ctx, "ssh", args)
	latencyMs := time.Since(start).Milliseconds()

	if errors.Is(err, ErrPullToolNotFound) {
		return SSHTestResult{OK: false, LatencyMs: latencyMs, Detail: err.Error()}, err
	}

	outStr := strings.TrimSpace(string(stdout))
	errStr := strings.TrimSpace(string(stderr))
	if keyFile != "" {
		errStr = strings.ReplaceAll(errStr, keyFile, "<ssh-key>")
	}

	if err == nil && (outStr == "OK" || strings.HasSuffix(outStr, "\nOK")) {
		return SSHTestResult{
			OK:             true,
			LatencyMs:      latencyMs,
			RemoteReadable: true,
			Detail:         "SSH connection succeeded and remote path is readable",
		}, nil
	}

	detail := errStr
	if detail == "" && err != nil {
		detail = err.Error()
	}
	if detail == "" {
		detail = "remote path does not exist or is not readable"
	}
	if len(detail) > 400 {
		detail = detail[:400] + "..."
	}
	return SSHTestResult{
		OK:             false,
		LatencyMs:      latencyMs,
		RemoteReadable: false,
		Detail:         detail,
	}, nil
}

// parseSSHHost strictly validates [user@]host against option injection and shell metacharacters.
// Returns the normalized ssh target ([user@]host) and whether host is an IPv6 literal.
func parseSSHHost(raw string) (string, bool, error) {
	if raw == "" || len(raw) > 320 {
		return "", false, errors.New("sshHost must be 1-320 characters")
	}
	if strings.HasPrefix(raw, "-") {
		return "", false, errors.New("sshHost cannot start with '-'")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return "", false, errors.New("sshHost cannot contain whitespace or control characters")
		}
	}
	user := ""
	host := raw
	if strings.Contains(raw, "@") {
		parts := strings.Split(raw, "@")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return "", false, errors.New("sshHost must be in [user@]host format")
		}
		user, host = parts[0], parts[1]
		if !sshUserRe.MatchString(user) {
			return "", false, fmt.Errorf("invalid SSH username %q", user)
		}
	}
	if strings.HasPrefix(host, "-") {
		return "", false, errors.New("sshHost hostname cannot start with '-'")
	}
	bareHost := host
	bracketed := strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]")
	if bracketed {
		bareHost = host[1 : len(host)-1]
	}
	isIPv6 := false
	if addr, err := netip.ParseAddr(bareHost); err == nil {
		if addr.Zone() != "" {
			return "", false, errors.New("sshHost IP address cannot contain a zone identifier")
		}
		if bracketed && !addr.Is6() {
			return "", false, errors.New("only IPv6 addresses may be bracketed in sshHost")
		}
		isIPv6 = addr.Is6()
		host = addr.String()
	} else {
		if bracketed || len(host) > 253 || !sshHostRe.MatchString(host) {
			return "", false, fmt.Errorf("invalid sshHost %q", raw)
		}
	}
	if user != "" {
		return user + "@" + host, isIPv6, nil
	}
	return host, isIPv6, nil
}

func formatRsyncRemote(rawHost, remotePath string) string {
	normalized, isIPv6, err := parseSSHHost(rawHost)
	if err != nil {
		return rawHost + ":" + remotePath
	}
	if !isIPv6 {
		return normalized + ":" + remotePath
	}
	if user, host, ok := strings.Cut(normalized, "@"); ok {
		return user + "@[" + host + "]:" + remotePath
	}
	return "[" + normalized + "]:" + remotePath
}

func validateRemotePath(p string) error {
	if p == "" || !strings.HasPrefix(p, "/") {
		return fmt.Errorf("remotePath must be an absolute path starting with '/', got %q", p)
	}
	if len(p) > 4096 {
		return errors.New("remotePath exceeds 4096 bytes")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return errors.New("remotePath contains whitespace or control characters")
		}
		switch r {
		case ';', '&', '|', '`', '$', '(', ')', '{', '}', '[', ']', '<', '>', '*', '?', '!', '~', '#', '\\', '\'', '"', '%':
			return fmt.Errorf("remotePath contains disallowed character %q", r)
		}
	}
	trimmed := strings.TrimSuffix(p, "/")
	if trimmed == "" {
		return nil
	}
	for _, seg := range strings.Split(trimmed, "/")[1:] {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("remotePath contains invalid segment in %q", p)
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned != trimmed {
		return fmt.Errorf("remotePath must be a clean absolute path, got %q", p)
	}
	return nil
}

func validateRsyncExclude(ex string) error {
	if ex == "" || strings.TrimSpace(ex) == "" {
		return errors.New("exclude pattern cannot be empty")
	}
	if strings.HasPrefix(ex, "-") {
		return fmt.Errorf("exclude pattern %q cannot start with '-'", ex)
	}
	for _, r := range ex {
		if r < 0x20 || r == 0x7f || r == '\n' || r == '\r' {
			return errors.New("exclude pattern contains control characters or newlines")
		}
	}
	return nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isStrictlyInsideRoots(roots []string, target string) bool {
	clean := filepath.Clean(target)
	for _, r := range roots {
		rc := filepath.Clean(r)
		prefix := strings.TrimRight(rc, "/") + "/"
		if clean != rc && strings.HasPrefix(clean, prefix) {
			return true
		}
	}
	return false
}

// ensureDestInsideRoots resolves any existing symlink ancestors of destPath so
// symlinks inside a share root cannot redirect a pull backup outside roots.
func ensureDestInsideRoots(roots []string, destPath string) (string, error) {
	clean := filepath.Clean(destPath)
	resolvedRoots := make([]string, 0, len(roots))
	for _, r := range roots {
		rc := filepath.Clean(r)
		if rr, err := filepath.EvalSymlinks(rc); err == nil {
			resolvedRoots = append(resolvedRoots, rr)
		} else {
			resolvedRoots = append(resolvedRoots, rc)
		}
	}

	cur := clean
	var tail []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			realCur, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", fmt.Errorf("resolve destination path: %w", err)
			}
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, realCur)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			resolved := filepath.Join(parts...)
			if !isStrictlyInsideRoots(resolvedRoots, resolved) {
				return "", fmt.Errorf("destPath %q resolves to %q outside allowed share roots", destPath, resolved)
			}
			return resolved, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}

	if !isStrictlyInsideRoots(resolvedRoots, clean) {
		return "", fmt.Errorf("destPath %q is outside allowed share roots", destPath)
	}
	return clean, nil
}

func writeTransientSSHKey(pem string) (string, func(), error) {
	// OpenSSH rejects CRLF-encoded keys ("invalid format"), common when a key
	// is pasted from a Windows clipboard.
	normalized := strings.TrimSpace(strings.ReplaceAll(pem, "\r\n", "\n"))
	if normalized == "" {
		return "", nil, errors.New("empty SSH private key")
	}
	if !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}

	f, err := os.CreateTemp("", "diskyard-ssh-*")
	if err != nil {
		return "", nil, err
	}
	tmpPath := f.Name()

	// Ensure strict 0600 permissions before writing key material.
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return "", nil, err
	}
	if _, err := io.WriteString(f, normalized); err != nil {
		_ = f.Close()
		shredAndRemove(tmpPath)
		return "", nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		shredAndRemove(tmpPath)
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		shredAndRemove(tmpPath)
		return "", nil, err
	}
	if strings.ContainsAny(tmpPath, " \t\n\r'\"\\") {
		shredAndRemove(tmpPath)
		return "", nil, errors.New("unsafe temporary key file path")
	}
	return tmpPath, func() { shredAndRemove(tmpPath) }, nil
}

func shredAndRemove(path string) {
	if path == "" {
		return
	}
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		if st, serr := f.Stat(); serr == nil && st.Size() > 0 {
			zeros := make([]byte, st.Size())
			_, _ = rand.Read(zeros)
			_, _ = f.Seek(0, 0)
			_, _ = f.Write(zeros)
			_ = f.Sync()
			for i := range zeros {
				zeros[i] = 0
			}
			_, _ = f.Seek(0, 0)
			_, _ = f.Write(zeros)
			_ = f.Sync()
		}
		_ = f.Close()
	}
	_ = os.Remove(path)
}

// ErrPullToolNotFound means rsync, ssh, or ssh-keyscan is not installed.
var ErrPullToolNotFound = errors.New("required binary not found in standard system paths")

func findPullBinary(name string) string {
	switch name {
	case "rsync", "ssh", "ssh-keyscan":
	default:
		return ""
	}
	for _, dir := range pullToolDirs {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func execPullTool(ctx context.Context, binary string, args []string) ([]byte, []byte, error) {
	binPath := findPullBinary(binary)
	if binPath == "" {
		return nil, nil, fmt.Errorf("%w: %s", ErrPullToolNotFound, binary)
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Stdin = nil
	// A stopped run (canceled, or the service stopping) asks rsync to stop
	// as on Ctrl-C, so it removes its partial file, before killing it.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 20 * time.Second
	env := []string{
		"LC_ALL=C",
		"PATH=" + pullToolPath,
	}
	for _, key := range []string{"HOME", "SSH_AUTH_SOCK"} {
		if val := os.Getenv(key); val != "" {
			env = append(env, key+"="+val)
		}
	}
	cmd.Env = env

	// The remote server decides how much is printed.
	var stdout, stderr headTailBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// headTailPart is how much a headTailBuffer keeps of each end.
const headTailPart = 512 << 10

// headTailBuffer keeps the start and the end of a command's output: rsync's
// totals come last.
type headTailBuffer struct {
	head, tail []byte
	dropped    int
}

func (b *headTailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := headTailPart - len(b.head); room > 0 {
		k := min(room, len(p))
		b.head = append(b.head, p[:k]...)
		p = p[k:]
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) > 2*headTailPart {
		cut := len(b.tail) - headTailPart
		b.dropped += cut
		b.tail = append(b.tail[:0], b.tail[cut:]...)
	}
	return n, nil
}

func (b *headTailBuffer) Bytes() []byte {
	out := bytes.Clone(b.head)
	if b.dropped > 0 {
		out = fmt.Appendf(out, "\n[%d bytes left out]\n", b.dropped)
	}
	return append(out, b.tail...)
}

func writeSanitizedLog(w io.Writer, data []byte, keyFile string) {
	if w == nil || len(data) == 0 {
		return
	}
	s := string(data)
	if keyFile != "" {
		s = strings.ReplaceAll(s, keyFile, "<ssh-key>")
	}
	_, _ = io.WriteString(w, s)
	if !strings.HasSuffix(s, "\n") {
		_, _ = io.WriteString(w, "\n")
	}
}

func summarizeRsyncStats(stdout []byte, remoteSrc, destPath string) string {
	var filesTransferred, bytesTransferred string
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Number of regular files transferred:"); ok {
			filesTransferred = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "Total transferred file size:"); ok {
			bytesTransferred = strings.TrimSpace(v)
		}
	}
	if filesTransferred != "" || bytesTransferred != "" {
		return fmt.Sprintf("Pulled %s -> %s (files=%s, transferred=%s)", remoteSrc, destPath, nonEmpty(filesTransferred, "0"), nonEmpty(bytesTransferred, "0"))
	}
	return fmt.Sprintf("Pulled %s -> %s", remoteSrc, destPath)
}

func nonEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// --- SSH host key scanning and pinning ---

// SSHHostKeyEntry is one host key offered by an SSH server, in the form
// diskyard pins it in its managed known_hosts file.
type SSHHostKeyEntry struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	KeyType     string `json:"keyType"`
	PublicKey   string `json:"publicKey"`
	Fingerprint string `json:"fingerprint"`
	Line        string `json:"line"`
	Trusted     bool   `json:"trusted"`
}

var (
	// ErrInvalidSSHHostKeyRequest marks errors caused by caller input
	// (bad host, port, key line, or known_hosts path) rather than the network.
	ErrInvalidSSHHostKeyRequest = errors.New("invalid SSH host key request")
	// ErrHostKeyFingerprintMismatch means the key line does not hash to the
	// fingerprint the operator confirmed.
	ErrHostKeyFingerprintMismatch = errors.New("host key fingerprint does not match")
)

type invalidHostKeyRequest struct{ err error }

func (e invalidHostKeyRequest) Error() string        { return e.err.Error() }
func (e invalidHostKeyRequest) Unwrap() error        { return e.err }
func (e invalidHostKeyRequest) Is(target error) bool { return target == ErrInvalidSSHHostKeyRequest }

func invalidHostKey(err error) error { return invalidHostKeyRequest{err} }

const maxHostKeyLineLen = 16 << 10

// Host key algorithms pinned by diskyard; certificates and DSA are refused.
var sshHostKeyTypes = map[string]int{
	"ssh-ed25519":                        0,
	"sk-ssh-ed25519@openssh.com":         1,
	"ecdsa-sha2-nistp256":                2,
	"ecdsa-sha2-nistp384":                3,
	"ecdsa-sha2-nistp521":                4,
	"sk-ecdsa-sha2-nistp256@openssh.com": 5,
	"ssh-rsa":                            6,
}

// ResolveKnownHostsPath returns the managed known_hosts file: KnownHostsPath,
// then $DISKYARD_KNOWN_HOSTS, then DefaultKnownHostsPath when its directory is
// writable, then a per-user config path for unprivileged dev runs.
func ResolveKnownHostsPath() (string, error) {
	for _, p := range []string{KnownHostsPath, os.Getenv(KnownHostsEnv)} {
		if p = strings.TrimSpace(p); p != "" {
			if err := validateKnownHostsPath(p); err != nil {
				return "", err
			}
			return p, nil
		}
	}
	dir := filepath.Dir(DefaultKnownHostsPath)
	if st, err := os.Stat(dir); err == nil && st.IsDir() && unix.Access(dir, unix.W_OK) == nil {
		return DefaultKnownHostsPath, nil
	}
	if cfgDir, err := os.UserConfigDir(); err == nil {
		p := filepath.Join(cfgDir, "diskyard", "known_hosts")
		if validateKnownHostsPath(p) == nil {
			return p, nil
		}
	}
	return "", errors.New("no writable location for the diskyard known_hosts file; set " + KnownHostsEnv)
}

func validateKnownHostsPath(p string) error {
	if !knownHostsPathRe.MatchString(p) || filepath.Clean(p) != p || len(p) > 1024 {
		return invalidHostKey(fmt.Errorf("unsafe known_hosts path %q", p))
	}
	return nil
}

// sshHostKeyOptions returns the ssh -o values that enforce pinned host keys:
// unknown or changed keys fail, and the managed file is consulted before the
// running user's own ~/.ssh/known_hosts (so existing pins keep working).
func sshHostKeyOptions() []string {
	opts := []string{"StrictHostKeyChecking=yes"}
	if p, err := ResolveKnownHostsPath(); err == nil {
		opts = append(opts, "UserKnownHostsFile="+p+" ~/.ssh/known_hosts")
	}
	return opts
}

// knownHostsPattern returns how ssh names host:port in known_hosts.
func knownHostsPattern(host string, port int) string {
	host = strings.ToLower(host)
	if port == defaultSSHPort {
		return host
	}
	return "[" + host + "]:" + strconv.Itoa(port)
}

// normalizeHostKeyTarget validates [user@]host and port and returns the bare
// host (user stripped, IPv6 unbracketed) and the effective port.
func normalizeHostKeyTarget(sshHost string, port int) (string, int, error) {
	target, _, err := parseSSHHost(strings.TrimSpace(sshHost))
	if err != nil {
		return "", 0, invalidHostKey(err)
	}
	if _, h, ok := strings.Cut(target, "@"); ok {
		target = h
	}
	if port == 0 {
		port = defaultSSHPort
	}
	if port < 1 || port > 65535 {
		return "", 0, invalidHostKey(fmt.Errorf("port must be between 1 and 65535, got %d", port))
	}
	return strings.ToLower(target), port, nil
}

// CheckRemoteHostKey refuses an SFTP remote whose server has no trusted host
// key: rclone checks the server against the same file (SaveCloudRemote), and
// would refuse it on every run.
func CheckRemoteHostKey(r domain.CloudRemote) error {
	r = domain.NormalizeCloudRemote(r)
	if r.Provider != "sftp" || r.Options["host"] == "" {
		return nil
	}
	port := defaultSSHPort
	if v := r.Options["port"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return invalidHostKey(fmt.Errorf("port must be a number, got %q", v))
		}
		port = n
	}
	host, port, err := normalizeHostKeyTarget(r.Options["host"], port)
	if err != nil {
		return err
	}
	path, err := ResolveKnownHostsPath()
	if err != nil {
		return err
	}
	if pattern := knownHostsPattern(host, port); len(pinnedHostKeys(path, pattern)) == 0 {
		return invalidHostKey(fmt.Errorf("the host key of %s is not trusted yet: scan it and trust it first", pattern))
	}
	return nil
}

// SSHHostKeyFingerprint returns the OpenSSH SHA256 fingerprint of a raw key blob.
func SSHHostKeyFingerprint(blob []byte) string {
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// parseHostKeyFields validates "[hostfield] keytype base64" and returns its
// parts. Only printable ASCII is accepted, so no newline, marker, or option
// can ride along into known_hosts.
func parseHostKeyFields(line string) (hostField, keyType, b64 string, blob []byte, err error) {
	if len(line) == 0 || len(line) > maxHostKeyLineLen {
		return "", "", "", nil, errors.New("host key line must be 1-16384 bytes")
	}
	for i := 0; i < len(line); i++ {
		if c := line[i]; c < 0x20 || c > 0x7e || c == '\t' {
			return "", "", "", nil, errors.New("host key line contains control or non-ASCII characters")
		}
	}
	fields := strings.Fields(line)
	switch len(fields) {
	case 2:
		keyType, b64 = fields[0], fields[1]
	case 3:
		hostField, keyType, b64 = fields[0], fields[1], fields[2]
	default:
		return "", "", "", nil, errors.New("host key line must be \"[host] keytype base64-key\"")
	}
	if strings.HasPrefix(hostField, "@") || strings.HasPrefix(hostField, "#") {
		return "", "", "", nil, errors.New("host key line cannot carry known_hosts markers or comments")
	}
	if _, ok := sshHostKeyTypes[keyType]; !ok {
		return "", "", "", nil, fmt.Errorf("unsupported host key type %q", keyType)
	}
	blob, err = base64.StdEncoding.Strict().DecodeString(b64)
	if err != nil || len(blob) < 4 {
		return "", "", "", nil, errors.New("host key is not valid base64")
	}
	n := binary.BigEndian.Uint32(blob)
	if uint64(n)+4 > uint64(len(blob)) || string(blob[4:4+n]) != keyType {
		return "", "", "", nil, fmt.Errorf("host key blob does not encode a %s key", keyType)
	}
	return hostField, keyType, b64, blob, nil
}

// ScanSSHHostKey asks sshHost:port for its host keys with ssh-keyscan and
// returns each key with its SHA256 fingerprint and the known_hosts line that
// would pin it. Fingerprints are computed in Go, so ssh-keygen is not needed.
func ScanSSHHostKey(ctx context.Context, sshHost string, port int) ([]SSHHostKeyEntry, error) {
	return scanSSHHostKeyWithRunner(ctx, execPullTool, sshHost, port)
}

func scanSSHHostKeyWithRunner(ctx context.Context, runner pullCmdFunc, sshHost string, port int) ([]SSHHostKeyEntry, error) {
	host, port, err := normalizeHostKeyTarget(sshHost, port)
	if err != nil {
		return nil, err
	}
	if runner == nil {
		runner = execPullTool
	}
	ctx, cancel := context.WithTimeout(ctx, sshKeyscanDeadline)
	defer cancel()
	args := []string{"-T", strconv.Itoa(sshKeyscanTimeoutSec), "-p", strconv.Itoa(port), "--", host}
	stdout, stderr, runErr := runner(ctx, "ssh-keyscan", args)
	if errors.Is(runErr, ErrPullToolNotFound) {
		return nil, runErr
	}

	pattern := knownHostsPattern(host, port)
	pinned := map[string]bool{}
	if p, perr := ResolveKnownHostsPath(); perr == nil {
		pinned = pinnedHostKeys(p, pattern)
	}
	var entries []SSHHostKeyEntry
	seen := map[string]bool{}
	for _, raw := range strings.Split(string(stdout), "\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		_, keyType, b64, blob, perr := parseHostKeyFields(raw)
		if perr != nil || seen[keyType+" "+b64] {
			continue
		}
		seen[keyType+" "+b64] = true
		entries = append(entries, SSHHostKeyEntry{
			Host:        host,
			Port:        port,
			KeyType:     keyType,
			PublicKey:   b64,
			Fingerprint: SSHHostKeyFingerprint(blob),
			Line:        pattern + " " + keyType + " " + b64,
			Trusted:     pinned[keyType+" "+b64],
		})
	}
	if len(entries) == 0 {
		detail := strings.TrimSpace(string(stderr))
		var kept []string
		for _, l := range strings.Split(detail, "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				kept = append(kept, l)
			}
		}
		detail = strings.Join(kept, "; ")
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		if detail == "" {
			detail = "host unreachable or not running SSH"
		}
		if len(detail) > 400 {
			detail = detail[:400] + "..."
		}
		return nil, fmt.Errorf("no SSH host keys received from %s: %s", pattern, detail)
	}
	slices.SortStableFunc(entries, func(a, b SSHHostKeyEntry) int {
		return sshHostKeyTypes[a.KeyType] - sshHostKeyTypes[b.KeyType]
	})
	return entries, nil
}

// TrustSSHHostKey pins keyLine for sshHost:port in knownHostsPath after
// checking that the key hashes to expectedFingerprint (the value the operator
// confirmed). Any older key of the same type for the same host:port is
// replaced; the file is rewritten atomically with mode 0600.
func TrustSSHHostKey(knownHostsPath, sshHost string, port int, keyLine, expectedFingerprint string) (SSHHostKeyEntry, error) {
	host, port, err := normalizeHostKeyTarget(sshHost, port)
	if err != nil {
		return SSHHostKeyEntry{}, err
	}
	if err := validateKnownHostsPath(knownHostsPath); err != nil {
		return SSHHostKeyEntry{}, err
	}
	pattern := knownHostsPattern(host, port)
	hostField, keyType, b64, blob, err := parseHostKeyFields(strings.TrimSpace(keyLine))
	if err != nil {
		return SSHHostKeyEntry{}, invalidHostKey(err)
	}
	if hostField != "" && !strings.EqualFold(hostField, pattern) {
		return SSHHostKeyEntry{}, invalidHostKey(fmt.Errorf("host key line is for %q, not %q", hostField, pattern))
	}
	want := strings.TrimSpace(expectedFingerprint)
	if want == "" {
		return SSHHostKeyEntry{}, invalidHostKey(errors.New("expected fingerprint is required"))
	}
	if !strings.HasPrefix(want, "SHA256:") {
		want = "SHA256:" + want
	}
	got := SSHHostKeyFingerprint(blob)
	if strings.TrimRight(want, "=") != got {
		return SSHHostKeyEntry{}, invalidHostKey(fmt.Errorf("%w: key is %s, expected %s", ErrHostKeyFingerprintMismatch, got, want))
	}
	line := pattern + " " + keyType + " " + b64

	knownHostsMu.Lock()
	defer knownHostsMu.Unlock()
	existing, err := os.ReadFile(knownHostsPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return SSHHostKeyEntry{}, fmt.Errorf("read known_hosts: %w", err)
	}
	var out []string
	for _, l := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if kept, ok := dropStaleHostKey(l, pattern, keyType); ok {
			out = append(out, kept)
		}
	}
	out = append(out, line)
	if err := writeFileAtomic(knownHostsPath, []byte(strings.Join(out, "\n")+"\n"), 0o600); err != nil {
		return SSHHostKeyEntry{}, fmt.Errorf("write known_hosts: %w", err)
	}
	return SSHHostKeyEntry{
		Host: host, Port: port, KeyType: keyType, PublicKey: b64,
		Fingerprint: got, Line: line, Trusted: true,
	}, nil
}

// dropStaleHostKey removes pattern from a known_hosts line holding a keyType
// key. It returns the line to keep (possibly with fewer hosts) and false when
// nothing of the line remains.
func dropStaleHostKey(line, pattern, keyType string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) < 3 || strings.HasPrefix(fields[0], "#") || strings.HasPrefix(fields[0], "@") || fields[1] != keyType {
		return line, true
	}
	var hosts []string
	removed := false
	for _, h := range strings.Split(fields[0], ",") {
		if strings.EqualFold(h, pattern) || hashedHostMatches(h, pattern) {
			removed = true
			continue
		}
		hosts = append(hosts, h)
	}
	if !removed {
		return line, true
	}
	if len(hosts) == 0 {
		return "", false
	}
	return strings.Join(append([]string{strings.Join(hosts, ",")}, fields[1:]...), " "), true
}

// hashedHostMatches checks an OpenSSH HashKnownHosts entry (|1|salt|hmac).
func hashedHostMatches(entry, pattern string) bool {
	rest, ok := strings.CutPrefix(entry, "|1|")
	if !ok {
		return false
	}
	saltB64, hashB64, ok := strings.Cut(rest, "|")
	if !ok {
		return false
	}
	salt, err1 := base64.StdEncoding.DecodeString(saltB64)
	want, err2 := base64.StdEncoding.DecodeString(hashB64)
	if err1 != nil || err2 != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(pattern))
	return hmac.Equal(mac.Sum(nil), want)
}

// pinnedHostKeys returns "keytype base64" for each key pinned to pattern.
func pinnedHostKeys(knownHostsPath, pattern string) map[string]bool {
	out := map[string]bool{}
	data, err := os.ReadFile(knownHostsPath)
	if err != nil {
		return out
	}
	for _, l := range strings.Split(string(data), "\n") {
		fields := strings.Fields(l)
		if len(fields) < 3 || strings.HasPrefix(fields[0], "@") {
			continue
		}
		for _, h := range strings.Split(fields[0], ",") {
			if strings.EqualFold(h, pattern) || hashedHostMatches(h, pattern) {
				out[fields[1]+" "+fields[2]] = true
				break
			}
		}
	}
	return out
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
