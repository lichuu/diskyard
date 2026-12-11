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
	"sort"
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
	// ByID is the disk's /dev/disk/by-id path, from udev's database; "" when
	// udev gives none. Disk guidance names a disk by it where the pool kind
	// wants a stable name.
	ByID string `json:"byId"`
	// PartTable is the disk's partition table, "gpt" or "dos", from lsblk;
	// "" when it has none or lsblk does not say.
	PartTable string `json:"partTable"`
	// Pools are the pools this disk, or something on it, is a member of.
	// Never null.
	Pools []PoolRef `json:"pools"`
	// Holds says what else is on a disk that is in no pool: partitions, a
	// filesystem or other signature, what is mounted. "" when lsblk shows
	// nothing on it, which makes it a disk guidance can offer as a new one.
	Holds string `json:"holds"`
}

// PoolRef names a pool.
type PoolRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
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
	Kind string `json:"kind"` // "zfs", "mdadm", "snapraid", "mergerfs", "btrfs", "lvm"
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
	// UUID is a Btrfs filesystem's or an LVM volume group's; omitted for
	// the other kinds.
	UUID string `json:"uuid,omitempty"`
	// Profile is a Btrfs filesystem's block group profiles: "raid1", or
	// "data single, metadata dup" when they differ. Omitted elsewhere.
	Profile string `json:"profile,omitempty"`
	// Layout is how a ZFS pool's data vdevs keep redundancy ("mirror",
	// "raidz1", "raidz2", "raidz3", "draid", "disk" for single-disk vdevs,
	// "mixed") or an mdadm array's level ("raid1", "raid5", ...). Omitted
	// elsewhere and when it is not known.
	Layout string `json:"layout,omitempty"`
	// Volumes are an LVM volume group's logical volumes; omitted elsewhere.
	Volumes []LogicalVolume `json:"volumes,omitempty"`

	lvm        *lvmState
	problems   []string
	alerts     []Alert
	membersCut bool // more than maxItems members were found
}

// Member is one disk, partition, file or branch of a pool.
type Member struct {
	Name string `json:"name"`
	// Path is the device or file path where the backend gives one: SnapRAID
	// disk and parity paths, mdadm, Btrfs and LVM member devices. ""
	// otherwise.
	Path string `json:"path"`
	// Disk is the name of the whole disk the member is on ("sdb" for
	// "sdb1"), from lsblk; "" when it is on none diskyard sees (a missing
	// device) or on more than one (an array used as a member).
	Disk string `json:"disk"`
	// Group is the ZFS top-level vdev the device is in ("mirror-0",
	// "raidz2-1"); omitted for a single-disk vdev and the other kinds.
	Group string `json:"group,omitempty"`
	// Devid is a Btrfs device's id; omitted elsewhere.
	Devid *int64 `json:"devid,omitempty"`
	// Role is "data", "parity", "spare", "cache", "log" or "branch".
	Role string `json:"role"`
	// State is "healthy", "degraded", "rebuilding", "failed", "missing",
	// "offline", "spare" (an idle hot spare) or "unknown".
	State          string `json:"state"`
	ReadErrors     *int64 `json:"readErrors"`
	WriteErrors    *int64 `json:"writeErrors"`
	ChecksumErrors *int64 `json:"checksumErrors"`
	// FlushErrors and GenerationErrors are Btrfs's two counters that have no
	// ZFS equivalent (its corruption count is ChecksumErrors); omitted
	// elsewhere.
	FlushErrors      *int64 `json:"flushErrors,omitempty"`
	GenerationErrors *int64 `json:"generationErrors,omitempty"`
}

