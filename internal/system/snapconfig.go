package system

import (
	"fmt"
	"strings"

	"diskyard/internal/model"
)

// SnapshotConfig is one entry of "snapshots": when diskyard snapshots a
// share and how many snapshots of each period it keeps. A period with keep
// 0 is not taken. Frequent snapshots are every 15 minutes, hourly ones on
// the hour, daily ones at At, weekly ones on Weekday at At and monthly ones
// on DayOfMonth at At, in the host's time zone. Whether the share exists and
// its folder can be snapshotted is known only from the host, so it is
// reported there (an alert and the API), not refused here.
type SnapshotConfig struct {
	Share string       `json:"share"`
	Keep  SnapshotKeep `json:"keep"`
	// At is the time of day of the daily, weekly and monthly snapshots,
	// HH:MM; "" is 00:00.
	At string `json:"at,omitempty"`
	// Weekday is the day of the weekly snapshot, sun to sat; "" is sun.
	Weekday string `json:"weekday,omitempty"`
	// DayOfMonth is the day of the monthly snapshot, 1 to 28; 0 is 1.
	DayOfMonth int `json:"day_of_month,omitempty"`
}

// SnapshotKeep is how many snapshots of each period to keep.
type SnapshotKeep struct {
	Frequent int `json:"frequent"`
	Hourly   int `json:"hourly"`
	Daily    int `json:"daily"`
	Weekly   int `json:"weekly"`
	Monthly  int `json:"monthly"`
}

// Of returns the count for a period (model.SnapFrequent ... SnapMonthly).
func (k SnapshotKeep) Of(period string) int {
	switch period {
	case model.SnapFrequent:
		return k.Frequent
	case model.SnapHourly:
		return k.Hourly
	case model.SnapDaily:
		return k.Daily
	case model.SnapWeekly:
		return k.Weekly
	case model.SnapMonthly:
		return k.Monthly
	}
	return 0
}

// Periods lists the periods taken (keep above 0), smallest first.
func (c SnapshotConfig) Periods() []string {
	var out []string
	for _, p := range model.SnapPeriods {
		if c.Keep.Of(p) > 0 {
			out = append(out, p)
		}
	}
	return out
}

// TimeOfDay is At, or 00:00.
func (c SnapshotConfig) TimeOfDay() string {
	if c.At == "" {
		return "00:00"
	}
	return c.At
}

// Day is Weekday, or sun.
func (c SnapshotConfig) Day() string {
	if c.Weekday == "" {
		return "sun"
	}
	return c.Weekday
}

// MonthDay is DayOfMonth, or 1.
func (c SnapshotConfig) MonthDay() int {
	if c.DayOfMonth == 0 {
		return 1
	}
	return c.DayOfMonth
}

const (
	maxSnapshotEntries = 256
	// MaxSnapshotKeep caps each period's count.
	MaxSnapshotKeep = 1000
)

// ValidateSnapshots checks the "snapshots" list.
func ValidateSnapshots(list []SnapshotConfig) error {
	if len(list) > maxSnapshotEntries {
		return fmt.Errorf("config: at most %d snapshots entries may be listed, got %d", maxSnapshotEntries, len(list))
	}
	seen := map[string]bool{}
	for i, c := range list {
		where := fmt.Sprintf("config: snapshots entry %d", i+1)
		if !model.ValidName(c.Share) {
			return fmt.Errorf("%s: share %q is not a share name", where, c.Share)
		}
		where += " (" + c.Share + ")"
		any := false
		for _, p := range model.SnapPeriods {
			n := c.Keep.Of(p)
			if n < 0 || n > MaxSnapshotKeep {
				return fmt.Errorf("%s: keep.%s must be 0 to %d, got %d", where, p, MaxSnapshotKeep, n)
			}
			any = any || n > 0
		}
		if !any {
			return fmt.Errorf("%s: keep must keep at least one period: give frequent, hourly, daily, weekly or monthly a count above 0", where)
		}
		if c.At != "" && !atRe.MatchString(c.At) {
			return fmt.Errorf("%s: at must be a time of day as HH:MM (00:00 to 23:59), got %q", where, c.At)
		}
		if c.Weekday != "" && !validWeekday(c.Weekday) {
			return fmt.Errorf("%s: weekday must be mon, tue, wed, thu, fri, sat or sun, got %q", where, c.Weekday)
		}
		if c.DayOfMonth != 0 && (c.DayOfMonth < 1 || c.DayOfMonth > 28) {
			return fmt.Errorf("%s: day_of_month must be 1 to 28 (every month has those), got %d", where, c.DayOfMonth)
		}
		key := strings.ToLower(c.Share)
		if seen[key] {
			return fmt.Errorf("%s: share %s is listed twice", where, c.Share)
		}
		seen[key] = true
	}
	return nil
}

// SnapshotEntry finds the "snapshots" entry of a share, ignoring case.
func (c Config) SnapshotEntry(share string) (SnapshotConfig, bool) {
	for _, e := range c.Snapshots {
		if strings.EqualFold(e.Share, share) {
			return e, true
		}
	}
	return SnapshotConfig{}, false
}
