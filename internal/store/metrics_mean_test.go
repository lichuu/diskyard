package store_test

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"diskyard/internal/store"
)

func TestInsertMetricKeepsTrueRunningMean(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "d.db"), filepath.Join(dir, "k"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	for _, v := range []float64{10, 20, 60} {
		if err := st.InsertMetric(ctx, 3600, "hourly", "cpu_pct", v, v); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.QueryMetrics(ctx, "hourly", 0)
	if err != nil {
		t.Fatal(err)
	}
	pts := got["cpu_pct"]
	if len(pts) != 1 || math.Abs(pts[0].Mean-30) > 1e-9 || pts[0].Max != 60 {
		t.Fatalf("want mean 30 max 60 (pairwise averaging gave 37.5), got %+v", pts)
	}
	// Reopening an already-migrated database must be a no-op.
	st.Close()
	st2, err := store.Open(filepath.Join(dir, "d.db"), filepath.Join(dir, "k"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	st2.Close()
}
