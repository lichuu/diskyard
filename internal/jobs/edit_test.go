package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

func resticJob(id string) domain.Job {
	return domain.Job{ID: id, Name: "Offsite", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true,
		Spec: json.RawMessage(`{"repo":"s3:http://minio:9000/bucket","paths":["/srv/media"],"keepDaily":7}`)}
}

// Editing every field of a job keeps its id, its history and its stored
// password, which the edit form never shows.
func TestUpdateJobKeepsIDHistoryAndSecret(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	j := resticJob("offsite")
	spec, err := jobs.SaveJobSecrets(ctx, st, j, "repo-password", map[string]string{"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "key"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	j.Spec = spec
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	first := runJobOK(t, eng, st, j.ID)
	_ = first

	out, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{
		Name:     new("Offsite (weekly)"),
		Schedule: new("30 3 * * 0"),
		Enabled:  new(true),
		Spec:     json.RawMessage(`{"repo":"s3:http://minio:9000/bucket","paths":["/srv/media","/srv/docs"],"keepDaily":14,"keepWeekly":8}`),
	})
	if err != nil {
		t.Fatalf("UpdateJob: %v", err)
	}
	if out.ID != j.ID || out.Name != "Offsite (weekly)" || out.Schedule != "30 3 * * 0" {
		t.Fatalf("updated job = %+v", out)
	}
	var s map[string]any
	_ = json.Unmarshal(out.Spec, &s)
	if s["secretName"] != jobs.JobSecretName(j.ID) || s["keepDaily"] != float64(14) {
		t.Fatalf("updated spec = %s", out.Spec)
	}
	if pw, err := st.GetSecret(ctx, jobs.JobSecretName(j.ID)); err != nil || string(pw) != "repo-password" {
		t.Fatalf("password after edit = %q err=%v", pw, err)
	}
	env, _ := jobs.LoadRepoEnv(ctx, st, "restic", "s3:http://minio:9000/bucket")
	if env["AWS_SECRET_ACCESS_KEY"] != "key" {
		t.Fatalf("storage credentials after edit = %v", env)
	}
	runs, err := st.ListJobRuns(ctx, j.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("history after edit = %d runs err=%v, want the earlier run", len(runs), err)
	}
	if out.LastSuccess == nil || out.LastSuccess.ID != runs[0].ID {
		t.Fatalf("LastSuccess = %+v, want run %s", out.LastSuccess, runs[0].ID)
	}

	// A kind change and an invalid schedule are refused.
	if _, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{Name: new("x"), Kind: "mirror.rclone", Spec: out.Spec}); !jobs.IsInvalid(err) {
		t.Fatalf("kind change: err=%v, want invalid", err)
	}
	if _, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{Name: new("x"), Schedule: new("61 * * * *"), Spec: out.Spec}); !jobs.IsInvalid(err) {
		t.Fatalf("bad schedule: err=%v, want invalid", err)
	}
	if _, err := eng.UpdateJob(ctx, "nope", jobs.JobChange{Name: new("x")}); err == nil {
		t.Fatal("edit of a missing job succeeded")
	}
}

