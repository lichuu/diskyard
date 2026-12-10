package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/maint"
	"diskyard/internal/sched"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// fakeMaint pretends an operation on the fake host, the way fakeRun
// pretends a backup: about 20 seconds of progress, then a result, with the
// record, the log and the history written as the runner would, and the fake
// zpool status or mdstat moved along so the storage report agrees. A stop
// (StopPoolOperation) ends it as stopped.
func (a *App) fakeMaint(p storage.Pool, op string, force bool, by string) {
	key := poolKey(p.Kind, p.Name)
	a.maint.mu.Lock()
	if a.maint.fake == nil {
		a.maint.fake = map[string]string{}
	}
	a.maint.fake[key] = op
	total := a.maint.fakeTime
	a.maint.mu.Unlock()
	if total <= 0 {
		total = 20 * time.Second
	}
	dir := a.maintDir(p.Kind, p.Name)
	start := a.now()
	rec := maint.Record{Operation: op, Trigger: sched.TriggerManual, By: by, Force: force,
		Unit: MaintUnit(p.Kind, op, p.Name), Started: start.UTC(), Outcome: maint.OutcomeRunning, Step: "starting"}
	var lines []string
	logLine := func(format string, args ...any) {
		lines = append(lines, a.now().Format("2006-01-02 15:04:05 ")+fmt.Sprintf(format, args...))
	}
	who := "manual"
	if by != "" {
		who += " by " + by
	}
	if force {
		who += ", sync anyway"
	}
	logLine("%s of %s started (%s)", op, p.Name, who)
	save := func() {
		if err := maint.WriteRecord(dir, rec); err != nil {
			a.logger().Printf("dev: could not write the pretended %s of %s: %s", op, p.Name, a.Sys.Scrub(err.Error()))
		}
		a.Publish(EventStorage, map[string]string{"pool": p.Name})
	}
	save()
	stopped := func() bool {
		a.maint.mu.Lock()
		defer a.maint.mu.Unlock()
		return a.maint.fake[key] == "stop:"+op
	}
	go func() {
		defer func() {
			a.maint.mu.Lock()
			delete(a.maint.fake, key)
			a.maint.mu.Unlock()
			a.Publish(EventStorage, map[string]string{"pool": p.Name})
			a.reprobeStorage()
		}()
		steps := 10
		tick := total / time.Duration(steps)
		step := map[string]string{system.OpScrub: "scrubbing", system.OpCheck: "checking", system.OpSync: "syncing"}[op]
		if p.Kind == system.PoolSnapRAID && op == system.OpSync {
			rec.Step = "diff"
			logLine("running snapraid -c /etc/snapraid.conf diff")
			save()
			time.Sleep(tick)
			removed, updated, added := int64(3), int64(12), int64(41)
			rec.Numbers = &maint.Numbers{Equal: ptr64(18290), Added: &added, Removed: &removed, Updated: &updated,
				Moved: ptr64(0), Copied: ptr64(0), Restored: ptr64(0)}
			logLine("   18290 equal")
			logLine("      41 added")
			logLine("       3 removed")
			logLine("      12 updated")
			steps--
		}
		logLine("step: %s", step)
		for i := 0; i < steps; i++ {
			if stopped() {
				a.fakeEnd(p, op, &rec, start, maint.OutcomeStopped, fmt.Sprintf("%s stopped at %.0f%%. Start it again to finish.", maint.Label(op), pct(rec.Percent)), lines)
				a.fakeScan(p, nil, false)
				return
			}
			f := float64(i) * 100 / float64(steps)
			rec.Step, rec.Percent = step, &f
			a.fakeScan(p, &f, false)
			save()
			time.Sleep(tick)
		}
		a.fakeScan(p, nil, true)
		rec.Step = "finished"
		switch {
		case p.Kind == system.PoolZFS:
			rec.Numbers = &maint.Numbers{Errors: ptr64(0)}
		case p.Kind == system.PoolMD:
			rec.Numbers = &maint.Numbers{MismatchCount: ptr64(0)}
		default:
			if rec.Numbers == nil {
				rec.Numbers = &maint.Numbers{}
			}
			rec.Numbers.FileErrors, rec.Numbers.IOErrors, rec.Numbers.DataErrors = ptr64(0), ptr64(0), ptr64(0)
			logLine("Everything OK")
		}
		result := maint.Label(op) + " finished: no errors."
		if p.Kind == system.PoolMD {
			result = "Check finished: no mismatched sectors."
		}
		a.fakeEnd(p, op, &rec, start, maint.OutcomeOK, result, lines)
	}()
}

