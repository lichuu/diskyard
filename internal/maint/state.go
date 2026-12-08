// Package maint runs pool maintenance: a ZFS scrub, an md check, and a
// SnapRAID sync or scrub. It runs only in "diskyard pool run" (in
// diskyard-maintenance@.service) and the foreground "diskyard pool scrub,
// check, sync"; the web service reads the state files it writes, starts
// and stops the unit, and schedules (see DESIGN.md, "Routine operations").
// The schedule, the lock, the request file and the log come from
// internal/sched, shared with backup jobs.
package maint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/sched"
)

// Outcomes of a run.
const (
	OutcomeRunning = "running"
	OutcomeOK      = "ok"
	// OutcomeErrors: the operation finished and found errors (a scrub's
	// checksum errors, an md check's mismatched sectors, SnapRAID's file,
	// I/O or data errors).
	OutcomeErrors  = "errors"
	OutcomeFailed  = "failed"
	OutcomeRefused = "refused"
	OutcomeStopped = "stopped"
)

// Numbers are what the operation counted; each is null when it did not
// say.
type Numbers struct {
	// Errors is a ZFS scrub's error count.
	Errors *int64 `json:"errors,omitempty"`
	// RepairedBytes is how much a ZFS scrub repaired from the pool's
	// redundancy.
	RepairedBytes *int64 `json:"repairedBytes,omitempty"`
	// MismatchCount is an md check's mismatch_cnt, in 512-byte sectors.
	MismatchCount *int64 `json:"mismatchCount,omitempty"`
	// What snapraid diff counted before a sync.
	Equal    *int64 `json:"equal,omitempty"`
	Added    *int64 `json:"added,omitempty"`
	Removed  *int64 `json:"removed,omitempty"`
	Updated  *int64 `json:"updated,omitempty"`
	Moved    *int64 `json:"moved,omitempty"`
	Copied   *int64 `json:"copied,omitempty"`
	Restored *int64 `json:"restored,omitempty"`
	// What a SnapRAID sync or scrub reported at the end.
	FileErrors *int64 `json:"fileErrors,omitempty"`
	IOErrors   *int64 `json:"ioErrors,omitempty"`
	DataErrors *int64 `json:"dataErrors,omitempty"`
}

// Record is one run of an operation on a pool, as kept in <op>.json and
// history.json and shown by the API.
type Record struct {
	Operation string `json:"operation"`
	// Trigger is schedule, catch-up or manual.
	Trigger string `json:"trigger"`
	// By is who started a manual run through diskyard; "" otherwise.
	By string `json:"by"`
	// Force is a manual sync started with "sync anyway".
	Force bool `json:"force"`
	// Unit is the systemd unit running it; "" for a run in a terminal.
	Unit     string     `json:"unit"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished"`
	Outcome  string     `json:"outcome"`
	// Step is what the run is doing, or for a finished run where it ended.
	Step string `json:"step"`
	// Percent is the progress, when the tool says.
	Percent *float64 `json:"percent"`
	// Result is one sentence a person can act on.
	Result          string   `json:"result"`
	DurationSeconds int64    `json:"durationSeconds"`
	Numbers         *Numbers `json:"numbers"`
}

// historyLen is how many runs history.json keeps, of every operation.
const historyLen = 50

// maxResultLen bounds a stored sentence.
const maxResultLen = 1000

const (
	historyFile = "history.json"
	// SchedulerFile is the daemon's own record of what it started.
	SchedulerFile = "scheduler.json"
)

// Dir is the state directory of one pool's maintenance:
// <state dir>/maintenance/<kind>-<name>. One lock per pool.
func Dir(stateDir, kind, name string) string {
	return filepath.Join(stateDir, "maintenance", kind+"-"+name)
}

func recordFile(op string) string { return op + ".json" }

// LogFile is the log of the latest run of op.
func LogFile(op string) string { return op + ".log" }

// ReadRecord reads the latest record of op; nil when there is none.
func ReadRecord(dir, op string) (*Record, error) {
	p := filepath.Join(dir, recordFile(op))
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

// WriteRecord saves r as the latest run of its operation.
func WriteRecord(dir string, r Record) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, recordFile(r.Operation)), r)
}

// ReadHistory reads the finished runs, newest first; empty when none.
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

// AppendHistory adds a finished run, keeping the newest 50. A damaged
// history is started again rather than losing the run.
func AppendHistory(dir string, r Record) error {
	list, err := ReadHistory(dir)
	if err != nil {
		list = nil
	}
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

// Interrupted is the result of a run whose record says running but whose
// lock nobody holds.
const Interrupted = "The run ended without finishing: the host restarted or the process was killed. Start it again."

// Effective returns r as it stands, with a running record whose lock is not
// held reported as failed.
func Effective(r *Record, held bool) *Record {
	if r == nil || r.Outcome != OutcomeRunning || held {
		return r
	}
	c := *r
	c.Outcome = OutcomeFailed
	c.Result = Interrupted
	return &c
}

// OpSchedule is what the daemon remembers about one operation of a pool.
type OpSchedule struct {
	// Since is when the scheduler first saw the entry: a new entry waits
	// for its first scheduled time.
	Since time.Time `json:"since"`
	// LastStart is when the daemon last started it, so a start that
	// failed is not retried every few seconds.
	LastStart time.Time `json:"lastStart"`
	// StartError says why the last start failed; "" when it did not.
	StartError string `json:"startError"`
}

// SchedulerState is scheduler.json in a pool's directory.
type SchedulerState struct {
	Operations map[string]OpSchedule `json:"operations"`
}

// ReadScheduler reads scheduler.json; empty when there is none.
func ReadScheduler(dir string) (SchedulerState, error) {
	s := SchedulerState{Operations: map[string]OpSchedule{}}
	p := filepath.Join(dir, SchedulerFile)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := sched.StrictJSON(data, &s); err != nil {
		return SchedulerState{Operations: map[string]OpSchedule{}}, fmt.Errorf("%s is damaged: %v", p, err)
	}
	if s.Operations == nil {
		s.Operations = map[string]OpSchedule{}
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
