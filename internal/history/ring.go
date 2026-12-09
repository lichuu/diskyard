package history

import "math"

// Each series is kept at four resolutions, each a fixed ring of buckets.
// A bucket holds the mean and the peak of the samples that fell in it, so
// a day's bucket still knows the busiest 10 seconds of that day. A bucket
// no sample reached is NaN: a gap, never a zero.
type tierSpec struct {
	step int64 // seconds per bucket
	size int   // buckets kept
}

// Tiers: the last hour at 10 s, the last day at 1 min, the last 30 days at
// 15 min, the last two years at 1 day (days start at 00:00 UTC).
var tierSpecs = [numTiers]tierSpec{
	{step: 10, size: 360},
	{step: 60, size: 1440},
	{step: 900, size: 2880},
	{step: 86400, size: 730},
}

const numTiers = 4

// SampleEvery is how often the recorder samples: the finest tier's step.
const SampleEvery = 10 // seconds

// tier is one ring. last is the bucket number (Unix seconds / step) of the
// newest bucket written, n how many samples it holds so far. Bucket b lives
// at index b mod size and is valid while last-size < b <= last. The finest
// tier has one sample per bucket and keeps no separate peak.
type tier struct {
	last int64
	n    int32
	mean []float32
	max  []float32
}

func newTier(spec tierSpec, withMax bool) tier {
	t := tier{mean: make([]float32, spec.size)}
	nan := float32(math.NaN())
	for i := range t.mean {
		t.mean[i] = nan
	}
	if withMax {
		t.max = make([]float32, spec.size)
		copy(t.max, t.mean)
	}
	return t
}

// add folds one sample taken at Unix time unix into the tier. A sample
// older than the newest bucket (the clock went back) is dropped.
func (t *tier) add(spec tierSpec, unix int64, v float32) {
	b := floorDiv(unix, spec.step)
	switch {
	case b < t.last:
		return
	case b > t.last:
		t.advance(spec, b)
	}
	i := int(mod(b, int64(spec.size)))
	if t.n == 0 {
		t.mean[i] = v
		if t.max != nil {
			t.max[i] = v
		}
	} else {
		t.mean[i] += (v - t.mean[i]) / float32(t.n+1)
		if t.max != nil && v > t.max[i] {
			t.max[i] = v
		}
	}
	t.n++
}

// advance makes b the newest bucket, clearing every bucket between.
func (t *tier) advance(spec tierSpec, b int64) {
	nan := float32(math.NaN())
	from := t.last + 1
	if b-from >= int64(spec.size) || t.last == 0 {
		from = b - int64(spec.size) + 1
	}
	for x := from; x <= b; x++ {
		i := mod(x, int64(spec.size))
		t.mean[i] = nan
		if t.max != nil {
			t.max[i] = nan
		}
	}
	t.last, t.n = b, 0
}

// at returns the bucket b's mean and peak, NaN when the tier has no such
// bucket.
func (t *tier) at(spec tierSpec, b int64) (mean, peak float32) {
	nan := float32(math.NaN())
	if t.last == 0 || b > t.last || b <= t.last-int64(spec.size) {
		return nan, nan
	}
	i := mod(b, int64(spec.size))
	mean = t.mean[i]
	peak = mean
	if t.max != nil {
		peak = t.max[i]
	}
	return mean, peak
}

// newest returns the bucket number of the newest bucket holding a value,
// or 0 when there is none.
func (t *tier) newest(spec tierSpec) int64 {
	if t.last == 0 {
		return 0
	}
	for b := t.last; b > t.last-int64(spec.size); b-- {
		if m, _ := t.at(spec, b); !math.IsNaN(float64(m)) {
			return b
		}
	}
	return 0
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && (a < 0) {
		q--
	}
	return q
}

func mod(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}

// series is one measured quantity at every tier.
type series struct {
	key   Key
	tiers [numTiers]tier
	// capacity is the latest whole the value is part of: a pool's size
	// for space used, the memory installed for memory used; 0 for none.
	capacity float64
}

func newSeries(k Key) *series {
	s := &series{key: k}
	for i, spec := range tierSpecs {
		s.tiers[i] = newTier(spec, i > 0)
	}
	return s
}

func (s *series) add(unix int64, v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	for i, spec := range tierSpecs {
		s.tiers[i].add(spec, unix, float32(v))
	}
}

// newestUnix is when the series last had a value, at any tier; 0 for never.
func (s *series) newestUnix() int64 {
	var best int64
	for i, spec := range tierSpecs {
		if b := s.tiers[i].newest(spec); b != 0 {
			if u := b * spec.step; u > best {
				best = u
			}
		}
	}
	return best
}

// span returns the mean of the means and the highest peak of k buckets
// from b, NaN when none of them holds a value.
func (t *tier) span(spec tierSpec, b int64, k int) (mean, peak float32) {
	if k == 1 {
		return t.at(spec, b)
	}
	var sum float32
	n := 0
	peak = float32(math.Inf(-1))
	for i := 0; i < k; i++ {
		m, p := t.at(spec, b+int64(i))
		if math.IsNaN(float64(m)) {
			continue
		}
		sum += m
		n++
		if p > peak {
			peak = p
		}
	}
	if n == 0 {
		nan := float32(math.NaN())
		return nan, nan
	}
	return sum / float32(n), peak
}
