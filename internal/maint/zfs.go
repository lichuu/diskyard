package maint

import (
	"context"
	"fmt"
	"strings"
	"time"

	"diskyard/internal/storage"
)

// zfsScrub starts a scrub (or resumes a paused one) and follows it with
// zpool status -p until it ends. A stop runs zpool scrub -s.
func (t *Task) zfsScrub(ctx context.Context, r *run) {
	zpool := t.Exec.Path("zpool")
	if zpool == "" {
		r.end(OutcomeFailed, "Scrub failed: zpool is not installed.")
		return
	}
	r.progress("checking", nil)
	st, err := t.zfsStatus(ctx, r, zpool)
	if err != nil {
		r.end(OutcomeFailed, "Scrub failed: "+err.Error())
		return
	}
	switch {
	case !st.Found:
		r.end(OutcomeFailed, fmt.Sprintf("Scrub failed: zpool does not know a pool named %s; check that it is imported.", t.Name))
		return
	case st.State == "FAULTED" || st.State == "UNAVAIL" || st.State == "SUSPENDED":
		r.end(OutcomeRefused, fmt.Sprintf("Scrub refused: %s is %s; bring the pool back first (zpool status %s says what is wrong).", t.Name, st.State, t.Name))
		return
	case st.InProgress && st.Kind == "rebuild":
		r.end(OutcomeRefused, fmt.Sprintf("Scrub refused: %s is resilvering; start the scrub when the resilver has finished.", t.Name))
		return
	case st.InProgress && !st.Paused:
		r.end(OutcomeRefused, fmt.Sprintf("Scrub refused: a scrub of %s started outside diskyard is already running; let it finish, or stop it with zpool scrub -s %s.", t.Name, t.Name))
		return
	}
	resumed := st.InProgress && st.Paused
	code, _, stderr, err := t.output(ctx, r, zpool, "scrub", t.Name)
	if err != nil || code != 0 {
		msg := stderr
		if err != nil {
			msg = err.Error()
		}
		r.end(OutcomeFailed, fmt.Sprintf("Scrub failed: zpool scrub %s did not start it: %s", t.Name, firstLine(msg)))
		return
	}
	if resumed {
		r.log.Line("resumed the paused scrub")
	}
	r.progress("scrubbing", nil)
	started := r.rec.Started.Add(-5 * time.Second)
	misses := 0
	delay := t.poll() / 6
	for {
		if !wait(ctx, delay) {
			t.zfsStop(ctx, r, zpool)
			return
		}
		delay = t.poll() / 3 // zpool status every 10 s by default
		st, err := t.zfsStatus(ctx, r, zpool)
		if err != nil || !st.Found {
			misses++
			if misses >= 10 {
				r.end(OutcomeFailed, fmt.Sprintf("Scrub failed: diskyard could not read zpool status %s ten times in a row; the scrub may still be running (zpool status %s).", t.Name, t.Name))
				return
			}
			continue
		}
		misses = 0
		switch {
		case st.InProgress && st.Kind == "rebuild":
			r.progress("waiting for a resilver", nil)
		case st.InProgress && st.Paused:
			r.progress("paused", st.Percent)
		case st.InProgress:
			r.progress("scrubbing", st.Percent)
		case st.Canceled:
			r.end(OutcomeStopped, fmt.Sprintf("Scrub stopped outside diskyard (zpool scrub -s %s); start it again to check the whole pool.", t.Name))
			return
		case st.Kind == "scrub" && !st.Finished.IsZero() && !st.Finished.Before(started):
			t.zfsResult(r, st)
			return
		}
	}
}

func (t *Task) zfsResult(r *run, st storage.ZFSScan) {
	r.rec.Numbers = &Numbers{Errors: st.Errors, RepairedBytes: st.Repaired}
	r.rec.Step = "finished"
	n := int64(0)
	if st.Errors != nil {
		n = *st.Errors
	}
	if n > 0 {
		r.end(OutcomeErrors, fmt.Sprintf("Scrub finished: %s found. zpool status -v %s lists the affected files; check the disks' SMART health.", plural(n, "error", "errors"), t.Name))
		return
	}
	if st.DataErrors != nil && *st.DataErrors > 0 {
		r.end(OutcomeErrors, fmt.Sprintf("Scrub finished, but %s has %s. zpool status -v %s lists the affected files.", t.Name, plural(*st.DataErrors, "data error", "data errors"), t.Name))
		return
	}
	if st.Repaired != nil && *st.Repaired > 0 {
		r.end(OutcomeErrors, fmt.Sprintf("Scrub finished: it found damaged data and repaired %s of it from the pool's redundancy. zpool status %s shows which disk had the errors; check its SMART health and cables, then clear the counts with zpool clear %s.", sizeText(*st.Repaired), t.Name, t.Name))
		return
	}
	r.end(OutcomeOK, "Scrub finished: no errors.")
}

// sizeText is a byte count in 1024-based units, as zpool prints them.
func sizeText(n int64) string {
	f, unit := float64(n), "B"
	for _, u := range []string{"K", "M", "G", "T", "P"} {
		if f < 1024 {
			break
		}
		f, unit = f/1024, u
	}
	if unit == "B" {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %siB", f, unit)
}

func (t *Task) zfsStatus(ctx context.Context, r *run, zpool string) (storage.ZFSScan, error) {
	code, out, stderr, err := t.output(ctx, r, zpool, "status", "-p", t.Name)
	if err != nil {
		return storage.ZFSScan{}, err
	}
	if code != 0 {
		if strings.Contains(stderr, "no such pool") {
			return storage.ZFSScan{}, nil
		}
		return storage.ZFSScan{}, fmt.Errorf("zpool status %s exited with status %d: %s", t.Name, code, firstLine(stderr))
	}
	return storage.ParseZFSScan(out, t.Name, time.Local), nil
}

func (t *Task) zfsStop(ctx context.Context, r *run, zpool string) {
	cctx, cancel := cleanup(ctx)
	defer cancel()
	r.log.Line("stopping: zpool scrub -s %s", t.Name)
	code, _, stderr, err := t.output(cctx, r, zpool, "scrub", "-s", t.Name)
	pct := ""
	if r.rec.Percent != nil {
		pct = fmt.Sprintf(" at %.0f%%", *r.rec.Percent)
	}
	if err != nil || code != 0 {
		msg := stderr
		if err != nil {
			msg = err.Error()
		}
		r.end(OutcomeFailed, fmt.Sprintf("Scrub was asked to stop, but zpool scrub -s %s failed: %s; it may still be running.", t.Name, firstLine(msg)))
		return
	}
	r.end(OutcomeStopped, fmt.Sprintf("Scrub stopped%s; start it again to check the whole pool.", pct))
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "it gave no reason"
	}
	return cutLine(s, 300)
}
