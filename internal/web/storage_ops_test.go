package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// planAndStart plans a storage operation and confirms it; it returns the
// started operation.
func planAndStart(t *testing.T, h http.Handler, tok string, req domain.StorageOpRequest) domain.StorageOperation {
	t.Helper()
	rec := doJSON(h, "POST", "/api/v1/storage/plan", req, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("plan %+v: %d %s", req, rec.Code, rec.Body.String())
	}
	var plan domain.StoragePlan
	_ = json.Unmarshal(rec.Body.Bytes(), &plan)
	rec = doJSON(h, "POST", "/api/v1/storage/execute", domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("execute %s: %d %s", plan.Summary, rec.Code, rec.Body.String())
	}
	var out struct {
		Operation domain.StorageOperation `json:"operation"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Operation
}

func getOp(t *testing.T, h http.Handler, tok, id string) domain.StorageOperation {
	t.Helper()
	rec := doJSON(h, "GET", "/api/v1/storage/operations/"+id, nil, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("get operation: %d %s", rec.Code, rec.Body.String())
	}
	var op domain.StorageOperation
	_ = json.Unmarshal(rec.Body.Bytes(), &op)
	return op
}

// waitOp waits for an operation to end and returns it.
func waitOp(t *testing.T, h http.Handler, tok, id string) domain.StorageOperation {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if op := getOp(t, h, tok, id); op.Status != "running" {
			return op
		}
	}
	t.Fatalf("operation %s did not end", id)
	return domain.StorageOperation{}
}

func poolActivity(t *testing.T, h http.Handler, tok, kind, name string) *domain.PoolActivity {
	t.Helper()
	var rep domain.StorageReport
	_ = json.Unmarshal(doJSON(h, "GET", "/api/v1/storage", nil, nil, tok).Body.Bytes(), &rep)
	for _, p := range rep.Pools {
		if p.Kind == kind && p.Name == name {
			return p.Activity
		}
	}
	t.Fatalf("no pool %s %s", kind, name)
	return nil
}

// A scrub runs after the request that started it has ended, shows its
// progress, keeps a second operation off the pool and can be stopped.
func TestStorageOperationRunsOutsideTheRequest(t *testing.T) {
	t.Parallel()
	host := driver.NewMock()
	host.SetStorageOpTime(10 * time.Second)
	_, _, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, host)
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "stor", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}

	// The request is gone (its context cancelled) as soon as it answered.
	rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "tank"}, nil, tok)
	var plan domain.StoragePlan
	_ = json.Unmarshal(rec.Body.Bytes(), &plan)
	body, _ := json.Marshal(domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase})
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest("POST", "/api/v1/storage/execute", strings.NewReader(string(body))).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(w, r)
	cancel()
	if w.Code != http.StatusOK || time.Since(start) > 2*time.Second {
		t.Fatalf("execute must answer at once: %d after %s: %s", w.Code, time.Since(start), w.Body.String())
	}
	var started struct {
		Operation domain.StorageOperation `json:"operation"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &started)
	if started.Operation.Status != "running" || started.Operation.ID == "" {
		t.Fatalf("started operation: %+v", started.Operation)
	}
	id := started.Operation.ID

	// While it runs: listed as running, the pool shows the scrub, and no
	// second operation may start on the pool.
	var list struct {
		Operations []domain.StorageOperation `json:"operations"`
	}
	_ = json.Unmarshal(doJSON(h, "GET", "/api/v1/storage/operations", nil, nil, tok).Body.Bytes(), &list)
	if len(list.Operations) != 1 || list.Operations[0].ID != id || list.Operations[0].Status != "running" {
		t.Fatalf("operations: %+v", list.Operations)
	}
	// The scrub itself starts a moment after the request was answered.
	a := poolActivity(t, h, tok, "zfs", "tank")
	for deadline := time.Now().Add(5 * time.Second); a == nil && time.Now().Before(deadline); a = poolActivity(t, h, tok, "zfs", "tank") {
		time.Sleep(10 * time.Millisecond)
	}
	if a == nil || a.What != "scrub" || a.Percent == nil {
		t.Fatalf("the pool shows no scrub: %+v", a)
	}
	if rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "tank"}, nil, tok); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "busy") {
		t.Fatalf("a second scrub of a scrubbing pool: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{Action: "add_disk", Kind: "zfs", Pool: "tank", Layout: "mirror", Devices: []string{"/dev/sdc", "/dev/sdd"}}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("plan add: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &plan)
	rec = doJSON(h, "POST", "/api/v1/storage/execute", domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase}, nil, tok)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "pool tank is busy") {
		t.Fatalf("adding disks to a pool being scrubbed: %d %s", rec.Code, rec.Body.String())
	}

	// Progress comes from the pool, as the kernel reports it.
	var op domain.StorageOperation
	for i := 0; i < 60; i++ {
		if op = getOp(t, h, tok, id); op.Progress != nil && op.Progress.Percent != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if op.Progress == nil || op.Progress.Percent == nil || op.StepIndex != 2 || !strings.Contains(op.Log, "zpool scrub tank") {
		t.Fatalf("running operation: %+v", op)
	}

	// Stop it: the scrub stops too.
	rec = doJSON(h, "POST", "/api/v1/storage/operations/"+id+"/stop", nil, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body.String())
	}
	if op = getOp(t, h, tok, id); op.Status != "stopped" || !strings.Contains(op.Log, "zpool scrub -s tank") {
		t.Fatalf("stopped operation: %+v", op)
	}
	if a := poolActivity(t, h, tok, "zfs", "tank"); a != nil {
		t.Fatalf("the scrub still runs after a stop: %+v", a)
	}

	// The pool is free again: the plan made earlier now runs.
	add := planAndStart(t, h, tok, domain.StorageOpRequest{Action: "add_disk", Kind: "zfs", Pool: "tank", Layout: "mirror", Devices: []string{"/dev/sdc", "/dev/sdd"}})
	if op = waitOp(t, h, tok, add.ID); op.Status != "ok" {
		t.Fatalf("add after the stop: %+v", op)
	}
	if rec := doJSON(h, "GET", "/api/v1/storage/operations/nope", nil, nil, tok); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown operation: %d", rec.Code)
	}
}

// A scrub that runs to the end records what it found.
func TestStorageOperationRecordsItsResult(t *testing.T) {
	t.Parallel()
	host := driver.NewMock()
	host.SetStorageOpTime(300 * time.Millisecond)
	_, _, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, host)
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "stor", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	op := planAndStart(t, h, tok, domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "snapraid"})
	if op.Status != "running" {
		t.Fatalf("a sync takes time: %+v", op)
	}
	op = waitOp(t, h, tok, op.ID)
	if op.Status != "ok" || op.FinishedAt == "" || !strings.Contains(op.Log, "snapraid sync") {
		t.Fatalf("finished sync: %+v", op)
	}
	op = waitOp(t, h, tok, planAndStart(t, h, tok, domain.StorageOpRequest{Action: "scrub_pool", Kind: "zfs", Pool: "tank"}).ID)
	if op.Status != "ok" || op.Result != "scrub repaired 0B with 0 errors" {
		t.Fatalf("finished scrub: %+v", op)
	}
}
