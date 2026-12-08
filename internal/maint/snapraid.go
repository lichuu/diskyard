package maint

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/system"
)

// snapraidStopGrace is how long snapraid has to save its state after
// SIGTERM ("Stopping for interruption"). The unit's TimeoutStopSec is
// longer.
const snapraidStopGrace = 9 * time.Minute

// snapraidGuard checks what must be true before SnapRAID touches parity:
// the configuration reads, every data disk is mounted, and the content
// files are all there, or none are (the first sync). It returns the
// refusal sentence, or "" when all is well.
func (t *Task) snapraidGuard(r *run, label string) string {
	data, err := os.ReadFile(t.hostPath(system.SnapRAIDConf))
	if err != nil {
		return fmt.Sprintf("%s refused: could not read %s: %s.", label, system.SnapRAIDConf, scrubErr(t.Root, err))
	}
	conf := parseSnapraidConf(string(data))
	if len(conf.data) == 0 || len(conf.content) == 0 || len(conf.parity) == 0 {
		return fmt.Sprintf("%s refused: %s lists no data disk, content file or parity; fix the configuration first.", label, system.SnapRAIDConf)
	}
	same := t.SameDevice
	if same == nil {
		same = sameDevice
	}
	for _, d := range conf.data {
		dir := filepath.Clean(d.dir)
		fi, err := os.Stat(t.hostPath(dir))
		if err != nil || !fi.IsDir() {
			return fmt.Sprintf("%s refused: data disk %s (%s) is not there; mount it and start the %s again.", label, d.name, dir, strings.ToLower(label))
		}
		// A disk that is not mounted leaves an empty directory on the
		// filesystem below it. Walk up to the mount point's parent.
		mount := dir
		for mount != "/" {
			parent := filepath.Dir(mount)
			s, err := same(t.hostPath(mount), t.hostPath(parent))
			if err != nil {
				return fmt.Sprintf("%s refused: could not check that data disk %s (%s) is mounted: %s.", label, d.name, dir, scrubErr(t.Root, err))
			}
			if !s {
				break
			}
			mount = parent
		}
		if mount == "/" {
			return fmt.Sprintf("%s refused: data disk %s (%s) is not mounted (it is on the root filesystem); mount it and start the %s again.", label, d.name, dir, strings.ToLower(label))
		}
	}
	var have, missing []string
	for _, c := range conf.content {
		c = filepath.Clean(c)
		if !exists(t.hostPath(filepath.Dir(c))) {
			return fmt.Sprintf("%s refused: the directory of content file %s is not there; mount its disk and start the %s again.", label, c, strings.ToLower(label))
		}
		if exists(t.hostPath(c)) {
			have = append(have, c)
		} else {
			missing = append(missing, c)
		}
	}
	if len(have) == 0 {
		if label == "Sync" {
			r.log.Line("no content file yet: this is the first sync")
			return ""
		}
		return "Scrub refused: there is no content file yet; run a sync first."
	}
	if len(missing) > 0 {
		return fmt.Sprintf("%s refused: content file %s is missing while %s is there; mount its disk, or if the disk was replaced copy a content file there, then start the %s again.", label, missing[0], have[0], strings.ToLower(label))
	}
	return ""
}

func scrubErr(root string, err error) string {
	if root == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), root, "")
}

// snapraid runs one snapraid command, feeding each line of its output to
// fn and logging stderr. The progress bar ends in carriage returns.
func (t *Task) snapraid(ctx context.Context, r *run, fn func(string), args ...string) (int, error) {
	program := t.Exec.Path("snapraid")
	all := append([]string{"-c", system.SnapRAIDConf}, args...)
	r.log.Line("running snapraid %s", strings.Join(all, " "))
	return t.Exec.Run(ctx, system.JobCommand{Program: program, Args: all, SplitCR: true, StopGrace: snapraidStopGrace,
		Stdout: func(s string) {
			if !progressRe.MatchString(s) {
				r.log.Line("%s", s)
			}
			fn(s)
		},
		Stderr: func(s string) {
			r.log.Line("snapraid: %s", s)
			fn(s)
		}})
}

