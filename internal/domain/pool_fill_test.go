package domain_test

import (
	"math"
	"testing"

	"diskyard/internal/domain"
)

const (
	gib  = 1024 * 1024 * 1024
	hour = 3600
	day  = 86400
)

// line is n points from t0, step apart, starting at used and growing by per
// each step.
func line(n int, t0, step, used, per float64) []domain.UsagePoint {
	out := make([]domain.UsagePoint, n)
	for i := range out {
		out[i] = domain.UsagePoint{TS: t0 + float64(i)*step, Used: used + float64(i)*per}
	}
	return out
}

func fullIn(pts []domain.UsagePoint, size float64) (float64, bool) {
	return domain.PoolFullIn(pts, int64(size), false)
}

const now = 1_797_350_700.0

// The cases the chart in the browser was tested with when it worked this out
// itself.
func TestPoolFullInAtTheRateTheLineShows(t *testing.T) {
	t.Parallel()
	// 10 GiB a day for 10 days, 500 GiB free: 50 days.
	if got, ok := fullIn(line(11, now-10*day, day, 400*gib, 10*gib), 1000*gib); !ok || math.Round(got) != 50*day {
		t.Fatalf("steady: %v %v", got, ok)
	}
	// The same growth seen for one day does not say where it is in 50 days.
	if _, ok := fullIn(line(25, now-day, hour, 490*gib, 10*gib/24), 1000*gib); ok {
		t.Fatal("one day carried 50 days")
	}
	// A day is enough to say it is full in hours: 240 GiB in a day, 60 GiB free.
	if got, ok := fullIn(line(25, now-day, hour, 300*gib, 10*gib), 600*gib); !ok || math.Round(got) != 6*hour {
		t.Fatalf("fast: %v %v", got, ok)
	}
	// A rate seen for ten days reaches 300 days ahead, and no further.
	slow := line(11, now-10*day, day, 400*gib, 2*gib)
	if got, ok := fullIn(slow, 400*gib+20*gib+299*2*gib); !ok || math.Round(got) != 299*day {
		t.Fatalf("slow: %v %v", got, ok)
	}
	if _, ok := fullIn(slow, 400*gib+20*gib+301*2*gib); ok {
		t.Fatal("slow carried past 30 times its span")
	}
}

func TestPoolFullInNeedsASteadyClimbThatIsNotOver(t *testing.T) {
	t.Parallel()
	const size = 1000 * gib
	jump := line(24, now-day, hour, 500*gib, 0)
	jump[23].Used = 700 * gib
	cycles := make([]domain.UsagePoint, 7*24)
	for i := range cycles {
		cycles[i] = domain.UsagePoint{TS: now - 7*day + float64(i)*hour, Used: float64(400+4*(i%24)) * gib}
	}
	// Ten days of steady growth that stopped four days ago.
	stopped := line(11, now-10*day, day, 400*gib, 10*gib)
	for i := 7; i < 11; i++ {
		stopped[i].Used = stopped[6].Used
	}
	for name, pts := range map[string][]domain.UsagePoint{
		"shrinking":                         line(11, now-10*day, day, 600*gib, -5*gib),
		"flat":                              line(11, now-10*day, day, 600*gib, 0),
		"one copy at the end":               jump,
		"filled by day, moved off at night": cycles,
		"already full":                      line(11, now-10*day, day, 990*gib, 0.5*gib),
		"an hour":                           line(3, now-hour, 1800, 500*gib, gib),
		"over five years":                   line(400, now-400*day, day, 100*gib, 0.1*gib),
		"two readings":                      line(2, now-day, day, 100*gib, gib),
		"growth stopped":                    stopped,
	} {
		if got, ok := fullIn(pts, size); ok {
			t.Errorf("%s: full in %v", name, got)
		}
	}
}

// A pool already said to be filling keeps its estimate through one large
// copy, but not once it stops growing or space is freed.
func TestPoolFullInHolding(t *testing.T) {
	t.Parallel()
	const size = 1000 * gib
	steady := line(30, now-29*day, day, 400*gib, 10*gib)
	if _, ok := domain.PoolFullIn(steady, size, false); !ok {
		t.Fatal("steady growth has no estimate")
	}
	copied := line(30, now-29*day, day, 300*gib, 10*gib)
	for i := 26; i < 30; i++ {
		copied[i].Used += 200 * gib
	}
	if _, ok := domain.PoolFullIn(copied, size, true); !ok {
		t.Fatal("one copy took a held estimate away")
	}
	stopped := line(30, now-29*day, day, 400*gib, 10*gib)
	for i := 22; i < 30; i++ {
		stopped[i].Used = stopped[21].Used
	}
	freed := line(30, now-29*day, day, 400*gib, 10*gib)
	freed[29].Used -= 100 * gib
	for name, pts := range map[string][]domain.UsagePoint{"stopped": stopped, "freed": freed} {
		if _, ok := domain.PoolFullIn(pts, size, true); ok {
			t.Errorf("%s: still held", name)
		}
	}
}

