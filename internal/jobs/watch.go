package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

const defaultWatchMaxAgeHours = 48

// backupWatchSpec configures a read-only external backup freshness check.
type backupWatchSpec struct {
	Tool        string `json:"tool"` // "restic" | "borg" | "kopia" | "pbs"
	Repo        string `json:"repo"`
	MaxAgeHours int    `json:"maxAgeHours,omitempty"`
	SecretName  string `json:"secretName,omitempty"`
	// Host counts only snapshots made on this host (restic, Kopia), for a
	// repository several machines share.
	Host string `json:"host,omitempty"`
	// Namespace is the Proxmox Backup Server namespace to look in.
	Namespace string `json:"namespace,omitempty"`
	// BackupID counts only one PBS backup group, as type/id (host/nas, vm/101).
	BackupID string `json:"backupId,omitempty"`
}

// backupWatchDriver executes read-only snapshot freshness checks against
// external Restic, Borg, Kopia, or Proxmox Backup Server repositories.
//
// With a host the listing runs in the root agent (root-owned local
// repositories stay readable); parsing and the freshness rule stay here.
type backupWatchDriver struct {
	store  *store.Store
	host   driver.Host
	runCmd func(ctx context.Context, binary string, args []string, extraEnv []string) ([]byte, error)
	now    func() time.Time
}

func (d *backupWatchDriver) Kind() string { return "backup.watch" }

func (d *backupWatchDriver) Validate(spec json.RawMessage) error {
	var s backupWatchSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	switch s.Tool {
	case "restic", "borg", "kopia", "pbs":
	default:
		return fmt.Errorf("backup.watch unsupported tool %q (want restic, borg, kopia, or pbs)", s.Tool)
	}
	for _, r := range s.Repo {
		if r < 0x20 || r == 0x7f {
			return errors.New("backup.watch repo contains control characters")
		}
	}
	repo := strings.TrimSpace(s.Repo)
	if repo == "" {
		return errors.New("backup.watch requires non-empty repo")
	}
	if strings.HasPrefix(repo, "-") {
		return errors.New("backup.watch repo cannot start with '-'")
	}
	if s.MaxAgeHours < 0 {
		return errors.New("backup.watch maxAgeHours cannot be negative")
	}
	if s.Host != "" && (s.Tool != "restic" && s.Tool != "kopia" || !domain.WatchHostRe.MatchString(s.Host)) {
		return errors.New("backup.watch host filter applies to restic and kopia and must be a host name")
	}
	if s.Namespace != "" && (s.Tool != "pbs" || !domain.PBSNamespaceRe.MatchString(s.Namespace)) {
		return errors.New("backup.watch namespace applies to pbs and must be names separated by '/'")
	}
	if s.BackupID != "" && (s.Tool != "pbs" || !domain.PBSBackupIDRe.MatchString(s.BackupID)) {
		return errors.New("backup.watch backupId applies to pbs and must be type/id, such as host/nas or vm/101")
	}
	return validateRepoSecretName("backup.watch", s.SecretName)
}

