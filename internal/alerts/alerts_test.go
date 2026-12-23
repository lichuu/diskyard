package alerts_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// errStorageHost wraps *driver.MockHost to inject storage reports or inspection errors.
type errStorageHost struct {
	*driver.MockHost
	mu     sync.Mutex
	report domain.StorageReport
	err    error
}

func newErrStorageHost() *errStorageHost {
	m := driver.NewMock()
	return &errStorageHost{MockHost: m, report: healthyMockReport(m)}
}

// healthyMockReport is the mock's storage with every disk healthy: the demo
// data has a disk with SMART warnings, which tests about other alerts must
// not count.
func healthyMockReport(m *driver.MockHost) domain.StorageReport {
	rep, _ := m.InspectStorage(context.Background())
	for i := range rep.Disks {
		rep.Disks[i] = domain.Disk{Name: rep.Disks[i].Name, Path: rep.Disks[i].Path, Health: "ok"}
	}
	return rep
}

func (h *errStorageHost) SetState(rep domain.StorageReport, err error) {
	h.mu.Lock()
	h.report = rep
	h.err = err
	h.mu.Unlock()
}

func (h *errStorageHost) InspectStorage(_ context.Context) (domain.StorageReport, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return domain.StorageReport{}, h.err
	}
	return domain.StorageReport{
		Disks:     append([]domain.Disk(nil), h.report.Disks...),
		Pools:     append([]domain.Pool(nil), h.report.Pools...),
		Problems:  append([]string(nil), h.report.Problems...),
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// evalFlush evaluates, then delivers what was queued and reports to heartbeat
// monitors, as the background loops would.
func evalFlush(ctx context.Context, e *alerts.Engine) ([]domain.ActiveAlert, error) {
	active, err := e.Evaluate(ctx)
	if err != nil {
		return nil, err
	}
	e.Flush(ctx)
	_ = e.HeartbeatNow(ctx)
	return active, nil
}

// longAgo is a creation time old enough that a daily job that never ran is
// overdue.
var longAgo = time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339Nano)

func TestAlertRouteValidateNewKinds(t *testing.T) {
	for _, kind := range []string{"pushover", "apprise", "heartbeat"} {
		r := domain.AlertRoute{
			Name:     "test-" + kind,
			Kind:     kind,
			Enabled:  true,
			Endpoint: "https://example.invalid/hook",
		}
		if kind == "pushover" {
			// An API URL endpoint needs the user key in config (deliver refuses it otherwise).
			r.Config = map[string]string{"user": "uKey123"}
		}
		if err := r.Validate(); err != nil {
			t.Fatalf("expected kind %q to validate, got error: %v", kind, err)
		}
		if r.MinLevel != "warning" {
			t.Fatalf("expected default MinLevel warning for %q, got %q", kind, r.MinLevel)
		}
	}

	bad := domain.AlertRoute{
		Name:     "bad",
		Kind:     "unknown-kind",
		Endpoint: "https://example.invalid",
	}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected unsupported alert route kind to fail validation")
	}
}

