// Package job runs restic backups that diskyard is configured to make (the
// "job" of a restic entry in "backups"): snapshots of LVM volumes, copies
// pulled over rsync, the backup itself, retention, a monthly verification
// with a sample restore, and a heartbeat. It runs only in "diskyard backup
// run" and "diskyard backup verify", started by systemd units outside the
// web service's sandbox; the web service only reads the state files this
// package writes and starts the units (see DESIGN.md, "Backup jobs").
package job

import (
	"time"

	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// Triggers: what started a run (shared with pool maintenance, sched).
const (
	TriggerSchedule = sched.TriggerSchedule
	TriggerCatchUp  = sched.TriggerCatchUp
	TriggerManual   = sched.TriggerManual
)

// Prev is the latest scheduled time at or before now (sched.Prev).
func Prev(s system.JobSchedule, now time.Time) time.Time { return sched.Prev(s, now) }

// Next is the first scheduled time after now (sched.Next).
func Next(s system.JobSchedule, now time.Time) time.Time { return sched.Next(s, now) }

// Due says whether a run is owed at now, and why (sched.Due).
func Due(s system.JobSchedule, lastStart, since, now time.Time) (bool, string) {
	return sched.Due(s, lastStart, since, now)
}

// Describe says when the schedule runs, in plain words (sched.Describe).
func Describe(s system.JobSchedule) string { return sched.Describe(s) }