func (d *backupWatchDriver) Run(ctx context.Context, _ string, spec json.RawMessage, logOut io.Writer) (string, error) {
	if err := d.Validate(spec); err != nil {
		return "", err
	}
	var s backupWatchSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	repo := strings.TrimSpace(s.Repo)
	maxAgeHours := s.MaxAgeHours
	if maxAgeHours <= 0 {
		maxAgeHours = defaultWatchMaxAgeHours
	}

	secret := ""
	if s.SecretName != "" && d.store != nil {
		if b, err := d.store.GetSecret(ctx, s.SecretName); err == nil {
			secret = string(b)
		}
	}
	if secret == "" && s.Tool == "restic" {
		secret = resticRepoPassword(ctx, d.store, "", repo, "")
	}
	creds := RepoCredentials(ctx, d.store, s.Tool, repo, secret)
	if err := missingWatchInputs(s.Tool, repo, creds); err != nil {
		return "", err
	}
	secrets := credentialSecrets(creds, s.Tool, repo)
	clean := func(text string) string {
		for _, v := range secrets {
			text = sanitizeSecret(text, v)
		}
		return redactRepo(text)
	}

	var (
		binary   string
		args     []string
		extraEnv []string
		parseFn  func([]byte) (time.Time, int, error)
	)
	switch s.Tool {
	case "restic":
		binary = "restic"
		args = []string{"snapshots", "--json"}
		extraEnv = append(extraEnv, "RESTIC_REPOSITORY="+repo)
		if secret != "" {
			extraEnv = append(extraEnv, "RESTIC_PASSWORD="+secret)
		}
		parseFn = parseResticSnapshotsJSON
	case "borg":
		binary = "borg"
		args = []string{"list", "--json", "--", repo}
		if secret != "" {
			extraEnv = append(extraEnv, "BORG_PASSPHRASE="+secret)
		}
		parseFn = parseBorgListJSON
	case "kopia":
		binary = "kopia"
		args = []string{"snapshot", "list", "--all", "--json"}
		if repo != "default" {
			args = append(args, "--config-file="+repo)
		}
		extraEnv = append(extraEnv, "KOPIA_CHECK_FOR_UPDATES=false")
		if secret != "" {
			extraEnv = append(extraEnv, "KOPIA_PASSWORD="+secret)
		}
		parseFn = parseKopiaSnapshotsJSON
	case "pbs":
		binary = "proxmox-backup-client"
		args = []string{"snapshot", "list", "--output-format=json", "--repository=" + repo}
		if secret != "" {
			extraEnv = append(extraEnv, "PBS_PASSWORD="+secret)
		}
		parseFn = parsePBSSnapshotsJSON
	default:
		return "", fmt.Errorf("unsupported backup watch tool %q", s.Tool)
	}

	displayRepo := redactRepo(repo)
	_, _ = fmt.Fprintf(logOut, "Watching %s repository %s (maxAgeHours=%d)\n", s.Tool, displayRepo, maxAgeHours)

	var raw []byte
	var err error
	if d.host != nil {
		var out string
		out, err = d.host.WatchExternalBackup(ctx, s.Tool, repo, creds, s.Namespace)
		raw = []byte(out)
	} else {
		runner := d.runCmd
		if runner == nil {
			runner = execWatchTool
		}
		if s.Namespace != "" {
			args = append(args, "--ns", s.Namespace)
		}
		raw, err = runner(ctx, binary, args, append(extraEnv, plainCredentialEnv(creds)...))
	}
	if err != nil {
		err = errors.New(clean(err.Error()))
		_, _ = fmt.Fprintf(logOut, "Command %s failed: %v\n", binary, err)
		return "", err
	}
	if s.Host != "" || s.BackupID != "" {
		if raw, err = filterWatchSnapshots(s.Tool, raw, s.Host, s.BackupID); err != nil {
			_, _ = fmt.Fprintf(logOut, "Failed to parse %s output: %v\n", s.Tool, err)
			return "", err
		}
		_, _ = fmt.Fprintf(logOut, "Counting only snapshots of %s\n", strings.TrimSpace(s.Host+" "+s.BackupID))
	}

	newest, count, err := parseFn(raw)
	if err != nil {
		_, _ = fmt.Fprintf(logOut, "Failed to parse %s output: %v\n", s.Tool, err)
		return "", err
	}

	nowFn := d.now
	if nowFn == nil {
		nowFn = time.Now
	}
	summary, err := evaluateWatchFreshness(s.Tool, displayRepo, newest, count, maxAgeHours, nowFn().UTC())
	if err != nil {
		_, _ = fmt.Fprintf(logOut, "Freshness check failed: %v\n", err)
		return "", err
	}
	_, _ = fmt.Fprintf(logOut, "%s\n", summary)
	return summary, nil
}

// evaluateWatchFreshness checks whether a watched repository has at least one
// snapshot and that the newest snapshot is within maxAgeHours of now.
func evaluateWatchFreshness(tool, repo string, newest time.Time, count int, maxAgeHours int, now time.Time) (string, error) {
	if maxAgeHours <= 0 {
		maxAgeHours = defaultWatchMaxAgeHours
	}
	if count == 0 || newest.IsZero() {
		return "", fmt.Errorf("%s repository %s has no snapshots", tool, repo)
	}
	age := now.Sub(newest)
	if age < 0 {
		age = 0
	}
	maxAge := time.Duration(maxAgeHours) * time.Hour
	if age > maxAge {
		return "", fmt.Errorf("%s backup overdue: newest snapshot is %.1fh old (max %dh, %d snapshot(s))",
			tool, age.Hours(), maxAgeHours, count)
	}
	return fmt.Sprintf("%s OK: %d snapshot(s), newest %.1fh ago (%s)",
		tool, count, age.Hours(), newest.UTC().Format(time.RFC3339)), nil
}

