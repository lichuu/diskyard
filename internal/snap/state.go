package snap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/sched"
)

// Outcomes of a run.
const (
	OutcomeRunning = "running"
	OutcomeOK      = "ok"
	// OutcomeWarning: the snapshot was taken (or none was due), but
	// pruning was refused or could not delete every old snapshot.
	OutcomeWarning = "warning"
	OutcomeFailed  = "failed"
)

// Record is one scheduled run, as kept in run.json and history.json and
// shown by the API.
type Record struct {
	// Trigger is schedule or catch-up.
	Trigger string `json:"trigger"`
	// Unit is the systemd unit that ran it; "" in a terminal or on the
	// fake host.
	Unit     string     `json:"unit"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished"`
	Outcome  string     `json:"outcome"`
	// Result is one sentence a person can act on.
	Result string `json:"result"`
	// Snapshot is the snapshot taken, "" when none was; Period its
	// period.
	Snapshot string `json:"snapshot"`
	Period   string `json:"period"`
	// Removed are the old snapshots retention deleted.
	Removed         []string `json:"removed"`
	DurationSeconds int64    `json:"durationSeconds"`
}

const (
	recordFile  = "run.json"
	historyFile = "history.json"
	// SchedulerFile is the daemon's record of what it started.
	SchedulerFile = "scheduler.json"
	// LogFile is the log of the latest run.
	LogFile = "run.log"
	// RequestKind names the request file the daemon leaves a run.
	RequestKind = "run"
	historyLen  = 50
	maxResult   = 1000
)

// Dir is the state directory of one share's snapshots:
// <state dir>/snapshots/<share in lower case>, so a rename that only
// changes case keeps the history. One lock per share, held by a run and by
// every snapshot taken or deleted and every limit set through diskyard.
func Dir(stateDir, share string) string {
	return filepath.Join(stateDir, "snapshots", strings.ToLower(share))
}

// ReadRecord reads the latest run; nil when there is none.
func ReadRecord(dir string) (*Record, error) {
	p := filepath.Join(dir, recordFile)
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

// WriteRecord saves r as the latest run.
func WriteRecord(dir string, r Record) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, recordFile), r)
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
const Interrupted = "The run ended without finishing: the host restarted or the process was killed. The next scheduled time runs it again."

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

// SchedulerState is scheduler.json: what the daemon remembers about a
// share's schedule.
type SchedulerState struct {
	// Since is when the daemon first saw the schedule: a new schedule
	// waits for its first time.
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
