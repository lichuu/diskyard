package alerts_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

type capturedReq struct {
	Method  string
	Path    string
	Query   url.Values
	Headers http.Header
	Body    string
}

type captureServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []capturedReq
}

func newCaptureServer(t *testing.T, statusCode int) *captureServer {
	t.Helper()
	cs := &captureServer{}
	cs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		cs.mu.Lock()
		cs.reqs = append(cs.reqs, capturedReq{
			Method:  r.Method,
			Path:    r.URL.Path,
			Query:   r.URL.Query(),
			Headers: r.Header.Clone(),
			Body:    string(b),
		})
		cs.mu.Unlock()
		w.WriteHeader(statusCode)
	}))
	t.Cleanup(cs.srv.Close)
	return cs
}

func (c *captureServer) snapshot() []capturedReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedReq(nil), c.reqs...)
}

func (c *captureServer) reset() {
	c.mu.Lock()
	c.reqs = nil
	c.mu.Unlock()
}

// mutableStorageHost wraps *driver.MockHost to inject controllable disk/pool health states.
type mutableStorageHost struct {
	*driver.MockHost
	mu     sync.Mutex
	report domain.StorageReport
}

func newMutableHost() *mutableStorageHost {
	m := driver.NewMock()
	return &mutableStorageHost{MockHost: m, report: healthyMockReport(m)}
}

func (h *mutableStorageHost) SetReport(rep domain.StorageReport) {
	h.mu.Lock()
	h.report = rep
	h.mu.Unlock()
}

