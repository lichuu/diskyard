// Package storage answers one question for the UI: what are the disks and
// pools on this host, and is anything wrong with them?
//
// It is read-only. It runs three tools, each with a fixed argument list
// (lsblk, smartctl with --nocheck=standby so a sleeping disk is never woken,
// and zpool list/status), and reads three files (/proc/mdstat, /proc/mounts,
// /etc/snapraid.conf) plus /sys/module/zfs/version to know whether ZFS is
// loaded. The only value taken from tool output that reaches a command line
// is a disk's device path, and only after it matches devPathRe.
//
// Probe never fails as a whole: each backend reports its own failure in
// Report.Sources, so a failed read never looks like "nothing there".
package storage

import (
	"context"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"

	"diskyard/internal/system"
)

const (
	// maxOutput is how much of any tool's output or file is kept.
	maxOutput = 1 << 20
	// maxItems caps the disks, the pools and the members of one pool.
	maxItems = 256
	// staleScrub is how old a ZFS pool's last scrub may be before it is a
	// problem.
	staleScrub = 35 * 24 * time.Hour
)

// The files read. They are fixed; nothing read from them names another file.
const (
	mdstatPath    = "/proc/mdstat"
	mountsPath    = "/proc/mounts"
	snapraidConf  = "/etc/snapraid.conf"
	zfsModulePath = "/sys/module/zfs/version"
)

// devPathRe is the only shape of tool output allowed onto a command line.
var devPathRe = regexp.MustCompile(`^/dev/[a-zA-Z0-9/_-]+$`)

// Report is the whole answer. Its JSON shape is part of the API: field names
// do not change.
type Report struct {
	// Disks is every whole physical disk lsblk lists. It is null when the
	// disks could not be listed at all (see the "lsblk" source), and an
	// empty list when lsblk ran and found none.
	Disks []Disk `json:"disks"`
	// Pools lists ZFS pools, then mdadm arrays, then the SnapRAID array, then
	// mergerfs mounts. Never null. A backend that could not be read adds no
	// pools and says why in Sources.
	Pools []Pool `json:"pools"`
	// Problems are plain sentences, each naming the disk or pool, for what a
	// person should look at. Empty, never null, when all is well.
	Problems []string `json:"problems"`
	// Alerts are the same problems, in the same order, each with a key that
	// stays the same while the condition lasts (no counts or dates in it),
	// for alerting: "disk:<serial or name>:failing",
	// "pool:<kind>:<name>:degraded", "pool:zfs:<name>:scrub-overdue"...
	Alerts []Alert `json:"alerts"`
	// Sources says, per backend, whether it is present and whether reading
	// it failed. Always the six backends, in this order: lsblk, smartctl,
	// zfs, mdadm, snapraid, mergerfs.
	Sources []Source `json:"sources"`
}

// Alert is one problem with its stable key.
type Alert struct {
	Key  string `json:"key"`
	Text string `json:"text"`
}

// Disk is one whole disk.
type Disk struct {
	Name      string `json:"name"` // "sda", "nvme0n1"
	Path      string `json:"path"` // "/dev/sda"
	SizeBytes *int64 `json:"sizeBytes"`
	Model     string `json:"model"`
	Serial    string `json:"serial"`
	// Rotational is true for a spinning disk; null when lsblk did not say.
	Rotational *bool  `json:"rotational"`
	Transport  string `json:"transport"` // "sata", "nvme", "usb", "sas", ""
	// Health is null when smartctl is not installed or was not reached
	// before the deadline.
	Health *Health `json:"health"`
}

// Health is what smartctl says about one disk. Every number is null when
// smartctl did not report it.
type Health struct {
	// Status is "ok", "failing", "unknown", "asleep" or "unsupported".
	// "asleep" means the disk was in standby and was left alone; nothing
	// else is known. "unsupported" means smartctl read the device and it
	// has no SMART (a virtual disk, a card reader), or the USB adapter in
	// front of it does not pass SMART on (Note): nothing is known to be
	// wrong, and nothing else is known; it is not a failed read.
	Status             string `json:"status"`
	TemperatureC       *int64 `json:"temperatureC"`
	PowerOnHours       *int64 `json:"powerOnHours"`
	ReallocatedSectors *int64 `json:"reallocatedSectors"` // ATA attribute 5, or the SCSI grown defect list
	PendingSectors     *int64 `json:"pendingSectors"`     // ATA attribute 197
	PercentageUsed     *int64 `json:"percentageUsed"`     // NVMe only
	MediaErrors        *int64 `json:"mediaErrors"`        // NVMe only
	// Error says why the status is "unknown", when smartctl said why.
	Error string `json:"error"`
	// Note says why the status is "unsupported" when it is not simply a
	// device without SMART: a USB adapter that does not pass SMART on.
	Note string `json:"note,omitempty"`
}

