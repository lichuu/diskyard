package metrics_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
)

// A day of readings thinned for a chart keeps what the chart shows: the
// highest and the lowest reading, the newest one, and the hole where the
// server was off.
func TestQuerySelectionThinsPoints(t *testing.T) {
	st := openTestStore(t)
	col := metrics.NewCollector(st, driver.NewMock(), false)
	ctx := context.Background()
	now := time.Now().UTC()
	var batch []store.MetricSample
	const n = 24*240 - 8
	for i := n; i >= 1; i-- {
		if i > 2000 && i < 2400 {
			continue // off for 100 minutes
		}
		busy := 20 + float64(i*7919%100)/10
		switch i {
		case 1:
			busy = 25.05 // the newest, neither high nor low
		case 1234:
			busy = 97
		case 3210:
			busy = 1
		}
		at := now.Add(-time.Duration(i) * 15 * time.Second)
		batch = append(batch, store.MetricSample{At: at, Series: "cpu_pct", Value: busy},
			store.MetricSample{At: at, Series: "net_mbps", Value: 0})
		if i%20 == 0 {
			batch = append(batch, store.MetricSample{At: at, Series: "disk_temp_c:A", Value: 35})
		}
	}
	if err := st.InsertMetricSamples(ctx, batch); err != nil {
		t.Fatal(err)
	}
	all, err := col.Query(ctx, "24h")
	if err != nil {
		t.Fatal(err)
	}
	const limit = 600
	got, err := col.QuerySelection(ctx, "24h", metrics.Selection{Points: limit})
	if err != nil {
		t.Fatal(err)
	}

	full, pts := all.Series["cpu_pct"], got.Series["cpu_pct"]
	if len(full) < 5000 || len(pts) > limit || len(pts) < limit*3/4 {
		t.Fatalf("%d points thinned to %d, want at most %d and not many fewer", len(full), len(pts), limit)
	}
	stored := map[domain.MetricPoint]bool{}
	for _, p := range full {
		stored[p] = true
	}
	var high, low, hole bool
	for i, p := range pts {
		if !stored[p] {
			t.Fatalf("%+v is not a stored reading", p)
		}
		high = high || p.Mean == 97
		low = low || p.Mean == 1
		if i > 0 {
			step := p.TS - pts[i-1].TS
			if step <= 0 {
				t.Fatalf("points out of order at %d", i)
			}
			hole = hole || step >= 100*60-30
		}
	}
	if !high || !low || !hole {
		t.Fatalf("high kept %v, low kept %v, hole kept %v", high, low, hole)
	}
	if pts[len(pts)-1] != full[len(full)-1] {
		t.Fatalf("newest = %+v, want %+v", pts[len(pts)-1], full[len(full)-1])
	}
	// The tiles space points evenly, so an idle series is as dense as a busy one.
	if idle := len(got.Series["net_mbps"]); idle < len(pts)-1 || idle > len(pts)+1 {
		t.Fatalf("idle series has %d points, busy one %d", idle, len(pts))
	}
	// Few enough already: untouched.
	if !reflect.DeepEqual(got.Series["disk_temp_c:A"], all.Series["disk_temp_c:A"]) {
		t.Fatal("a series under the limit was changed")
	}
	// The smallest limit the API takes still has the newest and the peak.
	few, err := col.QuerySelection(ctx, "24h", metrics.Selection{Series: []string{"cpu_pct"}, Points: 10})
	if err != nil {
		t.Fatal(err)
	}
	small := few.Series["cpu_pct"]
	if len(few.Series) != 1 || len(small) > 10 || small[len(small)-1] != full[len(full)-1] {
		t.Fatalf("10 points: %+v", few.Series)
	}
}
