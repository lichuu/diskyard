package repl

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
	// OutcomeWarning: everything was sent, but pruning the copy, or
	// removing a snapshot the run took itself, did not fully succeed.
	OutcomeWarning = "warning"
	OutcomeFailed  = "failed"
	// OutcomeStopped: someone stopped the run. What was received so far
	// is kept and the next run goes on from there.
	OutcomeStopped = "stopped"
)

// Steps of a run.
const (
	StepLook  = "look"
	StepSnap  = "snapshot"
	StepSend  = "send"
	StepPrune = "prune"
)

// Record is one run, as kept in run.json and history.json and shown by
// the API.
type Record struct {
	// Trigger is schedule, catch-up, after-snapshot or manual.
	Trigger string `json:"trigger"`
	// Unit is the systemd unit that ran it; "" in a terminal or on the
	// fake host.
	Unit     string     `json:"unit"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished"`
	Outcome  string     `json:"outcome"`
	// Result is one sentence a person can act on.
	Result string `json:"result"`
	// Step is the step running now, or the one that failed.
	Step string `json:"step"`
	// Kind is zfs or btrfs; Target the copy (ReplicationTarget.String).
	Kind   string `json:"kind"`
	Target string `json:"target"`
	// Sending is the snapshot being sent now.
	Sending string `json:"sending"`
	// Sent are the snapshots this run sent, oldest first.
	Sent []string `json:"sent"`
	// Resumed is set when the run went on with an interrupted receive.
	Resumed bool `json:"resumed"`
	// Raw is set when the share is encrypted and was sent raw: the copy
	// cannot be opened without the share's key.
	Raw bool `json:"raw"`
	// BytesSent is how much went through the pipe; BytesTotal what zfs
	// estimated in all (0 when unknown, as with Btrfs).
	BytesSent  int64 `json:"bytesSent"`
	BytesTotal int64 `json:"bytesTotal"`
	// Snapshot is the newest snapshot the copy has after the run, and
	// SnapshotTime when it was taken; "" and nil when unknown.
	Snapshot     string     `json:"snapshot"`
	SnapshotTime *time.Time `json:"snapshotTime"`
	// Taken is the snapshot the run took itself (a share without a
	// snapshot schedule).
	Taken string `json:"taken"`
	// Removed are the snapshots pruned from the copy.
	Removed         []string `json:"removed"`
	DurationSeconds int64    `json:"durationSeconds"`
}

// Copy is copy.json: what diskyard knows of the copy, kept across runs.
type Copy struct {
	// Target is the copy it describes (ReplicationTarget.String). A
	// replication given another target starts a new Copy.
	Target string `json:"target"`
	// Sent are the snapshots diskyard sent there and saw arrive, oldest
	// first. Only these are ever pruned from the copy.
	Sent []Sent `json:"sent"`
	// InFlight is the snapshot that was being sent when a run ended
	// without finishing; "" when none.
	InFlight string `json:"inFlight"`
	// Taken are the snapshots replication runs took of a share that has
	// no snapshot schedule. Only these are ever removed by a run.
	Taken []string `json:"taken"`
	// Newest is the newest snapshot the copy had at the end of the last
	// run that read it, and NewestTime when that snapshot was taken.
	Newest     string     `json:"newest"`
	NewestTime *time.Time `json:"newestTime"`
}

// Sent is one snapshot diskyard sent: its name, its id (a ZFS guid, or
// the Btrfs uuid the copy has as its received uuid) and when it was taken.
type Sent struct {
	Name    string    `json:"name"`
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
}

// HasID reports whether id was sent.
func (c *Copy) HasID(id string) bool {
	for _, s := range c.Sent {
		if s.ID == id {
			return true
		}
	}
	return false
}

// add records a snapshot as sent.
func (c *Copy) add(s Sent) {
	for _, x := range c.Sent {
		if x.ID == s.ID {
			return
		}
	}
	c.Sent = append(c.Sent, s)
}

// drop forgets a snapshot removed from the copy.
func (c *Copy) drop(id string) {
	out := c.Sent[:0]
	for _, s := range c.Sent {
		if s.ID != id {
			out = append(out, s)
		}
	}
	c.Sent = out
}