// While a job runs, a change to what it does is refused; its name and
// schedule can still change.
func TestUpdateJobRefusesRunChangesWhileRunning(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	drv := &controllableDriver{kind: "test.edit", started: make(chan struct{}), release: make(chan struct{})}
	eng.Register(drv)
	j := domain.Job{ID: "busy", Name: "Busy", Kind: "test.edit", Enabled: true, Spec: json.RawMessage(`{"a":1}`)}
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	run, err := eng.Trigger(ctx, j.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	<-drv.started

	if _, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{Name: new("Busy"), Enabled: new(true), Spec: json.RawMessage(`{"a":2}`)}); !errors.Is(err, jobs.ErrJobRunning) {
		t.Fatalf("spec change while running: err=%v, want ErrJobRunning", err)
	}
	if _, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{Name: new("Busy"), Enabled: new(true), Spec: j.Spec, Secret: "new"}); !errors.Is(err, jobs.ErrJobRunning) {
		t.Fatalf("secret change while running: err=%v, want ErrJobRunning", err)
	}
	if got, _ := st.GetJob(ctx, j.ID); string(got.Spec) != `{"a":1}` {
		t.Fatalf("spec changed under a running job: %s", got.Spec)
	}
	if _, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{Name: new("Busy renamed"), Schedule: new("@daily"), Enabled: new(true), Spec: j.Spec}); err != nil {
		t.Fatalf("rename while running: %v", err)
	}
	if _, err := eng.SetEnabled(ctx, j.ID, false); err != nil {
		t.Fatalf("pause while running: %v", err)
	}
	// The live log shows the run's output before it finishes.
	if text, ok := eng.LiveLog(run.ID); !ok || !strings.Contains(text, "driver test.edit running") {
		t.Fatalf("live log = %q ok=%v", text, ok)
	}
	close(drv.release)
	waitForRunFinish(t, st, j.ID, run.ID)
	if _, ok := eng.LiveLog(run.ID); ok {
		t.Fatal("live log kept after the run finished")
	}
	if _, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{Name: new("Busy"), Spec: json.RawMessage(`{"a":2}`)}); err != nil {
		t.Fatalf("spec change after the run: %v", err)
	}
}

// A snapshot job's share and prefix name the snapshots it prunes, so an
// edit cannot change them.
func TestUpdateSnapshotJobKeepsShareAndPrefix(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	j := domain.Job{ID: "snap", Name: "Snap", Kind: "snap.create", Enabled: true, Spec: json.RawMessage(`{"shareName":"media","keepCount":3}`)}
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{`{"shareName":"media","prefix":"other","keepCount":3}`, `{"shareName":"docs","keepCount":3}`} {
		if _, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{Name: new("Snap"), Spec: json.RawMessage(spec)}); !jobs.IsInvalid(err) {
			t.Fatalf("spec %s: err=%v, want invalid", spec, err)
		}
	}
	if _, err := eng.UpdateJob(ctx, j.ID, jobs.JobChange{Name: new("Snap"), Spec: json.RawMessage(`{"shareName":"media","prefix":"auto","keepCount":9}`)}); err != nil {
		t.Fatalf("keepCount edit: %v", err)
	}
}

// A paused job is not run by its schedule, even one built before it was
// paused (by another process), but can still be run by hand.
func TestPausedJobSkipsScheduledTrigger(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	drv := &controllableDriver{kind: "test.pause"}
	eng.Register(drv)
	j := domain.Job{ID: "p", Name: "P", Kind: "test.pause", Schedule: "@daily", Enabled: true, Spec: json.RawMessage(`{}`)}
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	out, err := eng.SetEnabled(ctx, j.ID, false)
	if err != nil || out.Enabled || out.ID != j.ID || out.Schedule != "@daily" {
		t.Fatalf("pause = %+v err=%v", out, err)
	}
	if _, err := eng.Trigger(ctx, j.ID, "schedule"); err == nil {
		t.Fatal("a scheduled trigger ran a paused job")
	}
	run, err := eng.Trigger(ctx, j.ID, "manual")
	if err != nil {
		t.Fatalf("manual run of a paused job: %v", err)
	}
	waitForRunFinish(t, st, j.ID, run.ID)
	if out, err := eng.SetEnabled(ctx, j.ID, true); err != nil || !out.Enabled {
		t.Fatalf("resume = %+v err=%v", out, err)
	}
	run, err = eng.Trigger(ctx, j.ID, "schedule")
	if err != nil {
		t.Fatalf("scheduled run after resume: %v", err)
	}
	waitForRunFinish(t, st, j.ID, run.ID)
}

