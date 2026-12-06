package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"diskyard/internal/store"
)

func auditLines(t *testing.T, a *App) []AuditEntry {
	t.Helper()
	data, err := os.ReadFile(a.AuditPath())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []AuditEntry
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		var e AuditEntry
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		if _, err := time.Parse(time.RFC3339, e.Time); err != nil || !strings.HasSuffix(e.Time, "Z") {
			t.Fatalf("time %q", e.Time)
		}
		out = append(out, e)
	}
	return out
}

func TestAuditEveryChange(t *testing.T) {
	f := newFixture(t)
	actx := WithActor(ctx, Actor{Name: "root (sudo: alice)", Via: "cli"})
	rev := func(n int) *int { return &n }
	steps := []struct {
		do                      func() error
		action, target, outcome string
		revision                *int
	}{
		{func() error { return f.app.AddUser(actx, "alice", "a good password") }, "user.add", "alice", "ok", nil},
		{func() error { _, err := f.app.CreateShare(actx, 0, f.share("media", "media")); return err }, "share.create", "media", "ok", rev(1)},
		{func() error { _, err := f.app.CreateShare(actx, 0, f.share("photos", "photos")); return err }, "share.create", "photos", "stale", nil},
		{func() error { _, err := f.app.UpdateShare(actx, 1, "media", f.share("media", "media")); return err }, "share.update", "media", "ok", rev(2)},
		{func() error { _, err := f.app.Reapply(actx, 2); return err }, "apply", "", "ok", nil},
		{func() error { return f.app.SetPassword(actx, "alice", "another good password") }, "user.password", "alice", "ok", nil},
		{func() error { return f.app.SetPassword(actx, "nobody-here", "another good password") }, "user.password", "nobody-here", "not_found", nil},
		{func() error { _, err := f.app.DeleteShare(actx, 2, "media"); return err }, "share.delete", "media", "ok", rev(3)},
		{func() error { return f.app.DeleteUser(actx, "alice") }, "user.delete", "alice", "ok", nil},
		{func() error {
			_, err := f.app.Restore(actx, func(context.Context, int) error { return nil })
			return err
		}, "reset", "", "ok", rev(4)},
	}
	for i, s := range steps {
		_ = s.do()
		lines := auditLines(t, f.app)
		if len(lines) != i+1 {
			t.Fatalf("step %d (%s): %d lines", i, s.action, len(lines))
		}
		e := lines[i]
		if e.Actor != "root (sudo: alice)" || e.Via != "cli" || e.Action != s.action || e.Target != s.target || e.Outcome != s.outcome ||
			(s.revision == nil) != (e.Revision == nil) || (s.revision != nil && *s.revision != *e.Revision) {
			t.Fatalf("step %d: %+v", i, e)
		}
	}
	data, _ := os.ReadFile(f.app.AuditPath())
	if strings.Contains(string(data), "good password") {
		t.Fatal("a password reached the audit log")
	}
	if fi, err := os.Stat(f.app.AuditPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	// Newest first, limited.
	got, err := f.app.AuditEntries(3)
	if err != nil || len(got) != 3 || got[0].Action != "reset" || got[2].Action != "share.delete" {
		t.Fatalf("entries: %+v %v", got, err)
	}
	if _, err := f.app.AuditEntries(501); err == nil {
		t.Fatal("limit over 500 accepted")
	}
	// A caller that set no actor is still logged.
	_, _ = f.app.CreateShare(ctx, 0, f.share("x", "media"))
	if l := auditLines(t, f.app); l[len(l)-1].Actor != "unknown" {
		t.Fatalf("%+v", l[len(l)-1])
	}
}

func TestAuditBusyIsLogged(t *testing.T) {
	f := newFixture(t)
	other := New(f.app.Sys, &store.Store{Path: f.app.Store.Path})
	unlock, err := f.app.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(WithActor(ctx, Actor{Name: "bob", Via: "mcp"}), 100*time.Millisecond)
	defer cancel()
	_, err = other.DeleteShare(short, 0, "media")
	unlock()
	wantCode(t, err, CodeBusy)
	l := auditLines(t, f.app)
	if len(l) != 1 || l[0].Outcome != "busy" || l[0].Actor != "bob" || l[0].Via != "mcp" {
		t.Fatalf("%+v", l)
	}
}

// A name holding a newline cannot start a second, forged line.
func TestAuditNewlineForgery(t *testing.T) {
	f := newFixture(t)
	forged := "x\n{\"time\":\"2020-01-01T00:00:00Z\",\"actor\":\"admin\",\"via\":\"web\",\"action\":\"share.delete\",\"target\":\"media\",\"outcome\":\"ok\"}"
	err := f.app.AddUser(ctx, forged, "a good password")
	wantCode(t, err, CodeInvalid)
	_, err = f.app.CreateShare(ctx, 0, f.share(forged, "media"))
	wantCode(t, err, CodeInvalid)
	l := auditLines(t, f.app)
	if len(l) != 2 || l[0].Target != forged || l[1].Target != forged || l[0].Outcome != "invalid" {
		t.Fatalf("%+v", l)
	}
	long := strings.Repeat("n", 1000)
	_ = f.app.DeleteUser(ctx, long)
	if l := auditLines(t, f.app); len(l[2].Target) > maxTarget+3 {
		t.Fatalf("target not bounded: %d", len(l[2].Target))
	}
}

func TestAuditRotation(t *testing.T) {
	f := newFixture(t)
	big := bytes.Repeat([]byte("x"), int(auditMaxSize)-10)
	if err := os.WriteFile(f.app.AuditPath(), append(big, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.app.AuditPath()+".1", []byte("older\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Reapply(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if l := auditLines(t, f.app); len(l) != 1 || l[0].Action != "apply" {
		t.Fatalf("new log: %+v", l)
	}
	old, err := os.ReadFile(f.app.AuditPath() + ".1")
	if err != nil || int64(len(old)) != auditMaxSize-9 {
		t.Fatalf("rotated log: %d bytes, %v", len(old), err)
	}
	// Reading goes on into the older file, skipping its unparsable lines.
	got, err := f.app.AuditEntries(10)
	if err != nil || len(got) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestAuditFailureIsAWarning(t *testing.T) {
	f := newFixture(t)
	if err := os.Mkdir(f.app.AuditPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	f.app.Log = newTestLogger(&logs)
	res, err := f.app.CreateShare(ctx, 0, f.share("media", "media"))
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "could not be written to the audit log") {
		t.Fatalf("%+v %v", res, err)
	}
	if !strings.Contains(logs.String(), "audit log") || strings.Contains(res.Warnings[0], f.dir) && f.app.Sys.Root != "" {
		t.Fatalf("stderr: %q", logs.String())
	}
	if f.state(t).Revision != 1 {
		t.Fatal("the change did not stand")
	}
}

func newTestLogger(b *bytes.Buffer) *log.Logger { return log.New(b, "", 0) }

// fillAudit makes the log n bytes of one unparsable line, so only real lines
// count when read back.
func fillAudit(t *testing.T, a *App, n int64) {
	t.Helper()
	if err := os.WriteFile(a.AuditPath(), append(bytes.Repeat([]byte("x"), int(n)-1), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func auditSize(t *testing.T, a *App) int64 {
	t.Helper()
	fi, err := os.Stat(a.AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// A sign-in line rotates a full log when it can take the change lock at once.
func TestAuditSessionRotatesWhenLockFree(t *testing.T) {
	f := newFixture(t)
	old := auditMaxSize
	auditMaxSize = 4096
	t.Cleanup(func() { auditMaxSize = old })
	fillAudit(t, f.app, auditMaxSize)
	f.app.RecordSession(ctx, "login.failed", "", "unauthorized")
	if l := auditLines(t, f.app); len(l) != 1 || l[0].Action != "login.failed" {
		t.Fatalf("new log: %+v", l)
	}
	if fi, err := os.Stat(f.app.AuditPath() + ".1"); err != nil || fi.Size() != auditMaxSize {
		t.Fatalf("rotated: %v %v", fi, err)
	}
}

// While someone else holds the change lock a sign-in line only appends; past
// four times the rotation size it rotates anyway.
func TestAuditSessionSkipsRotationUnderLockUntilCeiling(t *testing.T) {
	f := newFixture(t)
	old := auditMaxSize
	auditMaxSize = 4096
	t.Cleanup(func() { auditMaxSize = old })
	unlock, err := f.app.Store.Lock(ctx) // another holder, as another process would be
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	fillAudit(t, f.app, auditMaxSize)
	for auditSize(t, f.app) <= auditCeiling*auditMaxSize {
		before := auditSize(t, f.app)
		f.app.RecordSession(ctx, "login.failed", "", "unauthorized")
		if auditSize(t, f.app) <= before {
			t.Fatalf("rotated below the ceiling at %d bytes", before)
		}
		if _, err := os.Stat(f.app.AuditPath() + ".1"); err == nil {
			t.Fatal("rotated while the lock was held")
		}
	}
	f.app.RecordSession(ctx, "login.failed", "", "unauthorized")
	if l := auditLines(t, f.app); len(l) != 1 {
		t.Fatalf("not rotated past the ceiling: %d lines", len(l))
	}
	if fi, err := os.Stat(f.app.AuditPath() + ".1"); err != nil || fi.Size() <= auditCeiling*auditMaxSize {
		t.Fatalf("rotated file: %v %v", fi, err)
	}
}
