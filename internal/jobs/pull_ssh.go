package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"strconv"
	"strings"
	"time"
	"unicode"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

const (
	PullSSHKind          = "backup.pull.ssh"
	defaultSSHPort       = 22
	sshConnectTimeoutSec = 15
	sshTestTimeoutSec    = 10
	rsyncExitVanished    = 24
	sshTestDeadline      = 45 * time.Second
)

var (
	pullToolDirs = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	sshUserRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,63}$`)
	sshHostRe    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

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
	store    *store.Store
	runCmd   pullCmdFunc
	mkdirAll func(path string, perm os.FileMode) error
}

// NewPullSSHDriver constructs the backup.pull.ssh job driver.
func NewPullSSHDriver(st *store.Store) Driver {
	return &pullSSHDriver{
		store:    st,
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
	roots := d.shareRoots(ctx)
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

func (d *pullSSHDriver) shareRoots(ctx context.Context) []string {
	if d.store != nil {
		if cfg, err := d.store.GetConfig(ctx); err == nil && len(cfg.ShareRoots) > 0 {
			return cfg.ShareRoots
		}
	}
	return domain.DefaultConfig().ShareRoots
}

func (d *pullSSHDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (string, error) {
	s, err := d.parseAndValidate(ctx, spec)
	if err != nil {
		return "", err
	}
	roots := d.shareRoots(ctx)
	resolvedDest, err := ensureDestInsideRoots(roots, s.DestPath)
	if err != nil {
		return "", err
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

	if logOut != nil {
		_, _ = fmt.Fprintf(logOut, "Pulling %s -> %s (port=%d, delete=%t)\n", remoteSrc, resolvedDest, s.Port, s.Delete)
	}

	runner := d.runCmd
	if runner == nil {
		runner = execPullTool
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

	return summarizeRsyncStats(stdout, remoteSrc, resolvedDest), nil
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

	if errors.Is(err, errBinaryNotFound) {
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

var errBinaryNotFound = errors.New("required binary not found in standard system paths")

func findPullBinary(name string) string {
	switch name {
	case "rsync", "ssh":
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
		return nil, nil, fmt.Errorf("%w: %s", errBinaryNotFound, binary)
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Stdin = nil
	env := []string{
		"LC_ALL=C",
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
	}
	for _, key := range []string{"HOME", "SSH_AUTH_SOCK"} {
		if val := os.Getenv(key); val != "" {
			env = append(env, key+"="+val)
		}
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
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