func TestUnknownStorageHealthPreservesActiveAlerts(t *testing.T) {
	st := openTestStore(t)
	host := newErrStorageHost()
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	ctx := context.Background()

	wh := newCaptureServer(t, http.StatusOK)
	if err := st.UpsertAlertRoute(ctx, domain.AlertRoute{
		ID: "r-wh", Name: "Webhook", Kind: "webhook", Enabled: true, Endpoint: wh.srv.URL, MinLevel: "warning",
	}, ""); err != nil {
		t.Fatal(err)
	}

	// Seed a scheduled job that hasn't run yet alongside failing disk + degraded pool.
	if err := st.UpsertJob(ctx, domain.Job{
		ID: "j1", Name: "Nightly", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true, Spec: json.RawMessage(`{}`), CreatedAt: longAgo,
	}); err != nil {
		t.Fatal(err)
	}
	host.SetState(domain.StorageReport{
		Disks: []domain.Disk{{Name: "sda", Health: "failing"}},
		Pools: []domain.Pool{{Kind: "zfs", Name: "tank", State: "degraded"}},
	}, nil)

	active, err := evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate 1: %v", err)
	}
	if len(active) != 3 {
		t.Fatalf("expected 3 active alerts, got %d: %+v", len(active), active)
	}

	// Now storage inspection fails AND the job completes ok.
	// Existing storage alerts MUST remain active (never falsely resolved),
	// storage:inspection-failed MUST fire, and the resolved job alert MUST resolve.
	wh.reset()
	if err := st.InsertJobRun(ctx, domain.JobRun{
		ID: "run-1", JobID: "j1", Kind: "backup.restic", Trigger: "manual",
		Status: "ok", Summary: "ok", StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
		FinishedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	host.SetState(domain.StorageReport{}, errors.New("zpool status timed out"))

	active, err = evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate 2 (inspection error): %v", err)
	}
	keys := make(map[string]domain.ActiveAlert, len(active))
	for _, a := range active {
		keys[a.Key] = a
	}
	for _, wantKey := range []string{"disk:sda:failing", "pool:zfs:tank:state", "storage:inspection-failed"} {
		if _, ok := keys[wantKey]; !ok {
			t.Fatalf("expected alert %q to be active during inspection failure, got %+v", wantKey, active)
		}
	}
	if _, ok := keys["job:j1:never-ran"]; ok {
		t.Fatalf("expected job:j1:never-ran to resolve even during storage inspection failure")
	}
	if keys["storage:inspection-failed"].Level != "warning" || keys["storage:inspection-failed"].Source != "storage" {
		t.Fatalf("unexpected storage:inspection-failed alert: %+v", keys["storage:inspection-failed"])
	}
	// Webhook should see storage:inspection-failed fired and job:j1:never-ran resolved — NEVER disk/pool resolved!
	for _, req := range wh.snapshot() {
		if strings.Contains(req.Body, "[diskyard RESOLVED]") && (strings.Contains(req.Body, "sda") || strings.Contains(req.Body, "tank")) {
			t.Fatalf("storage alert was falsely resolved during inspection failure: %s", req.Body)
		}
	}

	// Repeated inspection failure is idempotent (no duplicate notifications, alerts stay preserved).
	wh.reset()
	active, err = evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate 3 (repeated inspection error): %v", err)
	}
	if len(active) != 3 {
		t.Fatalf("expected 3 active storage alerts on repeated error, got %d: %+v", len(active), active)
	}
	if len(wh.snapshot()) != 0 {
		t.Fatalf("expected 0 duplicate notifications on repeated inspection error, got %d", len(wh.snapshot()))
	}

	// Inspection recovers and storage is healthy -> all 3 storage alerts resolve cleanly.
	wh.reset()
	host.SetState(domain.StorageReport{
		Disks: []domain.Disk{{Name: "sda", Health: "ok"}},
		Pools: []domain.Pool{{Kind: "zfs", Name: "tank", State: "online"}},
	}, nil)
	active, err = evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate 4 (recovery): %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expected 0 active alerts after full recovery, got %+v", active)
	}
	if got := len(wh.snapshot()); got != 3 {
		t.Fatalf("expected 3 RESOLVED notifications after recovery, got %d", got)
	}
}

