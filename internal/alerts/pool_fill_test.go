package alerts_test

import (
	"context"
	"strings"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
)

// A pool projected to be full within the limit raises a warning. Once raised
// it holds until the estimate is half as far again as the limit, or gone, so
// an estimate that wavers around the limit does not raise and clear it. A
// pool already low on space gets that alert only.
func TestPoolFillingAlert(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := newMutableHost()
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	const key = "pool:zfs:tank:filling"
	set := func(days float64, usedPct int64) {
		pool := domain.Pool{Kind: "zfs", Name: "tank", State: "online", SizeBytes: 100 << 30, UsedBytes: usedPct << 30, FreeBytes: (100 - usedPct) << 30, LastScrub: "none requested"}
		if days >= 0 {
			secs := int64(days * 86400)
			pool.FullInSeconds = &secs
		}
		host.SetReport(domain.StorageReport{Pools: []domain.Pool{pool}})
	}
	pool := func(step string) map[string]string {
		t.Helper()
		active, err := eng.Evaluate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, a := range active {
			if strings.HasPrefix(a.Key, "pool:zfs:tank:") && !strings.HasSuffix(a.Key, ":scrub-never") {
				got[a.Key] = a.Message
			}
		}
		return got
	}
	expect := func(step string, want ...string) map[string]string {
		t.Helper()
		got := pool(step)
		if len(got) != len(want) {
			t.Fatalf("%s: %v, want %v", step, got, want)
		}
		for _, k := range want {
			if _, ok := got[k]; !ok {
				t.Fatalf("%s: %v, want %v", step, got, want)
			}
		}
		return got
	}

	set(-1, 50)
	expect("no estimate")
	set(18, 50)
	expect("further off than the 14-day default")
	set(10, 50)
	if msg := expect("within the limit", key)[key]; msg != "Pool tank (zfs) will be full in about 10 days at its current rate (50.0 GiB free)." {
		t.Fatalf("message %q", msg)
	}
	set(18, 50)
	expect("raised: held up to half as far again", key)
	set(22, 50)
	expect("cleared past that")
	set(18, 50)
	expect("not raised again until within the limit")
	set(10, 50)
	expect("raised again", key)
	set(-1, 50)
	expect("growth stopped")

	// Low on space already: that alert only.
	set(3, 92)
	expect("low on space", "pool:zfs:tank:space")

	l := domain.DefaultAlertLimits()
	l.PoolFullDays = 0
	if err := st.SaveAlertSettings(ctx, domain.AlertSettings{RemindHours: 24, Limits: &l}); err != nil {
		t.Fatal(err)
	}
	set(3, 50)
	expect("off")
}
