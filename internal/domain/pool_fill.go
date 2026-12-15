package domain

import (
	"math"
	"sort"
	"strconv"
)

// A pool's space used over time, as the Overview charts it, and the time
// until it is full at the rate that line shows. The server works this out
// once: the chart shows the estimate and the alert uses it, so both say the
// same.

const (
	usageMinute = 60
	usageHour   = 3600
	usageDay    = 86400
	// usageMinChart is the least history worth a chart, and an estimate.
	usageMinChart = 3 * usageHour
	// fillReach is how far ahead a rate is carried, as a multiple of the
	// time it was measured over.
	fillReach    = 30
	fillMaxAhead = 5 * 365 * usageDay
)

// UsageSeries is one tier of a pool's kept readings: percent used (what
// older servers kept) and bytes used.
type UsageSeries struct {
	Pct, Bytes []MetricPoint
}

// PoolUsageHistory is what is kept of one pool's space used: readings of the
// last day, hourly means of the last week and daily means of the last year.
type PoolUsageHistory struct {
	Raw, Hourly, Daily UsageSeries
}

// UsagePoint is one point of a pool's usage line: when (the middle of the
// hour or day a mean covers) and the bytes used.
type UsagePoint struct {
	TS   float64
	Used float64
}

func (s UsageSeries) first() float64 {
	t := math.Inf(1)
	for _, ser := range [][]MetricPoint{s.Pct, s.Bytes} {
		if len(ser) > 0 {
			t = math.Min(t, float64(ser[0].TS))
		}
	}
	return t
}

// PoolUsageLine is the line the Overview charts for a pool by default: the
// last month of daily means once the history is over ten days old, the last
// week of hourly means once it is over a day and a half, else the last day
// of readings, and the pool as it is now (used bytes at now) at its end. Nil
// while the history is under three hours.
func PoolUsageLine(h PoolUsageHistory, size, used int64, now int64) []UsagePoint {
	n := float64(now)
	raw, hourly, daily := h.Raw.first(), h.Hourly.first(), h.Daily.first()
	// Raw readings are kept a day and hourly means a month: a tier that
	// reaches back to its limit has lost its start, so the next coarser
	// one says.
	var first float64
	switch {
	case !math.IsInf(raw, 1) && raw > n-23*usageHour:
		first = raw
	case !math.IsInf(hourly, 1) && hourly > n-6.9*usageDay:
		first = math.Min(hourly, raw)
	default:
		first = math.Min(raw, math.Min(hourly, daily))
	}
	if math.IsInf(first, 1) || n-first < usageMinChart {
		return nil
	}
	tier, seconds, bucket := h.Raw, float64(usageDay), 0.0
	switch age := n - first; {
	case age > 10*usageDay:
		tier, seconds, bucket = h.Daily, 30*usageDay, usageDay
	case age > 1.5*usageDay:
		tier, seconds, bucket = h.Hourly, 7*usageDay, usageHour
	}
	since := n - seconds

	bytes := map[int64]float64{}
	if size > 0 {
		for _, r := range tier.Pct {
			bytes[r.TS] = r.Mean / 100 * float64(size)
		}
	}
	for _, r := range tier.Bytes {
		bytes[r.TS] = r.Mean
	}
	from := make([]int64, 0, len(bytes))
	for ts := range bytes {
		from = append(from, ts)
	}
	sort.Slice(from, func(i, j int) bool { return from[i] < from[j] })
	var out []UsagePoint
	for _, f := range from {
		b := bytes[f]
		ts := float64(f) + math.Max(0, math.Min(bucket, n-float64(f)))/2
		if ts < since || ts > n || math.IsNaN(b) || math.IsInf(b, 0) {
			continue
		}
		out = append(out, UsagePoint{TS: ts, Used: math.Max(0, b)})
	}
	if len(out) == 0 {
		return nil
	}
	if n > out[len(out)-1].TS+usageMinute {
		out = append(out, UsagePoint{TS: n, Used: math.Max(0, float64(used))})
	}
	return out
}

// usageSteadiness is how well a straight line fits: 1 for steady growth, low
// for one jump or a fill-and-empty cycle.
func usageSteadiness(pts []UsagePoint) float64 {
	n := float64(len(pts))
	if n < 3 {
		return 0
	}
	var mx, my float64
	for _, p := range pts {
		mx += p.TS
		my += p.Used
	}
	mx, my = mx/n, my/n
	var sxx, syy, sxy float64
	for _, p := range pts {
		dx, dy := p.TS-mx, p.Used-my
		sxx += dx * dx
		syy += dy * dy
		sxy += dx * dy
	}
	if sxx <= 0 || syy <= 0 {
		return 0
	}
	return sxy * sxy / (sxx * syy)
}

// PoolFullIn is how many seconds until the pool is full if it keeps filling
// as it did over pts (oldest first), or false when the line does not support
// saying so: too short (under two hours or three points), not growing, no
// longer growing in its last fifth at half its overall rate, growing in one
// jump or in cycles, already full, or so far ahead that the history behind
// it is too short to carry the rate there. A single jump on a flat line is
// never an estimate: the line is steady enough only once the jump is more
// than a fifth of it back, and by then its last fifth is flat.
//
// holding judges a pool already said to be filling, so that one large copy
// does not take the estimate away: its growth need not be steady, and its
// last fifth only has to grow at all. It still ends when the pool stops
// growing or space is freed.
func PoolFullIn(pts []UsagePoint, size int64, holding bool) (float64, bool) {
	if len(pts) < 3 || size <= 0 {
		return 0, false
	}
	first, last := pts[0], pts[len(pts)-1]
	span := last.TS - first.TS
	if span < 2*usageHour {
		return 0, false
	}
	rate := (last.Used - first.Used) / span
	free := float64(size) - last.Used
	if !(rate > 0) || free <= float64(size)*0.005 {
		return 0, false
	}
	// The last fifth of the line: growth that stopped is no rate.
	i := sort.Search(len(pts), func(i int) bool { return pts[i].TS >= last.TS-span/5 })
	if i >= len(pts)-1 {
		i = len(pts) - 2
	}
	recent := (last.Used - pts[i].Used) / (last.TS - pts[i].TS)
	if holding {
		if !(recent > 0) {
			return 0, false
		}
	} else if recent < rate/2 || usageSteadiness(pts) < 0.5 {
		return 0, false
	}
	t := free / rate
	if t > fillReach*span || t > fillMaxAhead {
		return 0, false
	}
	return t, true
}

// PoolFillingKey is the alert key of a pool projected to be full soon.
func PoolFillingKey(kind, name string) string {
	return "pool:" + kind + ":" + name + ":filling"
}

// FillDurationWords says a time to full in plain words, as the chart under
// a pool does: "under an hour", "about 5 hours", "about 12 days".
func FillDurationWords(s float64) string {
	switch {
	case s < usageHour:
		return "under an hour"
	case s < 36*usageHour:
		if h := math.Round(s / usageHour); h != 1 {
			return "about " + strconv.FormatInt(int64(h), 10) + " hours"
		}
		return "about an hour"
	case s < 60*usageDay:
		return "about " + strconv.FormatInt(int64(math.Round(s/usageDay)), 10) + " days"
	case s < 548*usageDay:
		return "about " + strconv.FormatInt(int64(math.Round(s/(30.44*usageDay))), 10) + " months"
	}
	return "about " + strconv.FormatInt(int64(math.Round(s/(365.25*usageDay))), 10) + " years"
}