func TestPoolUsageLine(t *testing.T) {
	t.Parallel()
	const n = int64(now)
	series := func(from, step int64, count int, used func(int64) float64) []domain.MetricPoint {
		var out []domain.MetricPoint
		for i := range count {
			ts := from + int64(i)*step
			out = append(out, domain.MetricPoint{TS: ts, Mean: used(ts), Max: used(ts)})
		}
		return out
	}
	grow := func(ts int64) float64 { return float64(400*gib) + float64(ts-(n-20*day))*float64(10*gib)/day }
	// Twenty days of history: the month of daily means, each drawn at the
	// middle of its day, and the pool as it is now at the end.
	h := domain.PoolUsageHistory{
		Raw:    domain.UsageSeries{Bytes: series(n-day+300, 300, 287, grow)},
		Hourly: domain.UsageSeries{Bytes: series(n-7*day+hour, hour, 167, grow)},
		Daily:  domain.UsageSeries{Bytes: series(n-20*day, day, 20, grow)},
	}
	pts := domain.PoolUsageLine(h, 1000*gib, 600*gib, n)
	if len(pts) != 21 || pts[0].TS != float64(n-20*day+day/2) || pts[20].TS != now || pts[20].Used != 600*gib {
		t.Fatalf("month line: %d points, first %+v, last %+v", len(pts), pts[0], pts[len(pts)-1])
	}
	if _, ok := domain.PoolFullIn(pts, 1000*gib, false); !ok {
		t.Fatal("no estimate from twenty days of steady growth")
	}

	// Two hours of readings: no line, so no estimate.
	young := domain.PoolUsageHistory{Raw: domain.UsageSeries{Bytes: series(n-2*hour, 300, 24, grow)}}
	if pts := domain.PoolUsageLine(young, 1000*gib, 600*gib, n); pts != nil {
		t.Fatalf("two hours: %d points", len(pts))
	}

	// Readings from before bytes were kept are a percent of today's size.
	old := domain.PoolUsageHistory{Raw: domain.UsageSeries{
		Pct:   []domain.MetricPoint{{TS: n - 5*hour, Mean: 40}},
		Bytes: series(n-4*hour, hour, 4, func(int64) float64 { return 500 * gib }),
	}}
	pts = domain.PoolUsageLine(old, 1000*gib, 500*gib, n)
	if len(pts) != 6 || pts[0].Used != 400*gib {
		t.Fatalf("percent readings: %+v", pts)
	}
}

func TestFillDurationWords(t *testing.T) {
	t.Parallel()
	for s, want := range map[float64]string{
		20 * 60:   "under an hour",
		hour + 60: "about an hour",
		5 * hour:  "about 5 hours",
		40 * hour: "about 2 days",
		45 * day:  "about 45 days",
		120 * day: "about 4 months",
		800 * day: "about 2 years",
	} {
		if got := domain.FillDurationWords(s); got != want {
			t.Errorf("%v: %q, want %q", s, got, want)
		}
	}
}

// One large copy on a pool that does not otherwise grow is no estimate,
// wherever it falls in the line: in the month of daily means, the week of
// hourly ones, or the day of readings.
func TestPoolFullInOneCopyIsNoRate(t *testing.T) {
	t.Parallel()
	const size = 1000 * gib
	for _, w := range []struct {
		n    int
		step float64
	}{{31, day}, {169, hour}, {289, 300}} {
		for k := 1; k < w.n-1; k++ {
			pts := line(w.n, now-float64(w.n-1)*w.step, w.step, 300*gib, 0)
			for i := w.n - k; i < w.n; i++ {
				pts[i].Used += 400 * gib
			}
			if got, ok := fullIn(pts, size); ok {
				t.Fatalf("%d points, copy %d back: full in %v", w.n, k, got)
			}
		}
	}
}
