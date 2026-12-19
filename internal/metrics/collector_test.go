package metrics_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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

func TestCollectorDoesNotCommitPartialRollups(t *testing.T) {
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
	if _, err := db.Exec(`CREATE TRIGGER reject_daily BEFORE INSERT ON metrics
		WHEN NEW.tier = 'daily' BEGIN SELECT RAISE(ABORT, 'write failed'); END`); err != nil {
		t.Fatal(err)
	}
	col := metrics.NewCollector(st, nil, true)
	col.SampleOnceForTest(ctx, time.Now().UTC())
	for _, tier := range []string{"raw", "hourly", "daily"} {
		got, err := st.QueryMetrics(ctx, tier, 0)
		if err != nil || len(got) != 0 {
			t.Fatalf("partial %s sample after failed rollup: %v, %v", tier, got, err)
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
		"diskyard_disks_total 9",
		"diskyard_pools_total 3",
		`diskyard_pool_healthy{kind="zfs",pool="tank",name="tank"} 1`,
		`diskyard_pool_used_bytes{kind="zfs",pool="tank",name="tank"} `,
		`diskyard_pool_size_bytes{kind="zfs",pool="tank",name="tank"} `,
		`diskyard_disk_temperature_celsius{disk="sda",device="sda",serial="VDG101"} 34`,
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
			_, _ = col.Query(ctx, "90d")
			_, _ = col.Query(ctx, "1y")
			_, _ = col.Query(ctx, "2y")
		}()
	}
	wg.Wait()
}

func TestParseProcDiskstats(t *testing.T) {
	raw := strings.Join([]string{
		"   8       0 sda 100 0 2000 50 200 0 4000 80 0 0 0",
		"   8       1 sda1 90 0 1800 40 190 0 3800 70 0 0 0",     // partition -> ignored
		"   8      16 sdaa 10 0 300 5 20 0 700 10 0 0 0",         // multi-letter sd -> included
		"   8      17 sdaa1 10 0 300 5 20 0 700 10 0 0 0",        // partition -> ignored
		" 259       0 nvme0n1 50 0 1000 10 60 0 2000 20 0 0 0",   // whole nvme -> included
		" 259       1 nvme0n1p1 50 0 1000 10 60 0 2000 20 0 0 0", // nvme partition -> ignored
		" 253       0 vda 10 0 500 1 10 0 500 1 0 0 0",           // virtio whole disk -> included
		" 253       1 vda1 10 0 500 1 10 0 500 1 0 0 0",          // virtio partition -> ignored
		"   3       0 hda 1 0 100 1 1 0 200 1 0 0 0",             // ide whole disk -> included
		"   3       1 hda1 1 0 100 1 1 0 200 1 0 0 0",            // ide partition -> ignored
		"   9       0 md0 5 0 400 1 5 0 600 1 0 0 0",             // mdadm (stacked on sd*) -> ignored
		"   9       1 md0p1 5 0 400 1 5 0 600 1 0 0 0",           // mdadm partition -> ignored
		" 254       0 dm-0 5 0 250 1 5 0 750 1 0 0 0",            // device-mapper (stacked) -> ignored
		" 202       0 xvda 1 0 50 1 1 0 50 1 0 0 0",              // xen whole disk -> included
		" 179       0 mmcblk0 1 0 25 1 1 0 25 1 0 0 0",           // eMMC/SD whole disk -> included
		" 179       1 mmcblk0p1 1 0 25 1 1 0 25 1 0 0 0",         // eMMC partition -> ignored
		" 252       0 zram0 1 0 777 1 1 0 777 1 0 0 0",           // zram -> ignored
		"   7       0 loop0 5 0 9999 1 5 0 9999 1 0 0 0",         // loop -> ignored
		"  11       0 sr0 1 0 500 1 0 0 0 0 0 0 0",               // optical -> ignored
		"malformed short line",
	}, "\n")

	// sda(6000) + sdaa(1000) + nvme0n1(3000) + vda(1000) + hda(300) + xvda(100) + mmcblk0(50) = 11450
	got := metrics.ParseProcDiskstats(raw)
	const want uint64 = 11450
	if got != want {
		t.Fatalf("ParseProcDiskstats() = %d, want %d", got, want)
	}
}

func TestParseProcNetDev(t *testing.T) {
	raw := strings.Join([]string{
		"Inter-|   Receive                                                |  Transmit",
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed",
		"    lo: 9999999   1000    0    0    0     0          0         0  9999999   1000    0    0    0     0       0          0",
		"  eth0: 1000000    500    0    0    0     0          0         0  2500000    600    0    0    0     0       0          0",
		"enp3s0:5000000 100 0 0 0 0 0 0 1500000 200 0 0 0 0 0 0", // no space after colon
		"badline: notenoughfields 123",
	}, "\n")

	// eth0 (1000000 + 2500000) + enp3s0 (5000000 + 1500000) = 10000000 (lo skipped)
	got := metrics.ParseProcNetDev(raw)
	const want uint64 = 10000000
	if got != want {
		t.Fatalf("ParseProcNetDev() = %d, want %d", got, want)
	}
}

