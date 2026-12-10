package mirror

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// rclone with --use-json-log writes one JSON object a line on stderr:
// {"level", "msg", "object", "size", "skipped", "stats", ...}. Lines that
// are not JSON (rclone's last "Failed to sync" line, a crash) are kept as
// plain text. The fields read here are the same in rclone 1.60 and 1.7x;
// the level of a dry run's "Skipped ..." line differs between them
// (warning, notice), so it is not looked at.

type logLine struct {
	Level   string     `json:"level"`
	Msg     string     `json:"msg"`
	Object  string     `json:"object"`
	Skipped string     `json:"skipped"`
	Size    *int64     `json:"size"`
	Stats   *statsJSON `json:"stats"`
}

type statsJSON struct {
	Bytes          int64    `json:"bytes"`
	TotalBytes     int64    `json:"totalBytes"`
	Transfers      int64    `json:"transfers"`
	TotalTransfers int64    `json:"totalTransfers"`
	Checks         int64    `json:"checks"`
	TotalChecks    int64    `json:"totalChecks"`
	Deletes        int64    `json:"deletes"`
	Errors         int64    `json:"errors"`
	Speed          float64  `json:"speed"`
	ETA            *float64 `json:"eta"`
}

// maxChanged bounds the names a dry run remembers to tell an update from a
// new file.
const maxChanged = 100000

// tally reads rclone's lines into a record's counts, progress and errors.
type tally struct {
	dry      bool
	counts   Counts
	changed  map[string]bool
	items    []Item
	more     int64
	stats    *statsJSON
	progress bool
	// errs are the distinct error messages, at most 5; errCount all.
	errs     []string
	errCount int
	// plain are the last non-JSON lines.
	plain []string
	// thresholdHits counts "--max-delete threshold reached" lines.
	thresholdHits int64
	// logged counts file lines written to the run's log.
	logged int
}

func newTally(dry bool) *tally { return &tally{dry: dry, changed: map[string]bool{}} }

// plainPrefix is the date and time rclone puts before a plain line.
var plainPrefix = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)

// maxLoggedFiles is how many file lines a run writes to its log.
const maxLoggedFiles = 200

func (t *tally) addItem(action, name string, size int64) {
	if len(t.items) < MaxItems {
		t.items = append(t.items, Item{Action: action, Name: name, Size: size})
		return
	}
	t.more++
}

// line takes one line of rclone's output. It returns what to write to the
// run's log, "" for nothing (progress, the dry run's debug lines, file lines
// past the first 200).
func (t *tally) line(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var l logLine
	if !strings.HasPrefix(s, "{") || json.Unmarshal([]byte(s), &l) != nil {
		p := plainPrefix.ReplaceAllString(s, "")
		t.plain = append(t.plain, p)
		if len(t.plain) > 5 {
			t.plain = t.plain[1:]
		}
		return p
	}
	if l.Stats != nil {
		t.stats, t.progress = l.Stats, true
		return ""
	}
	size := int64(0)
	if l.Size != nil {
		size = *l.Size
	}
	fileLine := func(what string) string {
		t.logged++
		if t.logged > maxLoggedFiles {
			if t.logged == maxLoggedFiles+1 {
				return "(further files are not listed in this log)"
			}
			return ""
		}
		return what + ": " + l.Object
	}
	switch {
	case l.Skipped == "copy" || strings.HasPrefix(l.Msg, "Skipped copy"):
		if t.changed[l.Object] {
			delete(t.changed, l.Object)
			t.counts.Updated++
			t.addItem("update", l.Object, size)
		} else {
			t.counts.New++
			t.addItem("copy", l.Object, size)
		}
		t.counts.Bytes += size
		return ""
	case l.Skipped == "delete" || strings.HasPrefix(l.Msg, "Skipped delete"):
		t.counts.Deleted++
		t.addItem("delete", l.Object, size)
		return ""
	case l.Level == "debug":
		if l.Object != "" && (strings.HasPrefix(l.Msg, "Sizes differ") || strings.HasPrefix(l.Msg, "Modification times differ") ||
			strings.Contains(l.Msg, "hashes differ")) && len(t.changed) < maxChanged {
			t.changed[l.Object] = true
		}
		return ""
	case l.Msg == "Copied (new)":
		t.counts.New++
		return fileLine("copied")
	case strings.HasPrefix(l.Msg, "Copied (replaced existing)"):
		t.counts.Updated++
		return fileLine("updated")
	case l.Msg == "Deleted" && l.Object != "":
		t.counts.Deleted++
		return fileLine("deleted")
	case strings.Contains(l.Msg, "--max-delete threshold reached"):
		t.thresholdHits++
		t.countError("--max-delete threshold reached")
		return ""
	case l.Level == "error" || l.Level == "critical":
		msg := l.Msg
		if l.Object != "" {
			msg = l.Object + ": " + msg
		}
		t.countError(msg)
		return "error: " + msg
	case l.Level == "info":
		return ""
	}
	if l.Object != "" {
		return l.Object + ": " + l.Msg
	}
	return l.Msg
}

func (t *tally) countError(msg string) {
	t.errCount++
	for _, e := range t.errs {
		if e == msg {
			return
		}
	}
	if len(t.errs) < 5 {
		t.errs = append(t.errs, msg)
	}
}

// errorText is rclone's errors reduced to the lines that matter: the
// distinct error messages (at most three), how many more, and its last
// plain line ("Failed to sync with 5 errors: ...").
func (t *tally) errorText() string {
	var parts []string
	shown := t.errs
	if len(shown) > 3 {
		shown = shown[:3]
	}
	for _, e := range shown {
		parts = append(parts, strings.TrimSuffix(e, "."))
	}
	if n := t.errCount - len(shown); n > 0 && len(shown) > 0 {
		parts = append(parts, fmt.Sprintf("%d more error lines in the log", n))
	}
	if len(t.plain) > 0 {
		last := t.plain[len(t.plain)-1]
		dup := false
		for _, p := range parts {
			if strings.Contains(last, p) {
				dup = true
			}
		}
		if !dup {
			parts = append(parts, strings.TrimSuffix(last, "."))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "; ") + "."
}

// currentProgress is the last stats line as a Progress.
func (t *tally) currentProgress() *Progress {
	s := t.stats
	if s == nil {
		return nil
	}
	p := &Progress{Bytes: s.Bytes, TotalBytes: s.TotalBytes, Transfers: s.Transfers, TotalTransfers: s.TotalTransfers,
		Checks: s.Checks, TotalChecks: s.TotalChecks, Deletes: s.Deletes, SpeedBytes: s.Speed}
	if s.ETA != nil {
		e := int64(*s.ETA)
		p.ETASeconds = &e
	}
	if s.TotalBytes > 0 {
		pc := float64(s.Bytes) * 100 / float64(s.TotalBytes)
		if pc > 100 {
			pc = 100
		}
		p.Percent = &pc
	}
	return p
}
