package demo

import (
	"math"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// The demo builds its snapshot history at start from the clock, whatever it
// says. Stepping a fake clock through awkward times (month ends, leap days,
// the turn of a year, odd fixed offsets, a clock far in the past or the
// future, the ends of what time.Time holds) must always finish, in no more
// steps than seven months of due times.
func TestHistoryTerminates(t *testing.T) {
	every := system.SnapshotConfig{Share: "all", Keep: system.SnapshotKeep{Frequent: 4, Hourly: 24, Daily: 7, Weekly: 4, Monthly: 6}, At: "23:45"}
	lastDay := system.SnapshotConfig{Share: "last", Keep: system.SnapshotKeep{Daily: 3, Monthly: 12}, DayOfMonth: 31}
	configs := append([]system.SnapshotConfig{every, lastDay}, snapshotsConfig...)

	var nows []time.Time
	zones := []*time.Location{time.UTC, time.FixedZone("+0545", 5*3600+45*60), time.FixedZone("-0330", -(3*3600 + 30*60)),
		time.FixedZone("lmt", 19*60+32)}
	for _, loc := range zones {
		for _, d := range [][3]int{{2026, 1, 31}, {2026, 2, 28}, {2028, 2, 29}, {2026, 3, 31}, {2026, 4, 30}, {2026, 12, 31}, {2027, 1, 1}, {1970, 1, 1}, {2038, 1, 19}, {9999, 12, 31}} {
			for _, hm := range [][2]int{{0, 0}, {23, 59}, {23, 45}, {0, 14}} {
				nows = append(nows, time.Date(d[0], time.Month(d[1]), d[2], hm[0], hm[1], 59, 999999999, loc))
			}
		}
	}
	nows = append(nows,
		time.Date(1, 1, 1, 0, 30, 0, 0, time.UTC),
		time.Date(1, 8, 1, 0, 0, 0, 0, time.UTC),
		time.Unix(0, 0),
		time.Unix(1<<62, 0).UTC(),
		time.Unix(-(1<<62), 0).UTC(),
		time.Unix(math.MaxInt64, 0).UTC(),
		time.Unix(math.MinInt64, 0).UTC(),
		time.Unix(math.MaxInt64-62135596800-60, 0).UTC(),
		time.Now(), // with a monotonic reading, as the demo has
	)
	// Seven months of each period's due times, and one more call each.
	bound := func(c system.SnapshotConfig) int {
		n := 0
		for _, p := range c.Periods() {
			switch p {
			case model.SnapFrequent:
				n += 215 * 96
			case model.SnapHourly:
				n += 215 * 24
			case model.SnapDaily:
				n += 215
			case model.SnapWeekly:
				n += 32
			case model.SnapMonthly:
				n += 8
			}
			n += 2
		}
		return n
	}
	for _, c := range configs {
		for _, now := range nows {
			done := make(chan int, 1)
			go func() {
				_, steps := dueTimes(c, now.AddDate(0, -7, 0), now)
				history(c, now)
				done <- steps
			}()
			select {
			case steps := <-done:
				if steps > bound(c) {
					t.Errorf("%s at %v: %d steps, more than %d", c.Share, now, steps, bound(c))
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s at %v: history still running after 10 seconds", c.Share, now)
			}
		}
	}
}
