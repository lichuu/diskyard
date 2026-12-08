// Package sched holds what diskyard's scheduled work shares: backup jobs
// (internal/job) and pool maintenance (internal/maint). It has the schedule
// arithmetic (Prev, Next, Due, Describe), the per-task lock that is never
// stale, the request file the daemon leaves for the unit it starts, the
// redacted log with its tail reader, and strict JSON state files (see
// DESIGN.md, "Routine operations", "What is shared").
package sched

import (
	"strconv"
	"strings"
	"time"

	"diskyard/internal/system"
)

// scanDays is how far Prev and Next look: a monthly schedule always has a
// time within it.
const scanDays = 70

// matches reports whether the schedule runs on the given calendar day.
func matches(s system.JobSchedule, y int, m time.Month, d int, loc *time.Location) bool {
	day := time.Date(y, m, d, 12, 0, 0, 0, loc)
	if s.DayOfMonth != 0 {
		return day.Day() == s.DayOfMonth
	}
	if len(s.Days) == 0 {
		return true
	}
	wd := system.Weekdays[day.Weekday()]
	for _, x := range s.Days {
		if x == wd {
			return true
		}
	}
	return false
}

// timeOn is the schedule's time on a calendar day in loc. On a day the
// clocks go forward, a time in the skipped hour does not exist and Go moves
// it forward by the size of the jump (02:30 becomes 03:30); on the day they
// go back, a time in the repeated hour is one of its two instances.
func timeOn(s system.JobSchedule, y int, m time.Month, d int, loc *time.Location) time.Time {
	hh, mm := parseAt(s.At)
	return time.Date(y, m, d, hh, mm, 0, 0, loc)
}

// parseAt reads "HH:MM", which validation has checked.
func parseAt(at string) (int, int) {
	h, m, _ := strings.Cut(at, ":")
	hh, _ := strconv.Atoi(h)
	mm, _ := strconv.Atoi(m)
	return hh, mm
}

// Prev is the latest scheduled time at or before now, in now's location;
// zero if there is none in the last 70 days.
func Prev(s system.JobSchedule, now time.Time) time.Time {
	loc := now.Location()
	y, m, d := now.Date()
	for i := 0; i <= scanDays; i++ {
		if !matches(s, y, m, d-i, loc) {
			continue
		}
		if t := timeOn(s, y, m, d-i, loc); !t.After(now) {
			return t
		}
	}
	return time.Time{}
}

// Next is the first scheduled time after now, in now's location; zero if
// there is none in the next 70 days.
func Next(s system.JobSchedule, now time.Time) time.Time {
	loc := now.Location()
	y, m, d := now.Date()
	for i := 0; i <= scanDays; i++ {
		if !matches(s, y, m, d+i, loc) {
			continue
		}
		if t := timeOn(s, y, m, d+i, loc); t.After(now) {
			return t
		}
	}
	return time.Time{}
}

// Triggers: what started a run.
const (
	TriggerSchedule = "schedule"
	TriggerCatchUp  = "catch-up"
	TriggerManual   = "manual"
)

// catchUpAfter is how late a scheduled run may start and still count as on
// schedule rather than a catch-up.
const catchUpAfter = 10 * time.Minute

// Due says whether a run is owed at now: the latest scheduled time is after
// both the last start and since (when the job was first seen, so a new job
// waits for its first scheduled time instead of starting at once). A time
// missed while diskyard or the host was down is owed once, however many
// were missed, like systemd's Persistent=true. trigger is catch-up when the
// run is more than ten minutes late.
//
// Times are compared as instants, so the hour repeated when the clocks go
// back cannot run a job twice: its second 02:30 is not after a start at the
// first.
func Due(s system.JobSchedule, lastStart, since, now time.Time) (due bool, trigger string) {
	p := Prev(s, now)
	if p.IsZero() || !p.After(lastStart) || !p.After(since) {
		return false, ""
	}
	if now.Sub(p) > catchUpAfter {
		return true, TriggerCatchUp
	}
	return true, TriggerSchedule
}

// Describe says when the schedule runs, in plain words.
func Describe(s system.JobSchedule) string {
	switch {
	case s.DayOfMonth != 0:
		return s.At + " on day " + strconv.Itoa(s.DayOfMonth) + " of every month"
	case len(s.Days) == 0 || len(s.Days) == 7:
		return s.At + " every day"
	}
	return s.At + " on " + strings.Join(s.Days, ", ")
}

// NextN is the next n scheduled times after now, in now's location; fewer
// when the schedule has none within 70 days of the last one found.
func NextN(s system.JobSchedule, now time.Time, n int) []time.Time {
	out := []time.Time{}
	t := now
	for len(out) < n {
		t = Next(s, t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out
}