// Each job keeps a bounded history.
func TestJobRunHistoryIsBoundedPerJob(t *testing.T) {
	_, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if err := st.UpsertJob(ctx, domain.Job{ID: id, Name: id, Kind: "test.none", Spec: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 30 {
		for _, id := range []string{"a", "b"} {
			r := domain.JobRun{ID: id + "-" + string(rune('A'+i)), JobID: id, JobName: id, Kind: "test.none", Trigger: "manual", Status: "running", StartedAt: base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339Nano)}
			if err := st.InsertJobRun(ctx, r); err != nil {
				t.Fatal(err)
			}
			if i < 29 { // the newest of each stays running
				if err := st.FinishJobRun(ctx, r.ID, "ok", "", "", 1); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := st.PruneJobRuns(ctx, "a", 10); err != nil {
		t.Fatal(err)
	}
	a, _ := st.ListJobRuns(ctx, "a", 100)
	b, _ := st.ListJobRuns(ctx, "b", 100)
	if len(a) != 10 || len(b) != 30 {
		t.Fatalf("after pruning a to 10: a=%d b=%d", len(a), len(b))
	}
	if a[0].Status != "running" || a[0].ID != "a-"+string(rune('A'+29)) {
		t.Fatalf("newest kept run = %+v, want the running one", a[0])
	}
	if err := st.PruneJobRuns(ctx, "a", 0); err != nil {
		t.Fatal(err)
	}
	a, _ = st.ListJobRuns(ctx, "a", 100)
	if len(a) != 1 || a[0].Status != "running" {
		t.Fatalf("pruning to 0 removed a running run: %+v", a)
	}
}

func TestNextRunsPreview(t *testing.T) {
	from := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC) // a Monday
	next, err := jobs.NextRuns("30 2 * * 1,4", from, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2026-03-05T02:30:00Z", "2026-03-09T02:30:00Z", "2026-03-12T02:30:00Z"}
	for i, w := range want {
		if next[i].UTC().Format(time.RFC3339) != w {
			t.Fatalf("next = %v, want %v", next, want)
		}
	}
	if _, err := jobs.NextRuns("0 25 * * *", from, 3); err == nil {
		t.Fatal("hour 25 accepted")
	}
}

func TestRejectedJobEditKeepsCredentials(t *testing.T) {
	eng, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	j := resticJob("offsite")
	spec, err := jobs.SaveJobSecrets(ctx, st, j, "old", map[string]string{"AWS_ACCESS_KEY_ID": "old-key"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	j.Spec = spec
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	_, err = eng.UpdateJob(ctx, j.ID, jobs.JobChange{
		Secret: "new", RepoCredentials: map[string]string{"AWS_ACCESS_KEY_ID": "new-key"},
		ReportToken: "no-report-address",
	})
	if !jobs.IsInvalid(err) || !strings.Contains(err.Error(), "report address") {
		t.Fatalf("edit without a report address: %v", err)
	}
	const repo = "s3:http://minio:9000/bucket"
	for _, name := range []string{jobs.JobSecretName(j.ID), "restic:" + repo} {
		if got, err := st.GetSecret(ctx, name); err != nil || string(got) != "old" {
			t.Errorf("%s changed on a rejected edit: %q, %v", name, got, err)
		}
	}
	if got, err := jobs.LoadRepoEnv(ctx, st, "restic", repo); err != nil || got["AWS_ACCESS_KEY_ID"] != "old-key" {
		t.Errorf("credentials changed on a rejected edit: %v, %v", got, err)
	}
}

func TestDuplicateJobCreationRollsBackPendingCredentials(t *testing.T) {
	_, st, _, _ := newTestJobsEnv(t)
	ctx := t.Context()
	j := resticJob("offsite")
	if err := jobs.CreateJob(ctx, st, j, "first", nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := jobs.CreateJob(ctx, st, j, "second", map[string]string{"AWS_ACCESS_KEY_ID": "second"}, ""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate creation: %v", err)
	}
	const repo = "s3:http://minio:9000/bucket"
	for _, key := range []string{jobs.JobSecretName(j.ID), "restic:" + repo} {
		got, err := st.GetSecret(ctx, key)
		if err != nil || string(got) != "first" {
			t.Errorf("original credential lost: %v", err)
		}
	}
	if env, err := jobs.LoadRepoEnv(ctx, st, "restic", repo); err != nil || len(env) != 0 {
		t.Fatalf("credentials survived a rejected creation: %v", err)
	}
}
