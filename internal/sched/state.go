package sched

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

// StrictJSON decodes one JSON value, refusing unknown fields and anything
// after it: a state file that does not parse is reported as damaged, never
// read as empty.
func StrictJSON(data []byte, v any) error {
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

// WriteJSON saves v indented, atomically, readable by root only.
func WriteJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return fileutil.WriteAtomic(path, append(data, '\n'), 0o600)
}

// LockFile is the name of a task's lock in its state directory.
const LockFile = "lock"

// ErrRunning means another run holds the task's lock.
var ErrRunning = errors.New("already running")

// LockWait is how long Lock tries: a reader probing the lock (Held) holds it
// for an instant, which must not make a starting run give up.
var LockWait = 2 * time.Second

// Lock takes the exclusive lock in dir. It is released when the process
// ends, however it ends, so there is never a stale lock to remove.
func Lock(ctx context.Context, dir string) (unlock func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, LockFile), os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, LockWait)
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

// Held reports whether a run holds the lock in dir now. It takes the lock
// shared for an instant; a run starting at that moment waits for it (Lock).
func Held(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, LockFile), os.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	return errors.Is(err, syscall.EWOULDBLOCK)
}

// Request is what the daemon leaves for the run it starts, so the run
// records why it started and for whom. A run started any other way finds
// none and is manual.
type Request struct {
	Trigger string    `json:"trigger"`
	At      time.Time `json:"at"`
	// By is who asked, for a manual start through the daemon.
	By string `json:"by,omitempty"`
	// Force is a manual start that overrides a guard (pool maintenance:
	// "sync anyway"). Only honoured when Trigger is manual.
	Force bool `json:"force,omitempty"`
}

func requestFile(kind string) string { return "request-" + kind + ".json" }

// WriteRequest leaves a request for the next run of that kind.
func WriteRequest(dir, kind string, r Request) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return WriteJSON(filepath.Join(dir, requestFile(kind)), r)
}

// TakeRequest reads and removes the request for a run of that kind. None,
// a damaged one, one older than an hour or one from the future is not this
// run's, and the run is manual with nobody named.
func TakeRequest(dir, kind string, now time.Time) Request {
	manual := Request{Trigger: TriggerManual, At: now}
	p := filepath.Join(dir, requestFile(kind))
	data, err := os.ReadFile(p)
	if err != nil {
		return manual
	}
	_ = os.Remove(p)
	var r Request
	if StrictJSON(data, &r) != nil || now.Sub(r.At) > time.Hour || r.At.After(now.Add(time.Minute)) {
		return manual
	}
	switch r.Trigger {
	case TriggerSchedule, TriggerCatchUp:
		r.By, r.Force = "", false
		return r
	case TriggerManual:
		r.By = Cut(strings.ToValidUTF8(r.By, "?"), 200)
		return r
	}
	return manual
}

// MaxLogSize caps one run's log; what comes after is dropped with a note.
var MaxLogSize int64 = 16 << 20

// Log is one run's log: every line redacted and timestamped, the previous
// run's log kept as <name>.1.
type Log struct {
	mu   sync.Mutex
	f    *os.File
	size int64
	full bool
	now  func() time.Time
	// Redact, when set, is applied to every line before it is written.
	Redact func(string) string
	// Echo, when set, gets every line too (the command line's output).
	Echo io.Writer
}

// OpenLog starts a new log at path, keeping the old one as path.1.
func OpenLog(path string, now func() time.Time) (*Log, error) {
	if _, err := os.Stat(path); err == nil {
		if err := os.Rename(path, path+".1"); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_APPEND|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	return &Log{f: f, now: now}, nil
}

// Line writes one line, redacted, with the time.
func (l *Log) Line(format string, a ...any) {
	if l == nil {
		return
	}
	msg := fmt.Sprintf(format, a...)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.full {
		return
	}
	if l.Redact != nil {
		msg = l.Redact(msg)
	}
	text := l.now().Format("2006-01-02 15:04:05 ") + strings.ToValidUTF8(msg, "?") + "\n"
	if l.size+int64(len(text)) > MaxLogSize {
		text = l.now().Format("2006-01-02 15:04:05 ") + "[the log is full; later output is not kept]\n"
		l.full = true
	}
	n, _ := l.f.WriteString(text)
	l.size += int64(n)
	if l.Echo != nil {
		_, _ = io.WriteString(l.Echo, text)
	}
}

// Close closes the log; a nil log is fine.
func (l *Log) Close() {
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

// Cut shortens s to at most n characters, on a character boundary.
func Cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-3]) + "..."
}
