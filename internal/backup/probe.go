package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"diskyard/internal/system"
)

// Runner is what the prober needs from the host: whether a tool is installed,
// and running it with an environment. system.ExecRunner is one.
type Runner interface {
	Has(tool string) bool
	system.EnvRunner
}

// checkTimeout bounds one backup's listing.
const checkTimeout = 3 * time.Minute

// Prober reads one backup repository at a time.
type Prober struct {
	Runner Runner
	// CacheDir is restic's cache (RESTIC_CACHE_DIR), a directory under
	// diskyard's state directory, so restic does not use root's ~/.cache.
	// Required for restic backups.
	CacheDir string
	// BorgDir is borg's home (BORG_BASE_DIR), a directory under diskyard's
	// state directory. borg keeps its config, cache, security records and
	// key files under the home directory, which the service cannot write
	// (ProtectHome). Required for borg backups.
	BorgDir string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (p *Prober) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

var toolFor = map[string]string{KindRestic: "restic", KindBorg: "borg", KindPBS: "proxmox-backup-client"}

// commandFor is the complete set of commands this package runs. Each only
// lists snapshots and none writes to or locks the repository:
//   - restic: --no-lock, because a plain "snapshots" writes a lock file into
//     the repository, and fails on append-only or no-delete keys.
//   - borg: --bypass-lock, so no lock is created; --lock-wait 1 only matters
//     if a borg version ignores it. The repository follows "--".
//   - proxmox-backup-client: "snapshot list" is a read over the API.
//
// The repository always follows a flag that takes a value, or "--".
func commandFor(c Config) (tool string, args []string) {
	switch c.Kind {
	case KindRestic:
		args = []string{"--repo", c.Repository, "--no-lock", "--json", "snapshots"}
		if c.Host != "" {
			args = append(args, "--host", c.Host)
		}
		return "restic", args
	case KindBorg:
		return "borg", []string{"list", "--json", "--bypass-lock", "--lock-wait", "1", "--last", "50", "--", c.Repository}
	case KindPBS:
		args = []string{"snapshot", "list", "--output-format", "json", "--repository", c.Repository}
		if c.Namespace != "" {
			args = append(args, "--ns", c.Namespace)
		}
		return "proxmox-backup-client", args
	}
	return "", nil
}

// Check reads one backup and reports its state. It never returns an error:
// every failure is a Status with state failed or unknown.
//
// s is a named result so the deferred redaction applies to what is returned.
func (p *Prober) Check(ctx context.Context, c Config) (s Status) {
	s = Status{Name: c.Name, Kind: c.Kind, Repository: c.Repository, MaxAgeHours: c.MaxAgeHours}
	if s.MaxAgeHours == 0 {
		s.MaxAgeHours = DefaultMaxAgeHours
	}
	var secrets []string
	defer func() {
		t := p.now()
		s.CheckedAt = &t
		s.Error = redact(s.Error, secrets)
		s.Summary = redact(s.Summary, secrets)
		// What the tool listed is output too.
		if snap := s.LastSnapshot; snap != nil && len(secrets) > 0 {
			snap.ID = redact(snap.ID, secrets)
			snap.Host = redact(snap.Host, secrets)
			for i := range snap.Paths {
				snap.Paths[i] = redact(snap.Paths[i], secrets)
			}
		}
	}()
	tool, args := commandFor(c)
	if tool == "" {
		fail(&s, fmt.Sprintf("kind %q is not supported", c.Kind))
		return s
	}
	if !p.Runner.Has(tool) {
		s.State = StateUnknown
		s.missingTool = tool
		s.Summary = fmt.Sprintf("%s is not installed on this server, so this backup cannot be checked; install it to see this backup's state.", tool)
		return s
	}
	var env []string
	if c.Kind == KindBorg {
		if !filepath.IsAbs(p.BorgDir) {
			fail(&s, "no directory is set for borg (an internal setup error)")
			return s
		}
		// borg's own questions are answered no without a prompt; first, so
		// an env file that says yes is the person's explicit choice.
		env = append(env, borgAnswers...)
	}
	if c.EnvFile != "" {
		vars, err := readEnvFile(c.EnvFile)
		if err != nil {
			fail(&s, err.Error())
			return s
		}
		for _, v := range vars {
			env = append(env, v.Name+"="+v.Value)
			secrets = append(secrets, v.Value)
		}
	}
	if c.Kind == KindRestic {
		if !filepath.IsAbs(p.CacheDir) {
			fail(&s, "no cache directory is set for restic (an internal setup error)")
			return s
		}
		// Last, so it wins over a RESTIC_CACHE_DIR in the env file.
		env = append(env, "RESTIC_CACHE_DIR="+p.CacheDir)
	}
	if c.Kind == KindBorg {
		// Last, so it wins over a BORG_BASE_DIR in the env file.
		env = append(env, "BORG_BASE_DIR="+p.BorgDir)
	}
	res, err := p.Runner.RunEnv(ctx, tool, args, env, checkTimeout)
	if err != nil {
		fail(&s, err.Error())
		return s
	}
	if res.Code != 0 {
		msg := stderrMessage(res.Stderr)
		if msg == "" {
			msg = "no message"
		}
		msg = fmt.Sprintf("%s exited with status %d: %s", tool, res.Code, strings.TrimSuffix(msg, "."))
		if advice := p.adviceFor(c.Kind, res.Stderr); advice != "" {
			msg += ". " + advice
		}
		fail(&s, msg)
		return s
	}
	var snap *Snapshot
	var count int
	switch c.Kind {
	case KindRestic:
		snap, count, err = parseRestic(res.Stdout)
		s.CoverageKnown = true
	case KindBorg:
		snap, count, err = parseBorg(res.Stdout)
	case KindPBS:
		snap, count, err = parsePBS(res.Stdout, c.BackupID)
	}
	if err != nil {
		s.CoverageKnown = false
		fail(&s, fmt.Sprintf("could not read the output of %s: %v", tool, err))
		return s
	}
	s.LastSnapshot, s.SnapshotCount = snap, count
	if snap == nil {
		s.CoverageKnown = false
	}
	judge(&s, p.now())
	return s
}

// borgAnswers answer the two questions borg asks before reading a
// repository its security records do not vouch for. Both default to no:
//   - an unencrypted repository borg has not seen (from diskyard's own
//     BORG_BASE_DIR, that is every unencrypted one at its first check). A
//     yes for everyone would let an unencrypted repository put in place of
//     an encrypted one, under a new id, report fresh backups that were
//     never made, which the encrypted one's key would otherwise refuse.
//   - a repository seen before at another address.
//
// The person says yes, for one backup, in its env file; the failure says
// how (adviceFor). Without these borg would ask on stdin, which is empty,
// and abort the same way, but only by accident of how it reads its answer.
var borgAnswers = []string{"BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=no", "BORG_RELOCATED_REPO_ACCESS_IS_OK=no"}

// adviceFor says what to do about a refusal a tool explains badly by itself,
// or "" when stderr is not one of them.
func (p *Prober) adviceFor(kind, stderr string) string {
	switch kind {
	case KindBorg:
		switch {
		case strings.Contains(stderr, "previously unknown unencrypted repository") || strings.Contains(stderr, "Cache initialization aborted"):
			return "This repository is not encrypted, and borg reads an unencrypted repository it has not seen before only when told to. " +
				"If it is meant to be unencrypted, add BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes to this backup's env file; " +
				"if it should be encrypted, this is not the repository you expect, so check it"
		case strings.Contains(stderr, "previously located at") || strings.Contains(stderr, "Repository access aborted"):
			return "borg has read this repository at another address before. " +
				"If it moved on purpose, add BORG_RELOCATED_REPO_ACCESS_IS_OK=yes to this backup's env file until a check passes, then remove it; " +
				"otherwise check the repository address"
		case strings.Contains(stderr, "No key file for repository"):
			return "This repository's key is kept in a key file, and diskyard's borg directory (" + p.BorgDir + ") has none. " +
				"Export the key where the backups are made (borg key export), keep the copy outside any home directory and readable only by root, " +
				"and set BORG_KEY_FILE to its path in this backup's env file"
		}
	case KindPBS:
		if strings.Contains(stderr, "certificate validation failed") || strings.Contains(stderr, "fingerprint") {
			return "proxmox-backup-client does not trust the server's certificate. " +
				"Set PBS_FINGERPRINT to the server's certificate fingerprint in this backup's env file (the server's dashboard shows it under Show Fingerprint); " +
				"a fingerprint accepted earlier at a prompt is kept in root's home directory, which the diskyard service cannot read"
		}
	}
	return ""
}

func fail(s *Status, msg string) {
	s.State = StateFailed
	s.Error = msg
	s.Summary = "Could not check this backup: " + strings.TrimSuffix(msg, ".") + "."
}

// stderrMessage returns the first few lines of a tool's error output. Newer
// restic prints errors as JSON lines with a "message"; those are unwrapped.
func stderrMessage(stderr string) string {
	var lines []string
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "{") {
			var m struct {
				Message string `json:"message"`
			}
			if json.Unmarshal([]byte(line), &m) == nil && m.Message != "" {
				line = m.Message
			}
		}
		lines = append(lines, line)
		if len(lines) == 3 {
			break
		}
	}
	msg := strings.Join(lines, "; ")
	if len(msg) > 400 {
		msg = msg[:400] + "..."
	}
	return strings.ToValidUTF8(msg, "?")
}