func TestRealThroughputBaselineAndDelta(t *testing.T) {
	st := openTestStore(t)
	host := driver.NewMock()
	col := metrics.NewCollector(st, host, false)
	col.SetPhysicalIfaceForTest(func(string) bool { return true })
	ctx := context.Background()

	var (
		diskRaw string
		netRaw  string
	)
	col.SetProcReadersForTest(
		func() (string, error) { return diskRaw, nil },
		func() (string, error) { return netRaw, nil },
	)

	t0 := time.Now().UTC().Add(-2 * time.Minute).Truncate(15 * time.Second)
	// Sample 1: baseline initialization -> records 0
	diskRaw = "   8       0 sda 10 0 1000 1 10 0 1000 1 0 0 0\n"
	netRaw = "  eth0: 1000000 1 0 0 0 0 0 0 2000000 1 0 0 0 0 0 0\n"
	col.SampleOnceForTest(ctx, t0)

	// Sample 2 (+10s): +20000 read sectors + 19062.5? Use exact integer sectors:
	// +20000 sectors (10000 read + 10000 write) * 512 / 10s / 1e6 = 1.024 MB/s
	// +15000000 bytes (10MB rx + 5MB tx) / 10s / 1e6 = 1.5 MB/s
	t1 := t0.Add(15 * time.Second)
	// Use dt = 15s so both samples land in distinct 15s raw buckets!
	// disk: delta = 30000 sectors -> 30000 * 512 / 15 / 1e6 = 1.024 MB/s
	// net:  delta = 30000000 bytes -> 30000000 / 15 / 1e6 = 2.0 MB/s
	diskRaw = "   8       0 sda 20 0 16000 2 20 0 16000 2 0 0 0\n"
	netRaw = "  eth0: 21000000 2 0 0 0 0 0 0 12000000 2 0 0 0 0 0 0\n"
	col.SampleOnceForTest(ctx, t1)

	series, err := st.QueryMetrics(ctx, "raw", t0.Unix()-1)
	if err != nil {
		t.Fatalf("QueryMetrics: %v", err)
	}
	diskPts := series["disk_mbps"]
	netPts := series["net_mbps"]
	if len(diskPts) != 2 || len(netPts) != 2 {
		t.Fatalf("expected 2 disk/net points, got disk=%d net=%d", len(diskPts), len(netPts))
	}
	if diskPts[0].Mean != 0 || netPts[0].Mean != 0 {
		t.Fatalf("expected baseline sample to record 0, got disk=%v net=%v", diskPts[0].Mean, netPts[0].Mean)
	}
	if math.Abs(diskPts[1].Mean-1.024) > 1e-6 {
		t.Fatalf("disk_mbps = %v, want 1.024", diskPts[1].Mean)
	}
	if math.Abs(netPts[1].Mean-2.0) > 1e-6 {
		t.Fatalf("net_mbps = %v, want 2.0", netPts[1].Mean)
	}

	// Sample 3 (+15s): counter reset (smaller than previous) -> safely records 0 (no underflow)
	t2 := t1.Add(15 * time.Second)
	diskRaw = "   8       0 sda 1 0 100 1 1 0 100 1 0 0 0\n"
	netRaw = "  eth0: 500 1 0 0 0 0 0 0 500 1 0 0 0 0 0 0\n"
	col.SampleOnceForTest(ctx, t2)

	series, err = st.QueryMetrics(ctx, "raw", t0.Unix()-1)
	if err != nil {
		t.Fatalf("QueryMetrics after reset: %v", err)
	}
	if len(series["disk_mbps"]) != 3 || series["disk_mbps"][2].Mean != 0 {
		t.Fatalf("expected 0 on disk counter reset, got %+v", series["disk_mbps"])
	}
	if len(series["net_mbps"]) != 3 || series["net_mbps"][2].Mean != 0 {
		t.Fatalf("expected 0 on net counter reset, got %+v", series["net_mbps"])
	}
}

type stubStorageHost struct {
	*driver.MockHost
	mu     sync.Mutex
	report domain.StorageReport
	err    error
	calls  int
}

func (s *stubStorageHost) InspectStorage(_ context.Context) (domain.StorageReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return domain.StorageReport{}, s.err
	}
	return s.report, nil
}

func TestPoolSampleReflectsClockRollbackAndLastPoolRemoval(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := &stubStorageHost{MockHost: driver.NewMock()}
	host.report.Pools = []domain.Pool{{Kind: "zfs", Name: "tank", SizeBytes: 100, UsedBytes: 50}}
	col := metrics.NewCollector(st, host, true)
	now := time.Now().UTC().Truncate(15 * time.Second)
	col.SampleOnceForTest(ctx, now)

	// An NTP correction after boot must not suppress the next sample.
	now = now.Add(-time.Hour)
	host.report.Pools[0].UsedBytes = 60
	col.SampleOnceForTest(ctx, now)
	if !strings.Contains(col.RenderPrometheus(ctx), "diskyard_storage_used_pct 60.00") {
		t.Error("clock rollback left the old pool utilization in place")
	}

	host.report.Pools = nil
	col.SampleOnceForTest(ctx, now.Add(2*time.Hour))
	if strings.Contains(col.RenderPrometheus(ctx), "diskyard_storage_used_pct") {
		t.Error("still reporting utilization after the last pool disappeared")
	}
	history, err := st.QueryMetrics(ctx, "raw", now.Unix()-1)
	if err != nil || len(history["storage_used_pct"]) != 2 {
		t.Fatalf("expected both historical samples, got %v, %v", history["storage_used_pct"], err)
	}
}

