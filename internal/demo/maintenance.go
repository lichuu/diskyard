package demo

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"diskyard/internal/maint"
	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// demoSnapraidConf is the demo's /etc/snapraid.conf.
const demoSnapraidConf = `# SnapRAID over two data disks with parity on a third.
parity /srv/parity/snapraid.parity
content /var/snapraid/snapraid.content
content /srv/disk1/snapraid.content
content /srv/disk2/snapraid.content
data d1 /srv/disk1/
data d2 /srv/disk2/
exclude *.unrecoverable
exclude /lost+found/
`

// maintenanceConfig is the demo's maintenance.json: tank scrubbed monthly,
// SnapRAID synced nightly and scrubbed weekly. md0 has no schedule; it is
// checked by hand.
var maintenanceConfig = []system.MaintenanceConfig{
	{Pool: "tank", Operation: system.OpScrub, Schedule: system.JobSchedule{At: "03:00", DayOfMonth: 1}},
	{Pool: "snapraid", Operation: system.OpSync, Schedule: system.JobSchedule{At: "01:30"}},
	{Pool: "snapraid", Operation: system.OpScrub, Schedule: system.JobSchedule{At: "04:00", Days: []string{"sun"}}},
}

func n64(n int64) *int64 { return &n }

// seedMaintenance writes the history of every pool's maintenance, relative
// to now: tank's monthly scrubs and a manual one at scrub (the time the
// fake zpool status shows), a manual check of md0, and SnapRAID's nightly
// syncs (one refused, then synced anyway) and weekly scrubs. The latest of
// each ended ok, so the demo has no maintenance problem.
func seedMaintenance(dir string, now, scrub time.Time) error {
	run := func(op, trigger, by string, start time.Time, dur time.Duration, outcome, result string, nums *maint.Numbers) maint.Record {
		fin := start.Add(dur).UTC()
		return maint.Record{Operation: op, Trigger: trigger, By: by, Started: start.UTC(), Finished: &fin, Outcome: outcome,
			Step: "finished", Result: result, DurationSeconds: int64(dur / time.Second), Numbers: nums,
			Unit: "diskyard-maintenance@" + map[string]string{"scrub": "zfs-scrub-tank", "check": "mdadm-check-md0"}[op] + ".service"}
	}
	loc := now.Location()

	// tank: the manual scrub a week ago, and the 1st of the three months
	// before.
	tankRun := 7*time.Hour + 41*time.Minute + 12*time.Second
	var tank []maint.Record
	tank = append(tank, run(system.OpScrub, sched.TriggerManual, "admin", scrub.Add(-tankRun), tankRun, maint.OutcomeOK, "Scrub finished: no errors.", &maint.Numbers{Errors: n64(0)}))
	first := time.Date(now.Year(), now.Month(), 1, 3, 0, 0, 0, loc)
	for i := 0; len(tank) < 4; i++ {
		t := first.AddDate(0, -i, 0)
		if !t.Before(tank[0].Started) {
			continue
		}
		d := tankRun - time.Duration(5*(i+1))*time.Minute
		tank = append(tank, run(system.OpScrub, sched.TriggerSchedule, "", t, d, maint.OutcomeOK, "Scrub finished: no errors.", &maint.Numbers{Errors: n64(0)}))
	}

	// md0: one manual check twenty days ago.
	mdStart := now.Add(-20 * 24 * time.Hour).Truncate(time.Hour)
	md := []maint.Record{run(system.OpCheck, sched.TriggerManual, "admin", mdStart, 41*time.Minute+8*time.Second, maint.OutcomeOK,
		"Check finished: no mismatched sectors.", &maint.Numbers{MismatchCount: n64(0)})}

	// SnapRAID: a week of nightly syncs; three nights ago the guard
	// refused one, and the admin synced anyway that morning.
	var sr []maint.Record
	lastSync := sched.Prev(maintenanceConfig[1].Schedule, now)
	for i := 0; i < 7; i++ {
		t := lastSync.AddDate(0, 0, -i)
		added, removed, updated := int64(20+7*i), int64(i%3), int64(4+i)
		nums := &maint.Numbers{Equal: n64(18290 - int64(i)*30), Added: &added, Removed: &removed, Updated: &updated,
			Moved: n64(0), Copied: n64(0), Restored: n64(0), FileErrors: n64(0), IOErrors: n64(0), DataErrors: n64(0)}
		if i == 3 {
			nums = &maint.Numbers{Equal: n64(18129), Added: n64(0), Removed: n64(212), Updated: n64(0), Moved: n64(0), Copied: n64(0), Restored: n64(0)}
			anyway := run(system.OpSync, sched.TriggerManual, "admin", t.Add(7*time.Hour+42*time.Minute), 11*time.Minute+3*time.Second, maint.OutcomeOK, "Sync finished: no errors.",
				&maint.Numbers{Equal: n64(18129), Added: n64(0), Removed: n64(212), Updated: n64(0), Moved: n64(0), Copied: n64(0), Restored: n64(0),
					FileErrors: n64(0), IOErrors: n64(0), DataErrors: n64(0)})
			anyway.Force = true
			sr = append(sr, anyway)
			sr = append(sr, run(system.OpSync, sched.TriggerSchedule, "", t, 4*time.Second, maint.OutcomeRefused,
				"Sync refused: 212 files would be removed from parity, more than the 50 allowed. If that is expected, start the sync by hand and choose to sync anyway.", nums))
			sr[len(sr)-1].Step = "diff"
			continue
		}
		sr = append(sr, run(system.OpSync, sched.TriggerSchedule, "", t, time.Duration(6+i)*time.Minute+17*time.Second, maint.OutcomeOK, "Sync finished: no errors.", nums))
	}
	lastScrub := sched.Prev(maintenanceConfig[2].Schedule, now)
	for i := 0; i < 3; i++ {
		t := lastScrub.AddDate(0, 0, -7*i)
		sr = append(sr, run(system.OpScrub, sched.TriggerSchedule, "", t, 38*time.Minute+time.Duration(i)*time.Minute, maint.OutcomeOK, "Scrub finished: no errors.",
			&maint.Numbers{FileErrors: n64(0), IOErrors: n64(0), DataErrors: n64(0)}))
	}
	for i := range sr {
		sr[i].Unit = "diskyard-maintenance@snapraid-" + sr[i].Operation + "-snapraid.service"
	}
	sort.SliceStable(sr, func(a, b int) bool { return sr[a].Started.After(sr[b].Started) })

	for _, p := range []struct {
		kind, name string
		hist       []maint.Record
	}{{system.PoolZFS, "tank", tank}, {system.PoolMD, "md0", md}, {system.PoolSnapRAID, "snapraid", sr}} {
		d := maint.Dir(dir, p.kind, p.name)
		// A visitor's pretended runs and their logs go at every reset.
		if err := os.RemoveAll(d); err != nil {
			return err
		}
		if err := maint.WriteHistory(d, p.hist); err != nil {
			return err
		}
		latest := map[string]bool{}
		for _, r := range p.hist {
			if latest[r.Operation] {
				continue
			}
			latest[r.Operation] = true
			if err := maint.WriteRecord(d, r); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(d, maint.LogFile(r.Operation)), []byte(demoMaintLog(p.name, r)), 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

// demoMaintLog is a plausible log of a finished run.
func demoMaintLog(pool string, r maint.Record) string {
	var b strings.Builder
	at := r.Started.Local()
	line := func(d time.Duration, format string, a ...any) {
		fmt.Fprintf(&b, "%s %s\n", at.Add(d).Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
	}
	who := r.Trigger
	if r.By != "" {
		who += " by " + r.By
	}
	if r.Force {
		who += ", sync anyway"
	}
	end := time.Duration(r.DurationSeconds) * time.Second
	line(0, "%s of %s started (%s)", r.Operation, pool, who)
	switch r.Operation {
	case system.OpScrub:
		if pool == "snapraid" {
			line(time.Second, "running snapraid -c /etc/snapraid.conf scrub -p 8 -o 10")
			line(2*time.Second, "step: scrubbing")
			line(end-2*time.Second, "Everything OK")
		} else {
			line(time.Second, "step: scrubbing")
		}
	case system.OpCheck:
		line(time.Second, "writing check to /sys/block/%s/md/sync_action", pool)
	case system.OpSync:
		line(time.Second, "running snapraid -c /etc/snapraid.conf diff")
		if n := r.Numbers; n != nil && n.Removed != nil {
			line(3*time.Second, "%8d equal", *n.Equal)
			line(3*time.Second, "%8d added", *n.Added)
			line(3*time.Second, "%8d removed", *n.Removed)
			line(3*time.Second, "%8d updated", *n.Updated)
		}
		if r.Force {
			line(3*time.Second, "sync anyway: %d files would be removed from parity, more than the 50 allowed", *r.Numbers.Removed)
		}
		line(4*time.Second, "running snapraid -c /etc/snapraid.conf sync")
		line(5*time.Second, "step: syncing")
		line(end-3*time.Second, "step: verifying")
		line(end-time.Second, "Everything OK")
	}
	line(end, "finished: %s. %s", r.Outcome, r.Result)
	return b.String()
}
