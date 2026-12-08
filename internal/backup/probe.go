package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
	// KopiaDir is kopia's directory under diskyard's state directory: each
	// kopia backup's cache is KopiaDir/cache/<name> and kopia's logs go to
	// KopiaDir/logs, as its defaults are under the home directory, which
	// the service cannot write. Required for kopia backups.
	KopiaDir string
	// HostPath maps a path on the host to the file diskyard opens for it
	// (the fake host's directory in dev mode); nil means unchanged. Only
	// the kopia config file check uses it: the tool is given the path as
	// configured.
	HostPath func(string) string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (p *Prober) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

var toolFor = map[string]string{KindRestic: "restic", KindBorg: "borg", KindPBS: "proxmox-backup-client", KindKopia: "kopia"}

// commandFor is the complete set of commands this package runs. Each only
// lists snapshots and none writes to or locks the repository:
//   - restic: --no-lock, because a plain "snapshots" writes a lock file into
//     the repository, and fails on append-only or no-delete keys.
//   - borg: --bypass-lock, so no lock is created; --lock-wait 1 only matters
//     if a borg version ignores it. The repository follows "--".
//   - proxmox-backup-client: "snapshot list" is a read over the API.
//   - kopia: "snapshot list" opens the repository without a write session,
//     so kopia neither writes to it nor runs maintenance. --all lists every
//     user's and host's snapshots; the host filter is applied in parsing.
//     The repository is the config file "kopia repository connect" wrote.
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
	case KindKopia:
		return "kopia", []string{"--config-file", c.Repository, "snapshot", "list", "--all", "--json"}
	}
	return "", nil
}

// kopiaEnv is set after the env file's variables, so the env file cannot
// change any of it: kopia's cache and logs stay in diskyard's directory, it
// never asks GitHub for updates (which would also write an update-info file
// beside the config file), never uses a keyring or stores a password, never
// sends the repository's error notifications about a failed check, and never
// writes its session log into the repository. Colour is off so no escape
// codes reach an error message.
func kopiaEnv(dir, name string) []string {
	return []string{
		"KOPIA_CHECK_FOR_UPDATES=false",
		"KOPIA_USE_KEYRING=false",
		"KOPIA_PERSIST_CREDENTIALS_ON_CONNECT=false",
		"KOPIA_SEND_ERROR_NOTIFICATIONS=never",
		"KOPIA_DISABLE_REPOSITORY_LOG=true",
		"KOPIA_DISABLE_COLOR=true",
		"KOPIA_CACHE_DIRECTORY=" + filepath.Join(dir, "cache", strings.ToLower(name)),
		"KOPIA_LOG_DIR=" + filepath.Join(dir, "logs"),
		"KOPIA_LOG_DIR_MAX_FILES=100",
		"KOPIA_CONTENT_LOG_DIR_MAX_FILES=100",
	}
}

// checkKopiaConfig fails unless the kopia config file is there and is a
// regular file, before kopia runs: kopia says "repository is not connected"
// for a missing file, and would wait on a FIFO put in its place.
func (p *Prober) checkKopiaConfig(path string) error {
	real := path
	if p.HostPath != nil {
		real = p.HostPath(path)
	}
	fi, err := os.Stat(real)
	hint := ""
	if under(path, "/root") || under(path, "/home") || under(path, "/run/user") {
		hint = "; the diskyard service cannot see files under /root, /home or /run/user, so keep it in /etc/diskyard"
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("the Kopia config file %s does not exist; connect the repository once with kopia repository connect, adding --config-file %s%s", path, path, hint)
	case err != nil:
		return fmt.Errorf("could not read the Kopia config file %s: %s%s", path, errText(err), hint)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("the Kopia config file %s is not a regular file", path)
	}
	return nil
}

