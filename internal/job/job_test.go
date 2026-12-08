package job

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/system"
)

// fakeExec stands in for the host: it records every command (the program's
// base name and its arguments, space-separated) and keeps just enough state
// for LVM snapshots and mounts to behave.
type fakeExec struct {
	mu      sync.Mutex
	calls   []string
	snaps   map[string]bool // vg/lv
	mounted map[string]bool
	// fail makes the first command whose line starts with it exit 1.
	fail string
	// handle, when set, answers a command first; ok false falls through.
	handle func(ctx context.Context, line string, c system.JobCommand) (code int, ok bool, err error)
	// backupOut is what restic backup prints, and backupCode its status.
	backupOut  []string
	backupCode int
}

func newFakeExec() *fakeExec {
	return &fakeExec{snaps: map[string]bool{}, mounted: map[string]bool{}, backupOut: []string{
		`{"message_type":"status","percent_done":0.5}`,
		`{"message_type":"summary","files_new":3,"files_changed":1,"files_unmodified":10,"dirs_new":1,"dirs_changed":2,"data_added":4096,"data_added_packed":2048,"total_files_processed":14,"total_bytes_processed":99999,"snapshot_id":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`,
	}}
}

func (f *fakeExec) Path(tool string) string { return "/usr/bin/" + tool }