// Pool is one ZFS pool, mdadm array, SnapRAID array or mergerfs mount.
type Pool struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // "zfs", "mdadm", "snapraid", "mergerfs"
	// State is "healthy", "degraded", "failed" or "unknown".
	State string `json:"state"`
	// Summary is one sentence a person can act on.
	Summary   string   `json:"summary"`
	SizeBytes *int64   `json:"sizeBytes"`
	UsedBytes *int64   `json:"usedBytes"`
	FreeBytes *int64   `json:"freeBytes"`
	Members   []Member `json:"members"` // never null
	// LastCheck is the last or current scrub, sync, check or rebuild; null
	// when the backend does not say.
	LastCheck *Check `json:"lastCheck"`
	// Mountpoint is where the pool, array or mergerfs mount is mounted, ""
	// when it is not (or, for ZFS, when the root dataset is not).
	Mountpoint string `json:"mountpoint"`

	problems   []string
	alerts     []Alert
	membersCut bool // more than maxItems members were found
}

// Member is one disk, partition, file or branch of a pool.
type Member struct {
	Name string `json:"name"`
	// Path is the device or file path where the backend gives one: SnapRAID
	// disk and parity paths, mdadm member devices. "" otherwise.
	Path string `json:"path"`
	// Role is "data", "parity", "spare", "cache", "log" or "branch".
	Role string `json:"role"`
	// State is "healthy", "degraded", "rebuilding", "failed", "missing",
	// "offline", "spare" (an idle hot spare) or "unknown".
	State          string `json:"state"`
	ReadErrors     *int64 `json:"readErrors"`
	WriteErrors    *int64 `json:"writeErrors"`
	ChecksumErrors *int64 `json:"checksumErrors"`
}

// Check is a scrub, sync, check or rebuild.
type Check struct {
	// Kind is "scrub" (ZFS), "rebuild" (a ZFS resilver or an mdadm
	// recovery), "sync" (an mdadm resync) or "check" (an mdadm check or
	// repair).
	Kind string `json:"kind"`
	// FinishedAt is when it last finished, RFC 3339; null while one is in
	// progress or when it never ran. A ZFS scrub with finishedAt null and
	// inProgress false has never run, or the last one was canceled.
	FinishedAt *string `json:"finishedAt"`
	// Errors is how many errors the last finished one found; null when
	// unknown.
	Errors      *int64   `json:"errors"`
	InProgress  bool     `json:"inProgress"`
	PercentDone *float64 `json:"percentDone"`

	finished time.Time
	never    bool
	canceled bool
	paused   bool
	// repaired is how many bytes the last finished scrub repaired, nil when
	// unknown.
	repaired *int64
}

// Source is one backend.
type Source struct {
	// Name is "lsblk", "smartctl", "zfs", "mdadm", "snapraid" or "mergerfs".
	Name string `json:"name"`
	// Available is whether the tool is installed or the file is present:
	// zpool for zfs, /proc/mdstat for mdadm, /etc/snapraid.conf for
	// snapraid, at least one fuse.mergerfs mount for mergerfs.
	Available bool `json:"available"`
	// Error is "" when the backend was read without trouble.
	Error string `json:"error"`
}

// FS reads the few files storage needs.
type FS interface {
	// ReadFile returns the file's content, or an error that satisfies
	// errors.Is(err, fs.ErrNotExist) when there is no such file. It may
	// return just over maxOutput bytes of a longer file; the rest is dropped.
	ReadFile(name string) ([]byte, error)
}

// OSFS reads the real files.
type OSFS struct{}

func (OSFS) ReadFile(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	// /proc files report a size of 0, so read until EOF, but no further than
	// one byte past the cap: that byte tells the caller it was cut.
	return io.ReadAll(io.LimitReader(f, maxOutput+1))
}

// MapFS is a fake FS for tests and dev mode: Files maps a path to its
// content, Errs a path to the error reading it gives.
type MapFS struct {
	Files map[string]string
	Errs  map[string]error
}

