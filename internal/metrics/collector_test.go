package metrics_test

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
)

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

func TestSQLiteRollupsAndQueryRanges(t *testing.T) {
	st := openTestStore(t)
	host := driver.NewMock()
	col := metrics.NewCollector(st, host, false)
	ctx := context.Background()
	now := time.Now().UTC()

	// 1. Verify rollup aggregation on conflicting (tier, series, ts) bucket
	bucketTS := now.Add(-10 * time.Minute).Truncate(time.Hour).Unix()
	if err := st.InsertMetric(ctx, bucketTS, "hourly", "rollup_test", 10.0, 12.0); err != nil {
		t.Fatalf("insert 1: %v", err)
	}
	if err := st.InsertMetric(ctx, bucketTS, "hourly", "rollup_test", 30.0, 45.0); err != nil {
		t.Fatalf("insert 2: %v", err)
	}
	rolled, err := st.QueryMetrics(ctx, "hourly", bucketTS-60)
	if err != nil {
		t.Fatalf("query rollup: %v", err)
	}
	pts := rolled["rollup_test"]
	if len(pts) != 1 {
		t.Fatalf("expected 1 rolled-up point, got %d", len(pts))
	}
	if math.Abs(pts[0].Mean-20.0) > 1e-6 || math.Abs(pts[0].Max-45.0) > 1e-6 {
		t.Fatalf("unexpected rollup mean/max: got mean=%v max=%v, want mean=20 max=45", pts[0].Mean, pts[0].Max)
	}

	// 2. Seed controlled points across raw, hourly, and daily tiers for Query("1h"/"24h"/"7d"/"30d")
	rawRecent := now.Add(-20 * time.Minute).Truncate(15 * time.Second).Unix()
	raw10h := now.Add(-10 * time.Hour).Truncate(15 * time.Second).Unix()
	raw30h := now.Add(-30 * time.Hour).Truncate(15 * time.Second).Unix()
	hour3d := now.Add(-3 * 24 * time.Hour).Truncate(time.Hour).Unix()
	hour10d := now.Add(-10 * 24 * time.Hour).Truncate(time.Hour).Unix()
	day15d := now.Add(-15 * 24 * time.Hour).Truncate(24 * time.Hour).Unix()
	day45d := now.Add(-45 * 24 * time.Hour).Truncate(24 * time.Hour).Unix()

	for _, row := range []struct {
		ts     int64
		tier   string
		series string
		val    float64
	}{
		{rawRecent, "raw", "cpu_pct", 25.0},
		{raw10h, "raw", "cpu_pct", 50.0},
		{raw30h, "raw", "cpu_pct", 75.0},
		{hour3d, "hourly", "cpu_pct", 33.0},
		{hour10d, "hourly", "cpu_pct", 88.0},
		{day15d, "daily", "cpu_pct", 44.0},
		{day45d, "daily", "cpu_pct", 99.0},
	} {
		if err := st.InsertMetric(ctx, row.ts, row.tier, row.series, row.val, row.val); err != nil {
			t.Fatalf("insert metric (%s): %v", row.tier, err)
		}
	}

	// Query("1h") -> raw within 1h (only rawRecent)
	h1, err := col.Query(ctx, "1h")
	if err != nil {
		t.Fatalf("Query(1h): %v", err)
	}
	if h1.Range != "1h" || len(h1.Series["cpu_pct"]) != 1 || h1.Series["cpu_pct"][0].TS != rawRecent {
		t.Fatalf("Query(1h) unexpected: %+v", h1)
	}

	// Query("24h") -> raw within 24h (raw10h + rawRecent, ordered ASC)
	h24, err := col.Query(ctx, "24h")
	if err != nil {
		t.Fatalf("Query(24h): %v", err)
	}
	if h24.Range != "24h" || len(h24.Series["cpu_pct"]) != 2 || h24.Series["cpu_pct"][0].TS != raw10h || h24.Series["cpu_pct"][1].TS != rawRecent {
		t.Fatalf("Query(24h) unexpected: %+v", h24)
	}

	// Query("7d") -> hourly within 7d (only hour3d, excludes hour10d)
	d7, err := col.Query(ctx, "7d")
	if err != nil {
		t.Fatalf("Query(7d): %v", err)
	}
	if d7.Range != "7d" || len(d7.Series["cpu_pct"]) != 1 || d7.Series["cpu_pct"][0].TS != hour3d {
		t.Fatalf("Query(7d) unexpected: %+v", d7)
	}

	// Query("30d") -> daily within 30d (only day15d, excludes day45d)
	d30, err := col.Query(ctx, "30d")
	if err != nil {
		t.Fatalf("Query(30d): %v", err)
	}
	if d30.Range != "30d" || len(d30.Series["cpu_pct"]) != 1 || d30.Series["cpu_pct"][0].TS != day15d {
		t.Fatalf("Query(30d) unexpected: %+v", d30)
	}

	// Unknown range defaults cleanly to "1h"
	def, err := col.Query(ctx, "invalid-range")
	if err != nil {
		t.Fatalf("Query(default): %v", err)
	}
	if def.Range != "1h" || len(def.Series["cpu_pct"]) != 1 {
		t.Fatalf("Query(default) unexpected: %+v", def)
	}
}

