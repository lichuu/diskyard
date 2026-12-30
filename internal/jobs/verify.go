package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

const defaultVerifyMaxSampleMB = 50

var (
	readDataSubsetPctRe   = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?)%$`)
	readDataSubsetGroupRe = regexp.MustCompile(`^([0-9]+)/([0-9]+)$`)
	readDataSubsetSizeRe  = regexp.MustCompile(`^[1-9][0-9]*[kKmMgGtT]$`)
)

// validReadDataSubset accepts the forms restic understands: "n/t" with
// 1 <= n <= t, "x%" with 0 < x <= 100, or a size with its unit, such as "500M".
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

// redactAddress keeps only the server of a ping or report address: the rest
// is often its key.
func redactAddress(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "***"
	}
	return u.Scheme + "://" + u.Host + "/***"
}

// withoutAddress drops the address from an HTTP client's error, which ends
// up in logs: it can hold a key.
func withoutAddress(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// backupVerifySpec configures scheduled restic repository integrity checks and
// automatic random-file test restores.
type backupVerifySpec struct {
	Repo string `json:"repo"`
	// Engine is the program that reads the repository: "restic" (the
	// default) or "rustic", which only reads.
	Engine           string `json:"engine,omitempty"`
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

// backupVerifyDriver checks a restic repository and test-restores a random
// file of its latest snapshot. The check and the test restore run in the
// root agent, which can read root-owned local repositories; secret lookup,
// redaction and the ping stay here.
type backupVerifyDriver struct {
	store      *store.Store
	host       driver.Host
	httpClient *http.Client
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
	if err := domain.ValidateBackupEngine(s.Engine); err != nil {
		return fmt.Errorf("backup.verify: %w", err)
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
	// The parse error quotes the address, which can hold a key.
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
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
		return domain.HideRepoLoginIn(text, repo)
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

	program := domain.BackupEngineName(s.Engine)
	_, _ = fmt.Fprintf(logOut, "Running %s integrity check on %s", program, domain.HideRepoLogin(repo))
	if subset != "" {
		_, _ = fmt.Fprintf(logOut, " (read-data-subset=%s)", subset)
	}
	_, _ = fmt.Fprintln(logOut)

	var hostLog bytes.Buffer
	sum, err := d.host.VerifyBackup(ctx, repo, creds, s.Engine, subset, s.shouldVerifyRandomFile(), s.effectiveMaxSampleMB(), &hostLog)
	if text := strings.TrimSpace(clean(hostLog.String())); text != "" {
		_, _ = fmt.Fprintln(logOut, text)
	}
	if err != nil {
		cleanErr := clean(err.Error())
		_, _ = fmt.Fprintf(logOut, "%s%s verification failed: %s\n", strings.ToUpper(program[:1]), program[1:], cleanErr)
		return "", fmt.Errorf("%s verification failed: %s", program, cleanErr)
	}
	summary = clean(sum)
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

func (d *backupVerifyDriver) sendVerifyPing(ctx context.Context, pingURL string, ok bool, message string) error {
	targetURL := pingURL
	if !ok {
		u, err := url.Parse(pingURL)
		if err != nil {
			return errors.New("the ping address is not valid")
		}
		domain.AddFailPath(u)
		targetURL = u.String()
	}
	// Report failures even when the run itself was canceled or timed out.
	pingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pingCtx, http.MethodPost, targetURL, strings.NewReader(message))
	if err != nil {
		return errors.New("the ping address is not valid")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	client := d.httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return withoutAddress(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ping endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// sanitizeSecret hides secret in text. As in the agent, one shorter than 4
// characters stays: it is part of ordinary words, and the gaps in them would
// spoil the text and tell what it is.
func sanitizeSecret(text, secret string) string {
	if len(secret) < 4 {
		return text
	}
	return strings.ReplaceAll(text, secret, "[REDACTED]")
}
