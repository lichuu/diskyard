// Package mirror runs cloud mirrors: rclone copy or sync of one folder to a
// cloud provider, on a schedule (see DESIGN.md, "Cloud mirrors"). It runs
// only in "diskyard mirror run-unit" (diskyard-mirror@.service), the
// command line's "diskyard mirror run|check", and, on the fake host, in the
// web service against the fake rclone. The web service reads the state files
// it writes and starts and stops the unit. The schedule, the lock, the log
// and the atomic writes come from internal/sched, shared with backup jobs
// and pool maintenance.
package mirror

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Kinds of run.
const (
	// KindRun copies or syncs.
	KindRun = "run"
	// KindCheck is the same command with --dry-run: what a run would do.
	KindCheck = "check"
)

// Outcomes.
const (
	OutcomeRunning = "running"
	OutcomeOK      = "ok"
	// OutcomeFailed: rclone failed, or hit the delete limit.
	OutcomeFailed = "failed"
	// OutcomeRefused: a check before rclone said no (the folder is
	// missing, empty, not mounted, reached through a link).
	OutcomeRefused = "refused"
	OutcomeStopped = "stopped"
)

// Counts are what a run did, or for a check what a run would do.
type Counts struct {
	// New files copied (would be copied).
	New int64 `json:"new"`
	// Updated files copied over an older copy.
	Updated int64 `json:"updated"`
	// Deleted at the destination (mirror mode).
	Deleted int64 `json:"deleted"`
	// DeletesRefused were refused by the delete limit.
	DeletesRefused int64 `json:"deletesRefused"`
	// Bytes copied (would be copied).
	Bytes int64 `json:"bytes"`
	// Errors rclone counted.
	Errors int64 `json:"errors"`
}

// Progress is rclone's last progress report of a running run.
type Progress struct {
	Bytes          int64    `json:"bytes"`
	TotalBytes     int64    `json:"totalBytes"`
	Transfers      int64    `json:"transfers"`
	TotalTransfers int64    `json:"totalTransfers"`
	Checks         int64    `json:"checks"`
	TotalChecks    int64    `json:"totalChecks"`
	Deletes        int64    `json:"deletes"`
	SpeedBytes     float64  `json:"speedBytes"`
	ETASeconds     *int64   `json:"etaSeconds"`
	Percent        *float64 `json:"percent"`
}

// Item is one file a check found would change.
type Item struct {
	// Action is copy (new), update or delete.
	Action string `json:"action"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
}

// MaxItems is how many names a check keeps.
const MaxItems = 50

// Record is one run or check of a mirror, as kept in run.json, check.json and
// history.json and shown by the API and MCP.
type Record struct {
	Kind    string `json:"kind"`
	Trigger string `json:"trigger"`
	// By is who started a manual run through diskyard; "" otherwise.
	By string `json:"by"`
	// Unit is the systemd unit running it; "" in a terminal or on the fake
	// host.
	Unit        string `json:"unit"`
	Mode        string `json:"mode"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	// MaxDelete is the delete limit of a mirror-mode run, AllowDeletes a
	// one-off raise of it asked for this run (0: none).
	MaxDelete    int        `json:"maxDelete"`
	AllowDeletes int        `json:"allowDeletes"`
	Started      time.Time  `json:"started"`
	Finished     *time.Time `json:"finished"`
	Outcome      string     `json:"outcome"`
	// Step is what the run is doing, or for a finished one where it ended.
	Step string `json:"step"`
	// Result is one sentence a person can act on.
	Result string `json:"result"`
	// Error is rclone's error output reduced to the lines that matter,
	// secrets redacted; "" when there was none.
	Error           string    `json:"error"`
	DurationSeconds int64     `json:"durationSeconds"`
	Progress        *Progress `json:"progress"`
	Counts          *Counts   `json:"counts"`
	// Items are the first 50 files a check found would change; MoreItems
	// how many more.
	Items     []Item `json:"items"`
	MoreItems int64  `json:"moreItems"`
	// Fingerprint names the settings a check was made for (Fingerprint).
	Fingerprint    string `json:"fingerprint"`
	HeartbeatError string `json:"heartbeatError"`
}

