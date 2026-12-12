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
	"strings"
	"time"

	"diskyard/internal/store"
)

const defaultVerifyMaxSampleMB = 50

var readDataSubsetRe = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?%|[0-9]+/[0-9]+|[0-9]+[bBkKmMgGtT]?|unlimited)$`)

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
type backupVerifyDriver struct {
	store      *store.Store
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
	if subset != "" && !readDataSubsetRe.MatchString(subset) {
		return fmt.Errorf("backup.verify invalid readDataSubset %q", s.ReadDataSubset)
	}
	if s.MaxSampleMB < 0 {
		return errors.New("backup.verify maxSampleMB cannot be negative")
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
	pw := d.resolveResticPassword(ctx, jobID, repo, s.SecretName)

	defer func() {
		if pingURL == "" {
			return
		}
		ok := runErr == nil
		msg := summary
		if !ok {
			msg = sanitizeSecret(runErr.Error(), pw)
		}
		if pingErr := d.sendVerifyPing(ctx, pingURL, ok, msg); pingErr != nil {
			_, _ = fmt.Fprintf(logOut, "Ping notification warning: %v\n", pingErr)
		}
	}()

	extraEnv := []string{"RESTIC_REPOSITORY=" + repo}
	if pw != "" {
		extraEnv = append(extraEnv, "RESTIC_PASSWORD="+pw)
	}

	runner := d.runCmd
	if runner == nil {
		runner = execWatchTool
	}

	checkArgs := []string{"check"}
	if subset != "" {
		checkArgs = append(checkArgs, "--read-data-subset="+subset)
	}
	_, _ = fmt.Fprintf(logOut, "Running restic integrity check on %s", repo)
	if subset != "" {
		_, _ = fmt.Fprintf(logOut, " (read-data-subset=%s)", subset)
	}
	_, _ = fmt.Fprintln(logOut)

	checkOut, err := runner(ctx, "restic", checkArgs, extraEnv)
	if len(checkOut) > 0 {
		_, _ = fmt.Fprintf(logOut, "%s\n", strings.TrimSpace(sanitizeSecret(string(checkOut), pw)))
	}
	if err != nil {
		cleanErr := sanitizeSecret(err.Error(), pw)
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
		cleanErr := sanitizeSecret(err.Error(), pw)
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
	restoreArgs := []string{"restore", "latest", "--target", tmpDir, "--include", picked.Path}
	if _, err := runner(ctx, "restic", restoreArgs, extraEnv); err != nil {
		cleanErr := sanitizeSecret(err.Error(), pw)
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
	if picked.Size > 0 && nBytes != picked.Size {
		return "", fmt.Errorf("test-restored file %s size mismatch: got %d bytes, expected %d", picked.Path, nBytes, picked.Size)
	}

	digestPrefix := hex.EncodeToString(h.Sum(nil))[:12]
	summary = fmt.Sprintf("Verified repo integrity + test-restored %s (%d bytes, sha256:%s)", picked.Path, nBytes, digestPrefix)
	_, _ = fmt.Fprintf(logOut, "%s\n", summary)
	return summary, nil
}

func (d *backupVerifyDriver) resolveResticPassword(ctx context.Context, jobID, repo, secretName string) string {
	if d.store == nil {
		return ""
	}
	candidates := make([]string, 0, 5)
	if secretName != "" {
		candidates = append(candidates, secretName)
	}
	if jobID != "" {
		candidates = append(candidates, "job:"+jobID, "job:"+jobID+":secret")
	}
	if repo != "" {
		candidates = append(candidates, "backup_repo:"+repo, "restic:"+repo)
	}
	for _, key := range candidates {
		if b, err := d.store.GetSecret(ctx, key); err == nil && len(b) > 0 {
			return string(b)
		}
	}
	if repo != "" {
		if list, err := d.store.ListJobs(ctx); err == nil {
			for _, j := range list {
				if j.Kind != "backup.restic" {
					continue
				}
				var spec struct {
					Repo       string `json:"repo"`
					SecretName string `json:"secretName"`
				}
				if json.Unmarshal(j.Spec, &spec) == nil && spec.Repo == repo && spec.SecretName != "" {
					if b, err := d.store.GetSecret(ctx, spec.SecretName); err == nil && len(b) > 0 {
						return string(b)
					}
				}
			}
		}
	}
	return ""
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
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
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
