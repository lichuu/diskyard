package sched

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fixedTime = time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)

func TestLogRotationAndRedaction(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "run.log")
	now := func() time.Time { return fixedTime }
	l, err := OpenLog(p, now)
	if err != nil {
		t.Fatal(err)
	}
	l.Redact = func(s string) string { return strings.ReplaceAll(s, "s3cret", "[redacted]") }
	l.Line("first run, password s3cret")
	l.Close()
	l, _ = OpenLog(p, now)
	old := MaxLogSize
	MaxLogSize = 200
	defer func() { MaxLogSize = old }()
	for i := 0; i < 20; i++ {
		l.Line("second run line %d", i)
	}
	l.Close()
	prev, _ := os.ReadFile(p + ".1")
	if !strings.Contains(string(prev), "password [redacted]") || strings.Contains(string(prev), "s3cret") {
		t.Errorf("rotated log: %q", prev)
	}
	cur, _ := os.ReadFile(p)
	if int64(len(cur)) > MaxLogSize+100 || !strings.Contains(string(cur), "the log is full") {
		t.Errorf("log not capped: %d bytes", len(cur))
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	text, trunc, err := ReadLogTail(p, 60)
	if err != nil || !trunc || strings.HasPrefix(text, "line") || len(text) > 60 {
		t.Errorf("tail %q %v %v", text, trunc, err)
	}
	if text, trunc, err := ReadLogTail(filepath.Join(dir, "none"), 10); text != "" || trunc || err != nil {
		t.Error("missing log")
	}
}

func TestTakeRequest(t *testing.T) {
	dir := t.TempDir()
	if r := TakeRequest(dir, "sync", fixedTime); r.Trigger != TriggerManual || r.By != "" || r.Force {
		t.Errorf("none: %+v", r)
	}
	_ = WriteRequest(dir, "sync", Request{Trigger: TriggerManual, At: fixedTime, By: "alice", Force: true})
	if r := TakeRequest(dir, "sync", fixedTime); r.By != "alice" || !r.Force {
		t.Errorf("manual: %+v", r)
	}
	// A scheduled start never carries a person or a force.
	_ = WriteRequest(dir, "sync", Request{Trigger: TriggerSchedule, At: fixedTime, By: "alice", Force: true})
	if r := TakeRequest(dir, "sync", fixedTime); r.Trigger != TriggerSchedule || r.By != "" || r.Force {
		t.Errorf("schedule: %+v", r)
	}
	// Damaged, stale and future requests are manual with nobody named.
	_ = os.WriteFile(filepath.Join(dir, "request-sync.json"), []byte(`{"trigger":"manual","force":true,"x":1}`), 0o600)
	if r := TakeRequest(dir, "sync", fixedTime); r.Force {
		t.Errorf("damaged: %+v", r)
	}
	_ = WriteRequest(dir, "sync", Request{Trigger: TriggerManual, At: fixedTime.Add(time.Hour), Force: true})
	if r := TakeRequest(dir, "sync", fixedTime); r.Force {
		t.Errorf("future: %+v", r)
	}
	_ = WriteRequest(dir, "sync", Request{Trigger: "bogus", At: fixedTime, Force: true})
	if r := TakeRequest(dir, "sync", fixedTime); r.Force || r.Trigger != TriggerManual {
		t.Errorf("bogus: %+v", r)
	}
}

func TestLock(t *testing.T) {
	old := LockWait
	LockWait = 50 * time.Millisecond
	defer func() { LockWait = old }()
	dir := filepath.Join(t.TempDir(), "x")
	if Held(dir) {
		t.Error("held before")
	}
	unlock, err := Lock(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if !Held(dir) {
		t.Error("not held")
	}
	if _, err := Lock(context.Background(), dir); err != ErrRunning {
		t.Errorf("second lock: %v", err)
	}
	unlock()
	if Held(dir) {
		t.Error("held after")
	}
}
