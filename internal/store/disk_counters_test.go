package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestTrackDiskCounterReportsOnlyGrowth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "d.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const week = 7 * 24 * time.Hour
	start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for i, c := range []struct {
		after    time.Duration
		value    int64
		grew     bool
		previous int64
	}{
		{0, 214, false, 214},                   // an old count is the baseline
		{time.Minute, 214, false, 214},         // unchanged
		{time.Hour, 220, true, 214},            // grew
		{2 * time.Hour, 221, true, 214},        // grew again: from the first count
		{3 * time.Hour, 221, true, 214},        // still recent
		{10 * 24 * time.Hour, 221, false, 214}, // a week later it is old
		{11 * 24 * time.Hour, 222, true, 221},  // a new increase
		{12 * 24 * time.Hour, 0, false, 0},     // reset by the drive
	} {
		got, err := st.TrackDiskCounter(ctx, "S1", "uncorrectable-errors", c.value, start.Add(c.after), week)
		if err != nil || got.Value != c.value || got.Grew != c.grew || got.Previous != c.previous {
			t.Fatalf("step %d: %+v, %v", i, got, err)
		}
	}
}
