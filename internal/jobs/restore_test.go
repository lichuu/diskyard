package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

func newBackupJob(t *testing.T, st *store.Store, id string) domain.Job {
	t.Helper()
	ctx := context.Background()
	if err := st.PutSecret(ctx, "job:"+id+":secret", []byte("repo-pass")); err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(map[string]any{"repo": "/srv/backups/repo", "paths": []string{"/srv/documents"}, "secretName": "job:" + id + ":secret"})
	j := domain.Job{ID: id, Name: "Docs backup", Kind: "backup.restic", Enabled: true, Spec: spec}
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	return j
}

func runCount(t *testing.T, st *store.Store, jobID string) int {
	t.Helper()
	runs, err := st.ListJobRuns(context.Background(), jobID, 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(runs)
}

func TestRestoreRunsInTheBackground_InTheJobsHistory(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	j := newBackupJob(t, st, "bk1")
	runJobOK(t, eng, st, j.ID)

	snaps, err := eng.BackupSnapshots(ctx, j.ID, "")
	if err != nil || len(snaps) < 2 {
		t.Fatalf("snapshots: %v %v", snaps, err)
	}
	for i := 1; i < len(snaps); i++ {
		if snaps[i-1].Time < snaps[i].Time {
			t.Fatalf("snapshots not newest first: %+v", snaps)
		}
	}
	snap := snaps[len(snaps)-1].ID // a seeded one: it holds /srv/documents
	files, err := eng.BackupFiles(ctx, j.ID, snap, "/srv/documents", "")
	if err != nil || len(files.Files) == 0 {
		t.Fatalf("files: %+v %v", files, err)
	}

	run, err := eng.StartRestore(ctx, j.ID, snap, domain.BackupRestoreOptions{Path: "/srv/documents/notes.txt"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "running" || run.Kind != domain.RunKindBackupRestore || run.Trigger != "restore" || run.JobID != j.ID {
		t.Fatalf("restore run = %+v", run)
	}
	if !eng.IsRunning(j.ID) {
		t.Fatal("the restore does not hold the job")
	}
	var live string
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if live, _ = eng.LiveLog(run.ID); strings.Contains(live, "Restoring /srv/documents/notes.txt") {
			break
		}
	}
	if !strings.Contains(live, "Restoring /srv/documents/notes.txt") {
		t.Fatalf("no live log while restoring: %q", live)
	}
	done := waitForRunFinish(t, st, j.ID, run.ID)
	if done.Status != "ok" || !strings.Contains(done.Summary, "/srv/documents/diskyard-restore-") {
		t.Fatalf("restore finished %+v", done)
	}
	if log, _ := st.GetJobRunLog(ctx, run.ID); !strings.Contains(log, "Restored 12 files") || strings.Contains(log, "repo-pass") {
		t.Fatalf("stored log: %q", log)
	}

	// A failed restore is in the history but is not the backup's last run:
	// it raises no "backup failed" alert and hides no real failure.
	run, err = eng.StartRestore(ctx, j.ID, snap, domain.BackupRestoreOptions{Path: "/srv/documents/missing.txt"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitForRunFinish(t, st, j.ID, run.ID); done.Status != "failed" {
		t.Fatalf("restore of a missing file: %+v", done)
	}
	got, err := st.GetJob(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastRun == nil || got.LastRun.Kind != "backup.restic" || got.LastRun.Status != "ok" {
		t.Fatalf("job's last run = %+v, want the backup run", got.LastRun)
	}
	if got.LastSuccess == nil || got.LastSuccess.Kind != "backup.restic" {
		t.Fatalf("job's last success = %+v, want the backup run", got.LastSuccess)
	}
	if n := runCount(t, st, j.ID); n != 3 {
		t.Fatalf("history holds %d runs, want the backup and both restores", n)
	}
}

func TestRestoreCanBeCanceledAndHoldsTheJob(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	j := newBackupJob(t, st, "bk2")
	run, err := eng.StartRestore(ctx, j.ID, "a1b2c3d4", domain.BackupRestoreOptions{Path: "/srv/documents/Photos"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Trigger(ctx, j.ID, "manual"); err == nil {
		t.Fatal("a backup started during a restore")
	}
	if _, err := eng.StartRestore(ctx, j.ID, "a1b2c3d4", domain.BackupRestoreOptions{}, nil); !errors.Is(err, jobs.ErrJobRunning) {
		t.Fatalf("a second restore: %v", err)
	}
	if !eng.Cancel(j.ID) {
		t.Fatal("cancel found nothing to cancel")
	}
	done := waitForRunFinish(t, st, j.ID, run.ID)
	if done.Status != "canceled" {
		t.Fatalf("canceled restore = %+v", done)
	}
	deadline := time.Now().Add(time.Second)
	for eng.IsRunning(j.ID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if eng.IsRunning(j.ID) {
		t.Fatal("the job is still held after the restore ended")
	}
}

func TestRestoreRefusalsStartNothing(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	j := newBackupJob(t, st, "bk3")
	snapSpec, _ := json.Marshal(map[string]any{"shareName": "media"})
	if err := st.UpsertJob(ctx, domain.Job{ID: "snap1", Name: "Snaps", Kind: "snap.create", Spec: snapSpec}); err != nil {
		t.Fatal(err)
	}
	refuse := errors.New("outside the share folders")
	for _, c := range []struct {
		name    string
		job     string
		snap    string
		opt     domain.BackupRestoreOptions
		allowed func(domain.BackupRestoreRequest) error
		want    string
	}{
		{"in place not confirmed", j.ID, "a1b2c3d4", domain.BackupRestoreOptions{Path: "/srv/documents/notes.txt", InPlace: true}, nil, "confirm the overwrite"},
		{"unknown snapshot", j.ID, "ffffffff", domain.BackupRestoreOptions{}, nil, "not in this job's repository"},
		{"snapshot alias", j.ID, "latest", domain.BackupRestoreOptions{}, nil, "invalid backup snapshot id"},
		{"outside the snapshot", j.ID, "a1b2c3d4", domain.BackupRestoreOptions{Path: "/etc/shadow"}, nil, "not in this backup"},
		{"not a backup job", "snap1", "a1b2c3d4", domain.BackupRestoreOptions{}, nil, "only restic backup jobs"},
		{"destination vetoed", j.ID, "a1b2c3d4", domain.BackupRestoreOptions{TargetDir: "/etc"}, func(domain.BackupRestoreRequest) error { return refuse }, "outside the share folders"},
	} {
		_, err := eng.StartRestore(ctx, c.job, c.snap, c.opt, c.allowed)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := eng.StartRestore(ctx, "nope", "a1b2c3d4", domain.BackupRestoreOptions{}, nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown job: %v", err)
	}
	if n := runCount(t, st, j.ID) + runCount(t, st, "snap1"); n != 0 {
		t.Fatalf("a refused restore left %d run(s)", n)
	}
}

type datedBackups struct{ *driver.MockHost }

func (datedBackups) ListBackupSnapshots(context.Context, string, domain.RepoCredentials, string) ([]domain.BackupSnapshot, error) {
	return []domain.BackupSnapshot{
		{ID: "earliest", Time: "2026-12-20T15:30:00+02:00"},
		{ID: "missing"},
		{ID: "second", Time: "2026-12-20T14:30:00Z"},
		{ID: "newest", Time: "2026-12-20T10:00:00-05:00"},
		{ID: "fraction", Time: "2026-12-20T14:30:00.000000001Z"},
		{ID: "malformed", Time: "unknown"},
	}, nil
}

func TestBackupSnapshotsOrderedByInstant(t *testing.T) {
	_, st, host, _ := newTestJobsEnv(t)
	j := newBackupJob(t, st, "dated")
	eng := jobs.NewEngine(st, datedBackups{host}, nil)
	got, err := eng.BackupSnapshots(t.Context(), j.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"newest", "fraction", "second", "earliest", "missing", "malformed"}
	if len(got) != len(want) {
		t.Fatalf("missing snapshots: %v", got)
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Fatalf("expected snapshot %d to be %q, got %+v", i, id, got)
		}
	}
}
