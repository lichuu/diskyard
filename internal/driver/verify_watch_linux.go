package driver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func init() {
	// External backup tools the agent may run for backup.verify / backup.watch
	// (restic is already allowlisted). Still fixed directories, never a shell.
	for _, t := range []string{"borg", "kopia", "proxmox-backup-client"} {
		allowedTools[t] = true
	}
}

const (
	defaultVerifySampleMB = 50
	maxVerifySampleMB     = 1 << 20
	// Snapshot listings of huge repositories are large but never this large.
	maxBackupToolOutput = 64 << 20
)

var (
	verifySubsetPctRe   = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?)%$`)
	verifySubsetGroupRe = regexp.MustCompile(`^([0-9]+)/([0-9]+)$`)
	verifySubsetSizeRe  = regexp.MustCompile(`^[1-9][0-9]*[kKmMgGtT]?$`)
	repoCredentialsRe   = regexp.MustCompile(`(://)[^/@\s]+@`)

	// verifyRandIntn picks the sample file; tests replace it.
	verifyRandIntn = func(n int) int {
		if n <= 1 {
			return 0
		}
		v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
		if err != nil {
			return 0
		}
		return int(v.Int64())
	}
)

// VerifyResticBackup runs `restic check` and optionally a random-file test
// restore. The password travels only in RESTIC_PASSWORD and is masked in
// every log line and error.
func (h *LinuxHost) VerifyResticBackup(ctx context.Context, repo, password, readDataSubset string, verifyRandomFile bool, maxSampleMB int, logOut io.Writer) (string, error) {
	if logOut == nil {
		logOut = io.Discard
	}
	if err := validateBackupRepo(repo); err != nil {
		return "", err
	}
	subset := strings.TrimSpace(readDataSubset)
	if subset != "" && !validVerifySubset(subset) {
		return "", fmt.Errorf("invalid readDataSubset %q", readDataSubset)
	}
	if maxSampleMB < 0 || maxSampleMB > maxVerifySampleMB {
		return "", fmt.Errorf("maxSampleMB must be between 0 and %d", maxVerifySampleMB)
	}
	if maxSampleMB == 0 {
		maxSampleMB = defaultVerifySampleMB
	}
	env := []string{"RESTIC_REPOSITORY=" + repo}
	if password != "" {
		env = append(env, "RESTIC_PASSWORD="+password)
	}
	mask := func(s string) string { return maskBackupSecret(s, password) }

	checkArgs := []string{"check"}
	if subset != "" {
		checkArgs = append(checkArgs, "--read-data-subset="+subset)
	}
	out, err := runBackupTool(ctx, "restic", checkArgs, env, password)
	if text := strings.TrimSpace(mask(string(out))); text != "" {
		_, _ = fmt.Fprintln(logOut, text)
	}
	if err != nil {
		return "", err
	}

	if !verifyRandomFile {
		if subset != "" {
			return fmt.Sprintf("Verified repo integrity (subset %s)", subset), nil
		}
		return "Verified repo integrity", nil
	}

	lsOut, err := runBackupTool(ctx, "restic", []string{"ls", "--json", "latest"}, env, password)
	if err != nil {
		return "", err
	}
	picked, ok, err := pickVerifySample(lsOut, int64(maxSampleMB)*1024*1024)
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("Verified repo integrity (no sample file <= %d MB in latest snapshot)", maxSampleMB), nil
	}

	tmpDir, err := os.MkdirTemp("", "diskyard-verify-*")
	if err != nil {
		return "", fmt.Errorf("create verify temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	_, _ = fmt.Fprintf(logOut, "Test-restoring sample file %s (%d bytes) from latest snapshot\n", mask(picked.path), picked.size)
	// --verify makes restic re-read the restored file against the snapshot's
	// content hashes; the include pattern is glob-escaped so names containing
	// *, ? or [ select exactly the sampled file.
	restoreArgs := []string{"restore", "latest", "--target", tmpDir, "--verify", "--include", escapeResticInclude(picked.path)}
	restoreOut, err := runBackupTool(ctx, "restic", restoreArgs, env, password)
	if text := strings.TrimSpace(mask(string(restoreOut))); text != "" {
		_, _ = fmt.Fprintln(logOut, text)
	}
	if err != nil {
		return "", err
	}

	n, digest, err := hashRestoredSample(tmpDir, picked.path)
	if err != nil {
		return "", errors.New(mask(err.Error()))
	}
	if n != picked.size {
		return "", fmt.Errorf("test-restored file %s size mismatch: got %d bytes, expected %d", mask(picked.path), n, picked.size)
	}
	return fmt.Sprintf("Verified repo integrity + test-restored %s (%d bytes, sha256:%s)", mask(picked.path), n, digest[:12]), nil
}

// WatchExternalBackup returns the raw JSON snapshot listing of an external
// backup repository; parsing and freshness rules stay with the caller.
func (h *LinuxHost) WatchExternalBackup(ctx context.Context, tool, repo, password string) (string, error) {
	if err := validateBackupRepo(repo); err != nil {
		return "", err
	}
	var (
		bin  string
		args []string
		env  []string
	)
	switch tool {
	case "restic":
		bin = "restic"
		args = []string{"snapshots", "--json"}
		env = append(env, "RESTIC_REPOSITORY="+repo)
		if password != "" {
			env = append(env, "RESTIC_PASSWORD="+password)
		}
	case "borg":
		bin = "borg"
		args = []string{"list", "--json", "--", repo}
		if password != "" {
			env = append(env, "BORG_PASSPHRASE="+password)
		}
	case "kopia":
		bin = "kopia"
		args = []string{"snapshot", "list", "--all", "--json"}
		if repo != "default" {
			args = append(args, "--config-file="+repo)
		}
		env = append(env, "KOPIA_CHECK_FOR_UPDATES=false")
		if password != "" {
			env = append(env, "KOPIA_PASSWORD="+password)
		}
	case "pbs":
		bin = "proxmox-backup-client"
		args = []string{"snapshot", "list", "--output-format=json", "--repository=" + repo}
		if password != "" {
			env = append(env, "PBS_PASSWORD="+password)
		}
	default:
		return "", fmt.Errorf("unsupported backup watch tool %q (want restic, borg, kopia, or pbs)", tool)
	}
	out, err := runBackupTool(ctx, bin, args, env, password)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// runBackupTool runs an allowlisted backup tool with a minimal environment,
// no stdin, and no timeout of its own (a repository check can take hours).
// Errors carry a masked tail of stderr.
func runBackupTool(ctx context.Context, tool string, args, extraEnv []string, secret string) ([]byte, error) {
	p := findTool(tool)
	if p == "" {
		return nil, fmt.Errorf("%s is not installed", tool)
	}
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = append(backupToolBaseEnv(), extraEnv...)
	cmd.Stdin = nil
	// After ctx ends and the tool is killed, don't wait on pipes a child it
	// spawned (borg's ssh, say) may still hold open.
	cmd.WaitDelay = 5 * time.Second
	stdout := &cappedBuffer{max: maxBackupToolOutput}
	var stderr tailBuffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	err := cmd.Run()
	if err == nil && stdout.overflow {
		err = fmt.Errorf("output exceeded %d bytes", maxBackupToolOutput)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return stdout.Bytes(), fmt.Errorf("%s %s: %w", tool, args[0], ctxErr)
		}
		msg := fmt.Sprintf("%s %s failed: %v", tool, args[0], err)
		if tail := stderr.String(); tail != "" {
			msg += ": " + tail
		}
		return stdout.Bytes(), errors.New(maskBackupSecret(msg, secret))
	}
	return stdout.Bytes(), nil
}

// backupToolBaseEnv is the whole environment the tools see besides their
// repository settings: nothing is inherited from the agent. HOME is set
// because kopia (and borg's cache/security dirs) resolve config from it.
func backupToolBaseEnv() []string {
	env := []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	if home != "" {
		env = append(env, "HOME="+home)
	}
	return env
}

func validateBackupRepo(repo string) error {
	if strings.TrimSpace(repo) == "" || repo != strings.TrimSpace(repo) {
		return errors.New("repository must be non-empty without surrounding spaces")
	}
	if strings.HasPrefix(repo, "-") {
		return errors.New("repository cannot start with '-'")
	}
	for _, r := range repo {
		if r < 0x20 || r == 0x7f {
			return errors.New("repository contains control characters")
		}
	}
	return nil
}

func validVerifySubset(v string) bool {
	if m := verifySubsetPctRe.FindStringSubmatch(v); m != nil {
		pct, err := strconv.ParseFloat(m[1], 64)
		return err == nil && pct > 0 && pct <= 100
	}
	if m := verifySubsetGroupRe.FindStringSubmatch(v); m != nil {
		n, err1 := strconv.Atoi(m[1])
		t, err2 := strconv.Atoi(m[2])
		return err1 == nil && err2 == nil && n >= 1 && n <= t
	}
	return verifySubsetSizeRe.MatchString(v)
}

// maskBackupSecret hides the repository password and URL credentials.
func maskBackupSecret(text, secret string) string {
	if secret != "" {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return repoCredentialsRe.ReplaceAllString(text, "${1}***@")
}

type verifySample struct {
	path string
	size int64
}

// pickVerifySample chooses a random regular file of at most maxBytes from
// the NDJSON output of `restic ls --json latest`.
func pickVerifySample(lsJSON []byte, maxBytes int64) (verifySample, bool, error) {
	sc := bufio.NewScanner(bytes.NewReader(lsJSON))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var candidates []verifySample
	for lineNo := 1; sc.Scan(); lineNo++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var item struct {
			Type string `json:"type"`
			Path string `json:"path"`
			Size int64  `json:"size"`
		}
		if err := json.Unmarshal(line, &item); err != nil {
			return verifySample{}, false, fmt.Errorf("parse restic ls JSON line %d: %w", lineNo, err)
		}
		if item.Type != "file" || item.Path == "" || strings.ContainsRune(item.Path, 0) || hasDotDot(item.Path) {
			continue
		}
		if item.Size < 0 || (maxBytes > 0 && item.Size > maxBytes) {
			continue
		}
		candidates = append(candidates, verifySample{path: item.Path, size: item.Size})
	}
	if err := sc.Err(); err != nil {
		return verifySample{}, false, fmt.Errorf("scan restic ls JSON: %w", err)
	}
	if len(candidates) == 0 {
		return verifySample{}, false, nil
	}
	idx := verifyRandIntn(len(candidates)) % len(candidates)
	if idx < 0 {
		idx += len(candidates)
	}
	return candidates[idx], true, nil
}

func hasDotDot(p string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// escapeResticInclude escapes glob metacharacters so restic's --include
// matches the literal snapshot path.
func escapeResticInclude(p string) string {
	var b strings.Builder
	for _, r := range p {
		switch r {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// hashRestoredSample opens the restored copy of snapshotPath inside tmpDir
// without following a final symlink and returns its size and SHA-256.
func hashRestoredSample(tmpDir, snapshotPath string) (int64, string, error) {
	rel := strings.TrimLeft(filepath.Clean("/"+snapshotPath), "/")
	if rel == "" || hasDotDot(snapshotPath) {
		return 0, "", fmt.Errorf("invalid snapshot file path %q", snapshotPath)
	}
	full := filepath.Join(tmpDir, rel)
	if r, err := filepath.Rel(tmpDir, full); err != nil || r == "." || strings.HasPrefix(r, "..") {
		return 0, "", fmt.Errorf("restored path escapes temp directory: %q", snapshotPath)
	}
	fd, err := unix.Open(full, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, "", fmt.Errorf("test-restored file %s missing: %w", snapshotPath, err)
	}
	f := os.NewFile(uintptr(fd), full)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, "", err
	}
	if !fi.Mode().IsRegular() {
		return 0, "", fmt.Errorf("test-restored path %s is not a regular file", snapshotPath)
	}
	hsh := sha256.New()
	n, err := io.Copy(hsh, f)
	if err != nil {
		return 0, "", fmt.Errorf("read test-restored file %s: %w", snapshotPath, err)
	}
	return n, hex.EncodeToString(hsh.Sum(nil)), nil
}

// cappedBuffer keeps at most max bytes and records whether more arrived.
type cappedBuffer struct {
	bytes.Buffer
	max      int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); room < len(p) {
		c.overflow = true
		if room > 0 {
			c.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return c.Buffer.Write(p)
}
