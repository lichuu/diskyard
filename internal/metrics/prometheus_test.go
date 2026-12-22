package metrics_test

import (
	"context"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
)

func TestPrometheusDuplicatePoolNames(t *testing.T) {
	host := &stubStorageHost{MockHost: driver.NewMock(), report: domain.StorageReport{Pools: []domain.Pool{
		{Kind: "btrfs", Name: "data", State: "online", SizeBytes: 100, UsedBytes: 10},
		{Kind: "btrfs", Name: "data", State: "degraded", SizeBytes: 200, UsedBytes: 90, LastScrub: "2026-11-01T00:00:00Z"},
		{Kind: "zfs", Name: "data", State: "online", SizeBytes: 300, UsedBytes: 120},
	}}}
	col := metrics.NewCollector(openTestStore(t), host, true)
	series := parseExposition(t, col.RenderPrometheus(t.Context()))
	if got := mustFind(t, series, "diskyard_pools_total", nil); got != 3 {
		t.Errorf("total pools = %v, want 3", got)
	}
	if got := mustFind(t, series, "diskyard_pool_size_bytes", map[string]string{"kind": "zfs", "pool": "data"}); got != 300 {
		t.Errorf("unambiguous pool size = %v, want 300", got)
	}
	for _, family := range []string{"healthy", "used_bytes", "size_bytes", "used_pct", "last_scrub_timestamp_seconds"} {
		if _, ok := find(series, "diskyard_pool_"+family, map[string]string{"kind": "btrfs", "pool": "data"}); ok {
			t.Errorf("%s attributed to an ambiguous pool", family)
		}
	}
}

func TestPrometheusScrubCompletion(t *testing.T) {
	host := &stubStorageHost{MockHost: driver.NewMock(), report: domain.StorageReport{Pools: []domain.Pool{
		{Kind: "zfs", Name: "canceled", LastScrub: "scrub canceled on Sun Dec  6 00:24:01 2026"},
		{Kind: "zfs", Name: "resilver", LastScrub: "resilvered 1G in 00:01:00 on Sun Dec  6 00:24:01 2026"},
		{Kind: "zfs", Name: "done", LastScrub: "scrub repaired 12K in 00:00:01 with 3 errors on Sun Dec  6 00:24:01 2026"},
	}}}
	col := metrics.NewCollector(openTestStore(t), host, true)
	series := parseExposition(t, col.RenderPrometheus(t.Context()))
	const family = "diskyard_pool_last_scrub_timestamp_seconds"
	for _, name := range []string{"canceled", "resilver"} {
		if _, ok := find(series, family, map[string]string{"pool": name}); ok {
			t.Errorf("%s reported as a completed scrub", name)
		}
	}
	mustFind(t, series, family, map[string]string{"pool": "done"})
}

type clientMetricsHost struct{ *driver.MockHost }

func (*clientMetricsHost) ListClients(context.Context) ([]domain.ConnectedClient, error) {
	return []domain.ConnectedClient{
		{Protocol: "nfs", Address: "192.0.2.1"},
		{Protocol: "nfs", Address: "192.0.2.1"},
		{Protocol: "smb", Address: "192.0.2.2", Username: "alice", Share: "a"},
		{Protocol: "smb", Address: "192.0.2.2", Username: "alice", Share: "b"},
	}, nil
}

func TestPrometheusCountsNFSClientRecordsAndDistinctSMBUsers(t *testing.T) {
	col := metrics.NewCollector(openTestStore(t), &clientMetricsHost{driver.NewMock()}, true)
	series := parseExposition(t, col.RenderPrometheus(t.Context()))
	for p, want := range map[string]float64{"nfs": 2, "smb": 1} {
		if got := mustFind(t, series, "diskyard_clients", map[string]string{"protocol": p}); got != want {
			t.Errorf("%s clients = %v, want %v", p, got, want)
		}
	}
}

func TestPrometheusSnapshotJobsUseConfiguredShareCase(t *testing.T) {
	st := openTestStore(t)
	host := driver.NewMock()
	if _, _, err := st.SaveShare(t.Context(), host, domain.Share{
		Name: "Media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
	}, true); err != nil {
		t.Fatal(err)
	}
	addJob(t, st, "a", "first", "snap.create", "", true, `{"shareName":"media"}`)
	addJob(t, st, "b", "second", "snap.create", "", true, `{"shareName":"MEDIA"}`)
	addRun(t, st, "a", "a1", "snap.create", "ok", time.Now().Add(-time.Hour), 200)
	addRun(t, st, "b", "b1", "snap.create", "running", time.Now(), 0)
	col := metrics.NewCollector(st, host, true)
	series := parseExposition(t, col.RenderPrometheus(t.Context()))
	for _, family := range []string{"diskyard_snapshot_running", "diskyard_snapshot_last_run_success"} {
		if got := mustFind(t, series, family, map[string]string{"share": "Media"}); got != 1 {
			t.Errorf("%s = %v, want 1", family, got)
		}
		for _, wrong := range []string{"media", "MEDIA"} {
			if _, ok := find(series, family, map[string]string{"share": wrong}); ok {
				t.Errorf("%s split across share name spellings", family)
			}
		}
	}
}

func TestPrometheusRunningBackupIgnoresRestoresAndIncludesOtherProcesses(t *testing.T) {
	st := openTestStore(t)
	host := driver.NewMock()
	addJob(t, st, "bk", "daily", "backup.restic", "", true, "{}")
	now := time.Now().UTC()
	addRun(t, st, "bk", "failed", "backup.restic", "failed", now.Add(-2*time.Hour), 4500)
	addRun(t, st, "bk", "restore", domain.RunKindBackupRestore, "ok", now.Add(-time.Hour), 500)
	addRun(t, st, "bk", "cli", "backup.restic", "running", now, 0)
	col := metrics.NewCollector(st, host, true)
	col.Attach("test", jobs.NewEngine(st, host, nil))
	series := parseExposition(t, col.RenderPrometheus(t.Context()))
	for metric, want := range map[string]float64{"running": 1, "last_run_success": 0, "last_run_duration_seconds": 4.5} {
		got := mustFind(t, series, "diskyard_job_"+metric, map[string]string{"name": "daily"})
		if got != want {
			t.Errorf("%s = %v, want %v", metric, got, want)
		}
	}
}