func (h *mutableStorageHost) InspectStorage(_ context.Context) (domain.StorageReport, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return domain.StorageReport{
		Disks:     append([]domain.Disk(nil), h.report.Disks...),
		Pools:     append([]domain.Pool(nil), h.report.Pools...),
		Problems:  append([]string(nil), h.report.Problems...),
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestAlertDeliveryFormatsAndHeaders(t *testing.T) {
	st := openTestStore(t)
	host := newMutableHost()
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	ctx := context.Background()

	cs := newCaptureServer(t, http.StatusOK)

	routes := []struct {
		route  domain.AlertRoute
		secret string
		check  func(t *testing.T, req capturedReq)
	}{
		{
			route: domain.AlertRoute{
				ID: "r-ntfy", Name: "ntfy", Kind: "ntfy", Enabled: true,
				Endpoint: cs.srv.URL + "/ntfy-topic", MinLevel: "warning",
			},
			secret: "ntfy-token-123",
			check: func(t *testing.T, req capturedReq) {
				if req.Method != http.MethodPost || req.Path != "/ntfy-topic" {
					t.Fatalf("ntfy unexpected request: %s %s", req.Method, req.Path)
				}
				if got := req.Headers.Get("Title"); !strings.HasPrefix(got, "diskyard") {
					t.Fatalf("ntfy Title header = %q, want diskyard", got)
				}
				if got := req.Headers.Get("Authorization"); got != "Bearer ntfy-token-123" {
					t.Fatalf("ntfy Authorization header = %q", got)
				}
				if !strings.Contains(req.Body, "Test alert from diskyard") {
					t.Fatalf("ntfy body = %q", req.Body)
				}
			},
		},
		{
			route: domain.AlertRoute{
				ID: "r-discord", Name: "discord", Kind: "discord", Enabled: true,
				Endpoint: cs.srv.URL + "/discord", MinLevel: "warning",
			},
			check: func(t *testing.T, req capturedReq) {
				if ct := req.Headers.Get("Content-Type"); ct != "application/json" {
					t.Fatalf("discord Content-Type = %q", ct)
				}
				var payload map[string]string
				if err := json.Unmarshal([]byte(req.Body), &payload); err != nil {
					t.Fatalf("discord body json: %v", err)
				}
				if !strings.Contains(payload["content"], "Test alert from diskyard") {
					t.Fatalf("discord content = %q", payload["content"])
				}
			},
		},
		{
			route: domain.AlertRoute{
				ID: "r-slack", Name: "slack", Kind: "slack", Enabled: true,
				Endpoint: cs.srv.URL + "/slack", MinLevel: "warning",
			},
			check: func(t *testing.T, req capturedReq) {
				if ct := req.Headers.Get("Content-Type"); ct != "application/json" {
					t.Fatalf("slack Content-Type = %q", ct)
				}
				var payload map[string]string
				if err := json.Unmarshal([]byte(req.Body), &payload); err != nil {
					t.Fatalf("slack body json: %v", err)
				}
				if !strings.Contains(payload["text"], "Test alert from diskyard") {
					t.Fatalf("slack text = %q", payload["text"])
				}
			},
		},
		{
			route: domain.AlertRoute{
				ID: "r-gotify", Name: "gotify", Kind: "gotify", Enabled: true,
				Endpoint: cs.srv.URL + "/gotify", MinLevel: "warning",
			},
			secret: "gotify-app-key",
			check: func(t *testing.T, req capturedReq) {
				if got := req.Headers.Get("X-Gotify-Key"); got != "gotify-app-key" {
					t.Fatalf("gotify X-Gotify-Key = %q", got)
				}
				if ct := req.Headers.Get("Content-Type"); ct != "application/json" {
					t.Fatalf("gotify Content-Type = %q", ct)
				}
				var payload struct {
					Title    string `json:"title"`
					Message  string `json:"message"`
					Priority int    `json:"priority"`
				}
				if err := json.Unmarshal([]byte(req.Body), &payload); err != nil {
					t.Fatalf("gotify body json: %v", err)
				}
				if !strings.HasPrefix(payload.Title, "diskyard") || payload.Priority != 5 || !strings.Contains(payload.Message, "Test alert from diskyard") {
					t.Fatalf("gotify payload = %+v", payload)
				}
			},
		},
		{
			route: domain.AlertRoute{
				ID: "r-telegram", Name: "telegram", Kind: "telegram", Enabled: true,
				Endpoint: cs.srv.URL + "/telegram", MinLevel: "warning",
				Config: map[string]string{"chatId": "-100987654321"},
			},
			check: func(t *testing.T, req capturedReq) {
				var payload struct {
					ChatID string `json:"chat_id"`
					Text   string `json:"text"`
				}
				if err := json.Unmarshal([]byte(req.Body), &payload); err != nil {
					t.Fatalf("telegram body json: %v", err)
				}
				if payload.ChatID != "-100987654321" || !strings.Contains(payload.Text, "Test alert from diskyard") {
					t.Fatalf("telegram payload = %+v", payload)
				}
			},
		},
		{
			route: domain.AlertRoute{
				ID: "r-webhook", Name: "webhook", Kind: "webhook", Enabled: true,
				Endpoint: cs.srv.URL + "/webhook", MinLevel: "warning",
			},
			secret: "wh-bearer-secret",
			check: func(t *testing.T, req capturedReq) {
				if got := req.Headers.Get("Authorization"); got != "Bearer wh-bearer-secret" {
					t.Fatalf("webhook Authorization = %q", got)
				}
				var payload struct {
					Source    string `json:"source"`
					Message   string `json:"message"`
					Timestamp string `json:"timestamp"`
				}
				if err := json.Unmarshal([]byte(req.Body), &payload); err != nil {
					t.Fatalf("webhook body json: %v", err)
				}
				if payload.Source != "diskyard" || payload.Timestamp == "" || !strings.Contains(payload.Message, "Test alert from diskyard") {
					t.Fatalf("webhook payload = %+v", payload)
				}
				if _, err := time.Parse(time.RFC3339, payload.Timestamp); err != nil {
					t.Fatalf("webhook timestamp not RFC3339: %q", payload.Timestamp)
				}
			},
		},
	}

	for _, tc := range routes {
		t.Run(tc.route.Kind, func(t *testing.T) {
			cs.reset()
			if err := st.UpsertAlertRoute(ctx, tc.route, tc.secret); err != nil {
				t.Fatalf("upsert route %s: %v", tc.route.Kind, err)
			}
			if err := eng.SendTest(ctx, tc.route); err != nil {
				t.Fatalf("SendTest(%s): %v", tc.route.Kind, err)
			}
			reqs := cs.snapshot()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 HTTP request for %s, got %d", tc.route.Kind, len(reqs))
			}
			tc.check(t, reqs[0])
		})
	}

	// Verify non-2xx HTTP status surfaces an error
	failSrv := newCaptureServer(t, http.StatusInternalServerError)
	err := eng.SendTest(ctx, domain.AlertRoute{
		ID: "r-fail", Name: "fail", Kind: "webhook", Enabled: true, Endpoint: failSrv.srv.URL,
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}

	// Unsupported kind returns an error
	if err := eng.SendTest(ctx, domain.AlertRoute{ID: "r-bad", Name: "bad", Kind: "pagerduty", Endpoint: cs.srv.URL}); err == nil {
		t.Fatal("expected unsupported alert kind error")
	}
}

func TestMinLevelFilteringAndNeverRanAndResolution(t *testing.T) {
	st := openTestStore(t)
	host := newMutableHost()
	var alertEvents atomic.Int32
	eng := alerts.NewEngine(st, host, func(topic string) {
		if topic == "alerts" {
			alertEvents.Add(1)
		}
	})
	eng.Confirm = 1
	ctx := context.Background()

	warnSrv := newCaptureServer(t, http.StatusOK)
	critSrv := newCaptureServer(t, http.StatusOK)
	disabledSrv := newCaptureServer(t, http.StatusOK)

	if err := st.UpsertAlertRoute(ctx, domain.AlertRoute{
		ID: "route-warn", Name: "Warn Webhook", Kind: "webhook", Enabled: true, Endpoint: warnSrv.srv.URL, MinLevel: "warning",
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAlertRoute(ctx, domain.AlertRoute{
		ID: "route-crit", Name: "Crit Webhook", Kind: "webhook", Enabled: true, Endpoint: critSrv.srv.URL, MinLevel: "critical",
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAlertRoute(ctx, domain.AlertRoute{
		ID: "route-off", Name: "Disabled Webhook", Kind: "webhook", Enabled: false, Endpoint: disabledSrv.srv.URL, MinLevel: "warning",
	}, ""); err != nil {
		t.Fatal(err)
	}

	// 1. Add three jobs:
	// - enabled + scheduled, created 3 days ago (never ran -> MUST fire warning alert)
	// - enabled + scheduled, created now (first run not due yet -> MUST NOT fire)
	// - disabled + scheduled (MUST NOT fire)
	// - enabled + manual (empty schedule -> MUST NOT fire)
	for _, j := range []domain.Job{
		{ID: "j-sched", Name: "Nightly Backup", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true, Spec: json.RawMessage(`{}`), CreatedAt: time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339Nano)},
		{ID: "j-new", Name: "New Backup", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true, Spec: json.RawMessage(`{}`)},
		{ID: "j-disabled", Name: "Disabled Backup", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: false, Spec: json.RawMessage(`{}`)},
		{ID: "j-manual", Name: "Manual Scrub", Kind: "maint.scrub", Schedule: "", Enabled: true, Spec: json.RawMessage(`{}`)},
	} {
		if err := st.UpsertJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}

	active, err := evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate 1: %v", err)
	}
	if len(active) != 1 || active[0].Key != "job:j-sched:never-ran" || active[0].Level != "warning" {
		t.Fatalf("expected only job:j-sched:never-ran warning alert, got %+v", active)
	}
	if len(warnSrv.snapshot()) != 1 || !strings.Contains(warnSrv.snapshot()[0].Body, "[diskyard WARNING]") {
		t.Fatalf("warning route did not receive never-ran alert: %+v", warnSrv.snapshot())
	}
	if len(critSrv.snapshot()) != 0 {
		t.Fatalf("critical-only route should NOT receive warning alert, got %d", len(critSrv.snapshot()))
	}
	if len(disabledSrv.snapshot()) != 0 {
		t.Fatalf("disabled route should NEVER receive alerts, got %d", len(disabledSrv.snapshot()))
	}

	// 2. Re-evaluate with unchanged state -> idempotent (no duplicate notifications)
	warnSrv.reset()
	critSrv.reset()
	if _, err := evalFlush(ctx, eng); err != nil {
		t.Fatalf("Evaluate 2: %v", err)
	}
	if len(warnSrv.snapshot()) != 0 || len(critSrv.snapshot()) != 0 {
		t.Fatalf("expected no duplicate notifications on unchanged state, got warn=%d crit=%d", len(warnSrv.snapshot()), len(critSrv.snapshot()))
	}

	// 3. Inject critical alerts (failing SMART disk + degraded pool) and a warning alert (disk temp 56°C)
	hotTemp := 56
	host.SetReport(domain.StorageReport{
		Disks: []domain.Disk{
			{Name: "sda", Health: "failing", Rotational: true, TempC: &hotTemp},
		},
		Pools: []domain.Pool{
			{Kind: "zfs", Name: "tank", State: "degraded"},
		},
	})
	active, err = evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate 3: %v", err)
	}
	// Active: job:j-sched:never-ran (warn), disk:sda:failing (crit), disk:sda:temp (warn), pool:zfs:tank:state (crit)
	if len(active) != 4 {
		t.Fatalf("expected 4 active alerts, got %d: %+v", len(active), active)
	}
	// Warn route gets all 3 newly fired alerts; crit route gets ONLY the 2 critical alerts!
	if got := len(warnSrv.snapshot()); got != 3 {
		t.Fatalf("expected warn route to receive 3 new alerts, got %d", got)
	}
	if got := len(critSrv.snapshot()); got != 2 {
		t.Fatalf("expected critical route to receive 2 critical alerts, got %d", got)
	}
	for _, r := range critSrv.snapshot() {
		if !strings.Contains(r.Body, "[diskyard CRITICAL]") {
			t.Fatalf("critical route received non-critical payload: %s", r.Body)
		}
	}

	// 4. Resolve everything: complete j-sched with status=ok AND restore healthy storage -> RESOLVED notifications!
	warnSrv.reset()
	critSrv.reset()
	if err := st.InsertJobRun(ctx, domain.JobRun{
		ID: "run-ok-1", JobID: "j-sched", Kind: "backup.restic", Trigger: "manual",
		Status: "ok", Summary: "done", StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	coolTemp := 35
	host.SetReport(domain.StorageReport{
		Disks: []domain.Disk{{Name: "sda", Health: "ok", TempC: &coolTemp}},
		Pools: []domain.Pool{{Kind: "zfs", Name: "tank", State: "online"}},
	})

	active, err = evalFlush(ctx, eng)
	if err != nil {
		t.Fatalf("Evaluate 4 (resolve): %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expected 0 active alerts after recovery, got %+v", active)
	}
	resolvedReqs := warnSrv.snapshot()
	if len(resolvedReqs) != 4 {
		t.Fatalf("expected 4 RESOLVED notifications on warn route, got %d", len(resolvedReqs))
	}
	for _, r := range resolvedReqs {
		if !strings.Contains(r.Body, "[diskyard RESOLVED]") {
			t.Fatalf("expected [diskyard RESOLVED] payload, got %s", r.Body)
		}
	}
	// Resolutions keep the alert's level: the critical-only route hears that
	// its two critical alerts are fixed, and nothing about the warnings.
	if got := len(critSrv.snapshot()); got != 2 {
		t.Fatalf("expected critical-only route to get the 2 critical resolutions, got %d", got)
	}
	// Verify historical alerts are marked resolved in SQLite
	allAlerts, err := st.ListAlerts(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(allAlerts) != 4 {
		t.Fatalf("expected 4 historical alerts in SQLite, got %d", len(allAlerts))
	}
	for _, a := range allAlerts {
		if a.ResolvedAt == "" {
			t.Fatalf("alert %q should have ResolvedAt set", a.Key)
		}
	}
	if alertEvents.Load() < 3 {
		t.Fatalf("expected alert events published on fire/resolve transitions, got %d", alertEvents.Load())
	}
}

func TestRoutingReadFailurePreservesAlertForRetry(t *testing.T) {
	for _, table := range []string{"alert_routes", "push_subscriptions"} {
		t.Run(table, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "db.sqlite")
			st, err := store.Open(path, filepath.Join(dir, "master.key"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			db, err := store.OpenRawForTest(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			r := domain.AlertRoute{ID: "test", Name: "test", Kind: "webhook", Enabled: true, Endpoint: "https://example.invalid", MinLevel: "warning"}
			if err := st.UpsertAlertRoute(ctx, r, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := st.SavePushSubscription(ctx, store.PushSubscription{
				Actor: "user", Endpoint: "https://example.invalid/push", P256DH: "key", Auth: "auth",
			}); err != nil {
				t.Fatal(err)
			}
			host := newMutableHost()
			host.SetReport(domain.StorageReport{Disks: []domain.Disk{{Name: "sda", Health: "failing"}}})
			eng := alerts.NewEngine(st, host, nil)
			eng.Confirm = 1
			if _, err := db.Exec("ALTER TABLE " + table + " RENAME COLUMN id TO unavailable"); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.Evaluate(ctx); err == nil {
				t.Fatal("evaluation succeeded without reading destinations")
			}
			if states, err := st.ListAlertStates(ctx); err != nil || len(states) != 0 {
				t.Fatalf("unexpected alert state after failure: %+v, %v", states, err)
			}
			if _, err := db.Exec("ALTER TABLE " + table + " RENAME COLUMN unavailable TO id"); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.Evaluate(ctx); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{r.ID, "@webpush"} {
				due, err := st.DueAlertDeliveries(ctx, id, time.Now(), 10)
				if err != nil || len(due) != 1 || due[0].AlertKey != "disk:sda:failing" || due[0].Kind != "raised" {
					t.Fatalf("missing notification for %s after recovery: %+v, %v", id, due, err)
				}
			}
		})
	}
}
