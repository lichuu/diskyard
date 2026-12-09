package history

import (
	"math"
	"time"
)

// Forecast says when a pool fills at the rate it has been filling.
type Forecast struct {
	// Days until it is full, at the fitted rate, from now.
	Days float64 `json:"days"`
	// BasedOnDays is how many days of history the rate was fitted to.
	BasedOnDays int `json:"basedOnDays"`
	// BytesPerDay is the fitted rate.
	BytesPerDay float64 `json:"bytesPerDay"`
}

// The forecast's rules, in DESIGN.md "Performance history".
const (
	forecastMinDays  = 14
	forecastWindow   = 30
	forecastMinR2    = 0.8
	forecastMaxDays  = 5 * 365
	forecastMinShare = 0.001 // growth over the window, as a share of the size
)

// forecast fits a straight line by least squares to the daily means of the
// last 30 days (at least 14 of them, spanning at least 14 days) and answers
// only when the line rises, fits well (R² at least 0.8), grew by at least
// 0.1 % of the size over the days fitted, and reaches the size within five
// years. Otherwise nil: flat, falling or too noisy to mean anything.
func (s *series) forecast(now time.Time) *Forecast {
	if s.capacity <= 0 {
		return nil
	}
	spec := tierSpecs[3]
	t := &s.tiers[3]
	today := floorDiv(now.Unix(), spec.step)
	var xs, ys []float64
	for b := today - forecastWindow + 1; b <= today; b++ {
		m, _ := t.at(spec, b)
		if math.IsNaN(float64(m)) {
			continue
		}
		xs = append(xs, float64(b-today))
		ys = append(ys, float64(m))
	}
	if len(xs) < forecastMinDays || xs[len(xs)-1]-xs[0] < forecastMinDays-1 {
		return nil
	}
	slope, intercept, r2 := fit(xs, ys)
	span := xs[len(xs)-1] - xs[0]
	if slope <= 0 || r2 < forecastMinR2 || slope*span < forecastMinShare*s.capacity {
		return nil
	}
	// The line's value now: a day's mean stands for its middle, and now is
	// part way into day 0.
	frac := float64(now.Unix()-today*spec.step) / float64(spec.step)
	at := intercept + slope*(frac-0.5)
	days := (s.capacity - at) / slope
	if days <= 0 || days > forecastMaxDays {
		return nil
	}
	return &Forecast{Days: math.Round(days*10) / 10, BasedOnDays: len(xs), BytesPerDay: math.Round(slope)}
}

// fit is ordinary least squares: y = intercept + slope x, and R².
func fit(xs, ys []float64) (slope, intercept, r2 float64) {
	n := float64(len(xs))
	var sx, sy float64
	for i := range xs {
		sx += xs[i]
		sy += ys[i]
	}
	mx, my := sx/n, sy/n
	var sxx, sxy, syy float64
	for i := range xs {
		dx, dy := xs[i]-mx, ys[i]-my
		sxx += dx * dx
		sxy += dx * dy
		syy += dy * dy
	}
	if sxx == 0 {
		return 0, my, 0
	}
	slope = sxy / sxx
	intercept = my - slope*mx
	if syy == 0 {
		return slope, intercept, 0
	}
	r2 = sxy * sxy / (sxx * syy)
	return slope, intercept, r2
}