// LogicalVolume is one LVM logical volume.
type LogicalVolume struct {
	Name      string `json:"name"`
	SizeBytes *int64 `json:"sizeBytes"`
	// Layout is LVM's segment type: linear, striped, raid1, raid5, mirror,
	// thin-pool, thin, cache, snapshot...
	Layout string `json:"layout"`
	// State is healthy, degraded (a RAID volume lost a device or needs a
	// refresh), failed (data on a missing device), inactive or unknown.
	State  string `json:"state"`
	Active bool   `json:"active"`
	// Health is lvm's own lv_health_status, "" when it has nothing to say.
	Health string `json:"health"`
	// Mountpoint is where it is mounted, "" when it is not.
	Mountpoint string `json:"mountpoint"`
	// Pool is a thin volume's thin pool.
	Pool string `json:"pool"`
	// SyncPercent is a RAID or mirror volume's sync; DataPercent and
	// MetadataPercent a thin pool's fullness (DataPercent also a thin
	// volume's and a snapshot's). Null where they do not apply.
	SyncPercent     *float64 `json:"syncPercent"`
	DataPercent     *float64 `json:"dataPercent"`
	MetadataPercent *float64 `json:"metadataPercent"`
}

// lvmState is what assessLVM needs beyond the members.
type lvmState struct {
	partial bool
	missing int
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
	// interrupted: a Btrfs scrub whose process ended without finishing it.
	interrupted bool
	paused      bool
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
	// Note says why a backend that is present was not read this time
	// although nothing failed (LVM on a disk that is asleep, or no recent
	// LVM report from diskyard-smart.service); omitted when empty. A noted
	// backend adds no pools.
	Note string `json:"note,omitempty"`
}

// FS reads the few files storage needs.
type FS interface {
	// ReadFile returns the file's content, or an error that satisfies
	// errors.Is(err, fs.ErrNotExist) when there is no such file. It may
	// return just over maxOutput bytes of a longer file; the rest is dropped.
	ReadFile(name string) ([]byte, error)
	// ReadDir lists the names in a directory (symbolic links included, not
	// followed), or fails like ReadFile.
	ReadDir(name string) ([]string, error)
}

func (OSFS) ReadDir(name string) ([]string, error) {
	ents, err := os.ReadDir(name)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out, nil
}

// ReadDir lists the names of the files and directories under name that
// Files holds (a directory exists while a file is under it).
func (m MapFS) ReadDir(name string) ([]string, error) {
	if err, ok := m.Errs[name]; ok {
		return nil, err
	}
	prefix := strings.TrimSuffix(name, "/") + "/"
	seen := map[string]bool{}
	var out []string
	for p := range m.Files {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok || rest == "" {
			continue
		}
		first, _, _ := strings.Cut(rest, "/")
		if !seen[first] {
			seen[first] = true
			out = append(out, first)
		}
	}
	if len(out) == 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	sort.Strings(out)
	return out, nil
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
	// What the kernel would answer (see Kernel): device names by mount
	// point and device id, extended attributes by "PATH NAME", size, used
	// and free bytes by path, and filesystem ids by path.
	BtrfsDevs map[string]map[int64]string
	Xattrs    map[string]string
	Spaces    map[string][3]int64
	Devices   map[string]uint64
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

const clipNote = "only the first 1 MiB of the output was read"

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

	disks, lsblkOut, lsblkSrc := listDisks(ctx, r, lsblkTreeArgs)
	tree := parseLsblkTree(lsblkOut)
	tree.readUdevLinks(fsys)
	mounts, mountsErr := readMounts(fsys)

	zfsPools, zfsSrc := probeZFS(ctx, r, fsys, mounts, now, loc)
	mdPools, mdSrc := probeMD(fsys, mounts)
	srPools, srSrc := probeSnapraid(fsys)
	mfPools, mfSrc := probeMergerfs(fsys, mounts, mountsErr)
	btPools, btSrc := probeBtrfs(ctx, r, fsys, tree, mounts, now)

	// SMART after the pools that only ask the kernel: it is the slow part,
	// one command per disk, and whatever it does not reach before the
	// deadline still leaves those pools reported.
	smartSrc, smartAlerts := probeSMART(ctx, r, disks, opt)
	// LVM last: vgs reads the physical volumes, so it waits for SMART to say
	// which disks are asleep, and leaves them alone.
	asleep := map[string]bool{}
	for _, d := range disks {
		if d.Health != nil && d.Health.Status == "asleep" {
			asleep[d.Name] = true
		}
	}
	lvPools, lvSrc := probeLVM(ctx, r, tree, asleep, mounts, opt)

	poolsCut := false
	for _, group := range [][]Pool{zfsPools, mdPools, srPools, mfPools, btPools, lvPools} {
		for _, p := range group {
			if len(rep.Pools) == maxItems {
				poolsCut = true
				break
			}
			rep.Pools = append(rep.Pools, p)
		}
	}
	if poolsCut {
		rep.add(Alert{Key: "storage:too-many-pools", Text: "Only the first 256 pools and arrays are shown."})
	}
	linkDisks(disks, rep.Pools, tree, mounts)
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
	rep.Sources = []Source{lsblkSrc, smartSrc, zfsSrc, mdSrc, srSrc, mfSrc, btSrc, lvSrc}
	return rep
}

