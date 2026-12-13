package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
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

func TestManualSnapRAIDSyncRefusedWhenParityMissing(t *testing.T) {
	t.Parallel()
	const reason = "cannot run snapraid sync: parity file /mnt/parity/snapraid.parity is missing"
	mock := driver.NewMock()
	mock.SetStorageOpTime(50 * time.Millisecond)
	host := &snapraidSyncRefusingHost{
		MockHost:  mock,
		refuseMsg: reason,
	}
	host.refuse.Store(true)

	_, _, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, host)
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "stor", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}

	req := domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "snapraid"}

	// Refused plan: HTTP 400 with visible reason, no operation started or executed.
	rec := doJSON(h, "POST", "/api/v1/storage/plan", req, nil, tok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when parity is missing, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), reason) {
		t.Fatalf("expected refusal reason %q in response body, got: %s", reason, rec.Body.String())
	}
	if got := host.execCalls.Load() + host.startCalls.Load(); got != 0 {
		t.Fatalf("expected 0 storage executions when sync plan is refused, got %d", got)
	}
	var list struct {
		Operations []domain.StorageOperation `json:"operations"`
	}
	opsRec := doJSON(h, "GET", "/api/v1/storage/operations", nil, nil, tok)
	if opsRec.Code != http.StatusOK {
		t.Fatalf("list operations: %d %s", opsRec.Code, opsRec.Body.String())
	}
	_ = json.Unmarshal(opsRec.Body.Bytes(), &list)
	if len(list.Operations) != 0 {
		t.Fatalf("expected no recorded storage operations, got: %+v", list.Operations)
	}

	// Healthy control: once parity is available, manual HTTP plan+execute succeeds.
	host.refuse.Store(false)
	op := waitOp(t, h, tok, planAndStart(t, h, tok, req).ID)
	if op.Status != "ok" || !strings.Contains(op.Log, "snapraid sync") {
		t.Fatalf("expected healthy control sync to succeed, got: %+v", op)
	}
	if host.startCalls.Load() != 1 {
		t.Fatalf("expected 1 StartStoragePlan call for healthy control, got %d", host.startCalls.Load())
	}
}
