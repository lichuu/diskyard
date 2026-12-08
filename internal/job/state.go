package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/sched"
)

// States of a run.
const (
	StateRunning = "running"
	StateOK      = "ok"
	// StateWarning: restic saved a snapshot but could not read some files
	// (exit 3). Still a failure for the heartbeat and the alerts.
	StateWarning = "warning"
	StateFailed  = "failed"
)

// Kinds of run.
const (
	KindBackup = "backup"
	KindVerify = "verify"
)

// Summary is what restic backup --json reported at the end.
type Summary struct {
	FilesNew            int64 `json:"filesNew"`
	FilesChanged        int64 `json:"filesChanged"`
	FilesUnmodified     int64 `json:"filesUnmodified"`
	DirsNew             int64 `json:"dirsNew"`
	DirsChanged         int64 `json:"dirsChanged"`
	DataAdded           int64 `json:"dataAdded"`
	DataAddedPacked     int64 `json:"dataAddedPacked"`
	TotalFilesProcessed int64 `json:"totalFilesProcessed"`
	TotalBytesProcessed int64 `json:"totalBytesProcessed"`
}

// Record is one run of a job, backup or verify, as kept in run.json,
// verify.json and history.json and shown by the API. Nothing in it holds a
// secret: every message is redacted before it is stored.
type Record struct {
	Kind     string     `json:"kind"`
	Trigger  string     `json:"trigger"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished"`
	State    string     `json:"state"`
	// Step is the step running, or for a failed run the step that failed.
	Step  string `json:"step"`
	Error string `json:"error"`
	// DurationSeconds is set when the run has finished.
	DurationSeconds int64 `json:"durationSeconds"`
	// SnapshotID is the short id of the snapshot a backup saved.
	SnapshotID string   `json:"snapshotId"`
	Summary    *Summary `json:"summary"`
	// Pruned is true when the run also pruned the repository.
	Pruned bool `json:"pruned"`
	// SampledFile is the file a verify restored and checked.
	SampledFile string `json:"sampledFile"`
	// HeartbeatError says why the heartbeat could not be sent.
	HeartbeatError string `json:"heartbeatError"`
}

// maxErrorLen bounds a stored error message.
const maxErrorLen = 1000

// historyLen is how many runs history.json keeps.
const historyLen = 30

// The files in a job's directory, <state dir>/backup/<name>.
const (
	runFile     = "run.json"
	verifyFile  = "verify.json"
	historyFile = "history.json"
	lockFile    = sched.LockFile
	runLog      = "run.log"
	verifyLog   = "verify.log"
	// SchedulerFile is the daemon's own record of what it started.
	SchedulerFile = "scheduler.json"
)

// Dir is the directory of a job's state files under diskyard's state
// directory.
func Dir(stateDir, name string) string { return filepath.Join(stateDir, "backup", name) }

func recordFile(kind string) string {
	if kind == KindVerify {
		return verifyFile
	}
	return runFile
}

// LogFile is the log of the latest run of that kind.
func LogFile(kind string) string {
	if kind == KindVerify {
		return verifyLog
	}
	return runLog
}

// ReadRecord reads the latest record of that kind; nil when there is none.
func ReadRecord(dir, kind string) (*Record, error) {
	data, err := os.ReadFile(filepath.Join(dir, recordFile(kind)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := strictJSON(data, &r); err != nil {
		return nil, fmt.Errorf("%s is damaged: %v", filepath.Join(dir, recordFile(kind)), err)
	}
	return &r, nil
}

// ReadHistory reads the finished runs, newest first; empty when none.
func ReadHistory(dir string) ([]Record, error) {
	data, err := os.ReadFile(filepath.Join(dir, historyFile))
	if errors.Is(err, os.ErrNotExist) {
		return []Record{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Record
	if err := strictJSON(data, &list); err != nil || list == nil {
		if err == nil {
			err = errors.New("not a list")
		}
		return nil, fmt.Errorf("%s is damaged: %v", filepath.Join(dir, historyFile), err)
	}
	return list, nil
}

func strictJSON(data []byte, v any) error { return sched.StrictJSON(data, v) }

func writeJSON(path string, v any) error { return sched.WriteJSON(path, v) }

// WriteRecord saves r as the latest run of its kind.
func WriteRecord(dir string, r Record) error {
	return writeJSON(filepath.Join(dir, recordFile(r.Kind)), r)
}

// AppendHistory adds a finished run to history.json, keeping the newest 30.
// A damaged history is started again rather than stopping the run's record.
func AppendHistory(dir string, r Record) error {
	list, err := ReadHistory(dir)
	if err != nil {
		list = nil
	}
	list = append([]Record{r}, list...)
	if len(list) > historyLen {
		list = list[:historyLen]
	}
	return writeJSON(filepath.Join(dir, historyFile), list)
}

// ErrRunning means another run of the job holds its lock.
var ErrRunning = sched.ErrRunning

// Lock takes the job's exclusive lock, shared by its backup and verify runs,
// so they never overlap (sched.Lock).
func Lock(ctx context.Context, dir string) (unlock func(), err error) { return sched.Lock(ctx, dir) }

// Held reports whether a run holds the job's lock now (sched.Held).
func Held(dir string) bool { return sched.Held(dir) }

// Interrupted is the error of a run whose record says running but whose
// lock nobody holds: the process ended without finishing its record.
const Interrupted = "interrupted: the run ended without finishing (the host restarted, or the process was killed)"

// Effective returns r as it stands, with a running record whose lock is not
// held reported as failed and interrupted.
func Effective(r *Record, held bool) *Record {
	if r == nil || r.State != StateRunning || held {
		return r
	}
	c := *r
	c.State = StateFailed
	c.Error = Interrupted
	return &c
}

// Request is what the daemon leaves for the run it starts (sched.Request).
type Request = sched.Request

// WriteRequest leaves a request for the next run of that kind.
func WriteRequest(dir, kind string, r Request) error { return sched.WriteRequest(dir, kind, r) }

// takeRequest reads and removes the request for a run of that kind and
// returns its trigger.
func takeRequest(dir, kind string, now time.Time) string {
	return sched.TakeRequest(dir, kind, now).Trigger
}

// SchedulerState is what the daemon remembers per job in scheduler.json.
type SchedulerState struct {
	// Since is when the scheduler first saw the job: a new job waits for
	// its first scheduled time.
	Since time.Time `json:"since"`
	// LastBackup and LastVerify are when it last started each kind, so a
	// start that failed is not retried every few seconds.
	LastBackup time.Time `json:"lastBackup"`
	LastVerify time.Time `json:"lastVerify"`
	// StartError says why starting the last run failed; "" when it did not.
	StartError string `json:"startError"`
}

// ReadScheduler reads scheduler.json; zero when there is none.
func ReadScheduler(dir string) (SchedulerState, error) {
	var s SchedulerState
	data, err := os.ReadFile(filepath.Join(dir, SchedulerFile))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := strictJSON(data, &s); err != nil {
		return SchedulerState{}, fmt.Errorf("%s is damaged: %v", filepath.Join(dir, SchedulerFile), err)
	}
	return s, nil
}

// WriteScheduler saves scheduler.json.
func WriteScheduler(dir string, s SchedulerState) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, SchedulerFile), s)
}

// ReadLogTail returns the end of a log (sched.ReadLogTail).
func ReadLogTail(path string, max int64) (text string, truncated bool, err error) {
	return sched.ReadLogTail(path, max)
}

func cut(s string, n int) string { return sched.Cut(s, n) }
