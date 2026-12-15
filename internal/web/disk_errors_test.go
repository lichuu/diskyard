package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

// The demo's sdh came with 214 uncorrectable errors logged: it shows as a
// warning in the API and the metrics until an admin acknowledges that count,
// which is kept per serial and audited.
func TestAcknowledgeDiskErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	host := web.JudgeAcknowledgedErrors(driver.NewMock(), st)
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	srv := web.NewServer(st, host, authMgr, jobEng, alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, true), ev, "2.0.0-test", "mock", false)
	h := srv.Handler()
	_, admin, err := authMgr.CreateAPIKey(ctx, "admin", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	_, writer, err := authMgr.CreateAPIKey(ctx, "storage", []string{"read", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}
	_, monitor, err := authMgr.CreateAPIKey(ctx, "prometheus", []string{"monitor"})
	if err != nil {
		t.Fatal(err)
	}
	sdh := func() domain.Disk {
		t.Helper()
		r := doJSON(h, http.MethodGet, "/api/v1/storage", nil, nil, admin)
		var rep domain.StorageReport
		if err := json.Unmarshal(r.Body.Bytes(), &rep); err != nil {
			t.Fatal(r.Body.String())
		}
		for _, d := range rep.Disks {
			if d.Name == "sdh" {
				return d
			}
		}
		t.Fatal("no sdh")
		return domain.Disk{}
	}
	metric := func(want string) {
		t.Helper()
		body := doJSON(h, http.MethodGet, "/metrics", nil, nil, monitor).Body.String()
		if !strings.Contains(body, want) {
			t.Fatalf("metrics lack %q", want)
		}
	}
	if d := sdh(); d.Health != "warning" || d.HealthNote != "214 reported uncorrectable errors" || d.UncorrectableErrorsAcknowledged != nil {
		t.Fatalf("before: %s %q", d.Health, d.HealthNote)
	}
	metric(`diskyard_disk_healthy{disk="sdh",device="sdh",serial="TSB304"} 1`)

	ack := func(tok string, count int64) (int, string) {
		r := doJSON(h, http.MethodPost, "/api/v1/storage/disk-errors/acknowledge", map[string]any{"serial": "TSB304", "uncorrectableErrors": count}, nil, tok)
		return r.Code, r.Body.String()
	}
	if code, body := ack(writer, 214); code != http.StatusForbidden {
		t.Fatalf("storage:write may acknowledge: %d %s", code, body)
	}
	if code, body := ack(admin, 213); code != http.StatusConflict {
		t.Fatalf("a count that is not the drive's: %d %s", code, body)
	}
	if r := doJSON(h, http.MethodPost, "/api/v1/storage/disk-errors/acknowledge", map[string]any{"serial": "NOPE", "uncorrectableErrors": 1}, nil, admin); r.Code != http.StatusNotFound {
		t.Fatalf("unknown serial: %d", r.Code)
	}
	code, body := ack(admin, 214)
	if code != http.StatusOK || !strings.Contains(body, `"health":"ok"`) || !strings.Contains(body, `"uncorrectableErrorsAcknowledged":214`) {
		t.Fatalf("acknowledge: %d %s", code, body)
	}
	if d := sdh(); d.Health != "ok" || d.HealthNote != "" {
		t.Fatalf("after: %s %q", d.Health, d.HealthNote)
	}
	metric(`diskyard_disk_uncorrectable_errors_acknowledged{disk="sdh",device="sdh",serial="TSB304"} 214`)
	audit, err := st.ListAudit(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) == 0 || audit[0].Action != "disk.errors.acknowledge" || audit[0].Target != "TSB304" {
		t.Fatalf("audit: %+v", audit)
	}
}
