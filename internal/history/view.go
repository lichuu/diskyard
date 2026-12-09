package history

import (
	"math"
	"sort"
	"strconv"
	"time"
)

// Range is a span the history can be read over.
type Range struct {
	Name   string
	tier   int
	points int
	// combine is how many buckets of the tier make one point: a chart has
	// no use for more than about 720 points, and the answer stays small.
	combine int
}

// Ranges, by name: an hour at 10 s, a day at 2 min, 30 days at 1 h, 365
// days at 1 day.
var Ranges = map[string]Range{
	"hour":  {Name: "hour", tier: 0, points: 360, combine: 1},
	"day":   {Name: "day", tier: 1, points: 720, combine: 2},
	"month": {Name: "month", tier: 2, points: 720, combine: 4},
	"year":  {Name: "year", tier: 3, points: 365, combine: 1},
}

// Numbers is a list of values written as JSON numbers with five
// significant digits, and null for a gap.
type Numbers []float32

// MarshalJSON writes NaN as null.
func (n Numbers) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 2+len(n)*6)
	b = append(b, '[')
	for i, v := range n {
		if i > 0 {
			b = append(b, ',')
		}
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			b = append(b, "null"...)
			continue
		}
		b = strconv.AppendFloat(b, float64(v), 'g', 5, 32)
	}
	return append(b, ']'), nil
}

// SeriesView is one series over a range.
type SeriesView struct {
	Key
	Unit string `json:"unit"`
	// Mean holds one value per step from View.Start, null where nothing
	// was recorded. Peak is the highest sample within each step; it is
	// absent for the hour, where each step is one sample.
	Mean Numbers `json:"mean,omitempty"`
	Peak Numbers `json:"peak,omitempty"`
	// Now is the newest value if it is at most two steps old (30 s for
	// the hour); Average is the mean of every recorded step in the range;
	// Max is the highest sample in it. Each is null without data.
	Now     *float64 `json:"now"`
	Average *float64 `json:"average"`
	Max     *float64 `json:"max"`
	// Capacity is the whole the value is part of (a pool's size, the
	// memory installed), when there is one.
	Capacity *float64 `json:"capacity,omitempty"`
	// FullIn is the space forecast (space series only; see Forecast).
	FullIn *Forecast `json:"fullIn,omitempty"`
}

// View is the history over one range.
type View struct {
	Range string `json:"range"`
	// Step is the seconds each value stands for; Start is the start of the
	// first, and the last ends at End (now).
	Step  int64     `json:"step"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	// Since is when this history began; null before the first sample.
	Since *time.Time `json:"since"`
	// SampleSeconds is how often the server is sampled.
	SampleSeconds int          `json:"sampleSeconds"`
	Series        []SeriesView `json:"series"`
	Notes         []string     `json:"notes"`
}

// View returns the history over rng as of now.
func (r *Recorder) View(rng Range, now time.Time) View {
	r.mu.Lock()
	defer r.mu.Unlock()
	spec := tierSpecs[rng.tier]
	k64 := int64(rng.combine)
	// Points are aligned to whole groups of buckets, so they do not move
	// from one read to the next; the last one is the group now in progress.
	lastB := floorDiv(floorDiv(now.Unix(), spec.step), k64)*k64 + k64 - 1
	firstB := lastB - int64(rng.points)*k64 + 1
	v := View{
		Range: rng.Name, Step: spec.step * k64,
		Start: time.Unix(firstB*spec.step, 0).UTC(), End: now.UTC().Truncate(time.Second),
		SampleSeconds: SampleEvery, Series: []SeriesView{}, Notes: r.notes(),
	}
	if v.Notes == nil {
		v.Notes = []string{}
	}
	if !r.since.IsZero() {
		s := r.since
		v.Since = &s
	}
	keys := make([]Key, 0, len(r.series))
	for k := range r.series {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keyLess(keys[i], keys[j]) })
	fresh := int64(2)
	if rng.tier == 0 {
		fresh = 3
	}
	for _, k := range keys {
		s := r.series[k]
		t := &s.tiers[rng.tier]
		sv := SeriesView{Key: k, Unit: k.Unit(), Mean: make(Numbers, rng.points)}
		if rng.tier > 0 {
			sv.Peak = make(Numbers, rng.points)
		}
		var sum float64
		var n int
		peak := math.Inf(-1)
		var newest float32 = float32(math.NaN())
		var newestB int64
		for i := 0; i < rng.points; i++ {
			b := firstB + int64(i)*k64
			m, p := t.span(spec, b, rng.combine)
			sv.Mean[i] = m
			if sv.Peak != nil {
				sv.Peak[i] = p
			}
			if !math.IsNaN(float64(m)) {
				sum += float64(m)
				n++
				newest, newestB = m, b+k64-1
				if float64(p) > peak {
					peak = float64(p)
				}
			}
		}
		if n == 0 {
			continue // nothing in this range: not listed
		}
		avg := sum / float64(n)
		sv.Average, sv.Max = &avg, &peak
		if (floorDiv(now.Unix(), spec.step)-newestB)/k64 < fresh {
			now := float64(newest)
			sv.Now = &now
		}
		if s.capacity > 0 {
			c := s.capacity
			sv.Capacity = &c
		}
		if k.Group == GroupSpace {
			sv.FullIn = s.forecast(now)
		}
		v.Series = append(v.Series, sv)
	}
	return v
}

var groupOrder = map[string]int{GroupDisk: 0, GroupNet: 1, GroupSystem: 2, GroupSpace: 3, GroupClients: 4}

// keyLess orders series by group, the whole (subject "") before each
// subject, then subject and metric.
func keyLess(a, b Key) bool {
	if a.Group != b.Group {
		return groupOrder[a.Group] < groupOrder[b.Group]
	}
	if a.Subject != b.Subject {
		return a.Subject < b.Subject
	}
	return a.Metric < b.Metric
}