func TestHistoricalPoolUtilizationAndLongQueryRanges(t *testing.T) {
	st := openTestStore(t)
	host := &stubStorageHost{
		MockHost: driver.NewMock(),
		report: domain.StorageReport{
			Pools: []domain.Pool{
				{Kind: "zfs", Name: "tank", State: "online", SizeBytes: 1000, UsedBytes: 400},
				{Kind: "btrfs", Name: "media-pool", State: "online", SizeBytes: 3000, UsedBytes: 1200},
			},
		},
	}
	col := metrics.NewCollector(st, host, true)
	ctx := context.Background()

	t0 := time.Now().UTC().Add(-10 * time.Minute).Truncate(15 * time.Second)
	// First sample records storage_used_pct and per-pool utilization
	col.SampleOnceForTest(ctx, t0)
	// Second sample 15s later skips InspectStorage (throttled to 5 minutes)
	col.SampleOnceForTest(ctx, t0.Add(15*time.Second))
	if host.calls != 1 {
		t.Fatalf("expected 1 InspectStorage call within 5m window, got %d", host.calls)
	}

	// Verify recorded utilization: tank=40%, media-pool=40%, aggregate=(400+1200)/(1000+3000)=40%
	rawSeries, err := st.QueryMetrics(ctx, "raw", t0.Unix()-1)
	if err != nil {
		t.Fatalf("QueryMetrics: %v", err)
	}
	for _, key := range []string{"storage_used_pct", "pool_used_pct:zfs:tank", "pool_used_pct:btrfs:media-pool"} {
		pts := rawSeries[key]
		if len(pts) != 1 || math.Abs(pts[0].Mean-40.0) > 1e-6 {
			t.Fatalf("series %s = %+v, want 1 point at 40.0", key, pts)
		}
	}
	// The bytes as well, so a pool that grows does not look like it emptied.
	for key, want := range map[string]float64{"pool_used_bytes:zfs:tank": 400, "pool_used_bytes:btrfs:media-pool": 1200} {
		pts := rawSeries[key]
		if len(pts) != 1 || pts[0].Mean != want {
			t.Fatalf("series %s = %+v, want 1 point at %v", key, pts, want)
		}
	}

	// RenderPrometheus must not emit invalid metric names with dashes for pool_used_pct:*
	prom := col.RenderPrometheus(ctx)
	for _, leaked := range []string{"diskyard_pool_used_pct:btrfs:media-pool", "diskyard_pool_used_bytes:"} {
		if strings.Contains(prom, leaked) {
			t.Fatalf("Prometheus output leaked invalid unlabelled metric name %q:\n%s", leaked, prom)
		}
	}
	if !strings.Contains(prom, `diskyard_pool_used_pct{kind="btrfs",pool="media-pool"} 40.00`) {
		t.Fatalf("Prometheus output missing labelled pool_used_pct:\n%s", prom)
	}
	if !strings.Contains(prom, "diskyard_storage_used_pct 40.00") {
		t.Fatalf("Prometheus output missing storage_used_pct:\n%s", prom)
	}

	// Inspection error after 5 minutes must not fail sampleOnce
	host.mu.Lock()
	callsBefore := host.calls
	host.err = errors.New("zfs binary unavailable")
	host.mu.Unlock()
	col.SampleOnceForTest(ctx, t0.Add(6*time.Minute))
	host.mu.Lock()
	callsAfter := host.calls
	host.mu.Unlock()
	if callsAfter != callsBefore+1 {
		t.Fatalf("expected InspectStorage call after 5m, got before=%d after=%d", callsBefore, callsAfter)
	}

	// Test 90d, 1y, 2y query ranges against daily tier
	now := time.Now().UTC()
	d20 := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour).Unix()
	d60 := now.Add(-60 * 24 * time.Hour).Truncate(24 * time.Hour).Unix()
	d200 := now.Add(-200 * 24 * time.Hour).Truncate(24 * time.Hour).Unix()
	d500 := now.Add(-500 * 24 * time.Hour).Truncate(24 * time.Hour).Unix()
	d800 := now.Add(-800 * 24 * time.Hour).Truncate(24 * time.Hour).Unix()
	for _, ts := range []int64{d20, d60, d200, d500, d800} {
		if err := st.InsertMetric(ctx, ts, "daily", "storage_used_pct", 55.0, 55.0); err != nil {
			t.Fatalf("insert daily: %v", err)
		}
	}

	for _, tc := range []struct {
		rng      string
		wantMin  int
		wantTS   int64
		forbidTS int64
	}{
		{"90d", 2, d60, d200},
		{"1y", 3, d200, d500},
		{"2y", 4, d500, d800},
	} {
		h, err := col.Query(ctx, tc.rng)
		if err != nil {
			t.Fatalf("Query(%s): %v", tc.rng, err)
		}
		if h.Range != tc.rng {
			t.Fatalf("Query(%s).Range = %q", tc.rng, h.Range)
		}
		pts := h.Series["storage_used_pct"]
		if len(pts) < tc.wantMin {
			t.Fatalf("Query(%s) got %d points, want >= %d", tc.rng, len(pts), tc.wantMin)
		}
		var sawWant, sawForbid bool
		for _, pt := range pts {
			if pt.TS == tc.wantTS {
				sawWant = true
			}
			if pt.TS == tc.forbidTS {
				sawForbid = true
			}
		}
		if !sawWant || sawForbid {
			t.Fatalf("Query(%s) sawWant=%v sawForbid=%v pts=%+v", tc.rng, sawWant, sawForbid, pts)
		}
	}
}

