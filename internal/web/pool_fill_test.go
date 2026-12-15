package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

// The demo's tank took 400 GB a day for the last 20 hours: the storage report
// (whose estimate the chart shows) and the alert say the same time to full.
func TestPoolFullInReachesAPIAndAlert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UTC()
	const used, perDay = 3_120_000_000_000, 400_000_000_000
	for at := now.Add(-20 * time.Hour); at.Before(now); at = at.Add(5 * time.Minute) {
		v := used - perDay*now.Sub(at).Hours()/24
		if err := st.InsertMetric(ctx, at.Unix(), "raw", "pool_used_bytes:zfs:tank", v, v); err != nil {
			t.Fatal(err)
		}
	}
	host := web.JudgeStorage(driver.NewMock(), st)
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	alertEng := alerts.NewEngine(st, host, ev.Publish)
	alertEng.Confirm = 1
	srv := web.NewServer(st, host, authMgr, jobs.NewEngine(st, host, ev.Publish), alertEng, metrics.NewCollector(st, host, true), ev, "2.0.0-test", "mock", false)
	_, tok, err := authMgr.CreateAPIKey(ctx, "reader", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	r := doJSON(srv.Handler(), http.MethodGet, "/api/v1/storage", nil, nil, tok)
	var rep domain.StorageReport
	if err := json.Unmarshal(r.Body.Bytes(), &rep); err != nil {
		t.Fatal(r.Body.String())
	}
	var full *int64
	for _, p := range rep.Pools {
		switch {
		case p.Kind == "zfs" && p.Name == "tank":
			full = p.FullInSeconds
		case p.FullInSeconds != nil:
			t.Fatalf("pool %s without history: %d", p.Name, *p.FullInSeconds)
		}
	}
	// 4.875 TB free at 400 GB a day.
	if full == nil || *full < 12*86400 || *full > 12.4*86400 {
		t.Fatalf("tank full in %v", full)
	}
	words := domain.FillDurationWords(float64(*full))
	active, err := alertEng.Evaluate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range active {
		if a.Key == "pool:zfs:tank:filling" {
			if !strings.Contains(a.Message, "will be full in "+words+" at its current rate") {
				t.Fatalf("alert %q, chart says %q", a.Message, words)
			}
			return
		}
	}
	t.Fatalf("no filling alert in %+v", active)
}