func (a *App) fakeEnd(p storage.Pool, op string, rec *maint.Record, start time.Time, outcome, result string, lines []string) {
	dir := a.maintDir(p.Kind, p.Name)
	end := a.now()
	fin := end.UTC()
	rec.Finished, rec.Outcome, rec.Result = &fin, outcome, result
	rec.DurationSeconds = int64(end.Sub(start) / time.Second)
	if outcome == maint.OutcomeOK {
		rec.Percent = nil
	}
	lines = append(lines, end.Format("2006-01-02 15:04:05 ")+"finished: "+outcome+". "+result)
	if err := maint.WriteRecord(dir, *rec); err != nil {
		a.logger().Printf("dev: could not write the pretended %s of %s: %s", op, p.Name, a.Sys.Scrub(err.Error()))
	}
	logPath := filepath.Join(dir, maint.LogFile(op))
	if _, err := os.Stat(logPath); err == nil {
		_ = os.Rename(logPath, logPath+".1") // a pretended log; losing the old one is harmless
	}
	if err := fileutil.WriteAtomic(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		a.logger().Printf("dev: could not write the log of the pretended %s of %s: %s", op, p.Name, a.Sys.Scrub(err.Error()))
	}
	if err := maint.AppendHistory(dir, *rec); err != nil {
		a.logger().Printf("dev: could not write the history of %s: %s", p.Name, a.Sys.Scrub(err.Error()))
	}
}

// fakeScan moves the fake host's zpool status or mdstat along: a scrub or
// check at percent, or finished now (done), or back to idle (neither).
func (a *App) fakeScan(p storage.Pool, percent *float64, done bool) {
	switch p.Kind {
	case system.PoolZFS:
		path := filepath.Join(a.Sys.Root, "fake", "zpool-status.txt")
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		var scan []string
		now := a.now().Local()
		switch {
		case percent != nil:
			scan = []string{"scrub in progress since " + now.Format("Mon Jan _2 15:04:05 2006"),
				fmt.Sprintf("\t0B repaired, %.2f%% done, 00:00:20 to go", *percent)}
		case done:
			scan = []string{"scrub repaired 0B in 00:00:20 with 0 errors on " + now.Format("Mon Jan _2 15:04:05 2006")}
		default:
			scan = []string{"scrub canceled on " + now.Format("Mon Jan _2 15:04:05 2006")}
		}
		_ = fileutil.WriteAtomic(path, []byte(replaceScan(string(data), p.Name, scan)), 0o644) // pretend only
	case system.PoolMD:
		path := filepath.Join(a.Sys.Root, "proc", "mdstat")
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		line := ""
		if percent != nil {
			line = fmt.Sprintf("      [====>................]  check = %.1f%% (0/0) finish=0.3min speed=200000K/sec", *percent)
		}
		_ = fileutil.WriteAtomic(path, []byte(replaceMdProgress(string(data), p.Name, line)), 0o644) // pretend only
		action := "idle"
		if percent != nil {
			action = "check"
		}
		_ = fileutil.WriteAtomic(filepath.Join(a.Sys.Root, "sys/block", p.Name, "md/sync_action"), []byte(action+"\n"), 0o644)
	}
}

// replaceScan replaces the scan line (and its continuation lines) of pool
// in the text of zpool status.
func replaceScan(text, pool string, scan []string) string {
	var out []string
	in, skipping := false, false
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimLeft(l, " "), "pool: ") {
			in = strings.TrimSpace(strings.TrimPrefix(strings.TrimLeft(l, " "), "pool: ")) == pool
		}
		if skipping {
			if strings.HasPrefix(l, "\t") {
				continue
			}
			skipping = false
		}
		if in && strings.HasPrefix(strings.TrimLeft(l, " "), "scan: ") {
			out = append(out, "  scan: "+scan[0])
			out = append(out, scan[1:]...)
			skipping = true
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// replaceMdProgress sets or removes the progress line of an md array in
// the text of /proc/mdstat.
func replaceMdProgress(text, name, progress string) string {
	var out []string
	in := false
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "md") {
			in = strings.HasPrefix(l, name+" ")
			out = append(out, l)
			continue
		}
		if in && strings.Contains(l, "check =") {
			continue
		}
		out = append(out, l)
		if in && strings.Contains(l, " blocks") && progress != "" {
			out = append(out, progress)
		}
	}
	return strings.Join(out, "\n")
}

func ptr64(n int64) *int64 { return &n }

func pct(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}
