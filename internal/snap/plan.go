// Package snap is the snapshot schedule of a share: when each period is
// due, which snapshot a run takes, which snapshots retention keeps, and the
// run itself ("diskyard snapshot run", in diskyard-snapshot@.service), with
// its state files. The names come from internal/model; the snapshots
// themselves from system.Volumes. See DESIGN.md, "Datasets, limits and
// snapshots".
package snap

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// frequentEvery is the period of frequent snapshots.
const frequentEvery = 15 * time.Minute

// Prev is the latest time at or before now when a period's snapshot is
// due, in now's location: every quarter hour, on the hour, or the daily,
// weekly or monthly time. A quarter hour and an hour are found by going
// back the wall clock's minutes and seconds, so the hour the clocks go
// back has two distinct on-the-hour times, and the one that is skipped
// has none.
func Prev(c system.SnapshotConfig, period string, now time.Time) time.Time {
	within := time.Duration(now.Second())*time.Second + time.Duration(now.Nanosecond())
	switch period {
	case model.SnapFrequent:
		return now.Add(-within - time.Duration(now.Minute()%15)*time.Minute)
	case model.SnapHourly:
		return now.Add(-within - time.Duration(now.Minute())*time.Minute)
	}
	return sched.Prev(periodSchedule(c, period), now)
}

// Next is the first time after now when a period's snapshot is due.
func Next(c system.SnapshotConfig, period string, now time.Time) time.Time {
	switch period {
	case model.SnapFrequent:
		return Prev(c, period, now).Add(frequentEvery)
	case model.SnapHourly:
		return Prev(c, period, now).Add(time.Hour)
	}
	return sched.Next(periodSchedule(c, period), now)
}

// periodSchedule is a daily, weekly or monthly period as a schedule.
func periodSchedule(c system.SnapshotConfig, period string) system.JobSchedule {
	s := system.JobSchedule{At: c.TimeOfDay()}
	switch period {
	case model.SnapWeekly:
		s.Days = []string{c.Day()}
	case model.SnapMonthly:
		s.DayOfMonth = c.MonthDay()
	}
	return s
}

// NextRun is the first time after now any period is due: when the daemon
// next starts a run.
func NextRun(c system.SnapshotConfig, now time.Time) time.Time {
	var next time.Time
	for _, p := range c.Periods() {
		if t := Next(c, p, now); !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	return next
}

// LastTick is the latest time at or before now any period was due.
func LastTick(c system.SnapshotConfig, now time.Time) time.Time {
	var last time.Time
	for _, p := range c.Periods() {
		if t := Prev(c, p, now); t.After(last) {
			last = t
		}
	}
	return last
}

// Smallest is the smallest period taken, "" for none.
func Smallest(c system.SnapshotConfig) string {
	if ps := c.Periods(); len(ps) > 0 {
		return ps[0]
	}
	return ""
}

// Describe says the schedule in words, such as "hourly (keep 24), daily
// at 00:00 (keep 7)".
func Describe(c system.SnapshotConfig) string {
	var parts []string
	for _, p := range c.Periods() {
		var when string
		switch p {
		case model.SnapFrequent:
			when = "every 15 minutes"
		case model.SnapHourly:
			when = "hourly"
		case model.SnapDaily:
			when = "daily at " + c.TimeOfDay()
		case model.SnapWeekly:
			when = "weekly on " + c.Day() + " at " + c.TimeOfDay()
		case model.SnapMonthly:
			when = fmt.Sprintf("monthly on day %d at %s", c.MonthDay(), c.TimeOfDay())
		}
		parts = append(parts, fmt.Sprintf("%s (keep %d)", when, c.Keep.Of(p)))
	}
	return strings.Join(parts, ", ")
}

// Snap is one of diskyard's scheduled snapshots: its name, period and time
// as the name says.
type Snap struct {
	Name   string
	Period string
	Time   time.Time
}

// Scheduled picks diskyard's scheduled snapshots out of names, oldest
// first. Manual snapshots and every other name are left out: retention
// never touches them.
func Scheduled(names []string) []Snap {
	var out []Snap
	for _, n := range names {
		kind, t, ok := model.ParseSnapshotName(n)
		if ok && model.SnapRank(kind) >= 0 {
			out = append(out, Snap{Name: n, Period: kind, Time: t})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}

// Due is the period a run at now takes a snapshot as: the largest period
// taken whose latest due time is after the newest snapshot that counts for
// it (one of that period or a larger one) and not before since (when the
// schedule was first seen, so a new schedule waits for its first time).
// "" when nothing is due. A larger period's snapshot counts for every
// smaller one, so one snapshot at midnight on the 1st serves the monthly,
// weekly, daily, hourly and frequent periods alike.
func Due(c system.SnapshotConfig, have []Snap, since, now time.Time) string {
	periods := c.Periods()
	for i := len(periods) - 1; i >= 0; i-- {
		p := periods[i]
		prev := Prev(c, p, now)
		if prev.IsZero() || prev.Before(since) {
			continue
		}
		newest := time.Time{}
		for _, s := range have {
			if model.SnapRank(s.Period) >= model.SnapRank(p) && s.Time.After(newest) {
				newest = s.Time
			}
		}
		if newest.Before(prev) {
			return p
		}
	}
	return ""
}

// Retention is what pruning would do.
type Retention struct {
	// Keep maps each kept snapshot to the period that keeps it, the
	// largest that does.
	Keep map[string]string
	// Remove are the snapshots no period keeps, oldest first.
	Remove []string
	// Refused says why nothing may be removed; "" when pruning may go on.
	Refused string
}

// clockSlack is how far in the future a snapshot's time may be before
// retention distrusts the clock.
const clockSlack = 5 * time.Minute

// Plan works out retention for diskyard's scheduled snapshots: for each
// period taken, the newest keep-N snapshots of that period or a larger one
// are kept; every other scheduled snapshot is removed. Manual snapshots and
// other tools' are never in the list. A snapshot dated after now means the
// clock went back (or forward and back), and keeping the newest would keep
// the wrong ones: pruning is then refused, and nothing is removed.
func Plan(c system.SnapshotConfig, have []Snap, now time.Time) Retention {
	r := Retention{Keep: map[string]string{}, Remove: []string{}}
	for _, s := range have {
		if s.Time.After(now.Add(clockSlack)) {
			r.Refused = fmt.Sprintf("snapshot %s is dated after the host's clock (%s), so the clock is not to be trusted to tell the newest; nothing was removed. Check the clock, then delete the snapshots from the future by hand.",
				s.Name, now.UTC().Format(time.RFC3339))
			return r
		}
	}
	newestFirst := append([]Snap(nil), have...)
	sort.SliceStable(newestFirst, func(i, j int) bool { return newestFirst[i].Time.After(newestFirst[j].Time) })
	for _, p := range c.Periods() {
		n := c.Keep.Of(p)
		for _, s := range newestFirst {
			if n == 0 {
				break
			}
			if model.SnapRank(s.Period) < model.SnapRank(p) {
				continue
			}
			r.Keep[s.Name] = p // periods go smallest first, so the largest wins
			n--
		}
	}
	for _, s := range have {
		if _, kept := r.Keep[s.Name]; !kept {
			r.Remove = append(r.Remove, s.Name)
		}
	}
	return r
}