func TestOverdueScheduledJobAlerts(t *testing.T) {
	st := openTestStore(t)
	host := newErrStorageHost()
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	ctx := context.Background()
	now := time.Now().UTC()

	jobs := []struct {
		job        domain.Job
		status     string
		finishedAt time.Time
	}{
		{
			// Daily (interval=24h, threshold=48h), finished 49h ago -> OVERDUE
			job:        domain.Job{ID: "j-daily-late", Name: "Daily Late", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true, Spec: json.RawMessage(`{}`)},
			status:     "ok",
			finishedAt: now.Add(-49 * time.Hour),
		},
		{
			// Daily, finished 20h ago: the next 02:00 run is at most 20h
			// in the past, so a full interval has not passed since it -> OK
			job:        domain.Job{ID: "j-daily-ok", Name: "Daily OK", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true, Spec: json.RawMessage(`{}`)},
			status:     "ok",
			finishedAt: now.Add(-20 * time.Hour),
		},
		{
			// Every 15m (interval=15m, threshold=max(30m, 2h)=2h), finished 45m ago -> OK
			job:        domain.Job{ID: "j-freq-ok", Name: "Freq OK", Kind: "snap", Schedule: "*/15 * * * *", Enabled: true, Spec: json.RawMessage(`{}`)},
			status:     "ok",
			finishedAt: now.Add(-45 * time.Minute),
		},
		{
			// Every 15m (threshold=2h), finished 3h ago -> OVERDUE
			job:        domain.Job{ID: "j-freq-late", Name: "Freq Late", Kind: "snap", Schedule: "*/15 * * * *", Enabled: true, Spec: json.RawMessage(`{}`)},
			status:     "ok",
			finishedAt: now.Add(-3 * time.Hour),
		},
		{
			// Disabled scheduled job, finished 100h ago -> NOT overdue
			job:        domain.Job{ID: "j-disabled", Name: "Disabled", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: false, Spec: json.RawMessage(`{}`)},
			status:     "ok",
			finishedAt: now.Add(-100 * time.Hour),
		},
		{
			// Manual job (no schedule), finished 100h ago -> NOT overdue
			job:        domain.Job{ID: "j-manual", Name: "Manual", Kind: "maint.scrub", Schedule: "", Enabled: true, Spec: json.RawMessage(`{}`)},
			status:     "ok",
			finishedAt: now.Add(-100 * time.Hour),
		},
		{
			// Failed scheduled job, finished 100h ago -> fires failed, NOT overdue
			job:        domain.Job{ID: "j-failed", Name: "Failed", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true, Spec: json.RawMessage(`{}`)},
			status:     "failed",
			finishedAt: now.Add(-100 * time.Hour),
		},
	}

	for _, tc := range jobs {
		if err := st.UpsertJob(ctx, tc.job); err != nil {
			t.Fatalf("UpsertJob(%s): %v", tc.job.ID, err)
		}
		if err := st.InsertJobRun(ctx, domain.JobRun{
			ID:         "run-" + tc.job.ID,
			JobID:      tc.job.ID,
			Kind:       tc.job.Kind,
			Trigger:    "schedule",
			Status:     tc.status,
			Summary:    tc.status,
			StartedAt:  tc.finishedAt.Add(-time.Minute).Format(time.RFC3339Nano),
			FinishedAt: tc.finishedAt.Format(time.RFC3339Nano),
		}); err != nil {
			t.Fatalf("InsertJobRun(%s): %v", tc.job.ID, err)
		}
	}

	active, err := evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	got := make(map[string]domain.ActiveAlert, len(active))
	for _, a := range active {
		got[a.Key] = a
	}

	wantKeys := []string{
		"job:j-daily-late:overdue",
		"job:j-freq-late:overdue",
		"job:j-failed:failed",
	}
	if len(got) != len(wantKeys) {
		t.Fatalf("expected exactly %d alerts (%v), got %d: %+v", len(wantKeys), wantKeys, len(got), active)
	}
	for _, k := range wantKeys {
		a, ok := got[k]
		if !ok {
			t.Fatalf("missing expected alert %q in %+v", k, active)
		}
		if a.Level != "warning" || a.Source != "jobs" {
			t.Fatalf("unexpected metadata on %q: %+v", k, a)
		}
	}

	// Completing j-daily-late resolves its overdue alert.
	if err := st.InsertJobRun(ctx, domain.JobRun{
		ID:         "run-j-daily-late-2",
		JobID:      "j-daily-late",
		Kind:       "backup.restic",
		Trigger:    "schedule",
		Status:     "ok",
		Summary:    "fresh backup ok",
		StartedAt:  now.Add(-time.Minute).Format(time.RFC3339Nano),
		FinishedAt: now.Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	active, err = evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate after fresh run: %v", err)
	}
	for _, a := range active {
		if a.Key == "job:j-daily-late:overdue" {
			t.Fatalf("expected job:j-daily-late:overdue to resolve after fresh ok run")
		}
	}
}

func TestPushoverAppriseAndHeartbeatDelivery(t *testing.T) {
	st := openTestStore(t)
	host := newErrStorageHost()
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	ctx := context.Background()

	t.Run("pushover_endpoint_url_and_config_user", func(t *testing.T) {
		srv := newCaptureServer(t, http.StatusOK)
		route := domain.AlertRoute{
			ID:       "r-po-1",
			Name:     "Pushover URL",
			Kind:     "pushover",
			Enabled:  true,
			Endpoint: srv.srv.URL + "/1/messages.json",
			MinLevel: "warning",
			Config:   map[string]string{"user": "uKey123", "device": "phone", "priority": "1"},
		}
		if err := st.UpsertAlertRoute(ctx, route, "aAppToken456"); err != nil {
			t.Fatal(err)
		}
		if err := eng.SendTest(ctx, route); err != nil {
			t.Fatalf("SendTest(pushover): %v", err)
		}
		reqs := srv.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 pushover request, got %d", len(reqs))
		}
		if reqs[0].Method != http.MethodPost || reqs[0].Path != "/1/messages.json" {
			t.Fatalf("unexpected pushover request: %s %s", reqs[0].Method, reqs[0].Path)
		}
		if ct := reqs[0].Headers.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			t.Fatalf("unexpected pushover Content-Type: %q", ct)
		}
		vals, err := url.ParseQuery(reqs[0].Body)
		if err != nil {
			t.Fatalf("parse form: %v", err)
		}
		if vals.Get("token") != "aAppToken456" || vals.Get("user") != "uKey123" || !strings.HasPrefix(vals.Get("title"), "diskyard") ||
			vals.Get("device") != "phone" || vals.Get("priority") != "1" || !strings.Contains(vals.Get("message"), "Test alert") {
			t.Fatalf("unexpected pushover form values: %v", vals)
		}
	})

	t.Run("pushover_user_in_endpoint_with_apiUrl", func(t *testing.T) {
		srv := newCaptureServer(t, http.StatusOK)
		route := domain.AlertRoute{
			ID:       "r-po-2",
			Name:     "Pushover User Endpoint",
			Kind:     "pushover",
			Enabled:  true,
			Endpoint: "uUserFromEndpoint",
			MinLevel: "warning",
			Config:   map[string]string{"apiUrl": srv.srv.URL + "/1/messages.json"},
		}
		if err := st.UpsertAlertRoute(ctx, route, "aToken789"); err != nil {
			t.Fatal(err)
		}
		if err := eng.SendTest(ctx, route); err != nil {
			t.Fatalf("SendTest(pushover user-in-endpoint): %v", err)
		}
		reqs := srv.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 pushover request, got %d", len(reqs))
		}
		vals, _ := url.ParseQuery(reqs[0].Body)
		if vals.Get("user") != "uUserFromEndpoint" || vals.Get("token") != "aToken789" {
			t.Fatalf("unexpected pushover form values: %v", vals)
		}

		// Missing token returns error
		if err := eng.SendTest(ctx, domain.AlertRoute{
			ID: "r-po-missing", Name: "Missing", Kind: "pushover", Enabled: true, Endpoint: "uOnly",
			Config: map[string]string{"apiUrl": srv.srv.URL + "/1/messages.json"},
		}); err == nil {
			t.Fatal("expected error when pushover token is missing")
		}
	})

	t.Run("apprise_test_and_severity_mapping", func(t *testing.T) {
		appriseStore := openTestStore(t)
		appriseHost := newErrStorageHost()
		appriseEng := alerts.NewEngine(appriseStore, appriseHost, nil)
		appriseEng.Confirm = 1
		srv := newCaptureServer(t, http.StatusOK)

		route := domain.AlertRoute{
			ID:       "r-apprise",
			Name:     "Apprise",
			Kind:     "apprise",
			Enabled:  true,
			Endpoint: srv.srv.URL + "/notify/diskyard",
			MinLevel: "warning",
			Config:   map[string]string{"tag": "ops"},
		}
		if err := appriseStore.UpsertAlertRoute(ctx, route, "apprise-bearer"); err != nil {
			t.Fatal(err)
		}
		if err := appriseEng.SendTest(ctx, route); err != nil {
			t.Fatalf("SendTest(apprise): %v", err)
		}
		reqs := srv.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 apprise request, got %d", len(reqs))
		}
		if got := reqs[0].Headers.Get("Authorization"); got != "Bearer apprise-bearer" {
			t.Fatalf("apprise Authorization = %q", got)
		}
		var body struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Type  string `json:"type"`
			Tag   string `json:"tag"`
		}
		if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
			t.Fatalf("apprise json: %v", err)
		}
		if !strings.HasPrefix(body.Title, "diskyard") || body.Type != "info" || body.Tag != "ops" || !strings.Contains(body.Body, "Test alert") {
			t.Fatalf("unexpected apprise payload: %+v", body)
		}

		// Trigger a critical alert -> type="failure", then resolve -> type="success"
		srv.reset()
		appriseHost.SetState(domain.StorageReport{
			Disks: []domain.Disk{{Name: "sda", Health: "failing"}},
		}, nil)
		if _, err := evalFlush(ctx, appriseEng); err != nil {
			t.Fatal(err)
		}
		reqs = srv.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 apprise critical request, got %d", len(reqs))
		}
		if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
			t.Fatal(err)
		}
		if body.Type != "failure" {
			t.Fatalf("expected apprise type=failure for critical alert, got %q", body.Type)
		}

		srv.reset()
		appriseHost.SetState(domain.StorageReport{
			Disks: []domain.Disk{{Name: "sda", Health: "ok"}},
		}, nil)
		if _, err := evalFlush(ctx, appriseEng); err != nil {
			t.Fatal(err)
		}
		reqs = srv.snapshot()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 apprise resolved request, got %d", len(reqs))
		}
		if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
			t.Fatal(err)
		}
		if body.Type != "success" {
			t.Fatalf("expected apprise type=success for resolved alert, got %q", body.Type)
		}
	})

	t.Run("heartbeat_healthchecks_kuma_and_gatus", func(t *testing.T) {
		hbStore := openTestStore(t)
		hbHost := newErrStorageHost()
		hbEng := alerts.NewEngine(hbStore, hbHost, nil)
		hbEng.Confirm = 1

		hcSrv := newCaptureServer(t, http.StatusOK)
		kumaSrv := newCaptureServer(t, http.StatusOK)
		gatusSrv := newCaptureServer(t, http.StatusOK)

		hcRoute := domain.AlertRoute{
			ID: "r-hc", Name: "Healthchecks", Kind: "heartbeat", Enabled: true,
			Endpoint: hcSrv.srv.URL + "/ping/abc-123",
		}
		kumaRoute := domain.AlertRoute{
			ID: "r-kuma", Name: "Uptime Kuma", Kind: "heartbeat", Enabled: true,
			Endpoint: kumaSrv.srv.URL + "/api/push/tok123?status=up&msg=OK",
		}
		gatusRoute := domain.AlertRoute{
			ID: "r-gatus", Name: "Gatus", Kind: "heartbeat", Enabled: true,
			Endpoint: gatusSrv.srv.URL + "/api/v1/endpoints/nas_diskyard/external?success=true",
		}
		for _, item := range []struct {
			r domain.AlertRoute
			s string
		}{
			{hcRoute, ""},
			{kumaRoute, ""},
			{gatusRoute, "gatus-token"},
		} {
			if err := hbStore.UpsertAlertRoute(ctx, item.r, item.s); err != nil {
				t.Fatal(err)
			}
		}

		// 1. Healthy evaluation (even with a warning-only alert, 0 critical alerts) -> pings all 3 healthy endpoints!
		hot := 56
		hbHost.SetState(domain.StorageReport{
			Disks: []domain.Disk{{Name: "sda", Health: "ok", Rotational: true, TempC: &hot}},
			Pools: []domain.Pool{{Kind: "zfs", Name: "tank", State: "online"}},
		}, nil)
		if _, err := evalFlush(ctx, hbEng); err != nil {
			t.Fatalf("Evaluate healthy: %v", err)
		}
		if reqs := hcSrv.snapshot(); len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/ping/abc-123" {
			t.Fatalf("Healthchecks healthy ping unexpected: %+v", reqs)
		}
		if reqs := kumaSrv.snapshot(); len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/api/push/tok123" {
			t.Fatalf("Uptime Kuma healthy ping unexpected: %+v", reqs)
		}
		if reqs := gatusSrv.snapshot(); len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Headers.Get("Authorization") != "Bearer gatus-token" {
			t.Fatalf("Gatus healthy ping unexpected: %+v", reqs)
		}

		// 2. Critical alert present -> Healthchecks receives POST /ping/abc-123/fail;
		// Gatus is told the reason; Uptime Kuma receives NO healthy ping so
		// dead-man's switch triggers!
		hcSrv.reset()
		kumaSrv.reset()
		gatusSrv.reset()
		hbHost.SetState(domain.StorageReport{
			Disks: []domain.Disk{{Name: "sda", Health: "failing"}},
			Pools: []domain.Pool{{Kind: "zfs", Name: "tank", State: "online"}},
		}, nil)
		if _, err := evalFlush(ctx, hbEng); err != nil {
			t.Fatalf("Evaluate critical: %v", err)
		}
		if reqs := hcSrv.snapshot(); len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Path != "/ping/abc-123/fail" || !strings.Contains(reqs[0].Body, "Disk sda failed its SMART") {
			t.Fatalf("Healthchecks fail ping unexpected: %+v", reqs)
		}
		if reqs := kumaSrv.snapshot(); len(reqs) != 0 {
			t.Fatalf("Uptime Kuma should skip healthy ping when critical alerts exist, got %+v", reqs)
		}
		if reqs := gatusSrv.snapshot(); len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Path != "/api/v1/endpoints/nas_diskyard/external" ||
			reqs[0].Query.Get("success") != "false" || !strings.Contains(reqs[0].Query.Get("error"), "Disk sda failed its SMART") ||
			reqs[0].Headers.Get("Authorization") != "Bearer gatus-token" {
			t.Fatalf("Gatus fail ping unexpected: %+v", reqs)
		}

		// 3. Direct PingHeartbeats + SendTest check
		hcSrv.reset()
		kumaSrv.reset()
		gatusSrv.reset()
		if err := hbEng.PingHeartbeats(ctx, true, "manual ok"); err != nil {
			t.Fatalf("PingHeartbeats(ok): %v", err)
		}
		if len(hcSrv.snapshot()) != 1 || len(kumaSrv.snapshot()) != 1 || len(gatusSrv.snapshot()) != 1 {
			t.Fatalf("PingHeartbeats(ok) counts: hc=%d kuma=%d gatus=%d", len(hcSrv.snapshot()), len(kumaSrv.snapshot()), len(gatusSrv.snapshot()))
		}

		hcSrv.reset()
		if err := hbEng.SendTest(ctx, hcRoute); err != nil {
			t.Fatalf("SendTest(heartbeat): %v", err)
		}
		if reqs := hcSrv.snapshot(); len(reqs) != 1 || reqs[0].Path != "/ping/abc-123" {
			t.Fatalf("SendTest(heartbeat) unexpected: %+v", reqs)
		}
	})
}