func under(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

// errText is an error's own reason without the path os puts before it.
func errText(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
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
			// The ids are matched whole, before shortening: a secret echoed
			// as an id must not leak its first characters through ID.
			if redact(snap.full, secrets) != snap.full {
				snap.ID = "[redacted]"
			}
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
	if c.Kind == KindKopia {
		if !filepath.IsAbs(p.KopiaDir) {
			fail(&s, "no directory is set for kopia (an internal setup error)")
			return s
		}
		if err := p.checkKopiaConfig(c.Repository); err != nil {
			fail(&s, err.Error())
			return s
		}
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
	if c.Kind == KindKopia {
		env = append(env, kopiaEnv(p.KopiaDir, c.Name)...)
	}
	res, err := p.Runner.RunEnv(ctx, tool, args, env, checkTimeout)
	if err != nil {
		// A tool stopped at the timeout may have said why it was still
		// going: restic retries a storage that refuses it for many minutes,
		// printing the reason each time.
		msg := strings.TrimSuffix(err.Error(), ".")
		if tail := stderrTail(res.Stderr); tail != "" {
			msg += ". The last it printed: " + strings.TrimSuffix(tail, ".")
			if c.Kind == KindRestic && strings.Contains(res.Stderr, "returned error, retrying after") {
				msg += ". restic retries for a long time when the repository's storage refuses it, so check the credentials and address in this backup's env file"
			}
		}
		fail(&s, msg)
		return s
	}
	if res.Code != 0 {
		msg := stderrMessage(res.Stderr)
		if msg == "" {
			msg = "no message"
		}
		msg = fmt.Sprintf("%s exited with status %d: %s", tool, res.Code, strings.TrimSuffix(msg, "."))
		if advice := p.adviceFor(c, res.Stderr); advice != "" {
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
	case KindKopia:
		snap, count, err = parseKopia(res.Stdout, c.Host, time.Duration(s.MaxAgeHours)*time.Hour)
		s.CoverageKnown = true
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
func (p *Prober) adviceFor(c Config, stderr string) string {
	switch c.Kind {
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
	case KindKopia:
		// Matched on kopia's own wording, which it prints after
		// "open repository: ". The order matters: a wrong password is also
		// a failure to get the password right.
		switch {
		case strings.Contains(stderr, "invalid repository password"):
			return "The password does not open this repository. Set KOPIA_PASSWORD in this backup's env file to the repository's password"
		case strings.Contains(stderr, "get password"):
			return "kopia was given no password and cannot ask for one. Set KOPIA_PASSWORD in this backup's env file to the repository's password"
		case strings.Contains(stderr, "repository is not connected") || strings.Contains(stderr, "not connected to a repository"):
			return "There is no Kopia connection at " + c.Repository + ". Connect the repository once with kopia repository connect, adding --config-file " + c.Repository + ", then check again"
		case strings.Contains(stderr, "error loading config file") || strings.Contains(stderr, "error decoding config json"):
			return "kopia could not read " + c.Repository + " as its config file. Point repository at the file kopia repository connect --config-file wrote, readable by root and outside /root and /home"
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

// ansiRe matches a terminal control sequence, which restic writes to
// clear its progress line.
var ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

// stderrTail is stderrMessage for the end of a tool's error output, for
// one stopped before it finished: its last two lines, unwrapped from JSON,
// without terminal control sequences, at most 400 bytes.
func stderrTail(stderr string) string {
	var lines []string
	for _, line := range strings.Split(ansiRe.ReplaceAllString(stderr, ""), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > 2 {
		lines = lines[len(lines)-2:]
	}
	return stderrMessage(strings.Join(lines, "\n"))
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
		s := &Snapshot{ID: clip(id), Time: t.UTC(), Host: clip(r.Hostname), Paths: []string{}, full: r.ID + "\n" + r.ShortID}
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
			latest = &Snapshot{ID: clip(id), Time: at.UTC(), Paths: []string{}, full: a.ID}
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

// kopia snapshot list --all --json: a list of snapshot manifests,
//
//	{"id", "source": {"host", "userName", "path"}, "startTime", "endTime",
//	 "stats": {"totalSize", ...}, "rootEntry": {"summ": {"size", ...}},
//	 "incomplete": "<reason>", ...}
//
// one per snapshot of each source (one directory of one user on one host).
// Unknown fields are ignored and missing ones tolerated, but a complete
// snapshot without a readable time fails the listing. A snapshot kopia marks
// incomplete (a checkpoint of an interrupted run) is neither counted nor
// the newest. A non-empty host counts only that host's snapshots (compared
// ignoring case); the others are still read, so a malformed listing fails.
//
// Kopia snapshots one directory at a time, so the newest snapshot holds one
// path. Paths are those of every source whose own newest snapshot is within
// maxAge before the newest snapshot of all: what the latest run backed up,
// without a directory backed up long ago and since retired.
func parseKopia(out, host string, maxAge time.Duration) (*Snapshot, int, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	var latest *Snapshot
	count := 0
	sources := map[string]time.Time{} // path -> newest complete snapshot
	n := 0
	err := eachInArray(dec, func() error {
		n++
		var r struct {
			ID     string `json:"id"`
			Source struct {
				Host string `json:"host"`
				Path string `json:"path"`
			} `json:"source"`
			StartTime  string          `json:"startTime"`
			EndTime    string          `json:"endTime"`
			Incomplete json.RawMessage `json:"incomplete"`
			Stats      *struct {
				TotalSize *int64 `json:"totalSize"`
			} `json:"stats"`
			RootEntry *struct {
				Summ *struct {
					Size *int64 `json:"size"`
				} `json:"summ"`
			} `json:"rootEntry"`
		}
		if err := dec.Decode(&r); err != nil {
			return err
		}
		if kopiaIncomplete(r.Incomplete) {
			return nil
		}
		t, err := time.Parse(time.RFC3339Nano, r.StartTime)
		if err != nil {
			if t, err = time.Parse(time.RFC3339Nano, r.EndTime); err != nil {
				return fmt.Errorf("snapshot %d has no readable time", n)
			}
		}
		if host != "" && !strings.EqualFold(r.Source.Host, host) {
			return nil
		}
		count++
		t = t.UTC()
		if path := strings.ToValidUTF8(r.Source.Path, "?"); path != "" {
			if cur, ok := sources[path]; !ok || t.After(cur) {
				sources[path] = t
			}
		}
		if !newer(latest, t) {
			return nil
		}
		id := r.ID
		if len(id) > 8 {
			id = id[:8]
		}
		s := &Snapshot{ID: clip(id), Time: t, Host: clip(r.Source.Host), Paths: []string{}, full: r.ID}
		switch {
		case r.Stats != nil && r.Stats.TotalSize != nil && *r.Stats.TotalSize >= 0:
			v := *r.Stats.TotalSize
			s.SizeBytes = &v
		case r.RootEntry != nil && r.RootEntry.Summ != nil && r.RootEntry.Summ.Size != nil && *r.RootEntry.Summ.Size >= 0:
			v := *r.RootEntry.Summ.Size
			s.SizeBytes = &v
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
	if latest != nil {
		for path, t := range sources {
			if !t.Before(latest.Time.Add(-maxAge)) {
				latest.Paths = append(latest.Paths, path)
			}
		}
		sort.Strings(latest.Paths)
	}
	return latest, count, nil
}

// kopiaIncomplete reads kopia's "incomplete": the reason a snapshot was
// cut short, absent or empty for a complete one. true is taken as
// incomplete too; anything else unexpected is not trusted as complete.
func kopiaIncomplete(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var reason string
	if json.Unmarshal(raw, &reason) == nil {
		return reason != ""
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	return true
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
			full:  r.Type + "/" + r.ID,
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