// SchedulerState is scheduler.json: what the daemon remembers.
type SchedulerState struct {
	// Since is when the daemon first saw the replication: a timed one
	// waits for its first time.
	Since time.Time `json:"since"`
	// LastStart is when the daemon last started a run.
	LastStart time.Time `json:"lastStart"`
	// AfterSnapshot is the scheduled snapshot whose arrival last started
	// a run, for a replication that runs after each one.
	AfterSnapshot string `json:"afterSnapshot"`
	// StartError says why the last start failed; "" when it did not.
	StartError string `json:"startError"`
}

const (
	recordFile  = "run.json"
	historyFile = "history.json"
	copyFile    = "copy.json"
	// SchedulerFile is the daemon's record of what it started.
	SchedulerFile = "scheduler.json"
	// LogFile is the log of the latest run.
	LogFile = "run.log"
	// RequestKind names the request file the daemon leaves a run.
	RequestKind = "run"
	historyLen  = 50
	maxResult   = 1000
)

// TriggerAfterSnapshot is a run started because the share's scheduled
// snapshot run took a snapshot.
const TriggerAfterSnapshot = "after-snapshot"

// Dir is the state directory of a share's replication:
// <state dir>/replication/<share in lower case>.
func Dir(stateDir, share string) string {
	return filepath.Join(stateDir, "replication", strings.ToLower(share))
}

func readStrict(p string, v any) (bool, error) {
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := sched.StrictJSON(data, v); err != nil {
		return false, fmt.Errorf("%s is damaged: %v", p, err)
	}
	return true, nil
}

func write(dir, name string, v any) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sched.WriteJSON(filepath.Join(dir, name), v)
}

// ReadRecord reads the latest run; nil when there is none.
func ReadRecord(dir string) (*Record, error) {
	var r Record
	ok, err := readStrict(filepath.Join(dir, recordFile), &r)
	if err != nil || !ok {
		return nil, err
	}
	return &r, nil
}

// WriteRecord saves r as the latest run.
func WriteRecord(dir string, r Record) error { return write(dir, recordFile, r) }

// ReadHistory reads the finished runs, newest first; empty when none.
func ReadHistory(dir string) ([]Record, error) {
	list := []Record{}
	ok, err := readStrict(filepath.Join(dir, historyFile), &list)
	if err != nil {
		return nil, err
	}
	if ok && list == nil {
		return nil, fmt.Errorf("%s is damaged: not a list", filepath.Join(dir, historyFile))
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
func WriteHistory(dir string, list []Record) error { return write(dir, historyFile, list) }

// ReadCopy reads copy.json; an empty Copy for target when there is none or
// it describes another target.
func ReadCopy(dir, target string) (Copy, error) {
	var c Copy
	ok, err := readStrict(filepath.Join(dir, copyFile), &c)
	if err != nil {
		return Copy{}, err
	}
	if !ok || c.Target != target {
		return Copy{Target: target, Sent: []Sent{}, Taken: c.Taken}, nil
	}
	if c.Sent == nil {
		c.Sent = []Sent{}
	}
	return c, nil
}

// WriteCopy saves copy.json.
func WriteCopy(dir string, c Copy) error { return write(dir, copyFile, c) }

// ReadScheduler reads scheduler.json; empty when there is none.
func ReadScheduler(dir string) (SchedulerState, error) {
	var s SchedulerState
	_, err := readStrict(filepath.Join(dir, SchedulerFile), &s)
	if err != nil {
		return SchedulerState{}, err
	}
	return s, nil
}

// WriteScheduler saves scheduler.json.
func WriteScheduler(dir string, s SchedulerState) error { return write(dir, SchedulerFile, s) }

// Interrupted is the result of a run whose record says running but whose
// lock nobody holds.
const Interrupted = "The run ended without finishing: the host restarted or the process was killed. The next run goes on from where it stopped."

// Effective returns r as it stands, with a running record whose lock is
// not held reported as failed.
func Effective(r *Record, held bool) *Record {
	if r == nil || r.Outcome != OutcomeRunning || held {
		return r
	}
	c := *r
	c.Outcome = OutcomeFailed
	c.Result = Interrupted
	return &c
}
