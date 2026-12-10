package snap

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestPrevNext(t *testing.T) {
	c := system.SnapshotConfig{Share: "media", At: "03:30", Weekday: "wed", DayOfMonth: 15,
		Keep: system.SnapshotKeep{Frequent: 4, Hourly: 1, Daily: 1, Weekly: 1, Monthly: 1}}
	now := at("2026-07-16T10:52:10Z") // a Thursday
	for _, tc := range []struct{ period, prev, next string }{
		{model.SnapFrequent, "2026-07-16T10:45:00Z", "2026-07-16T11:00:00Z"},
		{model.SnapHourly, "2026-07-16T10:00:00Z", "2026-07-16T11:00:00Z"},
		{model.SnapDaily, "2026-07-16T03:30:00Z", "2026-07-17T03:30:00Z"},
		{model.SnapWeekly, "2026-07-15T03:30:00Z", "2026-07-22T03:30:00Z"},
		{model.SnapMonthly, "2026-07-15T03:30:00Z", "2026-08-15T03:30:00Z"},
	} {
		if got := Prev(c, tc.period, now); !got.Equal(at(tc.prev)) {
			t.Errorf("%s prev %v", tc.period, got)
		}
		if got := Next(c, tc.period, now); !got.Equal(at(tc.next)) {
			t.Errorf("%s next %v", tc.period, got)
		}
	}
	if got := NextRun(c, now); !got.Equal(at("2026-07-16T11:00:00Z")) {
		t.Errorf("next run %v", got)
	}
	if got := LastTick(c, now); !got.Equal(at("2026-07-16T10:45:00Z")) {
		t.Errorf("last tick %v", got)
	}
	// On the tick itself, the tick is the previous time.
	if got := Prev(c, model.SnapFrequent, at("2026-07-16T11:00:00Z")); !got.Equal(at("2026-07-16T11:00:00Z")) {
		t.Errorf("on the tick %v", got)
	}
}

func TestDescribe(t *testing.T) {
	c := system.SnapshotConfig{Share: "media", Keep: system.SnapshotKeep{Hourly: 24, Daily: 7, Monthly: 6}}
	want := "hourly (keep 24), daily at 00:00 (keep 7), monthly on day 1 at 00:00 (keep 6)"
	if got := Describe(c); got != want {
		t.Errorf("%q", got)
	}
	if Smallest(c) != model.SnapHourly {
		t.Error("smallest")
	}
}

func names(period string, times ...string) []string {
	var out []string
	for _, s := range times {
		out = append(out, model.SnapshotName(period, at(s)))
	}
	return out
}

func TestScheduled(t *testing.T) {
	list := append(names(model.SnapDaily, "2026-07-02T00:00:00Z", "2026-07-01T00:00:00Z"),
		model.SnapshotName(model.SnapManual, at("2026-07-01T12:00:00Z")),
		"autosnap_2026-07-01_00:00:00_daily", "before-upgrade")
	got := Scheduled(list)
	if len(got) != 2 || got[0].Time.After(got[1].Time) || got[0].Period != model.SnapDaily {
		t.Errorf("%+v", got)
	}
}

func TestDue(t *testing.T) {
	c := system.SnapshotConfig{Share: "media", Keep: system.SnapshotKeep{Hourly: 24, Daily: 7, Monthly: 6}}
	since := at("2026-06-01T00:00:00Z")
	now := at("2026-07-16T10:05:00Z")
	if p := Due(c, nil, since, now); p != model.SnapMonthly {
		t.Errorf("nothing taken: %q", p)
	}
	have := Scheduled(append(names(model.SnapMonthly, "2026-07-01T00:00:00Z"), names(model.SnapDaily, "2026-07-16T00:00:00Z")...))
	if p := Due(c, have, since, now); p != model.SnapHourly {
		t.Errorf("hourly due: %q", p)
	}
	have = append(have, Scheduled(names(model.SnapHourly, "2026-07-16T10:00:03Z"))...)
	if p := Due(c, have, since, now); p != "" {
		t.Errorf("nothing due: %q", p)
	}
	// A larger snapshot counts for the smaller periods.
	have = Scheduled(append(names(model.SnapMonthly, "2026-07-01T00:00:00Z"), names(model.SnapDaily, "2026-07-16T10:00:00Z")...))
	if p := Due(c, have, since, now); p != "" {
		t.Errorf("daily counts for hourly: %q", p)
	}
	// A schedule first seen now waits for its first time.
	if p := Due(c, nil, now, now); p != "" {
		t.Errorf("new schedule: %q", p)
	}
	if p := Due(c, nil, at("2026-07-16T09:30:00Z"), now); p != model.SnapHourly {
		t.Errorf("new schedule after its first hour: %q", p)
	}
}

