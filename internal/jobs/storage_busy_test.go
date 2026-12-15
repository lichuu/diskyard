package jobs_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
)

// startByHand starts a storage operation the way the storage page does,
// outside the job engine.
func startByHand(t *testing.T, h driver.Host, req domain.StorageOpRequest) domain.StorageOperation {
	t.Helper()
	ctx := context.Background()
	plan, err := h.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	op, err := h.StartStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase})
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// finished waits for the job's one run to end and returns it with its log.
func (r *restartEnv) finished(t *testing.T, jobID string, within time.Duration) (domain.JobRun, string) {
	t.Helper()
	eventually(t, jobID+" to finish", within, func() bool {
		runs := r.runs(t, jobID)
		return len(runs) == 1 && runs[0].Status != "running"
	})
	run := r.runs(t, jobID)[0]
	text, _ := r.st.GetJobRunLog(context.Background(), run.ID)
	return run, text
}

// A scheduled job whose pool or array is busy with an operation started by
// hand waits for it, then plans again and runs, saying once what it waited
// for.
func TestStorageJobsWaitForAnOperationStartedByHand(t *testing.T) {
	for _, c := range []struct {
		name string
		job  domain.Job
		hand domain.StorageOpRequest
	}{
		{"scrub", domain.Job{ID: "scrub", Kind: "maint.scrub", Spec: json.RawMessage(`{"kind":"zfs","pool":"tank"}`)},
			domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "tank"}},
		{"sync", domain.Job{ID: "sync", Kind: "maint.snapraid.sync"},
			domain.StorageOpRequest{Action: "scrub_pool", Kind: "snapraid", Pool: "snapraid"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			jobs.SetStorageBusyRetry(t, 50*time.Millisecond)
			env := newRestartEnv(t)
			env.host.SetStorageOpTime(600 * time.Millisecond)
			c.job.Enabled = true
			job := env.job(t, c.job)
			eng := env.engine(t)
			op := startByHand(t, env.host, c.hand)
			if _, err := eng.Trigger(context.Background(), job.ID, "schedule"); err != nil {
				t.Fatal(err)
			}
			run, text := env.finished(t, job.ID, 20*time.Second)
			if run.Status != "ok" {
				t.Fatalf("run = %s: %s\n%s", run.Status, run.Summary, text)
			}
			if n := strings.Count(text, "Waiting until it is free: "); n != 1 {
				t.Errorf("the log says %d times what it waits for:\n%s", n, text)
			}
			if !strings.Contains(text, "is busy") {
				t.Errorf("the log does not say what keeps the storage busy:\n%s", text)
			}
			if done, _ := env.host.GetStorageOperation(context.Background(), op.ID); done.Status != "ok" {
				t.Errorf("the operation started by hand = %s: %s", done.Status, done.Result)
			}
		})
	}
}

// Only busy waits: any other refusal fails the run at once, as before.
func TestStorageJobRefusedForAnotherReasonFailsAtOnce(t *testing.T) {
	jobs.SetStorageBusyRetry(t, time.Hour)
	env := newRestartEnv(t)
	job := env.job(t, domain.Job{ID: "scrub", Kind: "maint.scrub", Enabled: true, Spec: json.RawMessage(`{"kind":"zfs","pool":"nosuch"}`)})
	eng := env.engine(t)
	if _, err := eng.Trigger(context.Background(), job.ID, "schedule"); err != nil {
		t.Fatal(err)
	}
	run, text := env.finished(t, job.ID, 5*time.Second)
	if run.Status != "failed" || !strings.Contains(run.Summary, "nosuch") || strings.Contains(text, "Waiting") {
		t.Fatalf("run = %s: %s\n%s", run.Status, run.Summary, text)
	}
}

// Cancelling a run that waits for busy storage ends it promptly, as
// canceled, and leaves the other work alone.
func TestCancellingAStorageJobWhileItWaits(t *testing.T) {
	jobs.SetStorageBusyRetry(t, time.Hour)
	env := newRestartEnv(t)
	env.host.SetStorageOpTime(time.Minute)
	job := env.job(t, domain.Job{ID: "scrub", Kind: "maint.scrub", Enabled: true, Spec: json.RawMessage(`{"kind":"zfs","pool":"tank"}`)})
	eng := env.engine(t)
	op := startByHand(t, env.host, domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "tank"})
	t.Cleanup(func() { _, _ = env.host.StopStorageOperation(context.Background(), op.ID) })
	run, err := eng.Trigger(context.Background(), job.ID, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the run to wait", 5*time.Second, func() bool {
		text, _ := eng.LiveLog(run.ID)
		return strings.Contains(text, "Waiting until it is free")
	})
	if !eng.Cancel(job.ID) {
		t.Fatal("no run to cancel")
	}
	got, _ := env.finished(t, job.ID, 2*time.Second)
	if got.Status != "canceled" {
		t.Fatalf("run = %s: %s", got.Status, got.Summary)
	}
	if cur, _ := env.host.GetStorageOperation(context.Background(), op.ID); cur.Status != "running" {
		t.Errorf("the operation started by hand = %s", cur.Status)
	}
}