// A RAID1 write lands on md0 and on both members; counting md0 (or a dm
// device on top of it) would triple the reported throughput.
func TestDiskThroughputIgnoresStackedDevices(t *testing.T) {
	st := openTestStore(t)
	col := metrics.NewCollector(st, driver.NewMock(), false)
	ctx := context.Background()
	var diskRaw string
	col.SetProcReadersForTest(
		func() (string, error) { return diskRaw, nil },
		func() (string, error) { return "", nil },
	)
	stack := func(sectors int) string {
		return fmt.Sprintf("   8 0 sda 1 0 0 1 1 0 %d 1 0 0 0\n   8 16 sdb 1 0 0 1 1 0 %d 1 0 0 0\n   9 0 md0 1 0 0 1 1 0 %d 1 0 0 0\n 253 0 dm-0 1 0 0 1 1 0 %d 1 0 0 0\n",
			sectors, sectors, sectors, sectors)
	}
	t0 := time.Now().UTC().Add(-time.Minute).Truncate(15 * time.Second)
	diskRaw = stack(0)
	col.SampleOnceForTest(ctx, t0)
	// 10 s of RAID1 writes: 9765 sectors (~5 MB) per member disk.
	diskRaw = stack(9765)
	col.SampleOnceForTest(ctx, t0.Add(15*time.Second))
	pts, err := st.QueryMetrics(ctx, "raw", t0.Unix()-1)
	if err != nil {
		t.Fatal(err)
	}
	got := pts["disk_mbps"][len(pts["disk_mbps"])-1].Mean
	want := 2 * 9765 * 512.0 / 15 / 1e6
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("disk_mbps = %v, want %v (members only, md/dm excluded)", got, want)
	}
}

// A disk or NIC that appears between samples must not contribute its whole
// lifetime counter, and one device resetting must not zero the others.
func TestThroughputPerDeviceHotplugAndReset(t *testing.T) {
	st := openTestStore(t)
	col := metrics.NewCollector(st, driver.NewMock(), false)
	col.SetPhysicalIfaceForTest(func(name string) bool { return strings.HasPrefix(name, "eth") })
	ctx := context.Background()
	var diskRaw, netRaw string
	col.SetProcReadersForTest(
		func() (string, error) { return diskRaw, nil },
		func() (string, error) { return netRaw, nil },
	)
	t0 := time.Now().UTC().Add(-2 * time.Minute).Truncate(15 * time.Second)
	diskRaw = "   8 0 sda 1 0 1000 1 1 0 0 1 0 0 0\n"
	netRaw = "  eth0: 1000 1 0 0 0 0 0 0 0 1 0 0 0 0 0 0\n"
	col.SampleOnceForTest(ctx, t0)

	// sdb is hot-plugged with a huge lifetime counter; eth1 appears too.
	diskRaw = "   8 0 sda 1 0 31000 1 1 0 0 1 0 0 0\n   8 16 sdb 1 0 900000000 1 1 0 0 1 0 0 0\n"
	netRaw = "  eth0: 30001000 1 0 0 0 0 0 0 0 1 0 0 0 0 0 0\n  eth1: 99999999999 1 0 0 0 0 0 0 0 1 0 0 0 0 0 0\n"
	col.SampleOnceForTest(ctx, t0.Add(15*time.Second))

	// sdb resets (re-plugged) while sda keeps going; eth1 resets, eth0 keeps going.
	diskRaw = "   8 0 sda 1 0 61000 1 1 0 0 1 0 0 0\n   8 16 sdb 1 0 10 1 1 0 0 1 0 0 0\n"
	netRaw = "  eth0: 60001000 1 0 0 0 0 0 0 0 1 0 0 0 0 0 0\n  eth1: 5 1 0 0 0 0 0 0 0 1 0 0 0 0 0 0\n"
	col.SampleOnceForTest(ctx, t0.Add(30*time.Second))

	pts, err := st.QueryMetrics(ctx, "raw", t0.Unix()-1)
	if err != nil {
		t.Fatal(err)
	}
	wantDisk := 30000 * 512.0 / 15 / 1e6
	wantNet := 30000000.0 / 15 / 1e6
	for i := 1; i <= 2; i++ {
		if d := pts["disk_mbps"][i].Mean; math.Abs(d-wantDisk) > 1e-9 {
			t.Fatalf("sample %d disk_mbps = %v, want %v", i, d, wantDisk)
		}
		if n := pts["net_mbps"][i].Mean; math.Abs(n-wantNet) > 1e-9 {
			t.Fatalf("sample %d net_mbps = %v, want %v", i, n, wantNet)
		}
	}
}

