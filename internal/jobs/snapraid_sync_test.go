package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

type snapraidSyncRefusingHost struct {
	*driver.MockHost
	refuse     atomic.Bool
	refuseMsg  string
	execCalls  atomic.Int32
	startCalls atomic.Int32
}

func (h *snapraidSyncRefusingHost) PlanStorageOp(ctx context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	if h.refuse.Load() && req.Kind == "snapraid" && req.Action == "sync_array" {
		return domain.StoragePlan{}, errors.New(h.refuseMsg)
	}
	return h.MockHost.PlanStorageOp(ctx, req)
}

func (h *snapraidSyncRefusingHost) ExecuteStoragePlan(ctx context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error {
	h.execCalls.Add(1)
	return h.MockHost.ExecuteStoragePlan(ctx, req, logOut)
}

func (h *snapraidSyncRefusingHost) StartStoragePlan(ctx context.Context, req domain.ExecutePlanRequest) (domain.StorageOperation, error) {
	h.startCalls.Add(1)
	return h.MockHost.StartStoragePlan(ctx, req)
}

func TestScheduledSnapRAIDSyncRefusedWhenParityMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const reason = "cannot run snapraid sync: parity file /mnt/parity/snapraid.parity is missing"
	mock := driver.NewMock()
	mock.SetStorageOpTime(50 * time.Millisecond)
	host := &snapraidSyncRefusingHost{
		MockHost:  mock,
		refuseMsg: reason,
	}
	host.refuse.Store(true)

	eng := jobs.NewEngine(st, host, nil)
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("start engine: %v", err)
	}
	t.Cleanup(eng.Stop)

	job := domain.Job{
		ID:       "snapraid-sched",
		Name:     "SnapRAID Scheduled Sync",
		Kind:     "maint.snapraid.sync",
		Schedule: "0 5 * * *",
		Enabled:  true,
		Spec:     json.RawMessage(`{}`),
	}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatalf("upsert job: %v", err)
	}
	if err := eng.Reload(ctx); err != nil {
		t.Fatalf("reload engine: %v", err)
	}

	// Refused run: missing parity blocks planning, no execution happens, reason is visible.
	run, err := eng.Trigger(ctx, job.ID, "schedule")
	if err != nil {
		t.Fatalf("trigger refused run: %v", err)
	}
	fin := waitForRunFinish(t, st, job.ID, run.ID)
	if fin.Status != "failed" || fin.Trigger != "schedule" {
		t.Fatalf("expected failed scheduled run, got: %+v", fin)
	}
	logText, _ := st.GetJobRunLog(ctx, run.ID)
	if !strings.Contains(fin.Summary, reason) && !strings.Contains(logText, reason) {
		t.Fatalf("expected refusal reason %q in summary (%q) or log (%q)", reason, fin.Summary, logText)
	}
	if got := host.execCalls.Load() + host.startCalls.Load(); got != 0 {
		t.Fatalf("expected 0 storage executions when sync plan is refused, got %d", got)
	}

	// Healthy control: once parity is available, the scheduled sync runs and succeeds.
	host.refuse.Store(false)
	okRun, err := eng.Trigger(ctx, job.ID, "schedule")
	if err != nil {
		t.Fatalf("trigger healthy control run: %v", err)
	}
	okFin := waitForRunFinish(t, st, job.ID, okRun.ID)
	if okFin.Status != "ok" || okFin.Summary != "SnapRAID parity sync completed" {
		okLog, _ := st.GetJobRunLog(ctx, okRun.ID)
		t.Fatalf("expected healthy control run to succeed, got %+v (log: %s)", okFin, okLog)
	}
	if host.execCalls.Load() != 1 {
		t.Fatalf("expected 1 ExecuteStoragePlan call for healthy control, got %d", host.execCalls.Load())
	}
	okLog, _ := st.GetJobRunLog(ctx, okRun.ID)
	if !strings.Contains(okLog, "snapraid sync") {
		t.Fatalf("expected healthy control log to mention snapraid sync, got: %s", okLog)
	}
}