func (m MapFS) ReadFile(name string) ([]byte, error) {
	if err, ok := m.Errs[name]; ok {
		return nil, err
	}
	s, ok := m.Files[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return []byte(s), nil
}

// addProblem records a problem of the pool under key
// pool:<kind>:<name>:<suffix>.
func (p *Pool) addProblem(suffix, text string) {
	p.problems = append(p.problems, text)
	p.alerts = append(p.alerts, Alert{Key: "pool:" + p.Kind + ":" + p.Name + ":" + suffix, Text: text})
}

// clip keeps at most maxOutput bytes and says whether anything was dropped.
func clip(s string) (string, bool) {
	if len(s) <= maxOutput {
		return s, false
	}
	return s[:maxOutput], true
}

const clipNote = "the output was longer than 1 MiB and only the first 1 MiB was read"

// joinErr adds one more sentence to a source's error.
func joinErr(old, add string) string {
	if old == "" {
		return add
	}
	return old + "; " + add
}

// Probe looks at the host's disks and pools. It finishes within ctx's
// deadline as far as the tools allow (each command also has the runner's own
// timeout); what was gathered by then is returned, with the backend that was
// cut short saying so.
func Probe(ctx context.Context, r system.Runner, fsys FS) Report {
	return probe(ctx, r, fsys, Options{}, time.Now(), time.Local)
}

// ProbeWith is Probe with opt deciding which disks are read here and which
// through the disk health reader (see Options).
func ProbeWith(ctx context.Context, r system.Runner, fsys FS, opt Options) Report {
	return probe(ctx, r, fsys, opt, time.Now(), time.Local)
}

// probe is Probe with the clock and the time zone of zpool's dates given, so
// tests do not depend on either.
func probe(ctx context.Context, r system.Runner, fsys FS, opt Options, now time.Time, loc *time.Location) Report {
	rep := Report{Pools: []Pool{}, Problems: []string{}, Alerts: []Alert{}}

	disks, lsblkSrc := listDisks(ctx, r)
	mounts, mountsErr := readMounts(fsys)

	zfsPools, zfsSrc := probeZFS(ctx, r, fsys, mounts, now, loc)
	mdPools, mdSrc := probeMD(fsys, mounts)
	srPools, srSrc := probeSnapraid(fsys)
	mfPools, mfSrc := probeMergerfs(mounts, mountsErr)

	poolsCut := false
	for _, group := range [][]Pool{zfsPools, mdPools, srPools, mfPools} {
		for _, p := range group {
			if len(rep.Pools) == maxItems {
				poolsCut = true
				break
			}
			rep.Pools = append(rep.Pools, p)
		}
	}
	if poolsCut {
		rep.add(Alert{Key: "storage:too-many-pools", Text: "There are more than 256 pools and arrays; only the first 256 are shown."})
	}

	// SMART last: it is the slow part, one command per disk, and whatever it
	// does not reach before the deadline still leaves the pools reported.
	smartSrc, smartAlerts := probeSMART(ctx, r, disks, opt)
	rep.Disks = disks

	// A health reader that cannot report comes first: until it is fixed, no
	// disk problem below can show.
	rep.add(smartAlerts...)
	for _, d := range rep.Disks {
		rep.add(diskAlerts(d)...)
	}
	for _, p := range rep.Pools {
		rep.add(p.alerts...)
	}
	rep.Sources = []Source{lsblkSrc, smartSrc, zfsSrc, mdSrc, srSrc, mfSrc}
	return rep
}

// add appends problems to both Problems and Alerts.
func (r *Report) add(as ...Alert) {
	for _, a := range as {
		r.Problems = append(r.Problems, a.Text)
		r.Alerts = append(r.Alerts, a)
	}
}

// lines splits text into lines without the trailing newline or carriage
// return.
func lines(s string) []string {
	out := strings.Split(s, "\n")
	for i, l := range out {
		out[i] = strings.TrimRight(l, "\r")
	}
	return out
}

// firstLines trims command output to something that fits in a sentence.
func firstLines(s string, n int) string {
	ls := strings.Split(strings.TrimSpace(s), "\n")
	if len(ls) > n {
		ls = ls[:n]
	}
	for i := range ls {
		ls[i] = strings.TrimSpace(ls[i])
	}
	out := strings.Join(ls, "; ")
	if len(out) > 300 {
		out = strings.ToValidUTF8(out[:300], "") + "..."
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