// linkDisks ties pools and disks together: each member's whole disk (for
// the members the backends could not name one for), each disk's pools, its
// by-id name, and what else a disk in no pool holds.
func linkDisks(disks []Disk, pools []Pool, t *blockTree, mounts []mountEntry) {
	byName := map[string]*Disk{}
	for i := range disks {
		d := &disks[i]
		byName[d.Name] = d
		d.Pools = []PoolRef{}
		if n := t.nodes[d.Name]; n != nil {
			d.ByID, d.PartTable = bestByID(n.byID), n.ptType
		}
	}
	for i := range pools {
		p := &pools[i]
		ref := PoolRef{Kind: p.Kind, Name: p.Name}
		var under []string
		for j := range p.Members {
			m := &p.Members[j]
			if m.Disk == "" && m.State != "missing" {
				switch p.Kind {
				case "zfs", "mdadm":
					m.Disk = t.memberDisk(m.Name)
				case "snapraid", "mergerfs":
					if src := mountSourceOf(mounts, m.Path, m.Name); src != "" {
						m.Disk = t.memberDisk(src)
					}
				}
			}
			n := t.lookup(m.Path)
			if n == nil {
				n = t.lookup(m.Name)
			}
			if n != nil {
				under = append(under, t.disksUnder(n)...)
			} else if m.Disk != "" {
				under = append(under, m.Disk)
			}
		}
		if p.Kind == "zfs" || p.Kind == "mdadm" || p.Kind == "btrfs" {
			if n := t.lookup(p.Name); n != nil && p.Kind == "mdadm" {
				under = append(under, t.disksUnder(n)...)
			}
		}
		for _, name := range under {
			if d := byName[name]; d != nil && !containsRef(d.Pools, ref) {
				d.Pools = append(d.Pools, ref)
			}
		}
	}
	for i := range disks {
		if len(disks[i].Pools) == 0 {
			disks[i].Holds = t.holds(disks[i].Name)
		}
	}
}

func containsRef(list []PoolRef, r PoolRef) bool {
	for _, x := range list {
		if x == r {
			return true
		}
	}
	return false
}

// mountSourceOf is the device mounted at the longest mount point that holds
// path (a SnapRAID or mergerfs member's directory); "" when that is not a
// device.
func mountSourceOf(mounts []mountEntry, path, name string) string {
	if path == "" {
		path = name
	}
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	root := ""
	for _, m := range mounts {
		if m.mountpoint == "/" {
			root = m.source
		}
	}
	best, src := -1, ""
	for _, m := range mounts {
		mp := strings.TrimSuffix(m.mountpoint, "/")
		// Not "/": a data disk that is not mounted is a directory on the
		// root filesystem, which is not that disk.
		if mp != "" && (path == m.mountpoint || strings.HasPrefix(path, mp+"/")) && len(mp) > best {
			best, src = len(mp), m.source
		}
	}
	// Nor a part of the root filesystem mounted over itself, which is how
	// the packaged service's sandbox shows the share roots.
	if !strings.HasPrefix(src, "/dev/") || src == root {
		return ""
	}
	return src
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