// A failing disk that spins down (smartctl --nocheck=standby reports it
// asleep) or whose SMART read fails must keep its alert instead of sending a
// false RESOLVED and re-firing when it wakes.
func TestAsleepOrUnknownDiskKeepsDiskAlerts(t *testing.T) {
	st := openTestStore(t)
	host := newErrStorageHost()
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	ctx := context.Background()
	wh := newCaptureServer(t, http.StatusOK)
	if err := st.UpsertAlertRoute(ctx, domain.AlertRoute{
		ID: "r-wh", Name: "Webhook", Kind: "webhook", Enabled: true, Endpoint: wh.srv.URL, MinLevel: "warning",
	}, ""); err != nil {
		t.Fatal(err)
	}
	hot := 60
	host.SetState(domain.StorageReport{Disks: []domain.Disk{
		{Name: "sda", Health: "failing", Rotational: true, TempC: &hot},
		{Name: "sdb", Health: "failing"},
	}}, nil)
	if _, err := evalFlush(ctx, eng); err != nil {
		t.Fatal(err)
	}

	for _, health := range []string{"asleep", "unknown"} {
		wh.reset()
		host.SetState(domain.StorageReport{Disks: []domain.Disk{
			{Name: "sda", Health: health},
			{Name: "sdb", Health: "ok"},
		}}, nil)
		active, err := evalFlush(ctx, eng)
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]bool{}
		for _, a := range active {
			keys[a.Key] = true
		}
		if !keys["disk:sda:failing"] || !keys["disk:sda:temp"] {
			t.Fatalf("health=%s: sda alerts resolved while SMART state unknown: %+v", health, active)
		}
		if keys["disk:sdb:failing"] {
			t.Fatalf("health=%s: sdb reported ok but alert not resolved", health)
		}
		for _, req := range wh.snapshot() {
			if strings.Contains(req.Body, "RESOLVED") && strings.Contains(req.Body, "sda") {
				t.Fatalf("health=%s: false RESOLVED for sleeping disk: %s", health, req.Body)
			}
		}
	}

	host.SetState(domain.StorageReport{Disks: []domain.Disk{{Name: "sda", Health: "ok"}}}, nil)
	active, err := evalFlush(ctx, eng)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 0 {
		t.Fatalf("expected all alerts resolved once SMART reads ok, got %+v", active)
	}
}