func TestPruneOldMetrics(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Insert expired and retained samples across raw (24h), hourly (30d), and daily (730d)
	entries := []struct {
		tier string
		ts   int64
		val  float64
	}{
		{"raw", now.Add(-25 * time.Hour).Unix(), 1},
		{"raw", now.Add(-2 * time.Hour).Unix(), 2},
		{"hourly", now.Add(-31 * 24 * time.Hour).Unix(), 3},
		{"hourly", now.Add(-5 * 24 * time.Hour).Unix(), 4},
		{"daily", now.Add(-735 * 24 * time.Hour).Unix(), 5},
		{"daily", now.Add(-100 * 24 * time.Hour).Unix(), 6},
	}
	for _, e := range entries {
		if err := st.InsertMetric(ctx, e.ts, e.tier, "mem_pct", e.val, e.val); err != nil {
			t.Fatalf("insert %s: %v", e.tier, err)
		}
	}

	if err := st.PruneOldMetrics(ctx, now); err != nil {
		t.Fatalf("PruneOldMetrics: %v", err)
	}

	for _, check := range []struct {
		tier    string
		wantVal float64
	}{
		{"raw", 2},
		{"hourly", 4},
		{"daily", 6},
	} {
		got, err := st.QueryMetrics(ctx, check.tier, 0)
		if err != nil {
			t.Fatalf("QueryMetrics(%s): %v", check.tier, err)
		}
		pts := got["mem_pct"]
		if len(pts) != 1 || pts[0].Mean != check.wantVal {
			t.Fatalf("tier %s after prune: got %+v, want single point with mean=%v", check.tier, pts, check.wantVal)
		}
	}
}

func TestCollectorRollupsAndPrometheusExposition(t *testing.T) {
	st := openTestStore(t)
	host := driver.NewMock()
	ctx := context.Background()

	// Seed 1 share and 1 active alert so Prometheus gauges reflect live SQLite counts
	_, _, err := st.SaveShare(ctx, host, domain.Share{
		Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}, true)
	if err != nil {
		t.Fatalf("seed share: %v", err)
	}
	if _, err := st.UpsertActiveAlert(ctx, domain.ActiveAlert{
		Key: "test:alert", Source: "storage", Level: "warning", Message: "test warning",
	}); err != nil {
		t.Fatalf("seed alert: %v", err)
	}

	col := metrics.NewCollector(st, host, true)
	col.Start(ctx)
	// Idempotent second Start
	col.Start(ctx)
	defer col.Stop()

	// Verify mock Start populated raw, hourly, and daily tables across all 4 core series
	for _, tier := range []string{"raw", "hourly", "daily"} {
		series, err := st.QueryMetrics(ctx, tier, 0)
		if err != nil {
			t.Fatalf("QueryMetrics(%s): %v", tier, err)
		}
		for _, name := range []string{"cpu_pct", "mem_pct", "disk_mbps", "net_mbps"} {
			if len(series[name]) == 0 {
				t.Fatalf("expected non-empty %s series in %s tier", name, tier)
			}
		}
	}

	// Verify Prometheus text exposition output
	prom := col.RenderPrometheus(ctx)
	expectedLines := []string{
		"# HELP diskyard_up Diskyard server availability.",
		"# TYPE diskyard_up gauge",
		"diskyard_up 1",
		"diskyard_cpu_pct ",
		"diskyard_mem_pct ",
		"diskyard_disk_mbps ",
		"diskyard_net_mbps ",
		"diskyard_shares_total 1",
		"diskyard_alerts_active 1",
		"diskyard_disks_total 5",
		"diskyard_pools_total 3",
		`diskyard_pool_healthy{kind="zfs",pool="tank"} 1`,
		`diskyard_pool_used_bytes{kind="zfs",pool="tank"} `,
		`diskyard_pool_size_bytes{kind="zfs",pool="tank"} `,
		`diskyard_disk_temperature_celsius{disk="sda"} 34`,
	}
	for _, want := range expectedLines {
		if !strings.Contains(prom, want) {
			t.Fatalf("Prometheus output missing %q:\n%s", want, prom)
		}
	}

	// Concurrent RenderPrometheus and Query calls under -race
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = col.RenderPrometheus(ctx)
			_, _ = col.Query(ctx, "1h")
			_, _ = col.Query(ctx, "7d")
			_, _ = col.Query(ctx, "30d")
		}()
	}
	wg.Wait()
}
