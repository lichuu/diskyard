package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"diskyard/internal/system"
)

// Getting files back from a restic backup (DESIGN.md, "Restoring from a
// backup"): reading the snapshot list and one folder of a snapshot as
// restic prints them. Both are read strictly: anything that is not the
// expected shape is a failure, never an empty list. Names come from the
// repository and may hold any byte but / and NUL; JSON carries newlines and
// other control characters escaped, so one line is always one entry, and a
// name that is not UTF-8 arrives with U+FFFD in it (restic's JSON cannot
// carry it), which is shown but not offered to restore by itself.

// MaxResticSnapshots bounds the snapshot list kept for the page: the newest.
const MaxResticSnapshots = 1000

// maxLsScan is how many entries of one folder are read (and counted) at
// most; the first system.MaxSnapshotEntries of them are kept.
const maxLsScan = 200000

// ResticSnapshot is one snapshot as the page lists it.
type ResticSnapshot struct {
	// ID is the full id, which the other commands are given.
	ID      string    `json:"id"`
	ShortID string    `json:"shortId"`
	Time    time.Time `json:"time"`
	Host    string    `json:"host"`
	Paths   []string  `json:"paths"`
	Tags    []string  `json:"tags"`
}

// ParseResticSnapshots reads restic --json snapshots: every snapshot, newest
// first, at most MaxResticSnapshots of them. An id that is not hex, or a
// time that cannot be read, is a failure.
func ParseResticSnapshots(out string) ([]ResticSnapshot, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	var list []ResticSnapshot
	err := eachInArray(dec, func() error {
		var r struct {
			Time     string   `json:"time"`
			Hostname string   `json:"hostname"`
			Paths    []string `json:"paths"`
			Tags     []string `json:"tags"`
			ID       string   `json:"id"`
			ShortID  string   `json:"short_id"`
		}
		if err := dec.Decode(&r); err != nil {
			return err
		}
		t, err := time.Parse(time.RFC3339Nano, r.Time)
		if err != nil {
			return fmt.Errorf("snapshot %d has no readable time", len(list)+1)
		}
		if !system.ValidResticID(r.ID) {
			return fmt.Errorf("snapshot %d has no readable id", len(list)+1)
		}
		short := r.ShortID
		if !system.ValidResticID(short) {
			short = r.ID[:8]
		}
		s := ResticSnapshot{ID: r.ID, ShortID: short, Time: t.UTC(), Host: clip(r.Hostname), Paths: []string{}, Tags: []string{}}
		for _, p := range r.Paths {
			s.Paths = append(s.Paths, strings.ToValidUTF8(p, "?"))
		}
		for _, tag := range r.Tags {
			s.Tags = append(s.Tags, clip(tag))
		}
		list = append(list, s)
		return nil
	})
	if err == nil {
		err = endOfInput(dec)
	}
	if err != nil {
		return nil, err
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Time.After(list[j].Time) })
	if len(list) > MaxResticSnapshots {
		list = list[:MaxResticSnapshots]
	}
	return list, nil
}

// resticNode is one line of restic ls --json: the snapshot first, then
// nodes. restic before 0.17 marks them with struct_type, 0.17 and later
// with message_type too.
type resticNode struct {
	StructType  string    `json:"struct_type"`
	MessageType string    `json:"message_type"`
	Name        string    `json:"name"`
	Type        string    `json:"type"`
	Path        string    `json:"path"`
	Size        *int64    `json:"size"`
	Mtime       time.Time `json:"mtime"`
	ID          string    `json:"id"`
	Time        string    `json:"time"`
}

func (n resticNode) isNode() bool { return n.StructType == "node" || n.MessageType == "node" }
func (n resticNode) isSnapshot() bool {
	return n.StructType == "snapshot" || n.MessageType == "snapshot"
}

// taken is the snapshot line's time; nil when it cannot be read.
func (n resticNode) taken() *time.Time {
	t, err := time.Parse(time.RFC3339Nano, n.Time)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}

func kindOf(t string) string {
	switch t {
	case "dir":
		return system.EntryFolder
	case "file":
		return system.EntryFile
	case "symlink":
		return system.EntryLink
	}
	return system.EntryOther
}

// LsFolder reads restic ls --json SNAPSHOT DIR one line at a time: restic
// prints the snapshot, the folder itself (not for /) and what is directly in
// it. Only entries whose parent is DIR are kept; the first
// system.MaxSnapshotEntries after sorting, folders first, as the snapshot
// browser shows them.
type LsFolder struct {
	Dir string
	// Found is set when restic printed DIR itself (always for /); Kind is
	// its kind then.
	Found bool
	Kind  string
	// Snapshot is the id restic printed first; Taken its time.
	Snapshot string
	Taken    *time.Time
	items    []system.SnapshotEntry
	total    int
	more     bool
	lines    int
	err      error
}

