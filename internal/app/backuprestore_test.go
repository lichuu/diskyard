package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/sched"
	"diskyard/internal/system"
)

const (
	brSnap   = "4f1c2b7d9e0a3c5b6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e"
	brSecret = "correct-horse-battery"
)

// backupRestoreFixture has share docs at mnt/docs with report.odt as it is
// now, and a restic backup offsite whose one snapshot holds docs as it was:
// report.odt (changed since), Letters/Bank.pdf (gone since) and a link to
// /etc/passwd; and a Borg backup local.
func backupRestoreFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	docs := filepath.Join(f.dir, "mnt", "docs")
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShare(ctx, 0, f.share("docs", "docs")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docs, "report.odt"), []byte("now"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(f.dir, "offsite.env")
	if err := os.WriteFile(env, []byte("RESTIC_PASSWORD="+brSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.app.Sys.Cfg.Backups = []system.BackupConfig{
		{Name: "offsite", Kind: system.BackupRestic, Repository: "/srv/repo", EnvFile: env},
		{Name: "local", Kind: system.BackupBorg, Repository: "/srv/borg"},
	}
	f.runner.FakeDir = filepath.Join(f.dir, "fake")
	f.runner.RepoNames = map[string]string{"restic /srv/repo": "offsite"}
	snaps := fmt.Sprintf(`[{"time":"2026-03-01T02:00:00Z","hostname":"nas","paths":[%q],"tags":["nightly"],"id":%q,"short_id":%q}]`, docs, brSnap, brSnap[:8])
	files := filepath.Join(f.runner.FakeDir, "restic-offsite.files", docs)
	for name, data := range map[string]string{"report.odt": "then", "Letters/Bank.pdf": "bank", "Letters/School.pdf": "school"} {
		p := filepath.Join(files, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(files, "passwd")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.runner.FakeDir, "restic-offsite.json"), []byte(snaps), 0o644); err != nil {
		t.Fatal(err)
	}
	return f, docs
}

func backupAudit(t *testing.T, a *App) []string {
	t.Helper()
	var got []string
	for _, e := range auditLines(t, a) {
		if strings.HasPrefix(e.Action, "backup.restore") {
			got = append(got, e.Actor+" "+e.Action+" "+e.Outcome+" "+e.Target)
		}
	}
	return got
}

func TestBackupRestoreBrowse(t *testing.T) {
	f, docs := backupRestoreFixture(t)
	v, err := f.app.BackupSnapshots(ctx, "OFFSITE")
	if err != nil || v.Backup != "offsite" || len(v.Snapshots) != 1 || v.Snapshots[0].ID != brSnap || v.Snapshots[0].Host != "nas" || v.Restore != nil {
		t.Fatalf("%+v %v", v, err)
	}
	// The password went to restic in its environment, never its arguments.
	for _, c := range f.runner.CallList() {
		if strings.Contains(c, brSecret) {
			t.Errorf("the password reached the command line: %s", c)
		}
	}
	top, err := f.app.BackupFiles(ctx, "offsite", brSnap, "/")
	if err != nil || len(top.Entries) != 1 || top.Entries[0].Kind != system.EntryFolder || top.Original != nil || top.Taken == nil {
		t.Fatalf("%+v %v", top, err)
	}
	in, err := f.app.BackupFiles(ctx, "offsite", brSnap, docs)
	if err != nil || len(in.Entries) != 3 || in.Entries[0].Name != "Letters" || in.Entries[1].Name != "passwd" || in.Entries[1].Kind != system.EntryLink ||
		in.Original == nil || in.Original.Share != "docs" || in.Original.Path != docs {
		t.Fatalf("%+v %v", in, err)
	}
	// Refusals: not in the snapshot, a file, a bad id, a bad path, Borg.
	_, err = f.app.BackupFiles(ctx, "offsite", brSnap, docs+"/nothing")
	wantCode(t, err, CodeNotFound, "is not in this snapshot")
	_, err = f.app.BackupFiles(ctx, "offsite", brSnap, docs+"/report.odt")
	wantCode(t, err, CodeInvalid, "is not a folder")
	_, err = f.app.BackupFiles(ctx, "offsite", "--repo=/x", "/")
	wantCode(t, err, CodeInvalid, "is not a restic snapshot id")
	_, err = f.app.BackupFiles(ctx, "offsite", brSnap, docs+"/../etc")
	wantCode(t, err, CodeInvalid)
	_, err = f.app.BackupFiles(ctx, "local", brSnap, "/")
	wantCode(t, err, CodeInvalid, "Borg backup", "borg extract")
	_, err = f.app.BackupSnapshots(ctx, "nosuch")
	wantCode(t, err, CodeNotFound)
}

func TestBackupRestoreFlow(t *testing.T) {
	f, docs := backupRestoreFixture(t)
	actx := WithActor(ctx, Actor{Name: "alice", Via: "cli"})
	// A changed file: beside the one there now, which is not touched.
	rec, err := f.app.StartBackupRestore(actx, "offsite", brSnap[:8], docs+"/report.odt", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Outcome != RestoreOK || rec.Name != "report (from backup 2026-03-01 "+time.Date(2026, 3, 1, 2, 0, 0, 0, time.UTC).Local().Format("15-04")+").odt" ||
		rec.To != docs || rec.Share != "docs" || rec.Kind != system.EntryFile || rec.By != "alice" || rec.Bytes == nil || *rec.Bytes != 4 ||
		!strings.Contains(rec.Result, "beside the one there now") || rec.Staging != "" {
		t.Fatalf("%+v", rec)
	}
	if b, _ := os.ReadFile(filepath.Join(docs, "report.odt")); string(b) != "now" {
		t.Error("the file there now was changed")
	}
	if b, _ := os.ReadFile(filepath.Join(docs, rec.Name)); string(b) != "then" {
		t.Error("the restored file")
	}
	// A folder, into another folder of the share, under its own name.
	into := filepath.Join(docs, "restored")
	if err := os.Mkdir(into, 0o755); err != nil {
		t.Fatal(err)
	}
	rec, err = f.app.StartBackupRestore(actx, "offsite", "latest", docs+"/Letters", into)
	if err != nil || rec.Name != "Letters" || rec.Kind != system.EntryFolder || rec.Snapshot != brSnap || rec.Result != "Put Letters back in "+into+"." {
		t.Fatalf("%+v %v", rec, err)
	}
	if b, _ := os.ReadFile(filepath.Join(into, "Letters", "Bank.pdf")); string(b) != "bank" {
		t.Error("the restored folder")
	}
	// A link comes back as a link, not what it points to.
	rec, err = f.app.StartBackupRestore(actx, "offsite", brSnap, docs+"/passwd", "")
	if err != nil || rec.Kind != system.EntryLink {
		t.Fatalf("%+v %v", rec, err)
	}
	if target, err := os.Readlink(filepath.Join(docs, "passwd")); err != nil || target != "/etc/passwd" {
		t.Errorf("link %q %v", target, err)
	}
	latest, err := f.app.LatestBackupRestore(ctx, "offsite")
	if err != nil || latest == nil || latest.Name != "passwd" || latest.Outcome != RestoreOK {
		t.Errorf("%+v %v", latest, err)
	}
	// No private folder is left anywhere.
	for _, d := range []string{docs, into} {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), system.RestoreStagingPrefix) {
				t.Errorf("left %s in %s", e.Name(), d)
			}
		}
	}

	// Refusals, each before restic restores anything.
	outside := filepath.Join(f.dir, "mnt", "photos") // in the roots, in no share
	for _, tt := range []struct {
		name, snap, path, to, code, msg string
	}{
		{"offsite", brSnap, "/", "", CodeInvalid, "not the whole backup"},
		{"offsite", brSnap, docs + "/../x", "", CodeInvalid, ""},
		{"offsite", brSnap, "relative/path", "", CodeInvalid, ""},
		{"offsite", brSnap, docs + "/nothing", "", CodeNotFound, "is not in this snapshot"},
		{"offsite", "nothex!", docs + "/report.odt", "", CodeInvalid, "is not a restic snapshot id"},
		{"offsite", brSnap, docs + "/report.odt", "/etc", CodeInvalid, "is not in a share"},
		{"offsite", brSnap, docs + "/report.odt", outside, CodeInvalid, "is not in a share"},
		{"offsite", brSnap, docs + "/report.odt", docs + "/../docs", CodeInvalid, "is not a folder path"},
		{"offsite", brSnap, docs + "/report.odt", docs + "/nofolder", CodeInvalid, "does not exist"},
		{"offsite", brSnap, "/srv/elsewhere/x.txt", "", CodeInvalid, "choose a folder in a share"},
		{"local", brSnap, docs + "/report.odt", "", CodeInvalid, "Borg"},
	} {
		_, err := f.app.StartBackupRestore(actx, tt.name, tt.snap, tt.path, tt.to)
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != tt.code || !strings.Contains(ae.Msg, tt.msg) {
			t.Errorf("%s %s %s: %v", tt.snap, tt.path, tt.to, err)
		}
	}
	// A link on the way to the folder is refused.
	if err := os.Symlink("/etc", filepath.Join(docs, "etc")); err != nil {
		t.Fatal(err)
	}
	_, err = f.app.StartBackupRestore(actx, "offsite", brSnap, docs+"/report.odt", docs+"/etc")
	wantCode(t, err, CodeInvalid)

	got := backupAudit(t, f.app)
	want := []string{
		"alice backup.restore ok offsite@" + brSnap[:8] + ":" + docs + "/report.odt -> " + filepath.Join(docs, "report (from backup"),
		"alice backup.restore ok offsite@" + brSnap[:8] + ":" + docs + "/Letters -> " + into + "/Letters",
		"alice backup.restore ok offsite@" + brSnap[:8] + ":" + docs + "/passwd -> " + docs + "/passwd",
	}
	if len(got) != 3+12 {
		t.Fatalf("audit:\n%s", strings.Join(got, "\n"))
	}
	for i, w := range want {
		if !strings.HasPrefix(got[i], w) {
			t.Errorf("audit line %d %q, want %q", i, got[i], w)
		}
	}
	if !strings.HasPrefix(got[3], "alice backup.restore invalid offsite@") {
		t.Errorf("refusal audit %q", got[3])
	}
}

