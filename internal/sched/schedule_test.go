package sched

import (
	"testing"
	"time"

	"diskyard/internal/system"
)

func TestPrevNext(t *testing.T) {
	utc := time.UTC
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, utc) }
	daily := system.JobSchedule{At: "02:30"}
	weekdays := system.JobSchedule{At: "23:00", Days: []string{"mon", "fri"}}
	monthly := system.JobSchedule{At: "12:00", DayOfMonth: 1}
	for _, tc := range []struct {
		name       string
		s          system.JobSchedule
		now        time.Time
		prev, next time.Time
	}{
		{"daily before", daily, at(2026, 3, 4, 1, 0), at(2026, 3, 3, 2, 30), at(2026, 3, 4, 2, 30)},
		{"daily exactly", daily, at(2026, 3, 4, 2, 30), at(2026, 3, 4, 2, 30), at(2026, 3, 5, 2, 30)},
		// 2026-03-04 is a Wednesday.
		{"weekdays", weekdays, at(2026, 3, 4, 12, 0), at(2026, 3, 2, 23, 0), at(2026, 3, 6, 23, 0)},
		{"monthly", monthly, at(2026, 3, 4, 0, 0), at(2026, 3, 1, 12, 0), at(2026, 4, 1, 12, 0)},
		{"monthly year end", monthly, at(2026, 12, 15, 0, 0), at(2026, 12, 1, 12, 0), at(2027, 1, 1, 12, 0)},
	} {
		if p := Prev(tc.s, tc.now); !p.Equal(tc.prev) {
			t.Errorf("%s: prev %v, want %v", tc.name, p, tc.prev)
		}
		if n := Next(tc.s, tc.now); !n.Equal(tc.next) {
			t.Errorf("%s: next %v, want %v", tc.name, n, tc.next)
		}
	}
}

func TestDue(t *testing.T) {
	s := system.JobSchedule{At: "02:00"}
	day := func(h, m int) time.Time { return time.Date(2026, 5, 10, h, m, 0, 0, time.UTC) }
	since := day(0, 0).Add(-30 * 24 * time.Hour)
	for _, tc := range []struct {
		name             string
		lastStart, since time.Time
		now              time.Time
		due              bool
		trigger          string
	}{
		{"on time", day(0, 0).Add(-24 * time.Hour), since, day(2, 0), true, TriggerSchedule},
		{"a little late", day(0, 0).Add(-24 * time.Hour), since, day(2, 9), true, TriggerSchedule},
		{"catch-up", day(0, 0).Add(-24 * time.Hour), since, day(9, 0), true, TriggerCatchUp},
		{"missed several: once", day(0, 0).Add(-5 * 24 * time.Hour), since, day(9, 0), true, TriggerCatchUp},
		{"already ran", day(2, 0).Add(3 * time.Second), since, day(3, 0), false, ""},
		{"before the time", day(0, 0).Add(-22 * time.Hour), since, day(1, 59), false, ""},
		{"new job waits", time.Time{}, day(1, 0), day(1, 30), false, ""},
		{"new job then runs", time.Time{}, day(1, 0), day(2, 0), true, TriggerSchedule},
		{"new job added after the time", time.Time{}, day(3, 0), day(4, 0), false, ""},
	} {
		due, trig := Due(s, tc.lastStart, tc.since, tc.now)
		if due != tc.due || trig != tc.trigger {
			t.Errorf("%s: %v %q, want %v %q", tc.name, due, trig, tc.due, tc.trigger)
		}
	}
}

// TestDST: in Europe/Berlin the clocks go forward at 02:00 on 2026-03-29
// and back at 03:00 on 2026-10-25.
func TestDST(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no time zone database:", err)
	}
	s := system.JobSchedule{At: "02:30"}

	// Spring: 02:30 does not exist that day; the run is at 03:30 CEST.
	before := time.Date(2026, 3, 29, 1, 0, 0, 0, loc)
	n := Next(s, before)
	if want := time.Date(2026, 3, 29, 3, 30, 0, 0, loc); !n.Equal(want) {
		t.Errorf("spring next %v, want %v", n, want)
	}
	if due, _ := Due(s, time.Date(2026, 3, 28, 2, 30, 0, 0, loc), before.Add(-48*time.Hour), n); !due {
		t.Error("spring: not due at 03:30")
	}
	// The next day is normal again.
	if n2 := Next(s, n); !n2.Equal(time.Date(2026, 3, 30, 2, 30, 0, 0, loc)) {
		t.Errorf("after spring %v", n2)
	}

	// Autumn: 02:30 happens twice; the job runs once.
	first := Next(s, time.Date(2026, 10, 25, 1, 0, 0, 0, loc))
	if first.Hour() != 2 || first.Minute() != 30 {
		t.Fatalf("autumn %v", first)
	}
	since := first.Add(-72 * time.Hour)
	if due, _ := Due(s, first.Add(-24*time.Hour), since, first); !due {
		t.Error("autumn: not due at the first 02:30")
	}
	ranAt := first.Add(time.Second)
	for m := 0; m <= 180; m += 5 {
		now := first.Add(time.Duration(m) * time.Minute)
		if due, _ := Due(s, ranAt, since, now); due && now.After(ranAt) {
			t.Errorf("autumn: due again at %v (%s)", now, now.Format("15:04 MST"))
		}
	}
	if n := Next(s, ranAt); !n.Equal(time.Date(2026, 10, 26, 2, 30, 0, 0, loc)) {
		t.Errorf("after autumn %v", n)
	}
}

func TestDescribe(t *testing.T) {
	for s, want := range map[*system.JobSchedule]string{
		{At: "02:00"}: "02:00 every day",
		{At: "02:00", Days: []string{"mon", "thu"}}: "02:00 on mon, thu",
		{At: "12:00", DayOfMonth: 1}:                "12:00 on day 1 of every month",
	} {
		if got := Describe(*s); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
