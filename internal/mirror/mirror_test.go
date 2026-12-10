package mirror

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/sched"
	"diskyard/internal/system"
)

type fixture struct {
	sys   *system.System
	root  string
	state string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{sys: sys, root: sys.Root, state: filepath.Join(sys.Root, "var/lib/diskyard")}
	f.write(t, "fake/rclone-remotes.txt", "b2:\n")
	for name, body := range map[string]string{"a.jpg": "aaaa", "b.jpg": "bbbb", "sub/c.txt": "cc", "x.tmp": "t"} {
		f.write(t, "mnt/photos/"+name, body)
	}
	return f
}

func (f *fixture) write(t *testing.T, rel, body string) {
	t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) remote(rel string) string {
	return filepath.Join(f.root, "fake/rclone/b2/bucket/photos", rel)
}

func (f *fixture) task(m system.MirrorConfig, kind string) *Task {
	return &Task{Entry: m, StateDir: f.state, Rclone: f.sys.Rclone, CheckSource: f.sys.CheckMirrorSourceReady, Kind: kind, Secrets: []string{"s3cr3t-value"}}
}

func entry(mode string) system.MirrorConfig {
	return system.MirrorConfig{Name: "photos", Source: "/mnt/photos", Destination: "b2:bucket/photos", Mode: mode,
		Schedule: system.JobSchedule{At: "03:00"}, Excludes: []string{"*.tmp"}}
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestCopyNeverDeletesAndMirrorGuardsDeletes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// A check changes nothing and counts what a run would do.
	rec, err := f.task(entry(system.MirrorCopy), KindCheck).Run(ctx)
	if err != nil || rec.Outcome != OutcomeOK || rec.Counts == nil || rec.Counts.New != 3 || rec.Counts.Bytes != 10 || len(rec.Items) != 3 {
		t.Fatalf("check: %v %+v %+v", err, rec, rec.Counts)
	}
	if exists(f.remote("a.jpg")) {
		t.Fatal("a check copied a file")
	}
	if rec.Fingerprint != Fingerprint(entry(system.MirrorCopy)) {
		t.Errorf("fingerprint %q", rec.Fingerprint)
	}

	// A copy copies, leaving the excluded file out.
	rec, err = f.task(entry(system.MirrorCopy), KindRun).Run(ctx)
	if err != nil || rec.Outcome != OutcomeOK || rec.Counts.New != 3 || !exists(f.remote("sub/c.txt")) || exists(f.remote("x.tmp")) {
		t.Fatalf("copy: %v %+v %+v", err, rec, rec.Counts)
	}

	// A file gone from the folder stays at the destination with copy.
	if err := os.Remove(filepath.Join(f.root, "mnt/photos/a.jpg")); err != nil {
		t.Fatal(err)
	}
	f.write(t, "mnt/photos/b.jpg", "bbbbbb")
	rec, _ = f.task(entry(system.MirrorCopy), KindRun).Run(ctx)
	if rec.Outcome != OutcomeOK || rec.Counts.Updated != 1 || rec.Counts.Deleted != 0 || !exists(f.remote("a.jpg")) {
		t.Fatalf("copy again: %+v %+v", rec, rec.Counts)
	}

	// Checking as a mirror says what would be deleted, and changes nothing.
	ct := f.task(entry(system.MirrorCopy), KindCheck)
	ct.Mode = system.MirrorMirror
	rec, _ = ct.Run(ctx)
	if rec.Outcome != OutcomeOK || rec.Mode != system.MirrorMirror || rec.Counts.Deleted != 1 || len(rec.Items) != 1 || rec.Items[0] != (Item{"delete", "a.jpg", 4}) {
		t.Fatalf("mirror check: %+v %+v", rec, rec.Items)
	}
	if !exists(f.remote("a.jpg")) {
		t.Fatal("a check deleted a file")
	}
	m := entry(system.MirrorMirror)
	if rec.Fingerprint != Fingerprint(m) {
		t.Errorf("mirror check fingerprint %q, want %q", rec.Fingerprint, Fingerprint(m))
	}

	// The delete limit stops a mirror and says how to allow it once.
	zero := 0
	m.MaxDelete = &zero
	rec, _ = f.task(m, KindRun).Run(ctx)
	if rec.Outcome != OutcomeFailed || rec.Counts.DeletesRefused != 1 || !strings.Contains(rec.Result, "--allow-deletes 1") || !exists(f.remote("a.jpg")) {
		t.Fatalf("limit: %+v %+v", rec, rec.Counts)
	}
	// Allowed once, the deletion goes through.
	run := f.task(m, KindRun)
	run.AllowDeletes = 1
	rec, _ = run.Run(ctx)
	if rec.Outcome != OutcomeOK || rec.Counts.Deleted != 1 || exists(f.remote("a.jpg")) || rec.AllowDeletes != 1 {
		t.Fatalf("allowed: %+v %+v", rec, rec.Counts)
	}

	// rclone gives up at the first deletion past the limit; the refused
	// ones are counted with a dry run, so "allow N" covers them all. A
	// check is not held to the limit.
	for _, n := range []string{"old1", "old2", "old3"} {
		f.write(t, "fake/rclone/b2/bucket/photos/"+n, "x")
	}
	one := 1
	m.MaxDelete = &one
	rec, _ = f.task(m, KindRun).Run(ctx)
	if rec.Outcome != OutcomeFailed || rec.Counts.Deleted != 1 || rec.Counts.DeletesRefused != 2 || !strings.Contains(rec.Result, "--allow-deletes 3") {
		t.Fatalf("limit of 1: %+v %+v", rec, rec.Counts)
	}
	rec, _ = f.task(m, KindCheck).Run(ctx)
	if rec.Outcome != OutcomeOK || rec.Counts.Deleted != 2 {
		t.Fatalf("check past the limit: %+v %+v", rec, rec.Counts)
	}

	h, err := ReadHistory(Dir(f.state, "photos"))
	if err != nil || len(h) != 8 || h[0].Items != nil {
		t.Fatalf("history: %v %d", err, len(h))
	}
}

