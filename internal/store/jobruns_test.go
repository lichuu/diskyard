package store_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

func runHistoryStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.UpsertJob(t.Context(), domain.Job{ID: "j", Name: "Daily", Kind: "backup.verify", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	return st, filepath.Join(dir, "db")
}

func TestRunHistorySubsecondOrdering(t *testing.T) {
	ctx := t.Context()
	st, _ := runHistoryStore(t)
	// RFC3339Nano elides trailing zeroes. Every pair here previously
	// sorted in reverse chronological order when compared as plain text.
	for _, tc := range []struct{ id, at, status string }{
		{"first", "2026-12-01T00:00:00Z", "ok"},
		{"middle", "2026-12-01T00:00:00.1Z", "ok"},
		{"last", "2026-12-01T00:00:00.100000001Z", "failed"},
	} {
		if err := st.InsertJobRun(ctx, domain.JobRun{ID: tc.id, JobID: "j", Kind: "backup.verify", StartedAt: tc.at, Status: tc.status}); err != nil {
			t.Fatal(err)
		}
	}
	job, err := st.GetJob(ctx, "j")
	if err != nil {
		t.Fatal(err)
	}
	if job.LastRun == nil || job.LastRun.ID != "last" || job.LastSuccess == nil || job.LastSuccess.ID != "middle" {
		t.Errorf("last run = %+v, last success = %+v", job.LastRun, job.LastSuccess)
	}
	for _, id := range []string{"j", ""} {
		history, err := st.ListJobRuns(ctx, id, 2)
		if err != nil || len(history) != 2 || history[0].ID != "last" || history[1].ID != "middle" {
			t.Errorf("history for %q: %+v, %v", id, history, err)
		}
	}
	if err := st.PruneJobRuns(ctx, "j", 1); err != nil {
		t.Fatal(err)
	}
	if status, err := st.JobRunStatus(ctx, "last"); err != nil || status != "failed" {
		t.Errorf("pruned newest run: %q, %v", status, err)
	}
}

func TestRunHistoryTerminalResultSurvivesLateCompletion(t *testing.T) {
	ctx := t.Context()
	st, _ := runHistoryStore(t)
	if err := st.InsertJobRun(ctx, domain.JobRun{ID: "r", JobID: "j", Kind: "backup.verify", Status: "running", StartedAt: "2026-12-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.InterruptJobRun(ctx, "r", "interrupted", "stopped", 1); err != nil || !ok {
		t.Fatalf("interrupt: %v %v", ok, err)
	}
	if err := st.FinishJobRun(ctx, "r", "ok", "late", "finished", 2); err != nil {
		t.Fatal(err)
	}
	run, err := st.LatestJobRun(ctx, "j")
	if err != nil || run.Status != "failed" || run.Summary != "interrupted" || run.DurationMs != 1 {
		t.Errorf("interruption overwritten: %+v, %v", run, err)
	}
	if log, err := st.GetJobRunLog(ctx, "r"); err != nil || log != "stopped" {
		t.Errorf("lost interruption log: %q, %v", log, err)
	}
}

func TestRunHistoryOmittedFromSettings(t *testing.T) {
	ctx := t.Context()
	st, _ := runHistoryStore(t)
	if err := st.InsertJobRun(ctx, domain.JobRun{ID: "r", JobID: "j", Kind: "backup.verify", Status: "ok",
		StartedAt: "2026-12-01T00:00:00Z", Summary: "checked private-file.txt"}); err != nil {
		t.Fatal(err)
	}
	b, err := st.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Jobs) != 1 || b.Jobs[0].LastRun != nil || b.Jobs[0].LastSuccess != nil || strings.Contains(string(raw), "private-file.txt") {
		t.Fatal("settings export included job history")
	}
}

func TestJobsFingerprintSeesScheduleEditAfterClockRollback(t *testing.T) {
	ctx := t.Context()
	st, path := runHistoryStore(t)
	if err := st.UpsertJob(ctx, domain.Job{ID: "later", Name: "Other", Kind: "backup.verify"}); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenRawForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE jobs SET updated_at='2099-01-01T00:00:00Z' WHERE id='later'"); err != nil {
		t.Fatal(err)
	}
	before, err := st.JobsFingerprint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	j, err := st.GetJob(ctx, "j")
	if err != nil {
		t.Fatal(err)
	}
	j.Schedule = "0 1 * * *"
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	after, err := st.JobsFingerprint(ctx)
	if err != nil || after == before {
		t.Fatalf("scheduler missed the edit: %v", err)
	}
}

func TestRunHistoryFreshHeartbeatInvalidatesAbandonment(t *testing.T) {
	ctx := t.Context()
	st, path := runHistoryStore(t)
	j, err := st.GetJob(ctx, "j")
	if err != nil {
		t.Fatal(err)
	}
	run := domain.JobRun{ID: "live", JobID: j.ID, Kind: j.Kind, StartedAt: "2026-12-01T00:00:00Z"}
	if err := st.ClaimJobRun(ctx, run, store.RunOwner{Token: "worker", PID: 1}, j.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenRawForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE job_runs SET heartbeat_at=started_at WHERE id='live'"); err != nil {
		t.Fatal(err)
	}
	observed, err := st.RunningJobRuns(ctx, j.ID)
	if err != nil || len(observed) != 1 {
		t.Fatalf("running = %+v, err %v", observed, err)
	}
	// A delayed worker catches up after the watchdog reads its stale heartbeat.
	if err := st.SaveRunProgress(ctx, run.ID, "still running"); err != nil {
		t.Fatal(err)
	}
	if interrupted, err := st.InterruptAbandonedJobRun(ctx, observed[0], "lost", "interrupted", 1); err != nil || interrupted {
		t.Fatalf("fresh heartbeat ignored: interrupted=%v err=%v", interrupted, err)
	}
	if status, err := st.JobRunStatus(ctx, run.ID); err != nil || status != "running" {
		t.Fatalf("status = %q, err %v", status, err)
	}
}