const (
	historyLen   = 30
	maxResultLen = 1000
	historyFile  = "history.json"
	// SchedulerFile is the daemon's record of what it started.
	SchedulerFile = "scheduler.json"
	requestFile   = "request.json"
	remotesFile   = "remotes.json"
)

// Dir is one mirror's state directory: <state dir>/mirror/<name>.
func Dir(stateDir, name string) string { return filepath.Join(stateDir, "mirror", name) }

// RemotesPath is where the list of root's rclone remotes is kept.
func RemotesPath(stateDir string) string { return filepath.Join(stateDir, "mirror", remotesFile) }

func recordFile(kind string) string { return kind + ".json" }

// LogFile is the log of the latest run of kind.
func LogFile(kind string) string { return kind + ".log" }

// Fingerprint names the settings that decide what a run changes at the
// destination: what a check is valid for.
func Fingerprint(m system.MirrorConfig) string {
	h := sha256.New()
	maxDel := 0
	if m.EffectiveMode() == system.MirrorMirror {
		maxDel = m.MaxDeletes()
	}
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%d", m.EffectiveMode(), m.Source, m.Destination, maxDel)
	for _, e := range m.Excludes {
		fmt.Fprintf(h, "\x00%s", e)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ReadRecord reads the latest record of kind; nil when there is none.
func ReadRecord(dir, kind string) (*Record, error) {
	p := filepath.Join(dir, recordFile(kind))
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := sched.StrictJSON(data, &r); err != nil {
		return nil, fmt.Errorf("%s is damaged: %v", p, err)
	}
	return &r, nil
}

// WriteRecord saves r as the latest of its kind.
func WriteRecord(dir string, r Record) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, recordFile(r.Kind)), r)
}

// ReadHistory reads the finished runs and checks, newest first.
func ReadHistory(dir string) ([]Record, error) {
	p := filepath.Join(dir, historyFile)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return []Record{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Record
	if err := sched.StrictJSON(data, &list); err != nil || list == nil {
		if err == nil {
			err = errors.New("not a list")
		}
		return nil, fmt.Errorf("%s is damaged: %v", p, err)
	}
	return list, nil
}

// AppendHistory adds a finished record, keeping the newest 30. A damaged
// history is started again rather than losing the run.
func AppendHistory(dir string, r Record) error {
	list, err := ReadHistory(dir)
	if err != nil {
		list = nil
	}
	r.Items, r.MoreItems = nil, 0
	list = append([]Record{r}, list...)
	if len(list) > historyLen {
		list = list[:historyLen]
	}
	return WriteHistory(dir, list)
}

// WriteHistory replaces history.json (the demo seeds it).
func WriteHistory(dir string, list []Record) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, historyFile), list)
}

// Interrupted is the result of a record that says running while nobody
// holds its lock.
const Interrupted = "The run ended without finishing: the host restarted or the process was killed. Start it again."

// Effective returns r as it stands, a running record whose lock is not held
// shown as failed.
func Effective(r *Record, held bool) *Record {
	if r == nil || r.Outcome != OutcomeRunning || held {
		return r
	}
	c := *r
	c.Outcome, c.Result, c.Progress = OutcomeFailed, Interrupted, nil
	return &c
}

// SchedulerState is scheduler.json in a mirror's directory.
type SchedulerState struct {
	// Since is when the scheduler first saw the mirror: a new one waits for
	// its first scheduled time.
	Since time.Time `json:"since"`
	// LastStart is when the daemon last started a run.
	LastStart time.Time `json:"lastStart"`
	// StartError says why the last start failed; "" when it did not.
	StartError string `json:"startError"`
}

// ReadScheduler reads scheduler.json; empty when there is none.
func ReadScheduler(dir string) (SchedulerState, error) {
	var s SchedulerState
	p := filepath.Join(dir, SchedulerFile)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := sched.StrictJSON(data, &s); err != nil {
		return SchedulerState{}, fmt.Errorf("%s is damaged: %v", p, err)
	}
	return s, nil
}

