package job

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/system"
)

// SeedDemo writes a plausible history for a job on the fake host (demo and
// dev mode), with every time relative to now: a week of nightly backups,
// the newest ok and started at lastStart with snapshot lastSnapshot, the one
// before it a warning (two unreadable files), and a verify six days ago that
// restored a sample. It also writes the logs of the newest run (run.log),
// the warning before it (run.log.1) and the verify (verify.log), worded as a
// real run of e's job would be. Nothing is run.
func SeedDemo(dir string, e system.BackupConfig, now, lastStart time.Time, lastSnapshot string) error {
	rec := func(kind, state string, start time.Time, dur time.Duration) Record {
		fin := start.Add(dur).UTC()
		return Record{Kind: kind, Trigger: TriggerSchedule, Started: start.UTC(), Finished: &fin, State: state,
			DurationSeconds: int64(dur / time.Second)}
	}
	var hist []Record
	for i := 0; i < 7; i++ {
		start := lastStart.Add(-time.Duration(i) * 24 * time.Hour)
		r := rec(KindBackup, StateOK, start, time.Duration(41+3*i)*time.Minute+17*time.Second)
		r.SnapshotID = fmt.Sprintf("%08x", 0x5eed0000+i)
		if i == 0 {
			r.SnapshotID = lastSnapshot
		}
		r.Summary = &Summary{FilesNew: int64(212 - 9*i), FilesChanged: int64(37 + i), FilesUnmodified: 418233,
			DirsNew: 4, DirsChanged: 51, DataAdded: int64(2100000000 - 70000000*i), DataAddedPacked: int64(1900000000 - 60000000*i),
			TotalFilesProcessed: int64(418482 - 8*i), TotalBytesProcessed: 1843200000000 + int64(6-i)*2100000000}
		if i == 1 {
			r.State = StateWarning
			r.Step = "backup"
			r.Error = "restic could not read 2 files (" + demoUnreadable[0] + ": permission denied; " + demoUnreadable[1] + ": permission denied); snapshot " + r.SnapshotID + " was saved without them."
		}
		if i == 0 && start.Local().Weekday() == time.Sunday {
			r.Pruned = true
		}
		hist = append(hist, r)
	}
	v := rec(KindVerify, StateOK, now.Add(-6*24*time.Hour).Truncate(time.Hour), 18*time.Minute+4*time.Second)
	v.SampledFile = "/mnt/documents/taxes/2025/return.pdf"
	if e.Job != nil && e.Job.Verify != nil && len(e.Job.Verify.SampleUnder) > 0 {
		v.SampledFile = filepath.Join(e.Job.Verify.SampleUnder[0], "taxes/2025/return.pdf")
	}
	all := append(append([]Record{}, hist...), v)
	sort.Slice(all, func(a, b int) bool { return all[a].Started.After(all[b].Started) })
	if err := WriteRecord(dir, hist[0]); err != nil {
		return err
	}
	if err := WriteRecord(dir, v); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, historyFile), all); err != nil {
		return err
	}
	if e.Job == nil {
		return nil
	}
	for _, l := range []struct {
		file string
		rec  Record
	}{{runLog, hist[0]}, {runLog + ".1", hist[1]}, {verifyLog, v}} {
		if err := fileutil.WriteAtomic(filepath.Join(dir, l.file), []byte(DemoLog(e, l.rec)), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// demoUnreadable are the two files the seeded warning run could not read.
var demoUnreadable = []string{"/mnt/media/.Trash-1000/files/clip.mkv", "/mnt/media/.Trash-1000/info/clip.mkv.trashinfo"}

// demoExec stands in for the host when a demo log is worded: every tool is
// "installed" where Debian puts it, and nothing runs.
type demoExec struct{}

func (demoExec) Path(tool string) string {
	switch tool {
	case "lvcreate", "lvchange", "lvremove", "lvs":
		return "/usr/sbin/" + tool
	case "mount", "umount":
		return "/bin/" + tool
	}
	return "/usr/bin/" + tool
}

func (demoExec) Run(context.Context, system.JobCommand) (int, error) {
	return 0, fmt.Errorf("the demo runs nothing")
}

// DemoLog words the log a real run of e's job that ended as rec would have
// written, for the fake host (demo and dev mode): the same steps, commands
// and closing line, with made-up output. Paths are shown as on a real
// install (state under /var/lib/diskyard); nothing is secret in it.
func DemoLog(e system.BackupConfig, rec Record) string {
	j := &Job{Entry: e, StateDir: "/var/lib/diskyard", Exec: demoExec{}}
	j.Entry.Repository = RedactURLPassword(e.Repository)
	c := e.Job
	host := c.Host
	if host == "" {
		host = e.Host
	}
	if host == "" {
		host = "nas"
	}
	var b strings.Builder
	at := rec.Started.Local()
	end := at.Add(time.Duration(rec.DurationSeconds) * time.Second)
	if rec.Finished != nil {
		end = rec.Finished.Local()
	}
	// The lines are spread over the run: most of the time goes to the
	// backup (or the check), the rest are a second or two each.
	line := func(format string, a ...any) {
		fmt.Fprintf(&b, "%s %s\n", at.Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
		at = at.Add(time.Second)
	}
	// jump moves the clock forward to t; never back, for a short run.
	jump := func(t time.Time) {
		if t.After(at) {
			at = t
		}
	}
	run := func(argv []string, out ...string) {
		prog := argv[0]
		if !filepath.IsAbs(prog) {
			prog = j.Exec.Path(prog)
		}
		line("$ %s", display(append([]string{prog}, argv[1:]...)))
		code := 0
		for _, o := range out {
			if n, ok := strings.CutPrefix(o, "exit "); ok {
				_, _ = fmt.Sscan(n, &code)
				continue
			}
			line("  %s", o)
		}
		line("  exit status %d", code)
	}
	srcs := j.sources()
	heartbeat := func() {
		if c.Heartbeat == nil {
			return
		}
		if rec.Kind == KindVerify && c.Heartbeat.VerifyEndpoint == "" && c.Heartbeat.VerifyURLEnv == "" {
			return
		}
		line("heartbeat sent to https://status.example.com")
	}
	line("%s of %s started (%s)", rec.Kind, e.Name, rec.Trigger)

	if rec.Kind == KindVerify {
		line("== prepare")
		line("== unlock")
		run(j.restic("unlock"), "successfully removed 0 locks")
		line("== check")
		v := c.Verify
		out := []string{"create exclusive lock for repository", "load indexes", "check all packs", "check snapshots, trees and blobs"}
		if v != nil && v.ReadDataSubset != "" {
			out = append(out, "read "+v.ReadDataSubset+" of the data packs")
		}
		out = append(out, "no errors were found")
		if v == nil {
			v = &system.JobVerify{}
		}
		run(j.checkArgs(), out...)
		jump(end.Add(-8 * time.Second))
		summary := "restic check passed."
		if v.RestoreSample && rec.SampledFile != "" {
			line("== sample")
			run(j.lsArgs(host))
			line("sample: %s (482113 bytes) from snapshot 5eed0006, one of 18234 candidates", rec.SampledFile)
			run(j.restoreArgs("5eed0006", rec.SampledFile), "restoring snapshot 5eed0006 to "+j.restoreDir(), "Summary: Restored 1 / 1 files/dirs (470.8 KiB / 470.8 KiB) in 0:01")
			line("restored %s intact (482113 bytes)", rec.SampledFile)
			summary = "restic check passed and " + rec.SampledFile + " was restored intact."
		}
		heartbeat()
		jump(end)
		line("finished: ok after %s. %s", (time.Duration(rec.DurationSeconds) * time.Second).String(), summary)
		return b.String()
	}

	line("== cleanup-leftovers")
	for _, s := range srcs {
		if s.Kind() == system.SourceLVM {
			run(lvsArgs(s), fmt.Sprintf("Failed to find logical volume \"%s/%s\"", s.vg, s.snap), "exit 5")
		}
	}
	line("== unlock")
	run(j.restic("unlock"), "successfully removed 0 locks")
	if len(c.Before) > 0 {
		line("== before")
		for _, h := range c.Before {
			run(h)
		}
	}
	if hasLVM(srcs) {
		line("== snapshot")
		for _, s := range srcs {
			if s.Kind() == system.SourceLVM {
				run(lvcreateArgs(s))
				run(lvchangeArgs(s))
				run(mountArgs(s))
			}
		}
	}
	for _, s := range srcs {
		if s.Kind() == system.SourcePull {
			line("== pull")
			_, from := system.SplitPull(s.Pull)
			run(rsyncArgs(s, from, j.Exec.Path("ssh")))
		}
	}
	line("== guard")
	for _, s := range srcs {
		if s.RequireContent {
			line("%s has content", s.dir)
		}
	}
	line("== backup")
	exit := "exit 0"
	var errLines []string
	if rec.State == StateWarning {
		exit = "exit 3"
		for _, f := range demoUnreadable {
			errLines = append(errLines, fmt.Sprintf(`{"message_type":"error","error":{"message":"open %s: permission denied"},"during":"archival","item":"%s"}`, f, f))
		}
	}
	sum := rec.Summary
	if sum == nil {
		sum = &Summary{}
	}
	out := append(errLines, fmt.Sprintf(`{"message_type":"summary","files_new":%d,"files_changed":%d,"files_unmodified":%d,"dirs_new":%d,"dirs_changed":%d,"data_added":%d,"data_added_packed":%d,"total_files_processed":%d,"total_bytes_processed":%d,"snapshot_id":"%s"}`,
		sum.FilesNew, sum.FilesChanged, sum.FilesUnmodified, sum.DirsNew, sum.DirsChanged, sum.DataAdded, sum.DataAddedPacked,
		sum.TotalFilesProcessed, sum.TotalBytesProcessed, rec.SnapshotID), exit)
	run(j.backupArgs(host), out...)
	if rec.State == StateWarning {
		line("warning: %s", rec.Error)
	}
	// The backup took most of the run; what follows takes the last minutes.
	jump(end.Add(-2 * time.Minute))
	if r := c.Retention; r != nil {
		line("== forget")
		run(j.forgetArgs(host), "Applying Policy: "+policyText(r), "remove 1 snapshots:", "[0:00] 100.00%  1 / 1 files deleted")
		if rec.Pruned {
			line("== prune")
			run(j.pruneArgs(), "loading indexes...", "searching used packs...", "collecting packs for deletion and repacking", "done")
		}
	}
	if len(c.After) > 0 {
		line("== after")
		for _, h := range c.After {
			run(h)
		}
	}
	if hasLVM(srcs) {
		line("== cleanup")
		for _, s := range srcs {
			if s.Kind() == system.SourceLVM {
				run(umountArgs(s))
				run(lvsArgs(s), s.snap)
				run(lvremoveArgs(s))
			}
		}
	}
	heartbeat()
	jump(end)
	switch rec.State {
	case StateWarning:
		line("finished with a warning: %s", rec.Error)
	case StateFailed:
		line("finished: failed at %s: %s", rec.Step, rec.Error)
	default:
		line("finished: ok after %s. Snapshot %s: %d new and %d changed files, %d bytes added.",
			(time.Duration(rec.DurationSeconds) * time.Second).String(), rec.SnapshotID, sum.FilesNew, sum.FilesChanged, sum.DataAdded)
	}
	return b.String()
}

// policyText is how restic forget sums up a retention policy.
func policyText(r *system.JobRetention) string {
	var parts []string
	for _, k := range []struct {
		n    int
		unit string
	}{{r.KeepLast, "latest"}, {r.KeepDaily, "daily"}, {r.KeepWeekly, "weekly"}, {r.KeepMonthly, "monthly"}, {r.KeepYearly, "yearly"}} {
		if k.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", k.n, k.unit))
		}
	}
	return "keep " + strings.Join(parts, ", ") + " snapshots"
}