func TestWarningDiskRaisesAlertAndAsleepKeepsIt(t *testing.T) {
	st := openTestStore(t)
	host := newErrStorageHost()
	eng := alerts.NewEngine(st, host, nil)
	ctx := context.Background()

	realloc := int64(8)
	host.SetState(domain.StorageReport{
		Disks: []domain.Disk{{Name: "sdb", Serial: "VDG102", Health: "warning", HealthNote: "8 reallocated sectors", ReallocatedSectors: &realloc}},
		Pools: []domain.Pool{{Kind: "btrfs", Name: "data", State: "online", Members: []domain.PoolMember{{Name: "sdc", Path: "/dev/sdc", CksumErr: 7}}}},
	}, nil)
	// First sighting is debounced; the second confirms and raises the alerts.
	active, err := eng.Evaluate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 0 {
		t.Fatalf("first sighting must be debounced, got %+v", active)
	}
	active, err = eng.Evaluate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]domain.ActiveAlert{}
	for _, a := range active {
		keys[a.Key] = a
	}
	w, ok := keys["disk:sdb:warning"]
	if !ok || w.Level != "warning" || !strings.Contains(w.Message, "sdb (serial VDG102)") || !strings.Contains(w.Message, "8 reallocated sectors") {
		t.Fatalf("warning disk alert missing or wrong: %+v", active)
	}
	if e, ok := keys["pool:btrfs:data:device-errors"]; !ok || e.Level != "warning" || !strings.Contains(e.Message, "sdc") || !strings.Contains(e.Message, "7 checksum") {
		t.Fatalf("pool member errors alert missing or wrong: %+v", active)
	}

	// The disk goes to sleep: its warning is not resolved even across two evaluations.
	host.SetState(domain.StorageReport{Disks: []domain.Disk{{Name: "sdb", Health: "asleep", LastHealth: "warning"}}}, nil)
	for range 2 {
		active, err = eng.Evaluate(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}
	found := false
	for _, a := range active {
		found = found || a.Key == "disk:sdb:warning"
	}
	if !found {
		t.Fatalf("a sleeping disk's warning must stay active: %+v", active)
	}

	// Back awake and clean: one clean reading is debounced, the second resolves.
	host.SetState(domain.StorageReport{Disks: []domain.Disk{{Name: "sdb", Health: "ok"}}}, nil)
	if active, err = eng.Evaluate(ctx); err != nil || len(active) != 1 || active[0].Key != "disk:sdb:warning" {
		t.Fatalf("first clean reading must be debounced, got %+v (%v)", active, err)
	}
	if active, err = eng.Evaluate(ctx); err != nil || len(active) != 0 {
		t.Fatalf("expected all resolved, got %+v (%v)", active, err)
	}
}