// NewLsFolder starts reading the listing of dir.
func NewLsFolder(dir string) *LsFolder {
	return &LsFolder{Dir: dir, Found: dir == "/", Kind: system.EntryFolder}
}

// Line takes one line of restic's output. The first error is kept.
func (l *LsFolder) Line(line string) {
	if l.err != nil {
		return
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	l.lines++
	var n resticNode
	if err := json.Unmarshal([]byte(line), &n); err != nil {
		l.err = fmt.Errorf("line %d of restic's listing is not JSON", l.lines)
		return
	}
	switch {
	case n.isSnapshot():
		if l.Snapshot == "" {
			l.Snapshot, l.Taken = n.ID, n.taken()
		}
		return
	case !n.isNode():
		// restic 0.17 and later may print other messages; none is an entry.
		return
	}
	if l.Snapshot == "" {
		l.err = errors.New("restic's listing did not start with its snapshot")
		return
	}
	if !strings.HasPrefix(n.Path, "/") || n.Name == "" {
		l.err = fmt.Errorf("line %d of restic's listing has no path", l.lines)
		return
	}
	if n.Path == l.Dir {
		l.Found, l.Kind = true, kindOf(n.Type)
		return
	}
	if path.Dir(n.Path) != l.Dir {
		return
	}
	l.total++
	if l.total > maxLsScan {
		l.more = true
		return
	}
	e := system.SnapshotEntry{Name: n.Name, Kind: kindOf(n.Type)}
	if !n.Mtime.IsZero() {
		t := n.Mtime.UTC()
		e.Modified = &t
	}
	if e.Kind == system.EntryFile && n.Size != nil && *n.Size >= 0 {
		s := *n.Size
		e.SizeBytes = &s
	}
	e.CanRestore = e.Kind != system.EntryOther && Restorable(n.Name)
	l.items = append(l.items, e)
}

// Restorable reports whether a name, as restic's listing gives it, can be
// restored on its own: valid UTF-8 without U+FFFD (a name that is not UTF-8
// arrives with it in place of its bytes, so it is not the real name).
// Its folder can still be restored whole.
func Restorable(name string) bool {
	return utf8.ValidString(name) && !strings.ContainsRune(name, utf8.RuneError)
}

// Result is the folder as the page shows it.
func (l *LsFolder) Result() (system.SnapshotFolder, error) {
	if l.err != nil {
		return system.SnapshotFolder{}, l.err
	}
	if l.Snapshot == "" {
		return system.SnapshotFolder{}, errors.New("restic's listing was empty")
	}
	items := l.items
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if (a.Kind == system.EntryFolder) != (b.Kind == system.EntryFolder) {
			return a.Kind == system.EntryFolder
		}
		la, lb := strings.ToLower(a.Name), strings.ToLower(b.Name)
		if la != lb {
			return la < lb
		}
		return a.Name < b.Name
	})
	if len(items) > system.MaxSnapshotEntries {
		items = items[:system.MaxSnapshotEntries]
	}
	out := system.SnapshotFolder{Entries: append([]system.SnapshotEntry{}, items...), Total: min(l.total, maxLsScan), More: l.more}
	return out, nil
}

// LsTotal reads restic ls --recursive --json SNAPSHOT PATH to measure what
// a restore of PATH takes: the sum of the files' sizes (a hard link counts
// each time, so it errs on the side of more) and how many entries there
// are. Found is set when restic printed PATH itself.
type LsTotal struct {
	Path     string
	Found    bool
	Kind     string
	Bytes    int64
	Entries  int64
	Snapshot string
	Taken    *time.Time
	lines    int
	err      error
}