// A restic failure is said plainly and never carries the password, in the
// error, the record or the audit log.
func TestBackupRestoreNoSecrets(t *testing.T) {
	f, docs := backupRestoreFixture(t)
	f.runner.Fail = map[string]string{"restic": "Fatal: wrong password or no key found (tried " + brSecret + ")\n"}
	_, err := f.app.BackupSnapshots(ctx, "offsite")
	wantCode(t, err, CodeInternal, "wrong password", "Set it again")
	if strings.Contains(err.Error(), brSecret) {
		t.Errorf("secret in %v", err)
	}
	_, err = f.app.StartBackupRestore(ctx, "offsite", brSnap, docs+"/report.odt", "")
	if err == nil || strings.Contains(err.Error(), brSecret) {
		t.Errorf("%v", err)
	}
	data, _ := os.ReadFile(f.app.AuditPath())
	if strings.Contains(string(data), brSecret) {
		t.Error("the password is in the audit log")
	}
}

func TestBackupRestoreOneAtATimeAndLeftover(t *testing.T) {
	f, docs := backupRestoreFixture(t)
	dir := f.app.backupRestoreDir("offsite")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := sched.Lock(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.app.StartBackupRestore(ctx, "offsite", brSnap, docs+"/report.odt", "")
	wantCode(t, err, CodeRunning, "is going on")
	unlock()
	// Killed: it reads as failed after a while, and its private folder is
	// removed by the next restore.
	staging := system.RestoreStagingPrefix + "abcdefghijkl"
	if err := os.MkdirAll(filepath.Join(docs, staging, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeBackupRestore(dir, BackupRestoreRecord{Backup: "offsite", Snapshot: brSnap, Path: docs + "/report.odt", To: docs,
		Started: time.Now().Add(-time.Hour).UTC(), Outcome: RestoreRunning, Staging: filepath.Join(docs, staging)}); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.app.LatestBackupRestore(ctx, "offsite"); r.Outcome != RestoreFailed || !strings.Contains(r.Result, "ended without finishing") || r.Staging != "" {
		t.Errorf("%+v", r)
	}
	if rec, err := f.app.StartBackupRestore(ctx, "offsite", brSnap, docs+"/report.odt", ""); err != nil || rec.Outcome != RestoreOK {
		t.Fatalf("%+v %v", rec, err)
	}
	if _, err := os.Stat(filepath.Join(docs, staging)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("leftover not removed: %v", err)
	}
}

// Room is checked first, with numbers.
func TestBackupRestoreRoom(t *testing.T) {
	f, docs := backupRestoreFixture(t)
	big := filepath.Join(f.runner.FakeDir, "restic-offsite.files", docs, "big.bin")
	if err := os.WriteFile(big, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A sparse file far larger than any disk the tests run on.
	if err := os.Truncate(big, 1<<60); err != nil {
		t.Skip("no sparse files here:", err)
	}
	_, err := f.app.StartBackupRestore(ctx, "offsite", brSnap, docs+"/big.bin", "")
	wantCode(t, err, CodeInvalid, "needs about", "free. Make room first")
	if entries, _ := os.ReadDir(docs); len(entries) != 1 {
		t.Errorf("something was left: %v", entries)
	}
}

// The web service starts the unit and returns; without the unit it says
// so, and what to run instead.
func TestBackupRestoreUnit(t *testing.T) {
	f, docs := backupRestoreFixture(t)
	f.app.VolumeHelper = true
	f.runner.Units = map[string]string{}
	_, err := f.app.StartBackupRestore(ctx, "offsite", brSnap, docs+"/report.odt", "")
	wantCode(t, err, CodeStartFailed, "diskyard-backup-restore@.service is not installed",
		"diskyard backup restore offsite "+brSnap[:8]+" "+docs+"/report.odt --to "+docs)
	f.runner.Units = map[string]string{BackupRestoreUnit("offsite"): "inactive"}
	rec, err := f.app.StartBackupRestore(ctx, "offsite", brSnap, docs+"/report.odt", "")
	if err != nil || rec.Outcome != RestoreRunning || rec.Unit != BackupRestoreUnit("offsite") {
		t.Fatalf("%+v %v", rec, err)
	}
	// What the unit runs takes the request and restores.
	f.app.VolumeHelper = false
	done, err := f.app.BackupRestoreRun(ctx, "offsite")
	if err != nil || done.Outcome != RestoreOK || !strings.HasPrefix(done.Name, "report (from backup") {
		t.Fatalf("%+v %v", done, err)
	}
	if _, err := f.app.BackupRestoreRun(ctx, "offsite"); err == nil {
		t.Error("a request was taken twice")
	}
}

// Stopped: restic is stopped, the private folder goes, nothing is put in
// place, and the record says who stopped it. The demo's limit counts.
func TestBackupRestoreStopAndLimit(t *testing.T) {
	f, docs := backupRestoreFixture(t)
	f.app.Serving = true
	f.app.Limits.Restores = 2
	f.runner.SetResticPace(time.Hour) // until stopped
	actx := WithActor(ctx, Actor{Name: "bob", Via: "web"})
	rec, err := f.app.StartBackupRestore(actx, "offsite", brSnap, docs+"/Letters", "")
	if err != nil || rec.Outcome != RestoreRunning {
		t.Fatalf("%+v %v", rec, err)
	}
	staged := func() bool {
		entries, _ := os.ReadDir(docs)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), system.RestoreStagingPrefix) {
				return true
			}
		}
		return false
	}
	waitUntil(t, "restic to start", func() bool {
		r, _ := f.app.LatestBackupRestore(ctx, "offsite")
		return staged() && r.Progress != nil
	})
	_, err = f.app.StartBackupRestore(actx, "offsite", brSnap, docs+"/report.odt", "")
	wantCode(t, err, CodeRunning)
	if _, err := f.app.StopBackupRestore(actx, "offsite"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the stop", func() bool {
		r, _ := f.app.LatestBackupRestore(ctx, "offsite")
		// The record is saved just before the run lets go of its lock.
		return r.Outcome == RestoreFailed && !sched.Held(f.app.backupRestoreDir("offsite"))
	})
	r, _ := f.app.LatestBackupRestore(ctx, "offsite")
	if r.Result != "The restore was stopped by bob before it finished. Nothing was put in place." {
		t.Errorf("%q", r.Result)
	}
	if staged() {
		t.Error("the private folder is still there")
	}
	if _, err := os.Stat(filepath.Join(docs, "Letters")); !errors.Is(err, os.ErrNotExist) {
		t.Error("something was put in place")
	}
	_, err = f.app.StopBackupRestore(actx, "offsite")
	wantCode(t, err, CodeInvalid, "Nothing is being restored")
	// The second of two; the third is refused.
	f.runner.SetResticPace(0)
	if _, err := f.app.StartBackupRestore(actx, "offsite", brSnap, docs+"/report.odt", ""); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the restore", func() bool {
		r, _ := f.app.LatestBackupRestore(ctx, "offsite")
		// The record is saved just before the run lets go of its lock.
		return r.Outcome == RestoreOK && !sched.Held(f.app.backupRestoreDir("offsite"))
	})
	_, err = f.app.StartBackupRestore(actx, "offsite", brSnap, docs+"/report.odt", "")
	wantCode(t, err, CodeInvalid, "allows 2 restores")
	// After the refusal while it ran: the stop and the restore it ended, in
	// any order. The ended restore writes its line after its record, so the
	// second stop's refusal may come first.
	got := backupAudit(t, f.app)
	first := strings.Join(got[1:min(4, len(got))], "\n")
	if !strings.Contains(first, "bob backup.restore.stop ok offsite@"+brSnap[:8]) || !strings.Contains(first, "bob backup.restore internal offsite@"+brSnap[:8]) {
		t.Errorf("audit:\n%s", strings.Join(got, "\n"))
	}
}