func TestPlan(t *testing.T) {
	c := system.SnapshotConfig{Share: "media", Keep: system.SnapshotKeep{Hourly: 3, Daily: 2}}
	now := at("2026-07-16T10:05:00Z")
	have := Scheduled(append(append(
		names(model.SnapHourly, "2026-07-16T07:00:00Z", "2026-07-16T08:00:00Z", "2026-07-16T09:00:00Z", "2026-07-16T10:00:00Z"),
		names(model.SnapDaily, "2026-07-14T00:00:00Z", "2026-07-15T00:00:00Z", "2026-07-16T00:00:00Z")...),
		// A monthly snapshot left from when the schedule had monthly:
		// it counts as daily now, and goes when it is not among the newest.
		names(model.SnapMonthly, "2026-07-01T00:00:00Z")...))
	r := Plan(c, have, now)
	if r.Refused != "" {
		t.Fatal(r.Refused)
	}
	want := names(model.SnapMonthly, "2026-07-01T00:00:00Z")
	want = append(want, names(model.SnapDaily, "2026-07-14T00:00:00Z")...)
	want = append(want, names(model.SnapHourly, "2026-07-16T07:00:00Z")...)
	if !reflect.DeepEqual(r.Remove, want) {
		t.Errorf("remove %v", r.Remove)
	}
	if len(r.Keep) != 5 || r.Keep[names(model.SnapDaily, "2026-07-16T00:00:00Z")[0]] != model.SnapDaily ||
		r.Keep[names(model.SnapHourly, "2026-07-16T09:00:00Z")[0]] != model.SnapHourly {
		t.Errorf("keep %v", r.Keep)
	}
	// A larger period's snapshot counts for a smaller one: with a daily
	// snapshot newer than the hourly ones, hourly keeps it and two hourly.
	r = Plan(c, append(have, Scheduled(names(model.SnapDaily, "2026-07-17T00:00:00Z"))...), at("2026-07-17T00:05:00Z"))
	if len(r.Keep) != 4 || r.Keep[names(model.SnapDaily, "2026-07-17T00:00:00Z")[0]] != model.SnapDaily ||
		r.Keep[names(model.SnapHourly, "2026-07-16T10:00:00Z")[0]] != model.SnapHourly {
		t.Errorf("larger counts: %v", r.Keep)
	}

	future := append(have, Scheduled(names(model.SnapHourly, "2026-07-17T10:00:00Z"))...)
	r = Plan(c, future, now)
	if r.Refused == "" || len(r.Remove) != 0 || !strings.Contains(r.Refused, "after the server's clock") {
		t.Errorf("future: %+v", r)
	}
	// A few minutes ahead is clock jitter, not a clock gone back.
	r = Plan(c, append(have, Scheduled(names(model.SnapHourly, "2026-07-16T10:08:00Z"))...), now)
	if r.Refused != "" {
		t.Errorf("jitter: %s", r.Refused)
	}
}

// Across both clock changes, each next time is after the last, and an
// hour apart in real time.
func TestPrevNextAcrossClockChanges(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no time zone data:", err)
	}
	c := system.SnapshotConfig{Share: "media", Keep: system.SnapshotKeep{Frequent: 4, Hourly: 24}}
	for _, start := range []time.Time{time.Date(2026, 11, 1, 0, 30, 0, 0, loc), time.Date(2026, 3, 8, 0, 30, 0, 0, loc)} {
		for _, p := range []string{model.SnapFrequent, model.SnapHourly} {
			step := time.Hour
			if p == model.SnapFrequent {
				step = 15 * time.Minute
			}
			prev := Prev(c, p, start)
			for i := 0; i < 20; i++ {
				next := Next(c, p, prev)
				if next.Sub(prev) != step {
					t.Fatalf("%s from %v: next %v", p, prev, next)
				}
				if got := Prev(c, p, next.Add(time.Minute)); !got.Equal(next) {
					t.Fatalf("%s: prev of %v is %v", p, next.Add(time.Minute), got)
				}
				prev = next
			}
		}
	}
}
