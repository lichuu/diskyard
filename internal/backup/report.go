package backup

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// States of a backup.
const (
	StateOK      = "ok"
	StateStale   = "stale"
	StateFailed  = "failed"
	StateNever   = "never"   // the repository was read and holds no snapshots
	StateUnknown = "unknown" // not checked yet, or the tool is not installed
)

// Snapshot is the newest snapshot in a repository.
type Snapshot struct {
	// ID is short: restic's short id, the first 8 characters of a borg
	// archive id or a kopia snapshot (manifest) id, or type/id/time for
	// Proxmox Backup Server.
	ID   string    `json:"id"`
	Time time.Time `json:"time"`
	// Host is the machine the snapshot was taken on: restic's hostname,
	// kopia's source host, the backup id for Proxmox Backup Server, empty
	// for borg (its listing does not include it).
	Host string `json:"host"`
	// Paths are the directories the snapshot holds (restic), or for kopia,
	// which snapshots one directory at a time, the directories backed up in
	// the same window as the newest snapshot (see parseKopia). It is empty
	// for borg and Proxmox Backup Server.
	Paths []string `json:"paths"`
	// SizeBytes is the size of the data backed up, when the tool says.
	SizeBytes *int64 `json:"sizeBytes"`

	// full is every id the tool gave for the snapshot, untruncated and one
	// per line, so redaction sees a secret whole before ID is shortened
	// (Prober.Check). Never shown.
	full string
}

// Status is the state of one configured backup.
type Status struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Repository string `json:"repository"`
	State      string `json:"state"`
	// Summary is one plain sentence for a person.
	Summary      string    `json:"summary"`
	LastSnapshot *Snapshot `json:"lastSnapshot"`
	// SnapshotCount counts snapshots in the repository; for borg, among the
	// newest 50 only, as that is all diskyard lists.
	SnapshotCount int `json:"snapshotCount"`
	MaxAgeHours   int `json:"maxAgeHours"`
	// CoverageKnown is true when LastSnapshot.Paths says what the backup
	// covers (restic, kopia). Covering never names a backup where it is
	// false.
	CoverageKnown bool       `json:"coverageKnown"`
	CheckedAt     *time.Time `json:"checkedAt"`
	Error         string     `json:"error"`

	// missingTool is set when the state is unknown because the tool is not
	// installed.
	missingTool string
}

// Report is the state of every configured backup, in config order.
type Report struct {
	Backups []Status `json:"backups"`
	// Checking is true while a check is running; entries are replaced one
	// by one as each backup finishes.
	Checking bool `json:"checking"`
}

// Problem is something about a backup a person should act on.
type Problem struct {
	// Key is stable for as long as the problem lasts, for example
	// "backup:offsite:stale".
	Key     string `json:"key"`
	Message string `json:"message"`
}

// Problems lists stale, failed and never-run backups, and backups that
// cannot be checked because their tool is not installed (key
// "backup:<name>:unchecked"; the state stays unknown). A backup not checked
// yet is not a problem.
func (r Report) Problems() []Problem {
	var out []Problem
	for _, s := range r.Backups {
		var msg string
		if s.State == StateUnknown && s.missingTool != "" {
			out = append(out, Problem{Key: "backup:" + s.Name + ":unchecked",
				Message: fmt.Sprintf("Backup %s cannot be checked: %s is not installed on this server.", s.Name, s.missingTool)})
			continue
		}
		switch s.State {
		case StateStale:
			msg = fmt.Sprintf("Backup %s is stale: %s", s.Name, s.Summary)
		case StateFailed:
			msg = fmt.Sprintf("Backup %s could not be checked: %s", s.Name, s.Error)
		case StateNever:
			msg = fmt.Sprintf("Backup %s has no snapshots yet; run it once and check again.", s.Name)
		default:
			continue
		}
		out = append(out, Problem{Key: "backup:" + s.Name + ":" + s.State, Message: msg})
	}
	return out
}

// Covering returns the names of backups whose newest snapshot holds path or a
// directory above it. path must be absolute; both sides are cleaned and
// compared whole component by component, so /mnt/media does not cover
// /mnt/mediaX.
//
// Only restic and kopia list the paths a snapshot holds. A borg listing does not, and
// the archive names of a Proxmox Backup Server snapshot (root.pxar and the
// like) are not paths on this host, so for those coverage is unknown
// (CoverageKnown false) and they are never named here rather than guessed.
func (r Report) Covering(path string) []string {
	if !filepath.IsAbs(path) {
		return nil
	}
	path = filepath.Clean(path)
	var names []string
	for _, s := range r.Backups {
		if !s.CoverageKnown || s.LastSnapshot == nil {
			continue
		}
		for _, p := range s.LastSnapshot.Paths {
			if covers(p, path) {
				names = append(names, s.Name)
				break
			}
		}
	}
	return names
}

func covers(snapshotPath, path string) bool {
	if !filepath.IsAbs(snapshotPath) {
		return false
	}
	p := filepath.Clean(snapshotPath)
	return p == path || p == "/" || strings.HasPrefix(path, p+"/")
}

// judge sets State and Summary from the newest snapshot and the age limit.
func judge(s *Status, now time.Time) {
	limit := time.Duration(s.MaxAgeHours) * time.Hour
	expect := fmt.Sprintf("expected within %d hours", s.MaxAgeHours)
	if s.LastSnapshot == nil {
		s.State = StateNever
		s.Summary = "The repository was read but holds no snapshots yet; run the backup once."
		return
	}
	age := now.Sub(s.LastSnapshot.Time)
	if age < -5*time.Minute {
		s.State = StateOK
		s.Summary = fmt.Sprintf("Last backup is dated %s in the future; check the clocks on this host and the backed-up one.", span(-age))
		return
	}
	if age > limit {
		s.State = StateStale
		s.Summary = fmt.Sprintf("Last backup %s ago; %s.", span(age), expect)
		return
	}
	s.State = StateOK
	if age < time.Minute {
		s.Summary = fmt.Sprintf("Last backup less than a minute ago; %s.", expect)
		return
	}
	s.Summary = fmt.Sprintf("Last backup %s ago; %s.", span(age), expect)
}

// span says how long d is in the largest sensible unit, rounded down.
func span(d time.Duration) string {
	plural := func(n int64, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return plural(int64(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return plural(int64(d/time.Hour), "hour")
	default:
		return plural(int64(d/(24*time.Hour)), "day")
	}
}
