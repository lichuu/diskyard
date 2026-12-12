package jobs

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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/driver"
	"diskyard/internal/store"
)

const defaultVerifyMaxSampleMB = 50

var (
	readDataSubsetPctRe   = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?)%$`)
	readDataSubsetGroupRe = regexp.MustCompile(`^([0-9]+)/([0-9]+)$`)
	readDataSubsetSizeRe  = regexp.MustCompile(`^[1-9][0-9]*[kKmMgGtT]?$`)
	repoUserinfoRe        = regexp.MustCompile(`(://)[^/@\s]+@`)
)

// validReadDataSubset accepts the forms restic understands: "n/t" with
// 1 <= n <= t, "x%" with 0 < x <= 100, or a size such as "500M".
func validReadDataSubset(v string) bool {
	if m := readDataSubsetPctRe.FindStringSubmatch(v); m != nil {
		pct, err := strconv.ParseFloat(m[1], 64)
		return err == nil && pct > 0 && pct <= 100
	}
	if m := readDataSubsetGroupRe.FindStringSubmatch(v); m != nil {
		n, err1 := strconv.Atoi(m[1])
		t, err2 := strconv.Atoi(m[2])
		return err1 == nil && err2 == nil && n >= 1 && n <= t
	}
	return readDataSubsetSizeRe.MatchString(v)
}

// redactRepo hides URL credentials (rest:https://user:pass@host/) in repository strings.
func redactRepo(repo string) string {
	return repoUserinfoRe.ReplaceAllString(repo, "${1}***@")
}

// backupVerifySpec configures scheduled restic repository integrity checks and
// automatic random-file test restores.
type backupVerifySpec struct {
	Repo             string `json:"repo"`
	ReadDataSubset   string `json:"readDataSubset,omitempty"`
	VerifyRandomFile *bool  `json:"verifyRandomFile,omitempty"`
	MaxSampleMB      int    `json:"maxSampleMB,omitempty"`
	PingURL          string `json:"pingUrl,omitempty"`
	SecretName       string `json:"secretName,omitempty"`
}

func (s backupVerifySpec) shouldVerifyRandomFile() bool {
	if s.VerifyRandomFile == nil {
		return true
	}
	return *s.VerifyRandomFile
}

func (s backupVerifySpec) effectiveMaxSampleMB() int {
	if s.MaxSampleMB <= 0 {
		return defaultVerifyMaxSampleMB
	}
	return s.MaxSampleMB
}

// verifyFileEntry is a candidate regular file from `restic ls --json latest`.
type verifyFileEntry struct {
	Path string
	Size int64
}

// backupVerifyDriver executes `restic check` (optionally with `--read-data-subset`)
// and optionally test-restores a randomly selected file from the latest snapshot
// into a private temporary directory, verifying its SHA-256 digest before cleanup.
//
// With a host the check and test restore run in the root agent, which can
// read root-owned local repositories; secret lookup, redaction and the ping
// stay here. Without one (tests) restic runs in this process.
type backupVerifyDriver struct {
	store      *store.Store
	host       driver.Host
	runCmd     func(ctx context.Context, binary string, args []string, extraEnv []string) ([]byte, error)
	randFn     func(int) int
	httpClient *http.Client
	mkTempDir  func() (string, error)
}

func (d *backupVerifyDriver) Kind() string { return "backup.verify" }

func (d *backupVerifyDriver) Validate(spec json.RawMessage) error {
	var s backupVerifySpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	for _, r := range s.Repo {
		if r < 0x20 || r == 0x7f {
			return errors.New("backup.verify repo contains control characters")
		}
	}
	repo := strings.TrimSpace(s.Repo)
	if repo == "" {
		return errors.New("backup.verify requires non-empty repo")
	}
	if strings.HasPrefix(repo, "-") {
		return errors.New("backup.verify repo cannot start with '-'")
	}
	subset := strings.TrimSpace(s.ReadDataSubset)
	if subset != "" && !validReadDataSubset(subset) {
		return fmt.Errorf("backup.verify invalid readDataSubset %q", s.ReadDataSubset)
	}
	if s.MaxSampleMB < 0 || s.MaxSampleMB > 1<<20 {
		return errors.New("backup.verify maxSampleMB must be between 0 and 1048576")
	}
	if s.SecretName != "" && !strings.HasPrefix(s.SecretName, "job:") && !strings.HasPrefix(s.SecretName, "restic:") {
		return errors.New("backup.verify secretName must reference a job or restic repository secret")
	}
	if err := validatePingURL(s.PingURL); err != nil {
		return err
	}
	return nil
}

func validatePingURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return errors.New("backup.verify pingUrl contains control characters")
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("backup.verify invalid pingUrl: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("backup.verify pingUrl must be a valid http or https URL")
	}
	return nil
}

func (d *backupVerifyDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (summary string, runErr error) {
	if err := d.Validate(spec); err != nil {
		return "", err
	}
	var s backupVerifySpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}

	repo := strings.TrimSpace(s.Repo)
	subset := strings.TrimSpace(s.ReadDataSubset)
	pingURL := strings.TrimSpace(s.PingURL)
	pw := resticRepoPassword(ctx, d.store, jobID, repo, s.SecretName)
	creds := RepoCredentials(ctx, d.store, "restic", repo, pw)
	secrets := credentialSecrets(creds, "restic", repo)
	clean := func(text string) string {
		for _, v := range secrets {
			text = sanitizeSecret(text, v)
		}
		return redactRepo(text)
	}

	defer func() {
		if pingURL == "" {
			return
		}
		ok := runErr == nil
		msg := summary
		if !ok {
			msg = clean(runErr.Error())
		}
		if pingErr := d.sendVerifyPing(ctx, pingURL, ok, msg); pingErr != nil {
			_, _ = fmt.Fprintf(logOut, "Ping notification warning: %v\n", pingErr)
		}
	}()

	_, _ = fmt.Fprintf(logOut, "Running restic integrity check on %s", redactRepo(repo))
	if subset != "" {
		_, _ = fmt.Fprintf(logOut, " (read-data-subset=%s)", subset)
	}
	_, _ = fmt.Fprintln(logOut)

	if d.host != nil {
		var hostLog bytes.Buffer
		sum, err := d.host.VerifyResticBackup(ctx, repo, creds, subset, s.shouldVerifyRandomFile(), s.effectiveMaxSampleMB(), &hostLog)
		if text := strings.TrimSpace(clean(hostLog.String())); text != "" {
			_, _ = fmt.Fprintln(logOut, text)
		}
		if err != nil {
			cleanErr := clean(err.Error())
			_, _ = fmt.Fprintf(logOut, "Restic verification failed: %s\n", cleanErr)
			return "", fmt.Errorf("restic verification failed: %s", cleanErr)
		}
		summary = clean(sum)
		_, _ = fmt.Fprintf(logOut, "%s\n", summary)
		return summary, nil
	}

	extraEnv := []string{"RESTIC_REPOSITORY=" + repo}
	if pw != "" {
		extraEnv = append(extraEnv, "RESTIC_PASSWORD="+pw)
	}
	extraEnv = append(extraEnv, plainCredentialEnv(creds)...)

	runner := d.runCmd
	if runner == nil {
		runner = execWatchTool
	}

	checkArgs := []string{"check"}
	if subset != "" {
		checkArgs = append(checkArgs, "--read-data-subset="+subset)
	}
	checkOut, err := runner(ctx, "restic", checkArgs, extraEnv)
	if len(checkOut) > 0 {
		_, _ = fmt.Fprintf(logOut, "%s\n", strings.TrimSpace(clean(string(checkOut))))
	}
	if err != nil {
		cleanErr := clean(err.Error())
		_, _ = fmt.Fprintf(logOut, "Restic check failed: %s\n", cleanErr)
		return "", fmt.Errorf("restic check failed: %s", cleanErr)
	}

	if !s.shouldVerifyRandomFile() {
		summary = "Verified repo integrity"
		if subset != "" {
			summary = fmt.Sprintf("Verified repo integrity (subset %s)", subset)
		}
		_, _ = fmt.Fprintf(logOut, "%s\n", summary)
		return summary, nil
	}

	maxMB := s.effectiveMaxSampleMB()
	maxBytes := int64(maxMB) * 1024 * 1024

	lsOut, err := runner(ctx, "restic", []string{"ls", "--json", "latest"}, extraEnv)
	if err != nil {
		cleanErr := clean(err.Error())
		_, _ = fmt.Fprintf(logOut, "Restic ls latest failed: %s\n", cleanErr)
		return "", fmt.Errorf("restic ls latest failed: %s", cleanErr)
	}

	picked, ok, err := pickRandomVerifyFile(lsOut, maxBytes, d.randFn)
	if err != nil {
		_, _ = fmt.Fprintf(logOut, "Failed to parse restic ls output: %v\n", err)
		return "", err
	}
	if !ok {
		summary = fmt.Sprintf("Verified repo integrity (no sample file <= %d MB in latest snapshot)", maxMB)
		_, _ = fmt.Fprintf(logOut, "%s\n", summary)
		return summary, nil
	}

	mkTemp := d.mkTempDir
	if mkTemp == nil {
		mkTemp = func() (string, error) {
			return os.MkdirTemp("", "diskyard-verify-*")
		}
	}
	tmpDir, err := mkTemp()
	if err != nil {
		return "", fmt.Errorf("create verify temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	_, _ = fmt.Fprintf(logOut, "Test-restoring sample file %s (%d bytes) from latest snapshot\n", picked.Path, picked.Size)
	// --verify makes restic re-read the restored file and check it against the
	// snapshot's SHA-256 content hashes; the include pattern is glob-escaped so
	// names containing *, ? or [ select exactly the sampled file.
	restoreArgs := []string{"restore", "latest", "--target", tmpDir, "--verify", "--include", escapeResticPattern(picked.Path)}
	if _, err := runner(ctx, "restic", restoreArgs, extraEnv); err != nil {
		cleanErr := clean(err.Error())
		_, _ = fmt.Fprintf(logOut, "Restic test restore failed: %s\n", cleanErr)
		return "", fmt.Errorf("restic test restore failed: %s", cleanErr)
	}

	restoredPath, err := safeRestoredFilePath(tmpDir, picked.Path)
	if err != nil {
		return "", err
	}
	fi, err := os.Lstat(restoredPath)
	if err != nil {
		return "", fmt.Errorf("test-restored file %s missing: %w", picked.Path, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("test-restored path %s is not a regular file", picked.Path)
	}

	f, err := os.Open(restoredPath)
	if err != nil {
		return "", fmt.Errorf("open test-restored file %s: %w", picked.Path, err)
	}
	h := sha256.New()
	nBytes, copyErr := io.Copy(h, f)
	closeErr := f.Close()
	if copyErr != nil {
		return "", fmt.Errorf("read test-restored file %s: %w", picked.Path, copyErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("close test-restored file %s: %w", picked.Path, closeErr)
	}
	if nBytes != picked.Size {
		return "", fmt.Errorf("test-restored file %s size mismatch: got %d bytes, expected %d", picked.Path, nBytes, picked.Size)
	}

	digestPrefix := hex.EncodeToString(h.Sum(nil))[:12]
	summary = fmt.Sprintf("Verified repo integrity + test-restored %s (%d bytes, sha256:%s)", picked.Path, nBytes, digestPrefix)
	_, _ = fmt.Fprintf(logOut, "%s\n", summary)
	return summary, nil
}

// resticRepoPassword resolves a restic repository password from, in order: the
// job's explicit secretName, the job's own "job:<id>:secret", the repository
// index "restic:<repo>", or the secret of a backup.restic job writing to repo.
func resticRepoPassword(ctx context.Context, st *store.Store, jobID, repo, secretName string) string {
	if st == nil {
		return ""
	}
	candidates := make([]string, 0, 3)
	if secretName != "" {
		candidates = append(candidates, secretName)
	}
	if jobID != "" {
		candidates = append(candidates, "job:"+jobID+":secret")
	}
	if repo != "" {
		candidates = append(candidates, "restic:"+repo)
	}
	for _, key := range candidates {
		if b, err := st.GetSecret(ctx, key); err == nil && len(b) > 0 {
			return string(b)
		}
	}
	if repo == "" {
		return ""
	}
	list, err := st.ListJobs(ctx)
	if err != nil {
		return ""
	}
	for _, j := range list {
		if j.Kind != "backup.restic" {
			continue
		}
		var spec struct {
			Repo       string `json:"repo"`
			SecretName string `json:"secretName"`
		}
		if json.Unmarshal(j.Spec, &spec) == nil && spec.Repo == repo && spec.SecretName != "" {
			if b, err := st.GetSecret(ctx, spec.SecretName); err == nil && len(b) > 0 {
				return string(b)
			}
		}
	}
	return ""
}

// escapeResticPattern escapes glob metacharacters so restic's --include
// matches the literal snapshot path.
func escapeResticPattern(p string) string {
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

func (d *backupVerifyDriver) sendVerifyPing(ctx context.Context, pingURL string, ok bool, message string) error {
	targetURL := pingURL
	if !ok {
		u, err := url.Parse(pingURL)
		if err != nil {
			return err
		}
		u.Path = strings.TrimRight(u.Path, "/") + "/fail"
		targetURL = u.String()
	}
	// Report failures even when the run itself was canceled or timed out.
	pingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pingCtx, http.MethodPost, targetURL, strings.NewReader(message))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	client := d.httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ping endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// pickRandomVerifyFile selects a random regular file <= maxBytes from the NDJSON
// output of `restic ls --json latest`.
func pickRandomVerifyFile(lsJSON []byte, maxBytes int64, randFn func(int) int) (verifyFileEntry, bool, error) {
	scanner := bufio.NewScanner(bytes.NewReader(lsJSON))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var candidates []verifyFileEntry
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var item struct {
			Type string `json:"type"`
			Path string `json:"path"`
			Size int64  `json:"size"`
		}
		if err := json.Unmarshal(line, &item); err != nil {
			return verifyFileEntry{}, false, fmt.Errorf("parse restic ls JSON line %d: %w", lineNo, err)
		}
		if item.Type != "file" {
			continue
		}
		if item.Path == "" || strings.ContainsRune(item.Path, 0) {
			continue
		}
		if hasDotDotSegment(item.Path) {
			continue
		}
		if item.Size < 0 {
			continue
		}
		if maxBytes > 0 && item.Size > maxBytes {
			continue
		}
		candidates = append(candidates, verifyFileEntry{
			Path: item.Path,
			Size: item.Size,
		})
	}
	if err := scanner.Err(); err != nil {
		return verifyFileEntry{}, false, fmt.Errorf("scan restic ls JSON: %w", err)
	}
	if len(candidates) == 0 {
		return verifyFileEntry{}, false, nil
	}
	if randFn == nil {
		randFn = cryptoRandIntn
	}
	idx := randFn(len(candidates)) % len(candidates)
	if idx < 0 {
		idx += len(candidates)
	}
	return candidates[idx], true, nil
}

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func safeRestoredFilePath(tmpDir, snapshotPath string) (string, error) {
	if hasDotDotSegment(snapshotPath) || strings.ContainsRune(snapshotPath, 0) {
		return "", fmt.Errorf("invalid snapshot file path %q", snapshotPath)
	}
	rel := strings.TrimLeft(filepath.Clean(snapshotPath), "/")
	if rel == "" || rel == "." {
		return "", fmt.Errorf("invalid snapshot file path %q", snapshotPath)
	}
	full := filepath.Join(tmpDir, rel)
	checkRel, err := filepath.Rel(tmpDir, full)
	if err != nil || checkRel == "." || checkRel == ".." || strings.HasPrefix(checkRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("restored path escapes temp directory: %q", snapshotPath)
	}
	return full, nil
}

func cryptoRandIntn(n int) int {
	if n <= 1 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

func sanitizeSecret(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "[REDACTED]")
}