// redact replaces every secret value that appears in s. Longer values go
// first so one secret containing another is removed whole.
func redact(s string, secrets []string) string {
	vals := make([]string, 0, len(secrets))
	for _, v := range secrets {
		if v != "" {
			vals = append(vals, v)
		}
	}
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return s
}

// Output parsing. Each listing is decoded as a stream: one snapshot at a time
// is decoded and only the newest and a count are kept. Anything that is not
// the expected shape is an error, never an empty list.

const maxFieldLen = 512

var shortIDRe = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

// clip keeps a tool-supplied string to a sane length and valid UTF-8.
func clip(s string) string {
	if len(s) > maxFieldLen {
		s = s[:maxFieldLen]
	}
	return strings.ToValidUTF8(s, "?")
}

// eachInArray calls fn with the decoder positioned at each element of the
// JSON array that dec is about to read.
func eachInArray(dec *json.Decoder, fn func() error) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := t.(json.Delim); !ok || d != '[' {
		return errors.New("expected a list")
	}
	for dec.More() {
		if err := fn(); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing ]
		return err
	}
	return nil
}

// endOfInput fails if anything but white space follows the value just read.
func endOfInput(dec *json.Decoder) error {
	_, err := dec.Token()
	switch {
	case err == nil:
		return errors.New("unexpected data after the listing")
	case errors.Is(err, io.EOF):
		return nil
	}
	return err
}