func TestNetThroughputCountsPhysicalNICsOnly(t *testing.T) {
	raw := strings.Join([]string{
		"  eth0: 1000 1 0 0 0 0 0 0 2000 1 0 0 0 0 0 0",
		"   br0: 1000 1 0 0 0 0 0 0 2000 1 0 0 0 0 0 0",
		"vethab: 500 1 0 0 0 0 0 0 500 1 0 0 0 0 0 0",
		"docker0: 500 1 0 0 0 0 0 0 500 1 0 0 0 0 0 0",
		"bond0: 1000 1 0 0 0 0 0 0 2000 1 0 0 0 0 0 0",
	}, "\n")
	all := metrics.ParseNetDevIfaces(raw)
	phys := metrics.SelectNetIfaces(all, func(n string) bool { return n == "eth0" })
	if len(phys) != 1 || phys["eth0"] != 3000 {
		t.Fatalf("physical selection = %v, want only eth0", phys)
	}
	// No physical NIC identifiable (container): fall back to non-virtual names.
	fb := metrics.SelectNetIfaces(all, func(string) bool { return false })
	if _, ok := fb["vethab"]; ok {
		t.Fatalf("fallback kept veth: %v", fb)
	}
	if _, ok := fb["docker0"]; ok {
		t.Fatalf("fallback kept docker0: %v", fb)
	}
	if _, ok := fb["eth0"]; !ok {
		t.Fatalf("fallback dropped eth0: %v", fb)
	}
}

func TestCPUPctNoUnderflowAndIgnoresGuest(t *testing.T) {
	total, idle, ok := metrics.ParseProcStatCPU("cpu  100 0 100 700 100 0 0 0 999 999\ncpu0 1 2 3 4 5\n")
	if !ok || total != 1000 || idle != 800 {
		t.Fatalf("ParseProcStatCPU = (%d, %d, %v), want (1000, 800, true): guest must not be added to total", total, idle, ok)
	}

	col := metrics.NewCollector(openTestStore(t), driver.NewMock(), false)
	var stat string
	col.SetCPUStatReaderForTest(func() (string, error) { return stat, nil })
	stat = "cpu 100 0 100 700 100 0 0 0\n"
	if v := col.ReadCPUPctForTest(); v != 0 {
		t.Fatalf("baseline = %v, want 0", v)
	}
	// iowait went backwards by more than total advanced: must not underflow.
	stat = "cpu 150 0 100 702 50 0 0 0\n"
	if v := col.ReadCPUPctForTest(); v < 0 || v > 100 {
		t.Fatalf("cpu pct out of range after iowait went backwards: %v", v)
	}
	// Normal progress: 50 busy, 50 idle -> 50%.
	stat = "cpu 200 0 100 752 50 0 0 0\n"
	if v := col.ReadCPUPctForTest(); math.Abs(v-50) > 1e-9 {
		t.Fatalf("cpu pct = %v, want 50", v)
	}
}

func TestRenderPrometheusWithoutHost(t *testing.T) {
	col := metrics.NewCollector(openTestStore(t), nil, false)
	if out := col.RenderPrometheus(context.Background()); !strings.Contains(out, "diskyard_up 1") {
		t.Fatalf("unexpected exposition: %q", out)
	}
}

// --- Prometheus exposition: V1 families and format ---

// promSeries is one parsed sample: its family name, labels and value.
type promSeries struct {
	name   string
	labels map[string]string
	value  float64
}

// parseExposition checks text against the Prometheus text format 0.0.4 and
// returns the samples. Every family must have exactly one HELP and one TYPE
// line before its first sample, its samples must be contiguous, no series may
// repeat, and label values must be escaped.
func parseExposition(t *testing.T, text string) []promSeries {
	t.Helper()
	if !strings.HasSuffix(text, "\n") {
		t.Fatalf("exposition does not end in a newline")
	}
	nameRe := regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelNameRe := regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	help := map[string]int{}
	typ := map[string]int{}
	done := map[string]bool{} // families whose samples have ended
	seen := map[string]bool{}
	current := ""
	var out []promSeries
	for i, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		fail := func(msg string) { t.Fatalf("line %d %q: %s\n%s", i+1, line, msg, text) }
		if strings.HasPrefix(line, "#") {
			f := strings.SplitN(line, " ", 4)
			if len(f) < 3 || (f[1] != "HELP" && f[1] != "TYPE") {
				fail("unknown comment")
			}
			name := f[2]
			if !nameRe.MatchString(name) {
				fail("bad metric name")
			}
			if done[name] || (current == name) {
				fail("HELP or TYPE after the family's samples")
			}
			if f[1] == "HELP" {
				help[name]++
			} else {
				typ[name]++
				if len(f) != 4 || (f[3] != "gauge" && f[3] != "counter") {
					fail("bad type")
				}
			}
			if help[name] > 1 || typ[name] > 1 {
				fail("family declared twice")
			}
			continue
		}
		// name{l="v",...} value
		j := strings.IndexAny(line, "{ ")
		if j <= 0 {
			fail("no name")
		}
		name := line[:j]
		if !nameRe.MatchString(name) {
			fail("bad metric name")
		}
		if help[name] != 1 || typ[name] != 1 {
			fail("sample without one HELP and one TYPE before it")
		}
		if name != current {
			if done[name] {
				fail("family's samples are not contiguous")
			}
			if current != "" {
				done[current] = true
			}
			current = name
		}
		rest := line[j:]
		labels := map[string]string{}
		var keys []string
		if rest[0] == '{' {
			k := 1
			for rest[k] != '}' {
				eq := strings.IndexByte(rest[k:], '=')
				if eq < 0 {
					fail("label without =")
				}
				ln := rest[k : k+eq]
				if !labelNameRe.MatchString(ln) {
					fail("bad label name " + ln)
				}
				k += eq + 1
				if rest[k] != '"' {
					fail("label value not quoted")
				}
				k++
				var v strings.Builder
				for {
					if k >= len(rest) {
						fail("unterminated label value")
					}
					c := rest[k]
					if c == '"' {
						k++
						break
					}
					if c == '\\' {
						switch rest[k+1] {
						case '\\':
							v.WriteByte('\\')
						case '"':
							v.WriteByte('"')
						case 'n':
							v.WriteByte('\n')
						default:
							fail("bad escape in label value")
						}
						k += 2
						continue
					}
					v.WriteByte(c)
					k++
				}
				if _, dup := labels[ln]; dup {
					fail("label repeated")
				}
				labels[ln] = v.String()
				keys = append(keys, ln+"="+v.String())
				if rest[k] == ',' {
					k++
				}
			}
			rest = rest[k+1:]
		}
		if !strings.HasPrefix(rest, " ") {
			fail("no space before the value")
		}
		val, err := strconv.ParseFloat(strings.TrimPrefix(rest, " "), 64)
		if err != nil {
			fail("bad value")
		}
		sort.Strings(keys)
		id := name + "{" + strings.Join(keys, ",") + "}"
		if seen[id] {
			fail("series repeated")
		}
		seen[id] = true
		out = append(out, promSeries{name: name, labels: labels, value: val})
	}
	for name := range typ {
		if help[name] != 1 {
			t.Fatalf("family %s has a TYPE but no HELP", name)
		}
	}
	return out
}