// snapraidSync runs the guards, snapraid diff and its limits, then the
// sync.
func (t *Task) snapraidSync(ctx context.Context, r *run) {
	if t.Exec.Path("snapraid") == "" {
		r.end(OutcomeFailed, "Sync failed: snapraid is not installed.")
		return
	}
	r.progress("checking", nil)
	if msg := t.snapraidGuard(r, "Sync"); msg != "" {
		r.end(OutcomeRefused, msg)
		return
	}
	r.progress("diff", nil)
	var d DiffSummary
	code, err := t.snapraid(ctx, r, d.Line, "diff")
	if ctx.Err() != nil {
		r.end(OutcomeStopped, "Sync stopped before it started; parity was not changed.")
		return
	}
	if err != nil {
		r.end(OutcomeFailed, "Sync failed: snapraid diff did not run: "+err.Error()+".")
		return
	}
	if d.AllMissing {
		what := "every file once on a data disk is missing or rewritten"
		if d.Warning != "" {
			what = d.Warning + " are now missing or have been rewritten"
		}
		r.rec.Numbers = d.Numbers()
		r.end(OutcomeRefused, fmt.Sprintf("Sync refused: %s, which usually means a disk is not mounted. Mount it and start the sync again; diskyard never syncs past this.", what))
		return
	}
	if code != 0 && code != 2 {
		r.end(OutcomeFailed, fmt.Sprintf("Sync failed: snapraid diff exited with status %d; read the log.", code))
		return
	}
	if !d.Complete() {
		r.end(OutcomeFailed, "Sync failed: snapraid diff did not print its summary; read the log.")
		return
	}
	r.rec.Numbers = d.Numbers()
	if code == 0 || d.NoDifferences {
		r.rec.Step = "finished"
		r.end(OutcomeOK, "Sync finished: nothing changed since the last sync.")
		return
	}
	removed, updated := d.Counts["removed"], d.Counts["updated"]
	maxDel, maxUpd := int64(t.Entry.Deleted()), int64(t.Entry.Updated())
	var over string
	switch {
	case removed > maxDel:
		over = fmt.Sprintf("%s would be removed from parity, more than the %d allowed", plural(removed, "file", "files"), maxDel)
	case updated > maxUpd:
		over = fmt.Sprintf("%s would be updated in parity, more than the %d allowed", plural(updated, "file", "files"), maxUpd)
	}
	if over != "" {
		if !r.rec.Force {
			r.end(OutcomeRefused, "Sync refused: "+over+". If that is expected, start the sync by hand and choose to sync anyway.")
			return
		}
		r.log.Line("sync anyway: %s", over)
	}
	r.progress("syncing", nil)
	var s RunSummary
	code, err = t.snapraid(ctx, r, func(line string) {
		if s.Line(line) {
			step := s.Step
			if step == "" {
				step = "syncing"
			}
			r.progress(step, s.Percent)
		}
	}, "sync")
	t.snapraidResult(ctx, r, "Sync", &s, code, err)
}

// snapraidScrub runs the guards, then snapraid scrub -p -o.
func (t *Task) snapraidScrub(ctx context.Context, r *run) {
	if t.Exec.Path("snapraid") == "" {
		r.end(OutcomeFailed, "Scrub failed: snapraid is not installed.")
		return
	}
	r.progress("checking", nil)
	if msg := t.snapraidGuard(r, "Scrub"); msg != "" {
		r.end(OutcomeRefused, msg)
		return
	}
	r.progress("scrubbing", nil)
	var s RunSummary
	code, err := t.snapraid(ctx, r, func(line string) {
		if s.Line(line) {
			step := s.Step
			if step == "" {
				step = "scrubbing"
			}
			r.progress(step, s.Percent)
		}
	}, "scrub", "-p", strconv.Itoa(t.Entry.Percent()), "-o", strconv.Itoa(t.Entry.OlderThanDays()))
	t.snapraidResult(ctx, r, "Scrub", &s, code, err)
}

func (t *Task) snapraidResult(ctx context.Context, r *run, label string, s *RunSummary, code int, err error) {
	if n, known := s.ErrorCount(); known {
		r.rec.Numbers = mergeNumbers(r.rec.Numbers, &Numbers{FileErrors: s.FileErrors, IOErrors: s.IOErrors, DataErrors: s.DataErrors})
		if n > 0 {
			r.rec.Step = "finished"
			r.end(OutcomeErrors, fmt.Sprintf("%s finished with errors: %s, %s and %s. snapraid status lists the bad blocks; check the disks' SMART health before running snapraid fix.",
				label, plural(deref(s.FileErrors), "file error", "file errors"), plural(deref(s.IOErrors), "I/O error", "I/O errors"), plural(deref(s.DataErrors), "data error", "data errors")))
			return
		}
	}
	switch {
	case ctx.Err() != nil || s.Interrupted:
		r.end(OutcomeStopped, fmt.Sprintf("%s stopped; SnapRAID saved what it had done. Start it again to finish.", label))
	case err != nil:
		r.end(OutcomeFailed, fmt.Sprintf("%s failed: %s.", label, err.Error()))
	case code != 0:
		r.end(OutcomeFailed, fmt.Sprintf("%s failed: snapraid exited with status %d; read the log.", label, code))
	case s.NothingToDo:
		r.rec.Step = "finished"
		if label == "Sync" {
			r.end(OutcomeOK, "Sync finished: nothing to do.")
		} else {
			r.end(OutcomeOK, "Scrub finished: nothing was due for a scrub.")
		}
	default:
		r.rec.Step = "finished"
		r.end(OutcomeOK, label+" finished: no errors.")
	}
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func mergeNumbers(a, b *Numbers) *Numbers {
	if a == nil {
		return b
	}
	c := *a
	c.FileErrors, c.IOErrors, c.DataErrors = b.FileErrors, b.IOErrors, b.DataErrors
	return &c
}