// parseResticSnapshotsJSON parses the JSON output of `restic snapshots --json`.
func parseResticSnapshotsJSON(raw []byte) (newest time.Time, count int, err error) {
	var snaps []struct {
		ID   string `json:"id"`
		Time string `json:"time"`
	}
	if err := json.Unmarshal(raw, &snaps); err != nil {
		return time.Time{}, 0, fmt.Errorf("parse restic snapshots JSON: %w", err)
	}
	if snaps == nil {
		return time.Time{}, 0, errors.New("invalid restic snapshots JSON: expected array")
	}
	for i, sn := range snaps {
		tsStr := strings.TrimSpace(sn.Time)
		if tsStr == "" {
			return time.Time{}, 0, fmt.Errorf("restic snapshot %d missing time", i)
		}
		t, err := parseBackupTimestamp(tsStr)
		if err != nil {
			return time.Time{}, 0, fmt.Errorf("restic snapshot %d time %q: %w", i, tsStr, err)
		}
		if t.After(newest) {
			newest = t
		}
	}
	return newest, len(snaps), nil
}

// parseBorgListJSON parses the JSON output of `borg list --json <repo>`.
func parseBorgListJSON(raw []byte) (newest time.Time, count int, err error) {
	var doc struct {
		Archives []struct {
			Name  string `json:"name"`
			Time  string `json:"time"`
			Start string `json:"start"`
		} `json:"archives"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return time.Time{}, 0, fmt.Errorf("parse borg list JSON: %w", err)
	}
	if doc.Archives == nil {
		return time.Time{}, 0, errors.New("invalid borg list JSON: missing archives array")
	}
	for i, a := range doc.Archives {
		tsStr := strings.TrimSpace(a.Time)
		if tsStr == "" {
			tsStr = strings.TrimSpace(a.Start)
		}
		if tsStr == "" {
			return time.Time{}, 0, fmt.Errorf("borg archive %d missing timestamp", i)
		}
		t, err := parseBackupTimestamp(tsStr)
		if err != nil {
			return time.Time{}, 0, fmt.Errorf("borg archive %d timestamp %q: %w", i, tsStr, err)
		}
		if t.After(newest) {
			newest = t
		}
	}
	return newest, len(doc.Archives), nil
}

// parseKopiaSnapshotsJSON parses the JSON output of `kopia snapshot list --all --json`.
func parseKopiaSnapshotsJSON(raw []byte) (newest time.Time, count int, err error) {
	var snaps []struct {
		ID        string `json:"id"`
		StartTime string `json:"startTime"`
		EndTime   string `json:"endTime"`
	}
	if err := json.Unmarshal(raw, &snaps); err != nil {
		return time.Time{}, 0, fmt.Errorf("parse kopia snapshots JSON: %w", err)
	}
	if snaps == nil {
		return time.Time{}, 0, errors.New("invalid kopia snapshots JSON: expected array")
	}
	for i, sn := range snaps {
		tsStr := strings.TrimSpace(sn.EndTime)
		if tsStr == "" {
			tsStr = strings.TrimSpace(sn.StartTime)
		}
		if tsStr == "" {
			return time.Time{}, 0, fmt.Errorf("kopia snapshot %d missing timestamp", i)
		}
		t, err := parseBackupTimestamp(tsStr)
		if err != nil {
			return time.Time{}, 0, fmt.Errorf("kopia snapshot %d timestamp %q: %w", i, tsStr, err)
		}
		if t.After(newest) {
			newest = t
		}
	}
	return newest, len(snaps), nil
}

// parsePBSSnapshotsJSON parses the JSON output of
// `proxmox-backup-client snapshot list --output-format=json`.
func parsePBSSnapshotsJSON(raw []byte) (newest time.Time, count int, err error) {
	var snaps []struct {
		BackupType string          `json:"backup-type"`
		BackupID   string          `json:"backup-id"`
		BackupTime json.RawMessage `json:"backup-time"`
	}
	if err := json.Unmarshal(raw, &snaps); err != nil {
		return time.Time{}, 0, fmt.Errorf("parse PBS snapshots JSON: %w", err)
	}
	if snaps == nil {
		return time.Time{}, 0, errors.New("invalid PBS snapshots JSON: expected array")
	}
	for i, sn := range snaps {
		if len(bytes.TrimSpace(sn.BackupTime)) == 0 {
			return time.Time{}, 0, fmt.Errorf("PBS snapshot %d missing backup-time", i)
		}
		t, err := parsePBSTimestamp(sn.BackupTime)
		if err != nil {
			return time.Time{}, 0, fmt.Errorf("PBS snapshot %d backup-time: %w", i, err)
		}
		if t.After(newest) {
			newest = t
		}
	}
	return newest, len(snaps), nil
}

func parseBackupTimestamp(raw string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported timestamp format %q", raw)
}

func parsePBSTimestamp(raw json.RawMessage) (time.Time, error) {
	var unixSec int64
	if err := json.Unmarshal(raw, &unixSec); err == nil {
		if unixSec <= 0 {
			return time.Time{}, fmt.Errorf("non-positive unix timestamp %d", unixSec)
		}
		return time.Unix(unixSec, 0).UTC(), nil
	}
	var unixFloat float64
	if err := json.Unmarshal(raw, &unixFloat); err == nil {
		if math.IsNaN(unixFloat) || math.IsInf(unixFloat, 0) || unixFloat <= 0 {
			return time.Time{}, fmt.Errorf("invalid unix timestamp %v", unixFloat)
		}
		sec, frac := math.Modf(unixFloat)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC(), nil
	}
	var tsStr string
	if err := json.Unmarshal(raw, &tsStr); err == nil && strings.TrimSpace(tsStr) != "" {
		return parseBackupTimestamp(strings.TrimSpace(tsStr))
	}
	return time.Time{}, fmt.Errorf("invalid backup-time value %s", string(raw))
}

var watchToolDirs = []string{
	"/usr/sbin",
	"/usr/bin",
	"/sbin",
	"/bin",
	"/usr/local/sbin",
	"/usr/local/bin",
}

func findWatchBinary(name string) string {
	switch name {
	case "restic", "borg", "kopia", "proxmox-backup-client":
	default:
		return ""
	}
	for _, dir := range watchToolDirs {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func execWatchTool(ctx context.Context, binary string, args []string, extraEnv []string) ([]byte, error) {
	binPath := findWatchBinary(binary)
	if binPath == "" {
		return nil, fmt.Errorf("%s binary not installed in standard system paths", binary)
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Stdin = nil
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if len(errMsg) > 400 {
			errMsg = errMsg[:400] + "..."
		}
		if errMsg != "" {
			return nil, fmt.Errorf("%s exited with error: %w (%s)", binary, err, errMsg)
		}
		return nil, fmt.Errorf("%s exited with error: %w", binary, err)
	}
	return stdout.Bytes(), nil
}

// filterWatchSnapshots keeps the snapshots of one host (restic, Kopia) or
// one PBS backup group, so a repository shared by several machines is
// judged by this one's backups only.
func filterWatchSnapshots(tool string, raw []byte, host, backupID string) ([]byte, error) {
	var list []map[string]any
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse %s snapshots JSON: %w", tool, err)
	}
	str := func(v any) string { s, _ := v.(string); return s }
	kept := make([]map[string]any, 0, len(list))
	for _, sn := range list {
		ok := true
		switch tool {
		case "restic":
			ok = host == "" || strings.EqualFold(str(sn["hostname"]), host)
		case "kopia":
			src, _ := sn["source"].(map[string]any)
			ok = host == "" || strings.EqualFold(str(src["host"]), host)
		case "pbs":
			ok = backupID == "" || str(sn["backup-type"])+"/"+str(sn["backup-id"]) == backupID
		}
		if ok {
			kept = append(kept, sn)
		}
	}
	return json.Marshal(kept)
}

// missingWatchInputs names what a watch needs and does not have, instead
// of letting the tool fail with its own message (or prompt for input).
// Borg and Kopia repositories can be unencrypted or keep their password
// in their own config, so only restic's password is always required.
func missingWatchInputs(tool, repo string, creds domain.RepoCredentials) error {
	var missing []string
	if tool == "restic" && creds.Password == "" {
		missing = append(missing, "repository password")
	}
	missing = append(missing, domain.MissingRequiredCredentials(tool, repo, creds.Env)...)
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("cannot check %s repository %s: %s not set (Protection -> the job's Edit, or Backups -> Storage credentials)", tool, redactRepo(repo), strings.Join(missing, ", "))
}
