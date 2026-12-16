package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/web"
)

// A run only stops counting when what the job backs up, or where, changes:
// pausing, resuming, renaming or a new schedule or retention leaves a good
// backup good; a new repository, source or exclude makes it stale.
func TestReadinessBackupSurvivesChangesThatKeepContent(t *testing.T) {
	srv, st, _, _, cookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	rec := doJSON(h, "POST", "/api/v1/shares", domain.Share{
		Name: "backups", Path: "/srv/backups",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}, cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create share: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Share domain.Share `json:"share"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	spec := map[string]any{"repo": "/srv/backup/repo", "shareId": created.Share.ID, "keepDaily": 7}
	specJSON := func() json.RawMessage { b, _ := json.Marshal(spec); return b }
	if err := st.UpsertJob(ctx, domain.Job{
		ID: "j-docs", Name: "Docs", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true, Spec: specJSON(),
	}); err != nil {
		t.Fatal(err)
	}
	n := 0
	goodRun := func() {
		t.Helper()
		n++
		id := "run-" + string(rune('a'+n))
		if err := st.InsertJobRun(ctx, domain.JobRun{ID: id, JobID: "j-docs", Kind: "backup.restic", Trigger: "schedule", Status: "running", StartedAt: runStamp()}); err != nil {
			t.Fatal(err)
		}
		if err := st.FinishJobRun(ctx, id, "ok", "Backed up", "", 10); err != nil {
			t.Fatal(err)
		}
	}
	backedUp := func() bool {
		t.Helper()
		rec := doJSON(h, "GET", "/api/v1/recovery/readiness", nil, cookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("readiness: %d %s", rec.Code, rec.Body.String())
		}
		var r web.RecoveryReadiness
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		if len(r.Shares) != 1 {
			t.Fatalf("shares: %+v", r.Shares)
		}
		return r.Shares[0].BackedUp
	}
	do := func(method, path string, body any) {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		if rec := doJSON(h, method, path, body, cookie, ""); rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
	}
	edit := func(name, schedule string, enabled bool) {
		t.Helper()
		do("PUT", "/api/v1/jobs/j-docs", map[string]any{"name": name, "schedule": schedule, "enabled": enabled, "spec": specJSON()})
	}

	goodRun()
	if !backedUp() {
		t.Fatal("a good run after the job's creation should count")
	}

	do("POST", "/api/v1/jobs/j-docs/pause", nil)
	do("POST", "/api/v1/jobs/j-docs/resume", nil)
	if !backedUp() {
		t.Fatal("pausing and resuming should not void the last backup")
	}
	edit("Documents", "0 3 * * *", true)
	spec["keepDaily"] = 14
	edit("Documents", "0 3 * * *", false)
	edit("Documents", "0 3 * * *", true)
	if !backedUp() {
		t.Fatal("a new name, schedule, retention or pause state should not void the last backup")
	}

	spec["repo"] = "/srv/backup/other"
	edit("Documents", "0 3 * * *", true)
	if backedUp() {
		t.Fatal("a backup into the old repository should be stale")
	}
	// Pausing after that change must not bring the old run back.
	do("POST", "/api/v1/jobs/j-docs/pause", nil)
	do("POST", "/api/v1/jobs/j-docs/resume", nil)
	if backedUp() {
		t.Fatal("a pause after a repository change brought back the old run")
	}

	goodRun()
	if !backedUp() {
		t.Fatal("a good run into the new repository should count")
	}
	spec["exclude"] = []string{"*.tmp"}
	edit("Documents", "0 3 * * *", true)
	if backedUp() {
		t.Fatal("a new exclude should make the backup stale")
	}

	goodRun()
	delete(spec, "shareId")
	spec["paths"] = []string{"/srv/backups"}
	edit("Documents", "0 3 * * *", true)
	if backedUp() {
		t.Fatal("a new source should make the backup stale")
	}

	goodRun()
	do("POST", "/api/v1/jobs/j-docs/pause", nil)
	do("POST", "/api/v1/jobs/j-docs/resume", nil)
	// Any other write of the job counts as a change of content.
	j, err := st.GetJob(ctx, "j-docs")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	if backedUp() {
		t.Fatal("an ordinary save of the job should make earlier runs stale")
	}
}

// A current, successful run of a backup job that includes Diskyard's
// settings is a settings backup; a failed, paused or overdue one is not.
func TestReadinessSettingsBackupJobCountsAsConfigBackup(t *testing.T) {
	srv, st, _, _, cookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	hasConfigBackup := func() bool {
		t.Helper()
		rec := doJSON(h, "GET", "/api/v1/recovery/readiness", nil, cookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("readiness: %d %s", rec.Code, rec.Body.String())
		}
		var r web.RecoveryReadiness
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		return r.HasConfigBackup
	}
	run := func(job, id, status string) {
		t.Helper()
		if err := st.InsertJobRun(ctx, domain.JobRun{ID: id, JobID: job, Kind: "backup.restic", Trigger: "schedule", Status: "running", StartedAt: runStamp()}); err != nil {
			t.Fatal(err)
		}
		if err := st.FinishJobRun(ctx, id, status, status, "", 10); err != nil {
			t.Fatal(err)
		}
	}

	// A good backup without settings is no settings backup.
	if err := st.UpsertJob(ctx, domain.Job{
		ID: "j-data", Name: "Data", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true,
		Spec: json.RawMessage(`{"repo":"/srv/backup/repo","paths":["/srv/data"]}`),
	}); err != nil {
		t.Fatal(err)
	}
	run("j-data", "r-data", "ok")
	if hasConfigBackup() {
		t.Fatal("a backup without settings counted as a settings backup")
	}

	if err := st.UpsertJob(ctx, domain.Job{
		ID: "j-set", Name: "Settings", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true,
		Spec: json.RawMessage(`{"repo":"/srv/backup/repo","settings":true}`),
	}); err != nil {
		t.Fatal(err)
	}
	if hasConfigBackup() {
		t.Fatal("a settings job that never ran counted")
	}
	run("j-set", "r1", "failed")
	if hasConfigBackup() {
		t.Fatal("a failed settings backup counted")
	}
	run("j-set", "r2", "ok")
	if !hasConfigBackup() {
		t.Fatal("a current, successful settings backup should count")
	}

	restore := web.SetRecoveryClock(func() time.Time { return time.Now().Add(5 * 24 * time.Hour) })
	overdue := hasConfigBackup()
	restore()
	if overdue {
		t.Fatal("an overdue settings backup counted")
	}

	if rec := doJSON(h, "POST", "/api/v1/jobs/j-set/pause", nil, cookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("pause: %d %s", rec.Code, rec.Body.String())
	}
	if hasConfigBackup() {
		t.Fatal("a paused settings backup counted")
	}
	if rec := doJSON(h, "POST", "/api/v1/jobs/j-set/resume", nil, cookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body.String())
	}
	if !hasConfigBackup() {
		t.Fatal("resuming should bring the current settings backup back")
	}
	run("j-set", "r3", "failed")
	if hasConfigBackup() {
		t.Fatal("a settings backup whose newest run failed counted")
	}
}