// skipValue reads and discards the next JSON value.
func skipValue(dec *json.Decoder) error {
	depth := 0
	for {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := t.(json.Delim); ok {
			if d == '[' || d == '{' {
				depth++
			} else {
				depth--
			}
		}
		if depth == 0 {
			return nil
		}
	}
}

// newer reports whether t should replace the newest seen so far; on a tie the
// later entry wins, as tools list oldest first.
func newer(cur *Snapshot, t time.Time) bool { return cur == nil || !t.Before(cur.Time) }

// restic --json snapshots: a list of snapshot objects.
func parseRestic(out string) (*Snapshot, int, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	var latest *Snapshot
	count := 0
	err := eachInArray(dec, func() error {
		var r struct {
			Time     string   `json:"time"`
			Hostname string   `json:"hostname"`
			Paths    []string `json:"paths"`
			ID       string   `json:"id"`
			ShortID  string   `json:"short_id"`
			Summary  *struct {
				TotalBytesProcessed *int64 `json:"total_bytes_processed"`
			} `json:"summary"`
		}
		if err := dec.Decode(&r); err != nil {
			return err
		}
		t, err := time.Parse(time.RFC3339Nano, r.Time)
		if err != nil {
			return fmt.Errorf("snapshot %d has no readable time", count+1)
		}
		count++
		if !newer(latest, t) {
			return nil
		}
		id := r.ShortID
		if !shortIDRe.MatchString(id) {
			id = r.ID
			if len(id) > 8 {
				id = id[:8]
			}
		}
		s := &Snapshot{ID: clip(id), Time: t.UTC(), Host: clip(r.Hostname), Paths: []string{}}
		for _, p := range r.Paths {
			s.Paths = append(s.Paths, strings.ToValidUTF8(p, "?"))
		}
		if r.Summary != nil && r.Summary.TotalBytesProcessed != nil && *r.Summary.TotalBytesProcessed >= 0 {
			n := *r.Summary.TotalBytesProcessed
			s.SizeBytes = &n
		}
		latest = s
		return nil
	})
	if err == nil {
		err = endOfInput(dec)
	}
	if err != nil {
		return nil, 0, err
	}
	return latest, count, nil
}

