package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// The estimate comes from the readings the metrics collector keeps, as the
// Overview's chart draws them.
func TestEstimatePoolFillFromKeptUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "d.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const gib = 1 << 30
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	// 10 GiB a day for twenty days, as daily means of the bytes used; the
	// older half also as percent, as servers before bytes kept it.
	start := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour)
	used := func(at time.Time) float64 { return 400*gib + at.Sub(start).Hours()/24*10*gib }
	for d := start; d.Before(now); d = d.Add(24 * time.Hour) {
		mid := d.Add(12 * time.Hour)
		if err := st.InsertMetric(ctx, d.Unix(), "daily", "pool_used_bytes:zfs:tank", used(mid), used(mid)); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertMetric(ctx, d.Unix(), "daily", "pool_used_pct:zfs:tank", used(mid)/(1000*gib)*100, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.InsertMetric(ctx, now.Unix(), "daily", "cpu_pct", 5, 5); err != nil {
		t.Fatal(err)
	}
	pools := []domain.Pool{
		{Kind: "zfs", Name: "tank", SizeBytes: 1000 * gib, UsedBytes: int64(used(now))},
		{Kind: "zfs", Name: "new", SizeBytes: 1000 * gib, UsedBytes: 10 * gib},
		{Kind: "lvm", Name: "tank", SizeBytes: 1000 * gib, UsedBytes: int64(used(now))},
	}
	rep := domain.StorageReport{Pools: pools}
	if err := st.EstimatePoolFill(ctx, &rep, now); err != nil {
		t.Fatal(err)
	}
	// 1000 - 600 GiB free at 10 GiB a day.
	free := 1000*gib - used(now)
	want := free / (10 * gib) * 86400
	if got := rep.Pools[0].FullInSeconds; got == nil || float64(*got) < want*0.98 || float64(*got) > want*1.02 {
		t.Fatalf("tank: %v, want about %v", got, want)
	}
	if rep.Pools[1].FullInSeconds != nil || rep.Pools[2].FullInSeconds != nil {
		t.Fatalf("no history or an LVM group: %v %v", rep.Pools[1].FullInSeconds, rep.Pools[2].FullInSeconds)
	}
	if pools[0].FullInSeconds != nil {
		t.Fatal("set on the caller's pools")
	}
}

// A server with no disks or pools says so with empty lists, which API
// clients iterate over, not with null.
func TestJudgingKeepsEmptyLists(t *testing.T) {
	t.Parallel()
	st, err := Open(filepath.Join(t.TempDir(), "d.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rep := domain.StorageReport{Disks: []domain.Disk{}, Pools: []domain.Pool{}}
	if err := st.JudgeAcknowledgedErrors(context.Background(), &rep); err != nil {
		t.Fatal(err)
	}
	if err := st.EstimatePoolFill(context.Background(), &rep, time.Now()); err != nil {
		t.Fatal(err)
	}
	if rep.Disks == nil || rep.Pools == nil {
		t.Fatalf("empty lists became null: %#v", rep)
	}
}