func (f *fakeExec) Run(ctx context.Context, c system.JobCommand) (int, error) {
	line := strings.Join(append([]string{filepath.Base(c.Program)}, c.Args...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	fail := f.fail != "" && strings.HasPrefix(line, f.fail)
	if fail {
		f.fail = ""
	}
	f.mu.Unlock()
	if f.handle != nil {
		if code, ok, err := f.handle(ctx, line, c); ok {
			return code, err
		}
	}
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	if fail {
		c.Stderr("Fatal: it went wrong")
		return 1, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a := c.Args
	switch filepath.Base(c.Program) {
	case "lvcreate":
		f.snaps[a[len(a)-1][:strings.Index(a[len(a)-1], "/")]+"/"+a[3]] = true
	case "lvs":
		if !f.snaps[a[len(a)-1]] {
			c.Stderr("  Failed to find logical volume")
			return 5, nil
		}
	case "lvremove":
		delete(f.snaps, a[len(a)-1])
	case "mount":
		f.mounted[a[len(a)-1]] = true
	case "umount":
		delete(f.mounted, a[0])
	case "restic":
		if len(a) > 2 && a[2] == "backup" {
			for _, l := range f.backupOut {
				c.Stdout(l)
			}
			return f.backupCode, nil
		}
	}
	return 0, nil
}

func (f *fakeExec) isMounted(p string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mounted[p], nil
}

func (f *fakeExec) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

var fixedTime = time.Date(2026, 3, 1, 2, 30, 0, 0, time.UTC) // a Sunday

// testJob is a job with every kind of source, hooks, retention that prunes
// daily, and a verify with a sample restore.
func testJob(t *testing.T, f *fakeExec) *Job {
	t.Helper()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Job{
		Entry: system.BackupConfig{Name: "nightly", Kind: system.BackupRestic, Repository: "/srv/repo", EnvFile: "/etc/diskyard/nightly.env",
			Job: &system.BackupJob{
				Schedule: system.JobSchedule{At: "02:30"},
				Host:     "nas.example.com",
				Tags:     []string{"auto"},
				Sources: []system.JobSource{
					{Path: data, RequireContent: true},
					{LVMSnapshot: "vg0/vm-100-disk-0"},
					{Pull: "backup@router.example.com:/etc/config", Into: filepath.Join(root, "router")},
				},
				Excludes:  []string{"*.tmp"},
				Retention: &system.JobRetention{KeepDaily: 7, PruneOn: "daily"},
				Verify:    &system.JobVerify{Schedule: system.JobSchedule{At: "12:00", DayOfMonth: 1}, ReadDataSubset: "5%"},
				Before:    [][]string{{"/usr/local/bin/before-hook", "--stop"}},
				After:     [][]string{{"/usr/local/bin/after-hook", "--start"}},
			}},
		StateDir: filepath.Join(root, "state"),
		Exec:     f,
		Now:      func() time.Time { return fixedTime },
		Mounted:  f.isMounted,
		ReadEnv: func(string) ([]backup.EnvVar, error) {
			return []backup.EnvVar{{Name: "RESTIC_PASSWORD", Value: "hunter2-secret"}}, nil
		},
	}
}

func TestRunOrder(t *testing.T) {
	f := newFakeExec()
	j := testJob(t, f)
	rec, err := j.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v (%+v)", err, rec)
	}
	snapDir := filepath.Join(j.Dir(), "snap", "vm-100-disk-0")
	into := j.cfg().Sources[2].Into
	data := j.cfg().Sources[0].Path
	want := []string{
		"lvs --noheadings -o lv_name vg0/diskyard-nightly-vm-100-disk-0",
		"restic --repo /srv/repo unlock",
		"before-hook --stop",
		"lvcreate -qq -s -n diskyard-nightly-vm-100-disk-0 vg0/vm-100-disk-0",
		"lvchange -qq -ay -K vg0/diskyard-nightly-vm-100-disk-0",
		"mount -o ro,noload /dev/vg0/diskyard-nightly-vm-100-disk-0 " + snapDir,
		"rsync -a --delete -e /usr/bin/ssh -o BatchMode=yes -o ConnectTimeout=10 backup@router.example.com:/etc/config " + into + "/",
		"restic --repo /srv/repo backup --json --host nas.example.com --tag auto --exclude=*.tmp -- " + data + " " + snapDir + " " + into,
		"restic --repo /srv/repo forget --host nas.example.com --tag auto --keep-daily 7",
		"restic --repo /srv/repo prune --max-unused 10%",
		"after-hook --start",
		"umount " + snapDir,
		"lvs --noheadings -o lv_name vg0/diskyard-nightly-vm-100-disk-0",
		"lvremove -fy vg0/diskyard-nightly-vm-100-disk-0",
	}
	if got := f.lines(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if rec.State != StateOK || rec.SnapshotID != "01234567" || !rec.Pruned || rec.Trigger != TriggerManual || rec.Summary == nil || rec.Summary.FilesNew != 3 || rec.Summary.TotalBytesProcessed != 99999 {
		t.Errorf("record %+v", rec)
	}
	saved, err := ReadRecord(j.Dir(), KindBackup)
	if err != nil || saved == nil || saved.State != StateOK {
		t.Errorf("run.json %+v %v", saved, err)
	}
	hist, _ := ReadHistory(j.Dir())
	if len(hist) != 1 {
		t.Errorf("history %d", len(hist))
	}
}

// TestRunFailureAtEachStep fails each command in turn: the run fails at
// that step, the after commands run once the before step was reached, and
// the snapshot never outlives the run.
func TestRunFailureAtEachStep(t *testing.T) {
	cases := []struct {
		fail, step string
		after      bool
	}{
		{"restic --repo /srv/repo unlock", "unlock", false},
		{"before-hook", "before", true},
		{"lvcreate", "snapshot", true},
		{"lvchange", "snapshot", true},
		{"mount", "snapshot", true},
		{"rsync", "pull", true},
		{"restic --repo /srv/repo backup", "backup", true},
		{"restic --repo /srv/repo forget", "forget", true},
		{"restic --repo /srv/repo prune", "prune", true},
		{"after-hook", "after", true},
		{"umount", "cleanup", true},
	}
	for _, tc := range cases {
		t.Run(tc.step+"/"+tc.fail, func(t *testing.T) {
			f := newFakeExec()
			f.fail = tc.fail
			j := testJob(t, f)
			rec, err := j.Run(context.Background())
			if err == nil || rec.State != StateFailed {
				t.Fatalf("want a failure, got %+v", rec)
			}
			if rec.Step != tc.step {
				t.Errorf("step %q, want %q (%s)", rec.Step, tc.step, rec.Error)
			}
			if strings.Contains(rec.Error, "hunter2") {
				t.Errorf("secret in error: %s", rec.Error)
			}
			ran := false
			for _, l := range f.lines() {
				if strings.HasPrefix(l, "after-hook") {
					ran = true
				}
			}
			if ran != tc.after {
				t.Errorf("after hook ran %v, want %v:\n%s", ran, tc.after, strings.Join(f.lines(), "\n"))
			}
			if tc.fail != "umount" && (len(f.snaps) != 0 || len(f.mounted) != 0) {
				t.Errorf("left behind: snaps %v mounts %v", f.snaps, f.mounted)
			}
			saved, _ := ReadRecord(j.Dir(), KindBackup)
			if saved == nil || saved.State != StateFailed || saved.Finished == nil {
				t.Errorf("run.json %+v", saved)
			}
		})
	}
}

// TestRunEmptySourceGuard stops before restic backup when a guarded source
// is empty.
func TestRunEmptySourceGuard(t *testing.T) {
	f := newFakeExec()
	j := testJob(t, f)
	if err := os.Remove(filepath.Join(j.cfg().Sources[0].Path, "file")); err != nil {
		t.Fatal(err)
	}
	rec, _ := j.Run(context.Background())
	if rec.State != StateFailed || rec.Step != "guard" || !strings.Contains(rec.Error, "is empty") {
		t.Fatalf("%+v", rec)
	}
	for _, l := range f.lines() {
		if strings.Contains(l, " backup ") {
			t.Errorf("backup ran: %s", l)
		}
	}
	if len(f.snaps) != 0 || len(f.mounted) != 0 {
		t.Errorf("left behind: %v %v", f.snaps, f.mounted)
	}
}

// TestRunStopped cancels the run during restic backup, as SIGTERM does:
// the after commands and the cleanup still run, on a fresh context.
func TestRunStopped(t *testing.T) {
	f := newFakeExec()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.handle = func(c context.Context, line string, _ system.JobCommand) (int, bool, error) {
		if strings.HasPrefix(line, "restic --repo /srv/repo backup") {
			cancel()
			<-c.Done()
			return -1, true, c.Err()
		}
		return 0, false, nil
	}
	j := testJob(t, f)
	rec, err := j.Run(ctx)
	if err == nil || rec.State != StateFailed || rec.Step != "backup" || !strings.Contains(rec.Error, "stopped") {
		t.Fatalf("%+v", rec)
	}
	got := strings.Join(f.lines(), "\n")
	for _, w := range []string{"after-hook --start", "umount ", "lvremove -fy"} {
		if !strings.Contains(got, w) {
			t.Errorf("%q did not run after the stop:\n%s", w, got)
		}
	}
	if strings.Contains(got, "forget") {
		t.Error("forget ran after the stop")
	}
	if len(f.snaps) != 0 || len(f.mounted) != 0 {
		t.Errorf("left behind: %v %v", f.snaps, f.mounted)
	}
}

// TestRunLeftovers removes a snapshot an earlier crashed run left mounted.
func TestRunLeftovers(t *testing.T) {
	f := newFakeExec()
	j := testJob(t, f)
	snapDir := filepath.Join(j.Dir(), "snap", "vm-100-disk-0")
	f.snaps["vg0/diskyard-nightly-vm-100-disk-0"] = true
	f.mounted[snapDir] = true
	if _, err := j.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	l := f.lines()
	if l[0] != "umount "+snapDir || !strings.HasPrefix(l[2], "lvremove") || !strings.HasSuffix(l[3], "unlock") {
		t.Errorf("leftovers not cleaned first:\n%s", strings.Join(l, "\n"))
	}
}

func TestRunWarning(t *testing.T) {
	f := newFakeExec()
	f.backupCode = 3
	f.backupOut = append([]string{`{"message_type":"error","error":{"message":"permission denied"},"during":"archival","item":"/data/locked"}`}, f.backupOut...)
	j := testJob(t, f)
	rec, err := j.Run(context.Background())
	if err == nil || rec.State != StateWarning || rec.SnapshotID != "01234567" || rec.Step != "backup" {
		t.Fatalf("%+v %v", rec, err)
	}
	if !strings.Contains(rec.Error, "/data/locked: permission denied") || !strings.Contains(rec.Error, "snapshot 01234567") {
		t.Errorf("error %q", rec.Error)
	}
	if !strings.Contains(strings.Join(f.lines(), "\n"), "forget") {
		t.Error("retention did not run after a warning")
	}
}

func TestBackupOutput(t *testing.T) {
	var o backupOutput
	lines := []string{
		`{"message_type":"status","percent_done":0.1}`,
		`{"message_type":"verbose_status","action":"new","item":"/a"}`,
		`{"message_type":"error","error":{"message":"no such file"},"item":"/gone"}`,
		`not json at all`,
		`{"message_type":"summary","files_new":1,"files_changed":2,"files_unmodified":3,"dirs_new":4,"dirs_changed":5,"data_added":6,"data_added_packed":7,"total_files_processed":8,"total_bytes_processed":9,"snapshot_id":"abcdef0123456789"}`,
	}
	var logged []bool
	for _, l := range lines {
		logged = append(logged, o.stdout(l))
	}
	if logged[0] || logged[1] || !logged[2] || !logged[3] || !logged[4] {
		t.Errorf("logged %v", logged)
	}
	want := Summary{1, 2, 3, 4, 5, 6, 7, 8, 9}
	if o.summary == nil || *o.summary != want || o.snapshotID != "abcdef0123456789" || o.errors != 1 || o.firstErrs[0] != "/gone: no such file" {
		t.Errorf("%+v %+v", o, o.summary)
	}
	if shortID(o.snapshotID) != "abcdef01" {
		t.Errorf("short %q", shortID(o.snapshotID))
	}
}

func TestSecretSnapshotIDRedacted(t *testing.T) {
	fx := newFakeExec()
	j := testJob(t, fx)
	j.ReadEnv = func(string) ([]backup.EnvVar, error) {
		return []backup.EnvVar{{Name: "RESTIC_PASSWORD", Value: "89abcdef"}}, nil
	}
	rec, _ := j.Run(context.Background())
	if rec.SnapshotID != "[redacted]" {
		t.Errorf("snapshot id %q", rec.SnapshotID)
	}
}

func TestVerify(t *testing.T) {
	fx := newFakeExec()
	j := testJob(t, fx)
	j.cfg().Verify.RestoreSample = true
	j.cfg().Verify.SampleUnder = []string{"/data"}
	j.Rand = func(int64) int64 { return 0 } // always take the newest candidate: the last one listed
	content := strings.Repeat("y", 2000)
	fx.handle = func(_ context.Context, line string, c system.JobCommand) (int, bool, error) {
		switch {
		case strings.Contains(line, " ls --json"):
			c.Stdout(`{"struct_type":"snapshot","id":"fedcba9876543210","short_id":"fedcba98"}`)
			c.Stdout(`{"struct_type":"node","type":"file","path":"/data/a[1].txt","size":2000}`)
			c.Stdout(`{"struct_type":"node","type":"file","path":"/other/b.txt","size":2000}`)
			c.Stdout(`{"struct_type":"node","type":"file","path":"/data/tiny","size":10}`)
			return 0, true, nil
		case strings.Contains(line, " restore "):
			p := filepath.Join(j.restoreDir(), "data", "a[1].txt")
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				return 1, true, nil
			}
			return 0, true, os.WriteFile(p, []byte(content), 0o600)
		}
		return 0, false, nil
	}
	rec, err := j.Verify(context.Background())
	if err != nil {
		t.Fatalf("%v %+v", err, rec)
	}
	want := []string{
		"restic --repo /srv/repo unlock",
		"restic --repo /srv/repo check --read-data-subset=5%",
		"restic --repo /srv/repo ls --json --host nas.example.com --tag auto latest",
		"restic --repo /srv/repo restore fedcba9876543210 --target " + j.restoreDir() + ` --include=/data/a\[1\].txt`,
	}
	if got := fx.lines(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if rec.SampledFile != "/data/a[1].txt" || rec.State != StateOK || rec.Kind != KindVerify {
		t.Errorf("%+v", rec)
	}
	if _, err := os.Stat(j.restoreDir()); !os.IsNotExist(err) {
		t.Error("restore directory left behind")
	}
	if r, _ := ReadRecord(j.Dir(), KindVerify); r == nil || r.State != StateOK {
		t.Errorf("verify.json %+v", r)
	}
}

func TestVerifyCheckFails(t *testing.T) {
	fx := newFakeExec()
	fx.fail = "restic --repo /srv/repo check"
	j := testJob(t, fx)
	rec, err := j.Verify(context.Background())
	if err == nil || rec.Step != "check" || !strings.Contains(rec.Error, "it went wrong") {
		t.Fatalf("%+v", rec)
	}
}

// TestLockContention: a second run while one holds the lock fails at once,
// sends no heartbeat and leaves run.json alone.
func TestLockContention(t *testing.T) {
	var beats int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { beats++ }))
	defer srv.Close()
	fx := newFakeExec()
	j := testJob(t, fx)
	j.cfg().Heartbeat = &system.JobHeartbeat{Kind: system.HeartbeatHealthchecks, URLEnv: "HC_URL"}
	j.ReadEnv = func(string) ([]backup.EnvVar, error) { return []backup.EnvVar{{Name: "HC_URL", Value: srv.URL}}, nil }
	old := lockWait
	lockWait = 50 * time.Millisecond
	defer func() { lockWait = old }()
	unlock, err := Lock(context.Background(), j.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if !Held(j.Dir()) {
		t.Error("Held: false while locked")
	}
	for _, run := range []func(context.Context) (Record, error){j.Run, j.Verify} {
		_, err = run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "already running") {
			t.Errorf("err %v", err)
		}
	}
	if beats != 0 || len(fx.lines()) != 0 {
		t.Errorf("beats %d commands %v", beats, fx.lines())
	}
	if r, _ := ReadRecord(j.Dir(), KindBackup); r != nil {
		t.Errorf("run.json written: %+v", r)
	}
	unlock()
	if Held(j.Dir()) {
		t.Error("Held: true after unlock")
	}
}

// TestHeartbeatTarget: where a run reports, from the env file.
func TestHeartbeatTarget(t *testing.T) {
	g := &system.JobHeartbeat{Kind: system.HeartbeatGatus, URLEnv: "U", TokenEnv: "T", Endpoint: "e", VerifyEndpoint: "v"}
	tg, err := target(g, KindVerify, map[string]string{"U": "https://status.example.com", "T": "tok"})
	if err != nil || tg.Endpoint != "v" || tg.Token != "tok" || tg.URL != "https://status.example.com" {
		t.Errorf("%+v %v", tg, err)
	}
	if _, err := target(g, KindBackup, map[string]string{"U": "https://status.example.com"}); err == nil || !strings.Contains(err.Error(), "does not set T") {
		t.Errorf("%v", err)
	}
	hc := &system.JobHeartbeat{Kind: system.HeartbeatHealthchecks, URLEnv: "U"}
	if tg, err := target(hc, KindVerify, map[string]string{"U": "https://hc.example.com/x"}); tg != nil || err != nil {
		t.Errorf("verify without a target: %+v %v", tg, err)
	}
	_, err = target(hc, KindBackup, map[string]string{"U": "http://status.example.com/ping/x"})
	if err == nil || !strings.HasPrefix(err.Error(), "U must use https") || strings.Contains(err.Error(), "/ping/x") {
		t.Errorf("%v", err)
	}
}

// TestHeartbeatInRun: the token reaches the server but never the log or
// the record, and restic is not given the heartbeat's variables.
func TestHeartbeatInRun(t *testing.T) {
	const token = "tok-very-secret"
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	fx := newFakeExec()
	var resticEnv []string
	fx.handle = func(_ context.Context, line string, c system.JobCommand) (int, bool, error) {
		if strings.HasPrefix(line, "restic") {
			resticEnv = c.Env
		}
		return 0, false, nil
	}
	j := testJob(t, fx)
	j.Client = srv.Client()
	j.cfg().Heartbeat = &system.JobHeartbeat{Kind: system.HeartbeatGatus, URLEnv: "GATUS_URL", TokenEnv: "GATUS_TOKEN", Endpoint: "backups_nightly"}
	j.ReadEnv = func(string) ([]backup.EnvVar, error) {
		return []backup.EnvVar{{Name: "RESTIC_PASSWORD", Value: "hunter2-secret"}, {Name: "GATUS_URL", Value: srv.URL}, {Name: "GATUS_TOKEN", Value: token}}, nil
	}
	rec, err := j.Run(context.Background())
	if err != nil {
		t.Fatalf("%v", err)
	}
	if auth != "Bearer "+token {
		t.Errorf("auth %q", auth)
	}
	if !strings.Contains(rec.HeartbeatError, "404") {
		t.Errorf("heartbeat error %q", rec.HeartbeatError)
	}
	for _, e := range resticEnv {
		if strings.HasPrefix(e, "GATUS_") {
			t.Errorf("restic got %s", e)
		}
	}
	if !strings.Contains(strings.Join(resticEnv, " "), "RESTIC_CACHE_DIR="+filepath.Join(j.StateDir, "cache", "restic")) {
		t.Errorf("restic env %v", resticEnv)
	}
	for _, name := range []string{"run.log", "run.json", "history.json"} {
		data, err := os.ReadFile(filepath.Join(j.Dir(), name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), token) || strings.Contains(string(data), "hunter2") {
			t.Errorf("%s holds a secret:\n%s", name, data)
		}
	}
}

func TestStateFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "backup", "x")
	fin := fixedTime.Add(time.Minute)
	r := Record{Kind: KindBackup, Trigger: TriggerSchedule, Started: fixedTime, Finished: &fin, State: StateOK}
	if err := WriteRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < historyLen+5; i++ {
		if err := AppendHistory(dir, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"run.json", "history.json"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", name, fi.Mode(), err)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temporary file left: %s", e.Name())
		}
	}
	h, err := ReadHistory(dir)
	if err != nil || len(h) != historyLen {
		t.Errorf("history %d %v", len(h), err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte(`{"kind":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecord(dir, KindBackup); err == nil {
		t.Error("a damaged run.json read as fine")
	}
	if r, err := ReadRecord(t.TempDir(), KindVerify); r != nil || err != nil {
		t.Errorf("missing: %v %v", r, err)
	}
}

func TestEffective(t *testing.T) {
	r := &Record{State: StateRunning, Step: "backup"}
	if e := Effective(r, true); e.State != StateRunning {
		t.Errorf("held: %+v", e)
	}
	if e := Effective(r, false); e.State != StateFailed || e.Error != Interrupted || r.State != StateRunning {
		t.Errorf("not held: %+v", e)
	}
	if Effective(nil, false) != nil {
		t.Error("nil")
	}
}

func TestRequest(t *testing.T) {
	dir := t.TempDir()
	if got := takeRequest(dir, KindBackup, fixedTime); got != TriggerManual {
		t.Errorf("none: %s", got)
	}
	if err := WriteRequest(dir, KindBackup, Request{Trigger: TriggerCatchUp, At: fixedTime.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got := takeRequest(dir, KindVerify, fixedTime); got != TriggerManual {
		t.Errorf("other kind: %s", got)
	}
	if got := takeRequest(dir, KindBackup, fixedTime); got != TriggerCatchUp {
		t.Errorf("got %s", got)
	}
	if got := takeRequest(dir, KindBackup, fixedTime); got != TriggerManual {
		t.Errorf("taken twice: %s", got)
	}
	_ = WriteRequest(dir, KindBackup, Request{Trigger: TriggerSchedule, At: fixedTime.Add(-2 * time.Hour)})
	if got := takeRequest(dir, KindBackup, fixedTime); got != TriggerManual {
		t.Errorf("stale: %s", got)
	}
}

func TestLogRotationAndRedaction(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "run.log")
	now := func() time.Time { return fixedTime }
	l, err := openLog(p, now)
	if err != nil {
		t.Fatal(err)
	}
	l.secrets = []string{"s3cret"}
	l.line("first run, password s3cret")
	l.close()
	l, _ = openLog(p, now)
	old := maxLogSize
	maxLogSize = 200
	defer func() { maxLogSize = old }()
	for i := 0; i < 20; i++ {
		l.line("second run line %d", i)
	}
	l.close()
	prev, _ := os.ReadFile(p + ".1")
	if !strings.Contains(string(prev), "password [redacted]") || strings.Contains(string(prev), "s3cret") {
		t.Errorf("rotated log: %q", prev)
	}
	cur, _ := os.ReadFile(p)
	if int64(len(cur)) > maxLogSize+100 || !strings.Contains(string(cur), "the log is full") {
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

func TestSampler(t *testing.T) {
	s := &sampler{under: []string{"/data"}, rand: func(n int64) int64 { return n - 1 }} // never replace: keep the first
	for _, l := range []string{
		`{"struct_type":"snapshot","id":"aa"}`,
		`{"struct_type":"node","type":"dir","path":"/data","size":0}`,
		`{"struct_type":"node","type":"file","path":"/data/x","size":5000}`,
		`{"struct_type":"node","type":"file","path":"/data/y","size":5000}`,
		`{"struct_type":"node","type":"file","path":"/database/z","size":5000}`,
		`{"struct_type":"node","type":"file","path":"/data/big","size":60000000}`,
		`{"struct_type":"node","type":"file","path":"/data/../etc","size":5000}`,
	} {
		s.line(l)
	}
	if s.snapshotID != "aa" || s.pick != "/data/x" || s.seen != 2 {
		t.Errorf("%+v", s)
	}
}

// TestPlan compares the plan with testdata/plan.golden; run with
// DISKYARD_UPDATE_GOLDEN=1 to rewrite it.
func TestPlan(t *testing.T) {
	fx := newFakeExec()
	j := testJob(t, fx)
	j.StateDir = "/var/lib/diskyard"
	j.cfg().Sources[0].Path = "/srv/documents"
	j.cfg().Sources[2].Into = ""
	j.cfg().Sources = append(j.cfg().Sources, system.JobSource{Pull: "backup@192.0.2.20:/var/backups/db-*", Pick: "latest"})
	j.cfg().Verify.RestoreSample = true
	j.cfg().Heartbeat = &system.JobHeartbeat{Kind: system.HeartbeatGatus, URLEnv: "GATUS_URL", TokenEnv: "GATUS_TOKEN", Endpoint: "backups_nightly"}
	j.Entry.Repository = "rest:https://user:pa55@backup.example.com/nas"
	j.ReadEnv = func(string) ([]backup.EnvVar, error) {
		return []backup.EnvVar{{Name: "RESTIC_PASSWORD", Value: "hunter2-secret"}, {Name: "GATUS_URL", Value: "https://status.example.com"}}, nil
	}
	got := j.Plan(fixedTime)
	if strings.Contains(got, "hunter2") || strings.Contains(got, "pa55") || strings.Contains(got, "status.example.com") {
		t.Errorf("secret in plan:\n%s", got)
	}
	if len(fx.lines()) != 0 {
		t.Errorf("plan ran commands: %v", fx.lines())
	}
	golden := filepath.Join("testdata", "plan.golden")
	if os.Getenv("DISKYARD_UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with DISKYARD_UPDATE_GOLDEN=1 to create it)", err)
	}
	if got != string(want) {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
}

func TestSeedDemo(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	e := system.BackupConfig{Name: "offsite", Kind: system.BackupRestic, Repository: "rest:https://user:hunter2-secret@backup.example.com/nas",
		Job: &system.BackupJob{Schedule: system.JobSchedule{At: "02:00"}, Tags: []string{"nightly"},
			Sources: []system.JobSource{{Path: "/srv/documents", RequireContent: true}, {LVMSnapshot: "vg0/data"},
				{Pull: "backup@router.example.com:/etc/config/"}},
			Retention: &system.JobRetention{KeepDaily: 7},
			Verify:    &system.JobVerify{Schedule: system.JobSchedule{At: "12:00", DayOfMonth: 1}, RestoreSample: true},
			Heartbeat: &system.JobHeartbeat{Kind: system.HeartbeatHealthchecks, URLEnv: "HC_URL"}}}
	if err := SeedDemo(dir, e, now, now.Add(-3*time.Hour), "abcd1234"); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string][]string{
		"run.log": {"backup of offsite started (schedule)", "== unlock", "/usr/sbin/lvcreate -qq -s -n diskyard-offsite-data vg0/data",
			"/usr/bin/rsync -a --delete", "/srv/documents has content", "backup --json --host nas --tag nightly", "== forget",
			"== cleanup", "heartbeat sent to https://status.example.com", "finished: ok after 41m17s. Snapshot abcd1234"},
		"run.log.1": {"exit status 3", "warning: restic could not read 2 files", "finished with a warning"},
		"verify.log": {"verify of offsite started (schedule)", "== check", "no errors were found", "== sample", "restored /mnt/documents/taxes/2025/return.pdf intact",
			"finished: ok after 18m4s. restic check passed and"},
	} {
		text, _, err := ReadLogTail(filepath.Join(dir, file), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s lacks %q:\n%s", file, w, text)
			}
		}
		if strings.Contains(text, "hunter2") {
			t.Errorf("%s holds the repository password", file)
		}
	}
	h, err := ReadHistory(dir)
	if err != nil || len(h) != 8 {
		t.Fatalf("history %d %v", len(h), err)
	}
	r, err := ReadRecord(dir, KindBackup)
	if err != nil || r.SnapshotID != "abcd1234" || r.State != StateOK {
		t.Errorf("%+v %v", r, err)
	}
	data, _ := json.Marshal(r)
	if strings.Contains(string(data), "secret") {
		t.Error(string(data))
	}
}

func TestIsMountPoint(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mountinfo")
	_ = os.WriteFile(p, []byte("36 35 98:0 / /mnt/my\\040disk rw,noatime master:1 - ext3 /dev/root rw\n"), 0o600)
	if ok, err := isMountPoint(p, "/mnt/my disk"); !ok || err != nil {
		t.Errorf("%v %v", ok, err)
	}
	if ok, _ := isMountPoint(p, "/mnt"); ok {
		t.Error("/mnt")
	}
	if _, err := isMountPoint(filepath.Join(t.TempDir(), "x"), "/"); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}
}

// TestPullLatest picks the newest match by name: a directory is mirrored,
// a file is copied alone with filters.
func TestPullLatest(t *testing.T) {
	for _, tc := range []struct {
		listing []string
		want    string
	}{
		{[]string{"/var/backups/db-2026-02-27/", "/var/backups/db-2026-02-28/", "/var/backups/other/", "/etc/db-2099/", "/var/backups/db-$(reboot)/"},
			"rsync -a --delete -e /usr/bin/ssh -o BatchMode=yes -o ConnectTimeout=10 backup@192.0.2.20:/var/backups/db-2026-02-28/ "},
		{[]string{"/var/backups/db-2026-02-28.sql.gz", "/var/backups/db-2026-02-27.sql.gz"},
			"rsync -a --delete --delete-excluded --include=/db-2026-02-28.sql.gz --exclude=* -e /usr/bin/ssh -o BatchMode=yes -o ConnectTimeout=10 backup@192.0.2.20:/var/backups/ "},
	} {
		fx := newFakeExec()
		fx.handle = func(_ context.Context, line string, c system.JobCommand) (int, bool, error) {
			if strings.HasPrefix(line, "ssh ") {
				for _, l := range tc.listing {
					c.Stdout(l)
				}
				return 0, true, nil
			}
			return 0, false, nil
		}
		j := testJob(t, fx)
		j.cfg().Sources = []system.JobSource{j.cfg().Sources[0], {Pull: "backup@192.0.2.20:/var/backups/db-*", Pick: "latest"}}
		if _, err := j.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		lines := fx.lines()
		found := false
		for i, l := range lines {
			if strings.HasPrefix(l, "ssh ") {
				if l != "ssh -o BatchMode=yes -o ConnectTimeout=10 -- backup@192.0.2.20 ls -1dp -- /var/backups/db-*" {
					t.Errorf("ls: %s", l)
				}
				found = strings.HasPrefix(lines[i+1], tc.want)
				if !found {
					t.Errorf("rsync: %s\nwant prefix %s", lines[i+1], tc.want)
				}
			}
		}
		if !found {
			t.Errorf("no pull:\n%s", strings.Join(lines, "\n"))
		}
	}
}