// borg list --json: {"archives": [...], "encryption": {...}, "repository": {...}}.
func parseBorg(out string) (*Snapshot, int, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	t, err := dec.Token()
	if err != nil {
		return nil, 0, err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return nil, 0, errors.New("expected an object")
	}
	var latest *Snapshot
	count := 0
	sawArchives := false
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, 0, err
		}
		key, _ := kt.(string)
		if key != "archives" {
			if err := skipValue(dec); err != nil {
				return nil, 0, err
			}
			continue
		}
		if sawArchives {
			return nil, 0, errors.New("archives listed twice")
		}
		sawArchives = true
		err = eachInArray(dec, func() error {
			var a struct {
				ID   string `json:"id"`
				Time string `json:"time"`
			}
			if err := dec.Decode(&a); err != nil {
				return err
			}
			at, err := parseBorgTime(a.Time)
			if err != nil {
				return fmt.Errorf("archive %d has no readable time", count+1)
			}
			count++
			if !newer(latest, at) {
				return nil
			}
			id := a.ID
			if len(id) > 8 {
				id = id[:8]
			}
			latest = &Snapshot{ID: clip(id), Time: at.UTC(), Paths: []string{}}
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing }
		return nil, 0, err
	}
	if err := endOfInput(dec); err != nil {
		return nil, 0, err
	}
	if !sawArchives {
		return nil, 0, errors.New("no archive list in the output")
	}
	return latest, count, nil
}

// parseBorgTime reads borg's timestamps: borg 1.x prints local time without
// an offset ("2006-01-02T15:04:05.000000"); an offset is accepted too.
func parseBorgTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.ParseInLocation("2006-01-02T15:04:05.999999999", s, time.Local)
}

// proxmox-backup-client snapshot list --output-format json: a list of
// {"backup-type", "backup-id", "backup-time" (Unix seconds), "size", ...}.
// A non-empty group ("type/id") counts only that group's snapshots; the
// others are still read, so a malformed listing still fails.
func parsePBS(out, group string) (*Snapshot, int, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	var latest *Snapshot
	count := 0
	err := eachInArray(dec, func() error {
		var r struct {
			Type string `json:"backup-type"`
			ID   string `json:"backup-id"`
			Time *int64 `json:"backup-time"`
			Size *int64 `json:"size"`
		}
		if err := dec.Decode(&r); err != nil {
			return err
		}
		// Year 1970 to 9999; anything else is not a real backup time.
		if r.Time == nil || *r.Time < 0 || *r.Time > 253402300799 {
			return fmt.Errorf("snapshot %d has no readable time", count+1)
		}
		if group != "" && r.Type+"/"+r.ID != group {
			return nil
		}
		count++
		t := time.Unix(*r.Time, 0).UTC()
		if !newer(latest, t) {
			return nil
		}
		s := &Snapshot{
			ID:    clip(r.Type + "/" + r.ID + "/" + t.Format(time.RFC3339)),
			Time:  t,
			Host:  clip(r.ID),
			Paths: []string{},
		}
		if r.Size != nil && *r.Size >= 0 {
			n := *r.Size
			s.SizeBytes = &n
		}
		latest = s
		return nil
	})
	if err == nil {
		err = endOfInput(dec)
	}
	if err != nil {
		return nil, 0, err
	}
	return latest, count, nil
}