// Line takes one line of restic's output.
func (t *LsTotal) Line(line string) {
	if t.err != nil {
		return
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	t.lines++
	var n resticNode
	if err := json.Unmarshal([]byte(line), &n); err != nil {
		t.err = fmt.Errorf("line %d of restic's listing is not JSON", t.lines)
		return
	}
	switch {
	case n.isSnapshot():
		if t.Snapshot == "" {
			t.Snapshot, t.Taken = n.ID, n.taken()
		}
		return
	case !n.isNode():
		return
	}
	if n.Path != t.Path && !strings.HasPrefix(n.Path, t.Path+"/") {
		return
	}
	if n.Path == t.Path {
		t.Found, t.Kind = true, kindOf(n.Type)
	}
	t.Entries++
	if n.Type == "file" && n.Size != nil && *n.Size > 0 {
		t.Bytes += *n.Size
	}
}

// Err is the first failure reading the listing.
func (t *LsTotal) Err() error {
	if t.err == nil && t.Snapshot == "" {
		return errors.New("restic's listing was empty")
	}
	return t.err
}

// RestoreProgress is what restic restore --json last said: a status line
// while it runs (restic 0.16 and later; earlier versions print none without
// a terminal), the summary at the end.
type RestoreProgress struct {
	Percent     float64  `json:"percent"`
	FilesDone   int64    `json:"filesDone"`
	FilesTotal  int64    `json:"filesTotal"`
	BytesDone   int64    `json:"bytesDone"`
	BytesTotal  int64    `json:"bytesTotal"`
	SecondsLeft int64    `json:"secondsLeft"`
	ErrorCount  int64    `json:"errors"`
	FirstErrors []string `json:"-"`
}

// Line takes one line of restic restore's stdout and says whether the
// progress changed. Lines that are not restic's JSON are left out.
func (p *RestoreProgress) Line(line string) bool {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return false
	}
	var m struct {
		MessageType    string  `json:"message_type"`
		PercentDone    float64 `json:"percent_done"`
		SecondsLeft    int64   `json:"seconds_remaining"`
		TotalFiles     int64   `json:"total_files"`
		FilesRestored  int64   `json:"files_restored"`
		TotalBytes     int64   `json:"total_bytes"`
		BytesRestored  int64   `json:"bytes_restored"`
		FilesSkipped   int64   `json:"files_skipped"`
		ErrorMessage   string  `json:"message"`
		ErrorStructure *struct {
			Message string `json:"message"`
		} `json:"error"`
		Item string `json:"item"`
	}
	if json.Unmarshal([]byte(line), &m) != nil {
		return false
	}
	switch m.MessageType {
	case "status", "summary":
		p.FilesTotal, p.FilesDone = m.TotalFiles, m.FilesRestored+m.FilesSkipped
		p.BytesTotal, p.BytesDone = m.TotalBytes, m.BytesRestored
		p.SecondsLeft = m.SecondsLeft
		p.Percent = m.PercentDone
		if m.MessageType == "summary" {
			p.Percent = 1
		}
		return true
	case "error":
		p.ErrorCount++
		if len(p.FirstErrors) < 3 {
			msg := m.ErrorMessage
			if m.ErrorStructure != nil {
				msg = m.ErrorStructure.Message
			}
			p.FirstErrors = append(p.FirstErrors, strings.TrimSpace(m.Item+": "+msg))
		}
		return true
	}
	return false
}

// ResticMessage is one line of restic's stderr made readable: a JSON error
// line (restic 0.17 prints its fatal error as one) unwrapped, control
// characters removed.
func ResticMessage(line string) string {
	line = strings.TrimSpace(ansiRe.ReplaceAllString(line, ""))
	if strings.HasPrefix(line, "{") {
		var m struct {
			Message string `json:"message"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(line), &m) == nil {
			switch {
			case m.Message != "":
				line = m.Message
			case m.Error != nil && m.Error.Message != "":
				line = m.Error.Message
			}
		}
	}
	return strings.ToValidUTF8(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, line), "?")
}

// ResticAdvice is what to do about a restic failure whose message says it
// cannot open the repository, or "" when it is something else.
func ResticAdvice(stderr string) string {
	switch {
	case strings.Contains(stderr, "wrong password") || strings.Contains(stderr, "no key found"):
		return "The repository password does not open this repository. Set it again in this backup's settings, or set RESTIC_PASSWORD in its env file"
	case strings.Contains(stderr, "returned error, retrying after"):
		return "restic retries for a long time when the repository's storage refuses it, so check the credentials and address in this backup's settings or env file"
	case strings.Contains(stderr, "repository does not exist") || strings.Contains(stderr, "unable to open config file"):
		return "There is no restic repository at that address. Check the repository in this backup's settings"
	}
	return ""
}

// ResticEnv is a restic command's environment for a backup: the env file's
// variables (all secrets), less the variables a job's heartbeat names (they
// are not restic's), then RESTIC_CACHE_DIR, last so it wins. secrets are the
// values, to redact from everything shown.
func ResticEnv(c Config, envFile, cacheDir string) (env, secrets []string, err error) {
	if envFile != "" {
		vars, err := readEnvFile(envFile)
		if err != nil {
			return nil, nil, err
		}
		skip := map[string]bool{}
		if c.Job != nil && c.Job.Heartbeat != nil {
			hb := c.Job.Heartbeat
			for _, n := range []string{hb.URLEnv, hb.TokenEnv, hb.VerifyURLEnv} {
				if n != "" {
					skip[n] = true
				}
			}
		}
		for _, v := range vars {
			secrets = append(secrets, v.Value)
			if !skip[v.Name] {
				env = append(env, v.Name+"="+v.Value)
			}
		}
	}
	return append(env, "RESTIC_CACHE_DIR="+cacheDir), secrets, nil
}
