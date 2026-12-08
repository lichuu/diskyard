package maint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"diskyard/internal/system"
)

func (t *Task) mdAttr(attr string) (string, error) { return system.ReadMDAttr(t.Root, t.Name, attr) }

var (
	mdstatArrayRe = regexp.MustCompile(`^md[A-Za-z0-9_]* :`)
	mdstatCheckRe = regexp.MustCompile(`\bcheck\s*=\s*([0-9]{1,3}(?:\.[0-9]{1,3})?)%`)
)

// mdPercent is how far the running check is. /proc/mdstat's "check =
// 12.3%" comes first: it moves with every block. sync_completed is the
// fallback; the kernel moves it on only in large steps (a sixteenth of the
// array), so a small or slow array would sit at 0% for a long time.
func (t *Task) mdPercent() *float64 {
	if p, ok := mdstatPercent(t.readMdstat(), t.Name); ok {
		return &p
	}
	if s, err := t.mdAttr("sync_completed"); err == nil {
		if p, ok := parseSyncCompleted(s); ok {
			return &p
		}
	}
	return nil
}

func (t *Task) readMdstat() string {
	f, err := os.Open(t.hostPath("/proc/mdstat"))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }() // read only
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	return string(b)
}

// mdstatPercent finds the check percent in name's block of /proc/mdstat.
func mdstatPercent(mdstat, name string) (float64, bool) {
	in := false
	for _, line := range strings.Split(mdstat, "\n") {
		if mdstatArrayRe.MatchString(line) {
			in = strings.HasPrefix(line, name+" :")
			continue
		}
		if !in {
			continue
		}
		if strings.TrimSpace(line) == "" {
			in = false
			continue
		}
		if m := mdstatCheckRe.FindStringSubmatch(line); m != nil {
			p, err := strconv.ParseFloat(m[1], 64)
			if err == nil && p >= 0 && p <= 100 {
				return p, true
			}
		}
	}
	return 0, false
}

// mdCheck writes check to sync_action, follows sync_action and
// sync_completed until the array is idle again, and reads mismatch_cnt.
// It never writes repair. A stop writes idle.
func (t *Task) mdCheck(ctx context.Context, r *run) {
	r.progress("checking", nil)
	level, err := t.mdAttr("level")
	if errors.Is(err, system.ErrNoMDAttr) {
		r.end(OutcomeFailed, fmt.Sprintf("Check failed: there is no md array %s on this host; cat /proc/mdstat lists them.", t.Name))
		return
	}
	if err != nil {
		r.end(OutcomeFailed, "Check failed: could not read the array's level: "+err.Error())
		return
	}
	action, err := t.mdAttr("sync_action")
	if errors.Is(err, system.ErrNoMDAttr) || level == "raid0" || level == "linear" {
		r.end(OutcomeRefused, fmt.Sprintf("Check refused: %s is %s, which has no redundancy to check.", t.Name, level))
		return
	}
	if err != nil {
		r.end(OutcomeFailed, "Check failed: could not read sync_action: "+err.Error())
		return
	}
	if state, err := t.mdAttr("array_state"); err == nil && (state == "inactive" || state == "clear" || state == "suspended") {
		r.end(OutcomeRefused, fmt.Sprintf("Check refused: %s is not running (array_state %s); assemble it first.", t.Name, state))
		return
	}
	if d, err := t.mdAttr("degraded"); err == nil && d != "0" {
		r.end(OutcomeRefused, fmt.Sprintf("Check refused: %s is degraded (%s missing); replace the failed member and let it rebuild first.", t.Name, plural(atoi(d), "member", "members")))
		return
	}
	switch action {
	case "idle":
	case "check", "repair":
		r.end(OutcomeRefused, fmt.Sprintf("Check refused: a %s of %s started outside diskyard is already running; let it finish, or stop it by writing idle to /sys/block/%s/md/sync_action.", action, t.Name, t.Name))
		return
	case "resync", "recover", "reshape":
		r.end(OutcomeRefused, fmt.Sprintf("Check refused: %s is busy with a %s; start the check when it has finished.", t.Name, action))
		return
	default:
		r.end(OutcomeRefused, fmt.Sprintf("Check refused: %s is %s (sync_action); start the check when it is idle.", t.Name, action))
		return
	}
	r.log.Line("writing check to /sys/block/%s/md/sync_action", t.Name)
	if err := system.WriteMDSyncAction(t.Root, t.Name, "check"); err != nil {
		r.end(OutcomeFailed, "Check failed: "+err.Error())
		return
	}
	r.progress("checking", nil)
	// Reading sysfs and mdstat costs nothing, so the check is followed
	// closely (every 5 s by default).
	delay := t.poll() / 6
	for {
		action, err := t.mdAttr("sync_action")
		if err != nil {
			r.end(OutcomeFailed, "Check failed: could not read sync_action: "+err.Error()+"; the check may still be running.")
			return
		}
		if action == "idle" {
			break
		}
		if action != "check" {
			r.end(OutcomeFailed, fmt.Sprintf("Check failed: %s started a %s while it was being checked; look at cat /proc/mdstat and the kernel log.", t.Name, action))
			return
		}
		r.progress("checking", t.mdPercent())
		if !wait(ctx, delay) {
			if p := t.mdPercent(); p != nil {
				r.progress("checking", p)
			}
			r.log.Line("stopping: writing idle to /sys/block/%s/md/sync_action", t.Name)
			at := ""
			if r.rec.Percent != nil {
				at = fmt.Sprintf(" at %.0f%%", *r.rec.Percent)
			}
			if err := system.WriteMDSyncAction(t.Root, t.Name, "idle"); err != nil {
				r.end(OutcomeFailed, "Check was asked to stop, but "+err.Error()+"; it may still be running.")
				return
			}
			r.end(OutcomeStopped, fmt.Sprintf("Check stopped%s; start it again to check the whole array.", at))
			return
		}
	}
	if d, err := t.mdAttr("degraded"); err == nil && d != "0" {
		r.end(OutcomeFailed, fmt.Sprintf("Check failed: %s became degraded during the check; replace the failed member (cat /proc/mdstat).", t.Name))
		return
	}
	cnt, err := t.mdAttr("mismatch_cnt")
	n, perr := strconv.ParseInt(cnt, 10, 64)
	if err != nil || perr != nil || n < 0 {
		r.end(OutcomeFailed, fmt.Sprintf("Check finished, but mismatch_cnt could not be read (%q).", cnt))
		return
	}
	r.rec.Step = "finished"
	r.rec.Numbers = &Numbers{MismatchCount: &n}
	if n == 0 {
		r.end(OutcomeOK, "Check finished: no mismatched sectors.")
		return
	}
	r.end(OutcomeErrors, mismatchSentence(n, level))
}

// mismatchSentence says what a mismatch count means on that level.
func mismatchSentence(n int64, level string) string {
	head := fmt.Sprintf("Check finished: %s", plural(n, "mismatched sector", "mismatched sectors"))
	switch level {
	case "raid1", "raid10":
		return head + fmt.Sprintf("; on %s this can be harmless (swap, or a write cut short), so check again and look closer if the count grows. diskyard never repairs.", level)
	case "raid4", "raid5", "raid6":
		return head + fmt.Sprintf("; on %s parity disagrees with the data, so check the members' SMART health and the kernel log before you repair. diskyard never repairs.", level)
	}
	return head + "; check the members' SMART health and the kernel log. diskyard never repairs."
}

func atoi(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}
