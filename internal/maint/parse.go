package maint

import (
	"regexp"
	"strconv"
	"strings"
)

// The formats below are SnapRAID's own (v12; cmdline/scan.c, sync.c,
// scrub.c, state.c): the summary lines are "%8u <word>", the progress bar
// "%u%%, %u MB, ..." ending in a carriage return, and steps are announced
// as "Scanning...", "Syncing..." and so on. Every reader takes the last
// value it sees, so a file name that happens to look like a summary line
// cannot outvote the real summary printed at the end.

var (
	summaryRe  = regexp.MustCompile(`^\s*([0-9]{1,15}) (equal|added|removed|updated|moved|copied|restored|file errors|io errors|data errors)$`)
	progressRe = regexp.MustCompile(`^\s*([0-9]{1,3})%(?:, [0-9]+ MB| completed, [0-9]+ MB accessed)`)
)

// DiffSummary is what snapraid diff printed.
type DiffSummary struct {
	Counts map[string]int64
	// NoDifferences and Differences are its last line.
	NoDifferences bool
	Differences   bool
	// AllMissing is SnapRAID's warning that every file once on a disk is
	// missing or rewritten (a disk that is not mounted). diskyard never
	// passes --force-empty, so this always refuses a sync.
	AllMissing bool
	// Warning is the start of that warning, naming the disks.
	Warning string
}

// Line reads one line of diff's output (stdout or stderr).
func (d *DiffSummary) Line(s string) {
	s = strings.TrimRight(s, " \t")
	if m := summaryRe.FindStringSubmatch(s); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			if d.Counts == nil {
				d.Counts = map[string]int64{}
			}
			d.Counts[m[2]] = n
		}
		return
	}
	switch {
	case s == "No differences":
		d.NoDifferences, d.Differences = true, false
	case s == "There are differences!":
		d.Differences, d.NoDifferences = true, false
	case strings.HasPrefix(s, "WARNING! All the files previously present in disk"):
		d.Warning = cutLine(strings.TrimPrefix(s, "WARNING! "), 300)
	case strings.HasPrefix(s, "are now missing or have been rewritten"):
		d.AllMissing = true
	}
}

// Complete reports whether all seven totals were printed: a diff cut short
// is not read as "nothing changed".
func (d *DiffSummary) Complete() bool {
	for _, k := range []string{"equal", "added", "removed", "updated", "moved", "copied", "restored"} {
		if _, ok := d.Counts[k]; !ok {
			return false
		}
	}
	return d.NoDifferences || d.Differences
}

func (d *DiffSummary) get(k string) *int64 {
	if n, ok := d.Counts[k]; ok {
		return &n
	}
	return nil
}

// Numbers are the diff's totals for the record.
func (d *DiffSummary) Numbers() *Numbers {
	return &Numbers{Equal: d.get("equal"), Added: d.get("added"), Removed: d.get("removed"),
		Updated: d.get("updated"), Moved: d.get("moved"), Copied: d.get("copied"), Restored: d.get("restored")}
}

// RunSummary is what a snapraid sync or scrub printed.
type RunSummary struct {
	FileErrors, IOErrors, DataErrors *int64
	EverythingOK                     bool
	NothingToDo                      bool
	// Interrupted: snapraid stopped on a signal ("Stopping for
	// interruption at block N").
	Interrupted bool
	Percent     *float64
	Step        string
}

// steps maps SnapRAID's announcements to diskyard's step names.
var steps = []struct{ prefix, step string }{
	{"Loading state from", "loading state"},
	{"Scanning", "scanning"},
	{"Comparing", "scanning"},
	{"Hashing", "hashing"},
	{"Resizing", "resizing"},
	{"Selecting", "selecting"},
	{"Syncing", "syncing"},
	{"Scrubbing", "scrubbing"},
	{"Autosaving", "saving state"},
	{"Saving state to", "saving state"},
	{"Verifying", "verifying"},
}

// Line reads one line; changed says the step or the whole percent moved.
func (r *RunSummary) Line(s string) (changed bool) {
	s = strings.TrimRight(s, " \t")
	if m := progressRe.FindStringSubmatch(s); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n <= 100 {
			f := float64(n)
			changed = r.Percent == nil || *r.Percent != f
			r.Percent = &f
		}
		return changed
	}
	if m := summaryRe.FindStringSubmatch(s); m != nil {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return false
		}
		switch m[2] {
		case "file errors":
			r.FileErrors = &n
		case "io errors":
			r.IOErrors = &n
		case "data errors":
			r.DataErrors = &n
		}
		return false
	}
	switch {
	case s == "Everything OK":
		r.EverythingOK = true
		return false
	case s == "Nothing to do":
		r.NothingToDo = true
		return false
	case strings.HasPrefix(s, "Stopping for interruption") || s == "Not starting for interruption":
		r.Interrupted = true
		return false
	}
	for _, st := range steps {
		if strings.HasPrefix(s, st.prefix) {
			changed = r.Step != st.step
			r.Step = st.step
			if st.step == "syncing" || st.step == "scrubbing" {
				r.Percent = nil
			}
			return changed
		}
	}
	return false
}

// ErrorCount is the errors reported, 0 when none were; known says snapraid
// printed the counts.
func (r *RunSummary) ErrorCount() (n int64, known bool) {
	for _, p := range []*int64{r.FileErrors, r.IOErrors, r.DataErrors} {
		if p != nil {
			n += *p
			known = true
		}
	}
	return n, known
}

// parseSyncCompleted reads md's sync_completed, "N / M" in sectors, or
// "none" or "delayed"; ok is false unless it is a fraction.
func parseSyncCompleted(s string) (percent float64, ok bool) {
	a, b, found := strings.Cut(strings.TrimSpace(s), "/")
	if !found {
		return 0, false
	}
	n, err1 := strconv.ParseUint(strings.TrimSpace(a), 10, 64)
	m, err2 := strconv.ParseUint(strings.TrimSpace(b), 10, 64)
	if err1 != nil || err2 != nil || m == 0 || n > m {
		return 0, false
	}
	return float64(n) * 100 / float64(m), true
}

func cutLine(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

// snapraidConf is what diskyard reads of /etc/snapraid.conf.
type snapraidConf struct {
	content []string
	parity  []string
	data    []snapraidDisk
}

type snapraidDisk struct{ name, dir string }

// parseSnapraidConf reads the content, parity and data (or disk) lines.
func parseSnapraidConf(text string) snapraidConf {
	var c snapraidConf
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		switch {
		case f[0] == "content":
			c.content = append(c.content, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "content")))
		case f[0] == "parity" || f[0] == "z-parity" || (strings.HasSuffix(f[0], "-parity") && len(f[0]) == 8 && f[0][0] >= '2' && f[0][0] <= '6'):
			c.parity = append(c.parity, f[1])
		case (f[0] == "data" || f[0] == "disk") && len(f) >= 3:
			rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), f[0]))
			rest = strings.TrimSpace(strings.TrimPrefix(rest, f[1]))
			c.data = append(c.data, snapraidDisk{name: f[1], dir: rest})
		}
	}
	return c
}