// find returns the value of the series of name whose labels include want.
func find(series []promSeries, name string, want map[string]string) (float64, bool) {
	for _, s := range series {
		if s.name != name {
			continue
		}
		match := true
		for k, v := range want {
			if s.labels[k] != v {
				match = false
				break
			}
		}
		if match {
			return s.value, true
		}
	}
	return 0, false
}

func mustFind(t *testing.T, series []promSeries, name string, want map[string]string) float64 {
	t.Helper()
	v, ok := find(series, name, want)
	if !ok {
		t.Fatalf("no %s%v in the exposition", name, want)
	}
	return v
}

func addJob(t *testing.T, st *store.Store, id, name, kind, schedule string, enabled bool, spec string) {
	t.Helper()
	if err := st.UpsertJob(context.Background(), domain.Job{ID: id, Name: name, Kind: kind, Schedule: schedule, Enabled: enabled, Spec: []byte(spec)}); err != nil {
		t.Fatalf("add job %s: %v", name, err)
	}
}

// addRun records a run started at started; status "running" leaves it open.
func addRun(t *testing.T, st *store.Store, jobID, runID, kind, status string, started time.Time, durationMs int64) {
	t.Helper()
	ctx := context.Background()
	if err := st.InsertJobRun(ctx, domain.JobRun{ID: runID, JobID: jobID, Kind: kind, Trigger: "manual", Status: "running", StartedAt: started.UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Fatalf("add run: %v", err)
	}
	if status != "running" {
		if err := st.FinishJobRun(ctx, runID, status, status, "", durationMs); err != nil {
			t.Fatalf("finish run: %v", err)
		}
	}
}

// TestPrometheusExpositionIsValid renders with odd pool and disk names and
// checks the whole output against the text format: one HELP and TYPE per
// family before its samples, contiguous families, no repeated series and
// escaped label values.
func TestPrometheusExpositionIsValid(t *testing.T) {
	st := openTestStore(t)
	temp := 40
	host := &stubStorageHost{
		MockHost: driver.NewMock(),
		report: domain.StorageReport{
			Pools: []domain.Pool{
				{Kind: "zfs", Name: `ta"nk\x`, State: "online", SizeBytes: 1000, UsedBytes: 400},
				{Kind: "btrfs", Name: "été", State: "degraded", SizeBytes: 3000, UsedBytes: 1200},
			},
			Disks: []domain.Disk{
				{Name: "sda", Serial: "S\"1\n", TempC: &temp, Health: "ok"},
				{Name: "sdb", TempC: &temp, Health: "failing"},
			},
		},
	}
	col := metrics.NewCollector(st, host, true)
	ctx := context.Background()
	col.SampleOnceForTest(ctx, time.Now().UTC())
	// Two scrub jobs of one pool and two snapshot jobs of one share must
	// still give one series each.
	addJob(t, st, "s1", "scrub a", "maint.scrub", "0 3 * * 0", true, `{"kind":"zfs","pool":"tank"}`)
	addJob(t, st, "s2", "scrub b", "maint.scrub", "0 4 * * 0", true, `{"kind":"zfs","pool":"tank"}`)
	addJob(t, st, "p1", "snap a", "snap.create", "@hourly", true, `{"shareName":"media"}`)
	addJob(t, st, "p2", "snap b", "snap.create", "@daily", true, `{"shareName":"media"}`)
	now := time.Now()
	addRun(t, st, "s1", "r1", "maint.scrub", "ok", now.Add(-2*time.Hour), 1000)
	addRun(t, st, "s2", "r2", "maint.scrub", "ok", now.Add(-time.Hour), 1000)
	addRun(t, st, "p1", "r3", "snap.create", "ok", now.Add(-2*time.Hour), 1000)
	addRun(t, st, "p2", "r4", "snap.create", "failed", now.Add(-time.Hour), 1000)

	out := col.RenderPrometheus(ctx)
	series := parseExposition(t, out)
	if v := mustFind(t, series, "diskyard_pool_healthy", map[string]string{"pool": `ta"nk\x`}); v != 1 {
		t.Fatalf("pool with a quote in its name: healthy = %v", v)
	}
	if v := mustFind(t, series, "diskyard_pool_healthy", map[string]string{"pool": "été"}); v != 0 {
		t.Fatalf("degraded pool: healthy = %v", v)
	}
	mustFind(t, series, "diskyard_disk_temperature_celsius", map[string]string{"disk": "sda", "serial": "S\"1\n"})

	// Two renders give the same text: no map order leaks into the output.
	for range 5 {
		if again := col.RenderPrometheus(ctx); again != out {
			t.Fatalf("output is not stable:\n%s\n---\n%s", out, again)
		}
	}
}

// TestPrometheusV1Families checks that the V1 families V2 can compute are
// there under V1's names and label names.
func TestPrometheusV1Families(t *testing.T) {
	st := openTestStore(t)
	host := driver.NewMock()
	ctx := context.Background()
	if _, _, err := st.SaveShare(ctx, host, domain.Share{
		Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}, true); err != nil {
		t.Fatalf("seed share: %v", err)
	}
	for _, a := range []domain.ActiveAlert{
		{Key: "a1", Source: "storage", Level: "warning", Message: "w"},
		{Key: "a2", Source: "storage", Level: "warning", Message: "w2"},
		{Key: "a3", Source: "services", Level: "critical", Message: "c"},
	} {
		if _, err := st.UpsertActiveAlert(ctx, a); err != nil {
			t.Fatalf("seed alert: %v", err)
		}
	}
	addJob(t, st, "b1", "nightly", "backup.restic", "0 2 * * *", true, `{"repo":"/srv/repo","paths":["/srv/media"]}`)
	addJob(t, st, "v1", "verify nightly", "backup.verify", "", true, `{}`)
	addJob(t, st, "paused", "paused", "backup.restic", "0 2 * * *", false, `{"repo":"/srv/repo","paths":["/srv/media"]}`)
	addJob(t, st, "sc", "scrub tank", "maint.scrub", "0 3 * * 0", true, `{"kind":"zfs","pool":"tank"}`)
	addJob(t, st, "md", "check md0", "maint.scrub", "", true, `{"kind":"mdadm","pool":"md0"}`)
	addJob(t, st, "sr", "parity sync", "maint.snapraid.sync", "", true, `{}`)
	addJob(t, st, "sn", "media snapshots", "snap.create", "@hourly", true, `{"shareName":"media"}`)
	now := time.Now()
	addRun(t, st, "b1", "b1-1", "backup.restic", "failed", now.Add(-3*time.Hour), 500)
	addRun(t, st, "b1", "b1-2", "backup.restic", "ok", now.Add(-2*time.Hour), 2500)
	// An open run: the job is running, and its last finished run stays b1-2.
	addRun(t, st, "b1", "b1-3", "backup.restic", "running", now.Add(-time.Minute), 0)
	addRun(t, st, "v1", "v1-1", "backup.verify", "canceled", now.Add(-time.Hour), 1000)
	addRun(t, st, "sc", "sc-1", "maint.scrub", "ok", now.Add(-time.Hour), 60000)
	addRun(t, st, "md", "md-1", "maint.scrub", "failed", now.Add(-time.Hour), 1000)
	addRun(t, st, "sr", "sr-1", "maint.snapraid.sync", "ok", now.Add(-time.Hour), 1000)
	addRun(t, st, "sn", "sn-1", "snap.create", "ok", now.Add(-time.Hour), 1000)

	col := metrics.NewCollector(st, host, true)
	series := parseExposition(t, col.RenderPrometheus(ctx))
	get := func(name string, labels ...string) float64 {
		t.Helper()
		want := map[string]string{}
		for i := 0; i+1 < len(labels); i += 2 {
			want[labels[i]] = labels[i+1]
		}
		return mustFind(t, series, name, want)
	}
	absent := func(name string, labels ...string) {
		t.Helper()
		want := map[string]string{}
		for i := 0; i+1 < len(labels); i += 2 {
			want[labels[i]] = labels[i+1]
		}
		if _, ok := find(series, name, want); ok {
			t.Fatalf("%s%v should be absent", name, want)
		}
	}
	eq := func(what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}

	// Health, from the active alerts, as GET /api/health.
	eq("health_status", get("diskyard_health_status"), 2)
	eq("problems storage", get("diskyard_problems", "source", "storage"), 2)
	eq("problems services", get("diskyard_problems", "source", "services"), 1)
	eq("problems jobs", get("diskyard_problems", "source", "jobs"), 0)

	// Jobs.
	eq("nightly success", get("diskyard_job_last_run_success", "name", "nightly", "kind", "backup.restic"), 1)
	eq("nightly duration", get("diskyard_job_last_run_duration_seconds", "name", "nightly", "kind", "backup.restic"), 2.5)
	if ts := get("diskyard_job_last_run_timestamp_seconds", "name", "nightly", "kind", "backup.restic"); ts < float64(now.Add(-time.Minute).Unix()) {
		t.Fatalf("nightly last run ended at %v, want the finished run's end, not before %v", ts, now.Add(-time.Minute).Unix())
	}
	eq("nightly running", get("diskyard_job_running", "name", "nightly", "kind", "backup.restic"), 1)
	if next := get("diskyard_job_next_run_timestamp_seconds", "name", "nightly", "kind", "backup.restic"); next <= float64(now.Unix()) || next > float64(now.Add(25*time.Hour).Unix()) {
		t.Fatalf("nightly next run = %v, want within a day of %v", next, now.Unix())
	}
	absent("diskyard_job_next_run_timestamp_seconds", "name", "paused")
	absent("diskyard_job_next_run_timestamp_seconds", "name", "verify nightly")
	absent("diskyard_job_last_run_success", "name", "paused")
	eq("paused running", get("diskyard_job_running", "name", "paused", "kind", "backup.restic"), 0)
	eq("verify canceled", get("diskyard_job_last_run_success", "name", "verify nightly", "kind", "backup.verify"), 0)

	// Pool maintenance, from maint.* jobs, with V1's operation words.
	get("diskyard_maintenance_last_run_timestamp_seconds", "pool", "tank", "kind", "zfs", "operation", "scrub")
	eq("scrub duration", get("diskyard_maintenance_last_run_duration_seconds", "pool", "tank", "kind", "zfs", "operation", "scrub"), 60)
	eq("scrub running", get("diskyard_maintenance_running", "pool", "tank", "kind", "zfs", "operation", "scrub"), 0)
	get("diskyard_maintenance_next_run_timestamp_seconds", "pool", "tank", "kind", "zfs", "operation", "scrub")
	get("diskyard_maintenance_last_run_timestamp_seconds", "pool", "md0", "kind", "mdadm", "operation", "check")
	get("diskyard_maintenance_last_run_timestamp_seconds", "pool", "snapraid", "kind", "snapraid", "operation", "sync")

	// Snapshot jobs, by share.
	eq("snapshot success", get("diskyard_snapshot_last_run_success", "share", "media"), 1)
	get("diskyard_snapshot_last_run_timestamp_seconds", "share", "media")
	eq("snapshot running", get("diskyard_snapshot_running", "share", "media"), 0)

	// Storage, with V1's label names next to V2's.
	eq("pool healthy", get("diskyard_pool_healthy", "name", "tank", "kind", "zfs", "pool", "tank"), 1)
	get("diskyard_pool_size_bytes", "name", "tank", "kind", "zfs")
	get("diskyard_pool_used_bytes", "name", "tank", "kind", "zfs")
	get("diskyard_pool_last_scrub_timestamp_seconds", "name", "tank", "kind", "zfs")
	absent("diskyard_pool_last_scrub_timestamp_seconds", "name", "snapraid") // its scrub text has no time
	eq("disk healthy", get("diskyard_disk_healthy", "device", "sda"), 1)
	eq("disk with early warnings still passes SMART", get("diskyard_disk_healthy", "device", "sdb"), 1)
	eq("power-on hours", get("diskyard_disk_power_on_hours", "device", "sda"), 12450)
	eq("temperature", get("diskyard_disk_temperature_celsius", "device", "sda", "disk", "sda"), 34)

	// Shares and clients.
	eq("smb shares", get("diskyard_shares", "protocol", "smb"), 1)
	eq("nfs shares", get("diskyard_shares", "protocol", "nfs"), 0)
	eq("smb clients", get("diskyard_clients", "protocol", "smb"), 1)
	eq("nfs clients", get("diskyard_clients", "protocol", "nfs"), 1)

	// V2's own families are still there.
	eq("shares_total", get("diskyard_shares_total"), 1)
	eq("alerts_active", get("diskyard_alerts_active"), 3)
}

func TestPrometheusBuildInfo(t *testing.T) {
	col := metrics.NewCollector(openTestStore(t), nil, false)
	series := parseExposition(t, col.RenderPrometheus(context.Background()))
	mustFind(t, series, "diskyard_build_info", map[string]string{"version": "unknown"})
	col.Attach("2.1.0", nil)
	series = parseExposition(t, col.RenderPrometheus(context.Background()))
	if v := mustFind(t, series, "diskyard_build_info", map[string]string{"version": "2.1.0"}); v != 1 {
		t.Fatalf("build_info = %v, want 1", v)
	}
	var nilCol *metrics.Collector
	nilCol.Attach("2.1.0", nil) // a server without metrics
}

type waitingInventory struct {
	driver.Host
	started chan struct{}
}

func (h waitingInventory) InspectStorage(ctx context.Context) (domain.StorageReport, error) {
	close(h.started)
	<-ctx.Done()
	return domain.StorageReport{}, ctx.Err()
}

func TestCollectorDoesNotBlockServingOrStoppingOnInventory(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := waitingInventory{Host: driver.NewMock(), started: make(chan struct{})}
	col := metrics.NewCollector(openTestStore(t), h, false)
	started := make(chan struct{})
	go func() { col.Start(ctx); close(started) }()
	select {
	case <-h.started:
	case <-time.After(3 * time.Second):
		t.Fatal("no inventory started")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Error("startup blocked on inventory")
	}
	stopped := make(chan struct{})
	go func() { col.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		cancel()
		<-stopped
		t.Error("stop did not cancel the pending inventory")
	}
}