// WriteScheduler saves scheduler.json.
func WriteScheduler(dir string, s SchedulerState) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, SchedulerFile), s)
}

// Request is what the web service leaves for the run it starts.
type Request struct {
	// Kind is run or check.
	Kind    string    `json:"kind"`
	Trigger string    `json:"trigger"`
	At      time.Time `json:"at"`
	By      string    `json:"by,omitempty"`
	// AllowDeletes raises the delete limit for this one manual run.
	AllowDeletes int `json:"allowDeletes,omitempty"`
	// Mode, on a check, checks as that mode instead of the mirror's own
	// (what switching it from copy to mirror would do).
	Mode string `json:"mode,omitempty"`
}

// WriteRequest leaves r for the next run of the mirror.
func WriteRequest(dir string, r Request) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, requestFile), r)
}

func requestExists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, requestFile))
	return err == nil
}

// TakeRequest reads and removes the request. One that is missing, damaged,
// older than an hour or in the future is a manual run. A scheduled one
// carries no person, raise or mode.
func TakeRequest(dir string, now time.Time) Request {
	manual := Request{Kind: KindRun, Trigger: sched.TriggerManual, At: now}
	p := filepath.Join(dir, requestFile)
	data, err := os.ReadFile(p)
	if err != nil {
		return manual
	}
	_ = os.Remove(p) // taken; a request is never acted on twice
	var r Request
	if sched.StrictJSON(data, &r) != nil || now.Sub(r.At) > time.Hour || r.At.After(now.Add(time.Minute)) {
		return manual
	}
	if r.Kind != KindRun && r.Kind != KindCheck {
		return manual
	}
	if r.Mode != "" && r.Mode != system.MirrorCopy && r.Mode != system.MirrorMirror {
		r.Mode = ""
	}
	if r.Kind == KindRun {
		r.Mode = ""
	}
	if r.AllowDeletes < 0 || r.AllowDeletes > 1000000 {
		r.AllowDeletes = 0
	}
	switch r.Trigger {
	case sched.TriggerSchedule, sched.TriggerCatchUp:
		r.By, r.AllowDeletes, r.Mode = "", 0, ""
		r.Kind = KindRun
	case sched.TriggerManual:
		r.By = sched.Cut(strings.ToValidUTF8(r.By, "?"), 200)
	default:
		return manual
	}
	return r
}

// Remotes is root's rclone remotes as the last listing found them.
type Remotes struct {
	CheckedAt time.Time `json:"checkedAt"`
	Names     []string  `json:"names"`
	// Version is rclone's version line.
	Version string `json:"version"`
	// Error says why the listing failed; Names is then the previous list.
	Error string `json:"error"`
}

// ReadRemotes reads remotes.json; nil when it was never written.
func ReadRemotes(stateDir string) (*Remotes, error) {
	p := RemotesPath(stateDir)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Remotes
	if err := sched.StrictJSON(data, &r); err != nil {
		return nil, fmt.Errorf("%s is damaged: %v", p, err)
	}
	if r.Names == nil {
		r.Names = []string{}
	}
	return &r, nil
}

// WriteRemotes saves remotes.json.
func WriteRemotes(stateDir string, r Remotes) error {
	if err := os.MkdirAll(filepath.Dir(RemotesPath(stateDir)), 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(RemotesPath(stateDir), r)
}

// MinVersion is the oldest rclone diskyard is tested with (Debian 12 and 13
// and Ubuntu 24.04 ship it).
const MinVersion = "1.60"

// VersionOK reports whether an "rclone vX.Y.Z" line is MinVersion or later.
// A line it cannot read passes: a build of rclone that words its version
// differently is not refused for that alone.
func VersionOK(line string) bool {
	v := strings.TrimPrefix(strings.TrimSpace(line), "rclone v")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return true
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(strings.TrimRightFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }))
	if err1 != nil || err2 != nil {
		return true
	}
	return major > 1 || (major == 1 && minor >= 60)
}
