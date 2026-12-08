package model

import (
	"strings"
	"time"
)

// Snapshot names. diskyard names every snapshot it takes
// diskyard-<kind>_<UTC time>, for example
// diskyard-daily_2026-12-08_00.00.04Z, and only ever deletes a snapshot
// whose name has exactly that shape. The same shape is what Samba's
// vfs_shadow_copy2 is told to read (SambaSnapPrefix, SambaSnapDelimiter,
// SambaSnapFormat), so Previous Versions lists diskyard's snapshots and
// nothing else. See DESIGN.md, "Datasets, limits and snapshots".

// The kinds of snapshot: the five periods of a schedule, smallest first,
// and one taken by hand.
const (
	SnapFrequent = "frequent"
	SnapHourly   = "hourly"
	SnapDaily    = "daily"
	SnapWeekly   = "weekly"
	SnapMonthly  = "monthly"
	SnapManual   = "manual"
)

// SnapPeriods are the scheduled kinds, smallest period first.
var SnapPeriods = []string{SnapFrequent, SnapHourly, SnapDaily, SnapWeekly, SnapMonthly}

// SnapPrefix starts every snapshot name diskyard makes.
const SnapPrefix = "diskyard-"

// snapTimeLayout is the time part, always UTC: no colon (Windows and
// Samba's @GMT tokens dislike them) and sorting as text sorts by time.
const snapTimeLayout = "2006-01-02_15.04.05Z"

// What vfs_shadow_copy2 is given. With a prefix set, Samba finds the
// delimiter in a snapshot's name, matches what comes before it against
// the prefix (a POSIX basic regular expression) and reads the rest,
// delimiter included, with strptime and the format. shadow:localtime is
// no: the time is UTC.
const (
	SambaSnapPrefix    = "^diskyard-[a-z][a-z]*$"
	SambaSnapDelimiter = "_"
	SambaSnapFormat    = "_%Y-%m-%d_%H.%M.%SZ"
)

// Where each filesystem keeps a share's snapshots, relative to the share's
// folder: ZFS's own snapshot directory, and the directory diskyard makes
// inside a Btrfs subvolume for its read-only snapshots.
const (
	ZFSSnapDir   = ".zfs/snapshot"
	BtrfsSnapDir = ".snapshots"
)

// The filesystems a share's Previous Versions can come from
// (SMB.PreviousVersionsFrom).
const (
	VersionsZFS   = "zfs"
	VersionsBtrfs = "btrfs"
)

// SnapshotName names a snapshot of kind taken at t.
func SnapshotName(kind string, t time.Time) string {
	return SnapPrefix + kind + "_" + t.UTC().Format(snapTimeLayout)
}

// SnapKind reports whether kind is one of the kinds above.
func SnapKind(kind string) bool {
	return kind == SnapManual || SnapRank(kind) >= 0
}

// SnapRank is a period's place, smallest first; -1 for manual or an
// unknown kind.
func SnapRank(kind string) int {
	for i, k := range SnapPeriods {
		if k == kind {
			return i
		}
	}
	return -1
}

// ParseSnapshotName reads a name diskyard made back into its kind and
// time. ok is false for any other name, including one that only looks
// close: the name must be exactly what SnapshotName makes.
func ParseSnapshotName(name string) (kind string, t time.Time, ok bool) {
	rest, found := strings.CutPrefix(name, SnapPrefix)
	if !found {
		return "", time.Time{}, false
	}
	kind, stamp, found := strings.Cut(rest, "_")
	if !found || !SnapKind(kind) {
		return "", time.Time{}, false
	}
	t, err := time.Parse(snapTimeLayout, stamp)
	if err != nil || SnapshotName(kind, t) != name {
		return "", time.Time{}, false
	}
	return kind, t.UTC(), true
}

// ShadowParams returns the vfs_shadow_copy2 settings that show the share's
// snapshots as Previous Versions, in the order they are written; nil while
// Previous Versions are off. The share's folder is the dataset's or
// subvolume's own top, so it is the mount point Samba resolves the
// snapshot directory against; the snapshot names are UTC
// (shadow:localtime = no) and only diskyard's are listed
// (shadow:snapprefix), newest first.
func (s *Share) ShadowParams() [][2]string {
	if !s.SMB.PreviousVersions {
		return nil
	}
	dir := ZFSSnapDir
	if s.SMB.PreviousVersionsFrom == VersionsBtrfs {
		dir = BtrfsSnapDir
	}
	return [][2]string{
		{"shadow:mountpoint", s.Path},
		{"shadow:snapdir", dir},
		{"shadow:snapprefix", SambaSnapPrefix},
		{"shadow:delimiter", SambaSnapDelimiter},
		{"shadow:format", SambaSnapFormat},
		{"shadow:localtime", "no"},
		{"shadow:sort", "desc"},
	}
}
