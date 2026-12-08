package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/app"
	"diskyard/internal/job"
	"diskyard/internal/system"
)

// jobFixture is a server whose config has one backup with a job, on a host
// where its units exist (the fake runner answers systemctl).
func jobFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, true)
	f.srv.App.Sys.Cfg.Backups = []system.BackupConfig{{Name: "offsite", Kind: system.BackupRestic, Repository: "/srv/repo",
		Job: &system.BackupJob{
			Schedule: system.JobSchedule{At: "02:00"},
			Sources:  []system.JobSource{{Path: "/srv/documents"}},
			Verify:   &system.JobVerify{Schedule: system.JobSchedule{At: "12:00", DayOfMonth: 1}},
		}}, {Name: "local", Kind: system.BackupBorg, Repository: "/mnt/borg"}}
	f.runner.Units = map[string]string{"diskyard-backup@offsite.service": "inactive", "diskyard-backup-verify@offsite.service": "inactive"}
	return f
}

func jobDir(f *fixture) string {
	return job.Dir(filepath.Dir(f.srv.App.Sys.Cfg.StateFile), "offsite")
}

func TestJobRoutesAuth(t *testing.T) {
	f := jobFixture(t)
	cookie := f.login(t)
	viewer, err := f.srv.newSession("sub:viewer-1 <v@example.com>", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	viewerKey := f.newKey(t, "reader", app.KeyRoleViewer)
	adminKey := f.newKey(t, "robot", app.KeyRoleAdmin)

	type who struct {
		name    string
		cookie  string
		headers []string
	}
	people := []who{{"anonymous", "", nil}, {"viewer", viewer, nil}, {"admin", cookie, nil}, {"viewer key", "", bearer(viewerKey)}, {"admin key", "", bearer(adminKey)}}
	for _, p := range people {
		for _, route := range []string{"run", "verify"} {
			w := f.do("POST", "/api/backups/offsite/"+route, "", p.cookie, p.headers...)
			want := map[string]int{"anonymous": 401, "viewer": 403, "admin": 202, "viewer key": 403, "admin key": 202}[p.name]
			if w.Code != want {
				t.Errorf("%s POST %s: %d, want %d: %s", p.name, route, w.Code, want, w.Body)
			}
		}
		for _, path := range []string{"/api/backups/offsite/log", "/api/backups/offsite/log?which=verify", "/api/backups/offsite/history"} {
			w := f.do("GET", path, "", p.cookie, p.headers...)
			want := 200
			if p.name == "anonymous" {
				want = 401
			}
			if w.Code != want {
				t.Errorf("%s GET %s: %d, want %d: %s", p.name, path, w.Code, want, w.Body)
			}
		}
	}
	var starts int
	for _, c := range f.runner.Calls {
		if strings.HasPrefix(c, "systemctl start --no-block diskyard-backup") {
			starts++
		}
	}
	if starts != 4 {
		t.Errorf("%d unit starts, want 4: %q", starts, f.runner.Calls)
	}
	data, _ := os.ReadFile(f.srv.App.AuditPath())
	if n := strings.Count(string(data), `"action":"backup.run"`); n != 2 {
		t.Errorf("%d backup.run audit lines:\n%s", n, data)
	}
	if n := strings.Count(string(data), `"action":"backup.verify"`); n != 2 {
		t.Errorf("%d backup.verify audit lines", n)
	}
}

func TestJobRun(t *testing.T) {
	f := jobFixture(t)
	cookie := f.login(t)

	w := f.do("POST", "/api/backups/offsite/run", "", cookie)
	if w.Code != http.StatusAccepted || strings.TrimSpace(w.Body.String()) != `{"name":"offsite","kind":"backup","unit":"diskyard-backup@offsite.service"}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if req, err := os.ReadFile(filepath.Join(jobDir(f), "request-backup.json")); err != nil || !strings.Contains(string(req), `"trigger": "manual"`) {
		t.Errorf("request %s %v", req, err)
	}

	// While a run holds the lock: 409, and the page says it is running.
	unlock, err := job.Lock(context.Background(), jobDir(f))
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, f.do("POST", "/api/backups/offsite/verify", "", cookie), http.StatusConflict, "running")
	var v app.BackupsView
	if err := json.Unmarshal(f.do("GET", "/api/backups", "", cookie).Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Backups) != 2 || v.Backups[0].Job == nil || !v.Backups[0].Job.Running || v.Backups[1].Job != nil {
		t.Errorf("backups view %+v", v.Backups)
	}
	unlock()

	wantError(t, f.do("POST", "/api/backups/nothing/run", "", cookie), http.StatusNotFound, "not_found")
	wantError(t, f.do("POST", "/api/backups/local/run", "", cookie), http.StatusNotFound, "not_found")
	wantError(t, f.do("GET", "/api/backups/offsite/log?which=other", "", cookie), http.StatusUnprocessableEntity, "invalid")

	// A unit that is not installed: the start fails with 503 start_failed,
	// says what to do, and is not logged as an internal error.
	f.runner.Units = nil
	f.logs.Reset()
	w = f.do("POST", "/api/backups/offsite/run", "", cookie)
	wantError(t, w, http.StatusServiceUnavailable, "start_failed")
	if !strings.Contains(w.Body.String(), "The unit diskyard-backup@.service is not installed") || !strings.Contains(w.Body.String(), "daemon-reload") {
		t.Errorf("%s", w.Body)
	}
	w = f.do("POST", "/api/backups/offsite/verify", "", cookie)
	wantError(t, w, http.StatusServiceUnavailable, "start_failed")
	if !strings.Contains(w.Body.String(), "diskyard-backup-verify@.service is not installed") {
		t.Errorf("%s", w.Body)
	}
	if logs := f.logs.String(); strings.Contains(logs, "internal") || !strings.Contains(logs, `backup run "offsite": start_failed: The unit`) {
		t.Errorf("log: %s", logs)
	}
}

func TestJobLogAndHistory(t *testing.T) {
	f := jobFixture(t)
	cookie := f.login(t)
	dir := jobDir(f)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "verify.log"), []byte("2026-01-01 12:00:00 check passed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fin := f.now
	if err := job.AppendHistory(dir, job.Record{Kind: job.KindBackup, Trigger: job.TriggerSchedule, Started: f.now, Finished: &fin, State: job.StateOK}); err != nil {
		t.Fatal(err)
	}
	if got := f.do("GET", "/api/backups/offsite/log?which=verify", "", cookie).Body.String(); strings.TrimSpace(got) != `{"name":"offsite","which":"verify","text":"2026-01-01 12:00:00 check passed\n","truncated":false}` {
		t.Errorf("log %s", got)
	}
	if got := f.do("GET", "/api/backups/offsite/log", "", cookie).Body.String(); !strings.Contains(got, `"which":"run","text":""`) {
		t.Errorf("no run log %s", got)
	}
	var h struct {
		Runs []job.Record `json:"runs"`
	}
	if err := json.Unmarshal(f.do("GET", "/api/backups/offsite/history", "", cookie).Body.Bytes(), &h); err != nil || len(h.Runs) != 1 || h.Runs[0].State != job.StateOK {
		t.Errorf("history %+v %v", h, err)
	}
}