func TestEmptyOrMissingSourceIsRefused(t *testing.T) {
	f := newFixture(t)
	if err := os.MkdirAll(filepath.Join(f.root, "mnt/empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{"/mnt/empty", "/mnt/missing"} {
		m := entry(system.MirrorMirror)
		m.Source = src
		rec, err := f.task(m, KindRun).Run(context.Background())
		if err != nil || rec.Outcome != OutcomeRefused || !strings.Contains(rec.Result, "nothing was sent") {
			t.Errorf("%s: %v %+v", src, err, rec)
		}
	}
	if exists(filepath.Join(f.root, "fake/rclone/b2")) {
		t.Error("rclone ran")
	}
}

func TestFailureIsReducedAndRedacted(t *testing.T) {
	f := newFixture(t)
	f.write(t, "fake/rclone/b2.fail", "Failed to copy: 403 Forbidden: key s3cr3t-value is not allowed\nsecond line")
	rec, _ := f.task(entry(system.MirrorCopy), KindRun).Run(context.Background())
	if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Error, "403 Forbidden") || strings.Contains(rec.Error+rec.Result, "s3cr3t") || !strings.Contains(rec.Error, "[redacted]") {
		t.Fatalf("%+v", rec)
	}
	log, _, err := sched.ReadLogTail(filepath.Join(Dir(f.state, "photos"), LogFile(KindRun)), 1<<20)
	if err != nil || strings.Contains(log, "s3cr3t") {
		t.Fatalf("log: %v %q", err, log)
	}
	// An unknown remote.
	m := entry(system.MirrorCopy)
	m.Destination = "nosuch:bucket"
	rec, _ = f.task(m, KindRun).Run(context.Background())
	if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Error, "didn't find section") {
		t.Fatalf("unknown remote: %+v", rec)
	}
}

func TestStopAndLock(t *testing.T) {
	f := newFixture(t)
	old := sched.LockWait
	sched.LockWait = 50 * time.Millisecond
	defer func() { sched.LockWait = old }()
	f.sys.Runner.(*system.DevRunner).SetRclonePace(300 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Record, 1)
	go func() {
		rec, _ := f.task(entry(system.MirrorCopy), KindRun).Run(ctx)
		done <- rec
	}()
	dir := Dir(f.state, "photos")
	deadline := time.Now().Add(5 * time.Second)
	for !sched.Held(dir) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := f.task(entry(system.MirrorCopy), KindRun).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("second run: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	cancel()
	rec := <-done
	if rec.Outcome != OutcomeStopped {
		t.Fatalf("%+v", rec)
	}
}

func TestTakeRequest(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if err := WriteRequest(dir, Request{Kind: KindCheck, Trigger: sched.TriggerSchedule, At: now, By: "x", AllowDeletes: 5, Mode: "mirror"}); err != nil {
		t.Fatal(err)
	}
	r := TakeRequest(dir, now)
	if r.Kind != KindRun || r.By != "" || r.AllowDeletes != 0 || r.Mode != "" {
		t.Errorf("scheduled: %+v", r)
	}
	if err := WriteRequest(dir, Request{Kind: KindRun, Trigger: sched.TriggerManual, At: now.Add(-2 * time.Hour), AllowDeletes: 5}); err != nil {
		t.Fatal(err)
	}
	if r := TakeRequest(dir, now); r.AllowDeletes != 0 || r.Kind != KindRun {
		t.Errorf("old: %+v", r)
	}
	if err := WriteRequest(dir, Request{Kind: KindCheck, Trigger: sched.TriggerManual, At: now, Mode: "bisync"}); err != nil {
		t.Fatal(err)
	}
	if r := TakeRequest(dir, now); r.Mode != "" || r.Kind != KindCheck {
		t.Errorf("mode: %+v", r)
	}
}

func TestVersionOK(t *testing.T) {
	for v, want := range map[string]bool{"rclone v1.60.1-DEV": true, "rclone v1.76.1": true, "rclone v1.53.3-DEV": false, "rclone v2.0.0": true, "odd": true} {
		if VersionOK(v) != want {
			t.Errorf("%s", v)
		}
	}
}
