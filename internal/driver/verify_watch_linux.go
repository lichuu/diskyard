package driver

import (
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

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

func init() {
	// External backup tools the agent may run for backup.watch (the
	// backup engine allowlists its own). Still fixed directories, never a shell.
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
	verifySubsetSizeRe  = regexp.MustCompile(`^[1-9][0-9]*[kKmMgGtT]$`)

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

// VerifyBackup checks the repository and optionally test-restores
// a random file of the latest snapshot, with the engine named. Credentials reach the engine only
// through its session and are masked in every log line and error.
func (h *LinuxHost) VerifyBackup(ctx context.Context, repo string, creds domain.RepoCredentials, engineName, readDataSubset string, verifyRandomFile bool, maxSampleMB int, logOut io.Writer) (string, error) {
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
	r, _, instead, err := openToRead(engineName, repo, creds)
	if err != nil {
		return "", err
	}
	defer r.Close()
	mask := r.Mask
	if instead != "" {
		_, _ = fmt.Fprintln(logOut, instead)
		instead = ". " + instead
	}

	if err := r.Check(ctx, subset, logOut); err != nil {
		return "", err
	}

	if !verifyRandomFile {
		if subset != "" {
			return fmt.Sprintf("Verified repo integrity (subset %s)", subset) + instead, nil
		}
		return "Verified repo integrity" + instead, nil
	}

	picked, ok, err := pickVerifySample(ctx, r, int64(maxSampleMB)*1024*1024)
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("Verified repo integrity (no sample file <= %d MB in latest snapshot)", maxSampleMB) + instead, nil
	}

	tmpDir, err := os.MkdirTemp("", "diskyard-verify-*")
	if err != nil {
		return "", fmt.Errorf("create verify temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	tmp, err := os.Open(tmpDir)
	if err != nil {
		return "", fmt.Errorf("open verify temp dir: %w", err)
	}
	defer tmp.Close()

	_, _ = fmt.Fprintf(logOut, "Test-restoring sample file %s (%d bytes) from latest snapshot\n", mask(picked.path), picked.size)
	// verify makes the engine re-read the restored file against the snapshot.
	if err := r.Restore(ctx, latestSnapshot, picked.path, tmp, true, logOut); err != nil {
		return "", err
	}

	n, digest, err := hashRestoredSample(tmpDir, picked.path)
	if err != nil {
		return "", errors.New(mask(err.Error()))
	}
	if n != picked.size {
		return "", fmt.Errorf("test-restored file %s size mismatch: got %d bytes, expected %d", mask(picked.path), n, picked.size)
	}
	return fmt.Sprintf("Verified repo integrity + test-restored %s (%d bytes, sha256:%s)", mask(picked.path), n, digest[:12]) + instead, nil
}

// WatchExternalBackup returns the raw JSON snapshot listing of an external
// backup repository; parsing and freshness rules stay with the caller.
// engineName is the program that reads a restic repository.
func (h *LinuxHost) WatchExternalBackup(ctx context.Context, tool, repo string, creds domain.RepoCredentials, namespace, engineName string) (string, error) {
	if err := validateBackupRepo(repo); err != nil {
		return "", err
	}
	if namespace != "" && (tool != "pbs" || !domain.PBSNamespaceRe.MatchString(namespace)) {
		return "", fmt.Errorf("invalid namespace %q", namespace)
	}
	if engineName != "" && tool != "restic" {
		return "", fmt.Errorf("a %s repository is read with %s only", tool, tool)
	}
	if tool == "restic" {
		// A restic repository, whoever wrote it, is read as Diskyard reads
		// its own: the listing is Diskyard's.
		r, _, _, err := openToRead(engineName, repo, creds)
		if err != nil {
			return "", err
		}
		defer r.Close()
		snaps, err := r.Snapshots(ctx)
		if err != nil {
			return "", err
		}
		out, err := json.Marshal(snaps)
		return string(out), err
	}
	var (
		bin  string
		args []string
	)
	switch tool {
	case "borg":
		bin = "borg"
		args = []string{"list", "--json", "--", repo}
	case "kopia":
		bin = "kopia"
		args = []string{"snapshot", "list", "--all", "--json"}
		if repo != "default" {
			args = append(args, "--config-file="+repo)
		}
	case "pbs":
		bin = "proxmox-backup-client"
		args = []string{"snapshot", "list", "--output-format=json", "--repository=" + repo}
		if namespace != "" {
			args = append(args, "--ns", namespace)
		}
	default:
		return "", fmt.Errorf("unsupported backup watch tool %q (want restic, borg, kopia, or pbs)", tool)
	}
	sess, err := newToolSession(tool, repo, creds)
	if err != nil {
		return "", err
	}
	defer sess.close()
	switch tool {
	case "kopia":
		sess.env = append(sess.env, "KOPIA_CHECK_FOR_UPDATES=false")
	case "borg":
		// Borg 1.x lists archive times in local time with no zone, which
		// the caller would read as UTC.
		sess.env = append(sess.env, "TZ=UTC")
	}
	out, err := runBackupTool(ctx, bin, args, sess)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// runBackupTool runs an allowlisted backup tool with a minimal environment,
// no stdin, and no timeout of its own (a repository check can take hours).
// Errors carry a masked tail of stderr.
func runBackupTool(ctx context.Context, tool string, args []string, sess *toolSession) ([]byte, error) {
	p := findTool(tool)
	if p == "" {
		return nil, fmt.Errorf("%s is not installed", tool)
	}
	cmd := stopGently(exec.CommandContext(ctx, p, append(append([]string{}, sess.args...), args...)...))
	cmd.Env = sess.env
	cmd.Stdin = nil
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
		if tail := stderr.masked(sess.mask); tail != "" {
			msg += ": " + tail
		}
		return stdout.Bytes(), errors.New(sess.mask(msg))
	}
	return stdout.Bytes(), nil
}

// backupToolBaseEnv is the whole environment the tools see besides their
// repository settings: nothing is inherited from the agent. HOME is set
// because kopia (and borg's cache/security dirs) resolve config from it.
func backupToolBaseEnv() []string {
	env := []string{"LC_ALL=C", "PATH=" + toolPath}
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

type verifySample struct {
	path string
	size int64
}

// pickVerifySample chooses, with equal chances, a regular file of at most
// maxBytes from the latest snapshot. It keeps one candidate at a time
// (reservoir sampling), so a snapshot of millions of files costs no memory.
//
// Where Rustic's listing breaks off at a name that is not UTF-8, the file is
// one of those listed before it or, when there is none, one of the first
// folder that has any.
func pickVerifySample(ctx context.Context, r engineRepo, maxBytes int64) (verifySample, bool, error) {
	var picked verifySample
	seen := 0
	consider := func(e snapshotEntry) bool {
		// U+FFFD stands for a byte that is not UTF-8: such a file cannot be
		// asked for by name.
		if e.Kind != entryFile || e.Path == "" || strings.ContainsAny(e.Path, "\x00\ufffd") || hasDotDot(e.Path) {
			return true
		}
		if e.Size < 0 || (maxBytes > 0 && e.Size > maxBytes) {
			return true
		}
		seen++
		if verifyRandIntn(seen) == 0 {
			picked = verifySample{path: e.Path, size: e.Size}
		}
		return true
	}
	err := r.Walk(ctx, latestSnapshot, consider)
	if errors.Is(err, errNameNotUTF8) {
		err = nil
		for dirs := []string{"/"}; seen == 0 && len(dirs) > 0; dirs = dirs[1:] {
			err = r.List(ctx, latestSnapshot, dirs[0], func(e snapshotEntry) bool {
				if e.Kind == entryDir && e.Path != dirs[0] && !strings.ContainsRune(e.Path, '\ufffd') && len(dirs) < maxSampleFolders {
					dirs = append(dirs, e.Path)
				}
				return consider(e)
			})
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		return verifySample{}, false, err
	}
	return picked, seen > 0, nil
}

// maxSampleFolders bounds the folders waiting to be searched for a sample:
// each takes a run of Rustic.
const maxSampleFolders = 200

func hasDotDot(p string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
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
// The buffer is a field, not embedded: exec copies a command's output with
// io.Copy, which would use an embedded bytes.Buffer's ReadFrom and so pass
// Write, and the cap, by.
type cappedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room < len(p) {
		c.overflow = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *cappedBuffer) Bytes() []byte { return c.buf.Bytes() }
