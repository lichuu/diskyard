package job

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"diskyard/internal/fileutil"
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
	lockFile    = "lock"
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

func strictJSON(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the value")
	}
	return nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return fileutil.WriteAtomic(path, append(data, '\n'), 0o600)
}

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
var ErrRunning = errors.New("already running")

// lockWait is how long Lock tries: a reader probing the lock (Held) holds it
// for an instant, which must not make a starting run give up.
var lockWait = 2 * time.Second

// Lock takes the job's exclusive lock, shared by its backup and verify runs,
// so they never overlap. It is released when the process ends, however it
// ends, so there is never a stale lock to remove.
func Lock(ctx context.Context, dir string) (unlock func(), err error) {
	f, err := openLock(dir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, lockWait)
	defer cancel()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ErrRunning
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func openLock(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, lockFile), os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
}

// Held reports whether a run holds the job's lock now. It takes the lock
// shared for an instant; a run starting at that moment waits for it (Lock).
func Held(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	return errors.Is(err, syscall.EWOULDBLOCK)
}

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

// Request is what the daemon leaves for the run it starts, so the run
// records why it started. A run started any other way finds none and is
// manual.
type Request struct {
	Trigger string    `json:"trigger"`
	At      time.Time `json:"at"`
}

func requestFile(kind string) string { return "request-" + kind + ".json" }

// WriteRequest leaves a request for the next run of that kind.
func WriteRequest(dir, kind string, r Request) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, requestFile(kind)), r)
}

// takeRequest reads and removes the request for a run of that kind. One
// older than an hour is not this run's.
func takeRequest(dir, kind string, now time.Time) string {
	p := filepath.Join(dir, requestFile(kind))
	data, err := os.ReadFile(p)
	if err != nil {
		return TriggerManual
	}
	_ = os.Remove(p)
	var r Request
	if strictJSON(data, &r) != nil || now.Sub(r.At) > time.Hour || r.At.After(now.Add(time.Minute)) {
		return TriggerManual
	}
	switch r.Trigger {
	case TriggerSchedule, TriggerCatchUp, TriggerManual:
		return r.Trigger
	}
	return TriggerManual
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

// maxLogSize caps one run's log; what comes after is dropped with a note.
var maxLogSize int64 = 16 << 20

// logFile is one run's log: every line redacted, the previous run's log
// kept as <name>.1.
type logFile struct {
	mu      sync.Mutex
	f       *os.File
	size    int64
	full    bool
	secrets []string
	now     func() time.Time
	// echo, when set, gets every line too (the command line's output).
	echo io.Writer
}

func openLog(path string, now func() time.Time) (*logFile, error) {
	if _, err := os.Stat(path); err == nil {
		if err := os.Rename(path, path+".1"); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_APPEND|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	return &logFile{f: f, now: now}, nil
}

// line writes one line, redacted, with the time.
func (l *logFile) line(format string, a ...any) {
	if l == nil {
		return
	}
	msg := fmt.Sprintf(format, a...)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.full {
		return
	}
	msg = redactAll(msg, l.secrets)
	text := l.now().Format("2006-01-02 15:04:05 ") + strings.ToValidUTF8(msg, "?") + "\n"
	if l.size+int64(len(text)) > maxLogSize {
		text = l.now().Format("2006-01-02 15:04:05 ") + "[the log is full; later output is not kept]\n"
		l.full = true
	}
	n, _ := l.f.WriteString(text)
	l.size += int64(n)
	if l.echo != nil {
		_, _ = io.WriteString(l.echo, text)
	}
}

func (l *logFile) close() {
	if l != nil {
		_ = l.f.Close()
	}
}

// ReadLogTail returns the end of a log, at most max bytes, starting at a
// line; truncated says the log is longer. No log yet is "".
func ReadLogTail(path string, max int64) (text string, truncated bool, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	start := int64(0)
	if fi.Size() > max {
		start, truncated = fi.Size()-max, true
	}
	data, err := io.ReadAll(io.NewSectionReader(f, start, fi.Size()-start))
	if err != nil {
		return "", false, err
	}
	if truncated {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	return strings.ToValidUTF8(string(data), "?"), truncated, nil
}

// cut shortens s to at most n characters, on a character boundary.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-3]) + "..."
}
