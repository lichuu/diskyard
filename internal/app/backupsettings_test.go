package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/job"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// backupFixture is an alert fixture (it has a log) with no backups in the
// config and the fake restic answering from fake/.
func backupFixture(t *testing.T) *alertFixture {
	t.Helper()
	f := newAlertFixture(t)
	f.app.Sys.Cfg.Backups = nil
	f.runner.FakeDir = filepath.Join(f.dir, "fake")
	if err := os.MkdirAll(f.runner.FakeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func fakeRepo(t *testing.T, f *alertFixture, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.runner.FakeDir, "restic-"+name+".json"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func envFileOf(t *testing.T, f *alertFixture, name string) string {
	t.Helper()
	fl, err := f.app.backups()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range fl.list {
		if b.Name == name {
			return f.app.Sys.HostPath(b.EnvFile)
		}
	}
	t.Fatalf("no backup %s in force", name)
	return ""
}

// A watched backup set on the page: the password goes to a 0600 env file
// under secrets/ and nowhere else; an edit without it keeps it; a new
// repository needs it typed again; the test reads the repository the way
// the status check does; delete removes the file.
func TestBackupOnThePage(t *testing.T) {
	f := backupFixture(t)
	bg := context.Background()
	const pw, pw2 = "SECRET-PW-1 it's $HOME `x`", "SECRET-PW-2"
	fakeRepo(t, f, "nightly", "[]")

	in := BackupInput{Name: "nightly", Kind: system.BackupRestic, Repository: "/srv/backup/nightly", MaxAgeHours: 26, Secrets: map[string]string{"password": pw}}
	test, err := f.app.TestBackup(bg, "", in)
	if err != nil || !test.OK || test.State != backup.StateNever {
		t.Fatalf("test %+v %v", test, err)
	}
	s, err := f.app.SaveBackup(bg, "", in)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Secrets["password"] || s.Repository != "/srv/backup/nightly" {
		t.Fatalf("saved %+v", s)
	}
	env := envFileOf(t, f, "nightly")
	if fi, err := os.Stat(env); err != nil || fi.Mode().Perm() != 0o600 || !strings.HasPrefix(env, f.app.SecretsPath()) {
		t.Fatalf("env file %s: %v %v", env, fi, err)
	}
	vars, err := backup.ReadEnvFile(env)
	if err != nil || len(vars) != 1 || vars[0].Name != "RESTIC_PASSWORD" || vars[0].Value != pw {
		t.Fatalf("env file reads back %+v %v", vars, err)
	}
	// What the page and the status show.
	v, err := f.app.Backups(bg)
	if err != nil || len(v.Backups) != 1 || v.Backups[0].Source != SourcePage || v.Backups[0].Name != "nightly" {
		t.Fatalf("backups %+v %v", v, err)
	}
	answers := []string{mustJSON(t, s), mustJSON(t, test), mustJSON(t, v)}

	// An edit without the password keeps it.
	in.Secrets = nil
	in.MaxAgeHours = 30
	s, err = f.app.SaveBackup(bg, "nightly", in)
	if err != nil || !s.Secrets["password"] || s.MaxAgeHours != 30 {
		t.Fatalf("edit %+v %v", s, err)
	}
	if _, err := os.Stat(env); !os.IsNotExist(err) {
		t.Errorf("the old env file is still there: %v", err)
	}
	env = envFileOf(t, f, "nightly")
	if vars, _ := backup.ReadEnvFile(env); len(vars) != 1 || vars[0].Value != pw {
		t.Fatalf("password not kept: %+v", vars)
	}
	// A new repository without the password is refused; with it, saved.
	in.Repository = "/srv/backup/elsewhere"
	_, err = f.app.SaveBackup(bg, "nightly", in)
	wantCode(t, err, CodeInvalid, "Enter its repository password again")
	answers = append(answers, err.Error())
	in.Secrets = map[string]string{"password": pw2}
	if _, err := f.app.SaveBackup(bg, "nightly", in); err != nil {
		t.Fatal(err)
	}
	// A failed test shows the tool's words, without the password.
	// (The fake restic is installed while it has any file.)
	fakeRepo(t, f, "other", "[]")
	if err := os.Remove(filepath.Join(f.runner.FakeDir, "restic-nightly.json")); err != nil {
		t.Fatal(err)
	}
	test, err = f.app.TestBackup(bg, "nightly", BackupInput{Name: "nightly", Kind: system.BackupRestic, Repository: "/srv/backup/none", Secrets: map[string]string{"password": pw2}})
	if err != nil || test.OK || !strings.Contains(test.Error, "repository does not exist") {
		t.Fatalf("failed test %+v %v", test, err)
	}
	answers = append(answers, mustJSON(t, test))
	set, err := f.app.BackupSettings()
	if err != nil || len(set.Backups) != 1 || !set.Backups[0].Secrets["password"] {
		t.Fatalf("settings %+v %v", set, err)
	}
	answers = append(answers, mustJSON(t, set))

	if err := f.app.RemoveBackup(bg, "nightly"); err != nil {
		t.Fatal(err)
	}
	if files := secretFiles(t, f); len(files) != 0 {
		t.Errorf("secrets left: %v", files)
	}
	if v, _ := f.app.Backups(bg); len(v.Backups) != 0 {
		t.Errorf("deleted backup still shown: %+v", v.Backups)
	}
	audit := fileOrEmpty(f.app.AuditPath())
	for _, want := range []string{`"action":"backup.settings.add"`, `"action":"backup.settings.change"`, `"action":"backup.settings.remove"`, `"action":"backup.test"`, `password set`} {
		if !strings.Contains(audit, want) {
			t.Errorf("audit has no %s:\n%s", want, audit)
		}
	}
	leaks(t, f, strings.Join(answers, "\n"), pw, pw2, "SECRET-PW")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The config wins by name: the page cannot add, change or delete a backup
// the config has, and a page entry the config later took is shown as
// shadowed, not in force.
func TestBackupConfigWins(t *testing.T) {
	f := backupFixture(t)
	bg := context.Background()
	f.app.Sys.Cfg.Backups = []system.BackupConfig{{Name: "offsite", Kind: system.BackupRestic, Repository: "/srv/repo"}}
	_, err := f.app.SaveBackup(bg, "", BackupInput{Name: "OFFSITE", Kind: system.BackupRestic, Repository: "/srv/other"})
	wantCode(t, err, CodeInvalid, "already a backup called OFFSITE in the config file")
	_, err = f.app.SaveBackup(bg, "offsite", BackupInput{Name: "offsite", Kind: system.BackupRestic, Repository: "/srv/other"})
	wantCode(t, err, CodeInvalid, "set in the config file", "restart diskyard")
	wantCode(t, f.app.RemoveBackup(bg, "offsite"), CodeInvalid, "set in the config file")
	_, err = f.app.TestBackup(bg, "offsite", BackupInput{Name: "offsite", Kind: system.BackupRestic, Repository: "/srv/repo"})
	wantCode(t, err, CodeInvalid, "set in the config file")

	// One added on the page, then the config takes the name.
	if _, err := f.app.SaveBackup(bg, "", BackupInput{Name: "local", Kind: system.BackupRestic, Repository: "/srv/local", Secrets: map[string]string{"password": "pw-local"}}); err != nil {
		t.Fatal(err)
	}
	f.app.Sys.Cfg.Backups = append(f.app.Sys.Cfg.Backups, system.BackupConfig{Name: "Local", Kind: system.BackupBorg, Repository: "/srv/borg"})
	fl, err := f.app.backups()
	if err != nil || len(fl.list) != 2 || fl.list[1].Kind != system.BackupBorg || len(fl.shadowed) != 1 || fl.source("local") != SourceConfig {
		t.Fatalf("in force %+v %v", fl, err)
	}
	set, _ := f.app.BackupSettings()
	if len(set.Backups) != 1 || !set.Backups[0].Shadowed || strings.Join(set.ConfigNames, ",") != "offsite,Local" {
		t.Fatalf("settings %+v", set)
	}
	// The shadowed entry can be deleted; the config's backup and its job
	// state stay.
	dir := f.app.jobDir("Local")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.app.RemoveBackup(bg, "local"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the config job's state went: %v", err)
	}
	fl, _ = f.app.backups()
	if len(fl.list) != 2 || len(fl.shadowed) != 0 || len(secretFiles(t, f)) != 0 {
		t.Fatalf("after delete %+v", fl)
	}
	wantCode(t, f.app.RemoveBackup(bg, "local"), CodeInvalid, "set in the config file")
}

// What the page may not set, each refused in words, and nothing saved.
func TestBackupRefusals(t *testing.T) {
	f := backupFixture(t)
	bg := context.Background()
	media := filepath.Join(f.dir, "mnt", "media")
	job := func(j *JobInput) BackupInput {
		return BackupInput{Name: "nightly", Kind: system.BackupRestic, Repository: "/srv/backup/n", Secrets: map[string]string{"password": "pw"}, Job: j}
	}
	good := &JobInput{Schedule: ScheduleInput{At: "02:00"}, Sources: []JobSourceInput{{Path: media}}}
	for _, tt := range []struct {
		name string
		in   BackupInput
		want string
	}{
		{"rclone repository", BackupInput{Name: "x", Kind: system.BackupRestic, Repository: "rclone:remote:path"}, "config file"},
		{"option as host", BackupInput{Name: "x", Kind: system.BackupRestic, Repository: "sftp:-oProxyCommand=x:/p"}, "sftp:user@host:/path"},
		{"rest with password in url", BackupInput{Name: "x", Kind: system.BackupRestic, Repository: "rest:https://u:p@backup.example.com/"}, ""},
		{"borg option", BackupInput{Name: "x", Kind: system.BackupBorg, Repository: "--rsh=evil"}, ""},
		{"unknown secret", BackupInput{Name: "x", Kind: system.BackupRestic, Repository: "/srv/x", Secrets: map[string]string{"RESTIC_PASSWORD_COMMAND": "id"}}, "no secret called"},
		{"secret with a newline", BackupInput{Name: "x", Kind: system.BackupRestic, Repository: "/srv/x", Secrets: map[string]string{"password": "a\nB=c"}}, ""},
		{"folder outside the share roots", job(&JobInput{Schedule: ScheduleInput{At: "02:00"}, Sources: []JobSourceInput{{Path: "/etc"}}}), "share roots"},
		{"relative folder", job(&JobInput{Schedule: ScheduleInput{At: "02:00"}, Sources: []JobSourceInput{{Path: "mnt/media"}}}), "Folder 1"},
		{"no folder", job(&JobInput{Schedule: ScheduleInput{At: "02:00"}}), ""},
		{"bad time", job(&JobInput{Schedule: ScheduleInput{At: "2am"}, Sources: []JobSourceInput{{Path: media}}}), ""},
		{"job on borg", BackupInput{Name: "x", Kind: system.BackupBorg, Repository: "/srv/b", Job: good}, ""},
		{"heartbeat without url", job(&JobInput{Schedule: ScheduleInput{At: "02:00"}, Sources: []JobSourceInput{{Path: media}}, Heartbeat: &JobHeartbeatInput{Kind: system.HeartbeatHealthchecks}}), "heartbeat URL"},
		{"heartbeat over public http", BackupInput{Name: "nightly", Kind: system.BackupRestic, Repository: "/srv/backup/n",
			Secrets: map[string]string{"password": "pw", "heartbeatUrl": "http://hc.example.com/ping/SECRET-HB"},
			Job:     &JobInput{Schedule: ScheduleInput{At: "02:00"}, Sources: []JobSourceInput{{Path: media}}, Heartbeat: &JobHeartbeatInput{Kind: system.HeartbeatHealthchecks}}}, "heartbeat URL"},
		{"no name", BackupInput{Kind: system.BackupRestic, Repository: "/srv/x"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := f.app.SaveBackup(bg, "", tt.in)
			var ae *Error
			if !errors.As(err, &ae) || ae.Code != CodeInvalid || !strings.Contains(ae.Msg, tt.want) {
				t.Fatalf("%v", err)
			}
			if strings.Contains(ae.Msg, "SECRET-HB") {
				t.Errorf("secret in the error: %s", ae.Msg)
			}
		})
	}
	if _, err := os.Stat(f.app.SettingsPath()); !os.IsNotExist(err) {
		t.Errorf("a refused save wrote settings.json: %v", err)
	}
	if files := secretFiles(t, f); len(files) != 0 {
		t.Errorf("a refused save left secrets: %v", files)
	}

	// Kind and name stay; an unknown backup is not found.
	if _, err := f.app.SaveBackup(bg, "", job(good)); err != nil {
		t.Fatal(err)
	}
	_, err := f.app.SaveBackup(bg, "nightly", BackupInput{Name: "nightly", Kind: system.BackupKopia, Repository: "/srv/backup/n"})
	wantCode(t, err, CodeInvalid, "kind can't be changed")
	_, err = f.app.SaveBackup(bg, "nightly", BackupInput{Name: "weekly", Kind: system.BackupRestic, Repository: "/srv/backup/n"})
	wantCode(t, err, CodeInvalid, "name can't be changed")
	_, err = f.app.SaveBackup(bg, "", job(good))
	wantCode(t, err, CodeInvalid, "already a backup called nightly")
	_, err = f.app.SaveBackup(bg, "nope", job(good))
	wantCode(t, err, CodeNotFound)
	wantCode(t, f.app.RemoveBackup(bg, "nope"), CodeNotFound)

	// A damaged or newer settings.json is never saved over.
	for _, bad := range []string{`{"version":99}`, `{"version":1,"backups":[{"name":"x"}]}`, `{"version":1,"backups":{}}`} {
		if err := os.WriteFile(f.app.SettingsPath(), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.SaveBackup(bg, "", BackupInput{Name: "other", Kind: system.BackupRestic, Repository: "/srv/o"}); err == nil {
			t.Errorf("saved over %s", bad)
		}
		if got := fileOrEmpty(f.app.SettingsPath()); got != bad {
			t.Errorf("%s became %s", bad, got)
		}
		// The page's backups are not in force, and that is said.
		if _, err := f.app.backups(); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}

	// The demo stores and runs nothing.
	if err := os.Remove(f.app.SettingsPath()); err != nil {
		t.Fatal(err)
	}
	f.app.NoOutbound = true
	_, err = f.app.SaveBackup(bg, "", BackupInput{Name: "demo", Kind: system.BackupRestic, Repository: "/srv/d"})
	wantCode(t, err, CodeInvalid, "in the demo")
	_, err = f.app.TestBackup(bg, "", BackupInput{Name: "demo", Kind: system.BackupRestic, Repository: "/srv/d"})
	wantCode(t, err, CodeInvalid, "in the demo")
}

// A job set on the page: the scheduler picks it up at its next look with
// no restart, runs it when due, and stops when it is deleted. Its history
// is moved aside, so a new job of the same name starts with none.
func TestPageJobScheduler(t *testing.T) {
	f := backupFixture(t)
	bg := context.Background()
	media := filepath.Join(f.dir, "mnt", "media")
	f.runner.Units = map[string]string{"diskyard-backup@nightly.service": "inactive"}
	now := time.Date(2026, 3, 10, 1, 0, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }

	in := BackupInput{Name: "nightly", Kind: system.BackupRestic, Repository: "/srv/backup/n", Secrets: map[string]string{"password": "pw"},
		Job: &JobInput{Schedule: ScheduleInput{At: "02:00"}, Sources: []JobSourceInput{{Path: media, RequireContent: true}},
			Retention: &RetentionInput{KeepDaily: 7, PruneOn: "sun"}, Verify: &VerifyInput{Schedule: ScheduleInput{At: "12:00", DayOfMonth: 1}}}}
	f.app.scheduleJobs(ctx)
	if _, err := f.app.SaveBackup(bg, "", in); err != nil {
		t.Fatal(err)
	}
	if !f.app.HasJobs() {
		t.Fatal("HasJobs does not see the page's job")
	}
	f.app.scheduleJobs(ctx) // the first look: it waits for its first time
	if s := starts(f.fixture); len(s) != 0 {
		t.Fatalf("a new job started at once: %v", s)
	}
	now = time.Date(2026, 3, 10, 2, 0, 30, 0, time.Local)
	f.app.scheduleJobs(ctx)
	if s := starts(f.fixture); len(s) != 1 || s[0] != "systemctl start --no-block diskyard-backup@nightly.service" {
		t.Fatalf("starts %v", s)
	}
	// What the unit runs finds the page's job and its env file.
	e, err := f.app.jobEntry("nightly")
	if err != nil || e.Job == nil || e.EnvFile == "" {
		t.Fatalf("jobEntry %+v %v", e, err)
	}
	dir := f.app.jobDir("nightly")
	if err := job.WriteRecord(dir, job.Record{Kind: job.KindBackup, State: job.StateOK, Started: now.UTC()}); err != nil {
		t.Fatal(err)
	}

	// While a run holds the lock, it cannot be deleted.
	unlock, err := sched.Lock(bg, dir)
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.app.RemoveBackup(bg, "nightly"), CodeRunning, "is running")
	unlock()
	if err := f.app.RemoveBackup(bg, "nightly"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the job's state is still at %s: %v", dir, err)
	}
	kept, _ := filepath.Glob(filepath.Join(f.app.stateDir(), "backup-removed", "nightly-*", "run.json"))
	if len(kept) != 1 {
		entries, _ := filepath.Glob(filepath.Join(f.app.stateDir(), "backup-removed", "*", "*"))
		t.Fatalf("history not kept aside: %v", entries)
	}
	now = time.Date(2026, 3, 11, 2, 0, 30, 0, time.Local)
	f.app.scheduleJobs(ctx)
	if s := starts(f.fixture); len(s) != 1 {
		t.Fatalf("a deleted job started: %v", s)
	}

	// The same name again: no history, and it waits for its first time.
	if _, err := f.app.SaveBackup(bg, "", in); err != nil {
		t.Fatal(err)
	}
	if rec, err := job.ReadRecord(f.app.jobDir("nightly"), job.KindBackup); err != nil || rec != nil {
		t.Fatalf("the new job has a record %+v %v", rec, err)
	}
	f.app.scheduleJobs(ctx)
	if s := starts(f.fixture); len(s) != 1 {
		t.Fatalf("the new job started at once: %v", s)
	}
}
