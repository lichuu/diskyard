package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/system"
)

// Btrfs filesystems. A mounted filesystem is read from the kernel's own
// record, /sys/fs/btrfs/<fsid>/ (its label, devices, missing devices, error
// counters and block group profiles), and from the scrub record btrfs-progs
// keeps in /var/lib/btrfs/scrub.status.<fsid>. None of that needs a
// capability or a device node, so it works in the packaged service's
// sandbox. Which device has which device id is the one thing sysfs does not
// say. The kernel is asked, with the DEV_INFO ioctl on the mount point
// (Kernel.BtrfsDevices), which needs no capability and opens no device.
// Where that is not possible, one command is run per mounted filesystem:
//
//	btrfs --format json device stats MOUNTPOINT
//
// It works for root in a terminal. In the packaged service's sandbox
// btrfs-progs 6.14 fails it with "Operation not permitted" (the array
// trial, Debian 13), which is why the ioctl comes first. btrfs filesystem
// show and usage are not run: inside the sandbox show calls every device
// MISSING (it opens each /dev node) and usage needs CAP_SYS_ADMIN for its
// detail.
// A filesystem that is not mounted has no record in /sys; lsblk names its
// devices and it is listed as not mounted, without guessing its state.
// See DESIGN.md "Btrfs, LVM and disk replacement".

const (
	btrfsSysDir      = "/sys/fs/btrfs/"
	btrfsScrubPrefix = "/var/lib/btrfs/scrub.status."
)

var (
	btrfsUUIDRe  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	btrfsLabelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,63}$`)
	devidRe      = regexp.MustCompile(`^[0-9]{1,9}$`)
	// mountArgRe is the only shape of mount point put on a command line:
	// an absolute path of plain characters, which a shell leaves alone.
	mountArgRe = regexp.MustCompile(`^/[A-Za-z0-9._/+:-]{0,1000}$`)
)

// SafeMountpoint reports whether a mount point from /proc/mounts may be put
// on a command line: plain characters, no "." or ".." component.
func SafeMountpoint(p string) bool {
	if !mountArgRe.MatchString(p) {
		return false
	}
	for _, c := range strings.Split(p, "/") {
		if c == "." || c == ".." {
			return false
		}
	}
	return true
}

// btrfsStatsArgs is the one btrfs command the status read runs.
func btrfsStatsArgs(mount string) []string {
	return []string{"--format", "json", "device", "stats", mount}
}

// btrfsDev is one device of a mounted filesystem, from /sys.
type btrfsDev struct {
	devid    int64
	missing  bool
	replace  bool // the target of a running btrfs replace
	errs     [5]*int64
	kernName string // from btrfs device stats, resolved through lsblk
	path     string
}

// btrfsFS is one mounted filesystem's record in /sys.
type btrfsFS struct {
	uuid, label   string
	devs          []btrfsDev
	present       []string // kernel names in devices/
	profiles      map[string][]string
	sizeBytes     *int64
	usedBytes     *int64
	mountpoint    string
	statsErr      string
	scrub         *Check
	scrubRepaired int64
}

func readTrim(fsys FS, name string) (string, error) {
	b, err := fsys.ReadFile(name)
	if err != nil {
		return "", err
	}
	s, _ := clip(string(b))
	return strings.TrimSpace(s), nil
}

// parseErrorStats reads devinfo/N/error_stats: "write_errs 0" and so on,
// one per line, or the single word "invalid" (kernel 5.14 and later;
// fs/btrfs/sysfs.c btrfs_devinfo_error_stats_show).
func parseErrorStats(s string) [5]*int64 {
	var out [5]*int64
	names := map[string]int{"write_errs": 0, "read_errs": 1, "flush_errs": 2, "corruption_errs": 3, "generation_errs": 4}
	for _, l := range lines(s) {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		if i, ok := names[f[0]]; ok {
			if n := parseInt(f[1]); n != nil && *n >= 0 {
				out[i] = n
			}
		}
	}
	return out
}

// readBtrfsFS reads one filesystem's record. err is set only when the
// record itself could not be read.
func readBtrfsFS(fsys FS, uuid string) (btrfsFS, error) {
	dir := btrfsSysDir + uuid + "/"
	f := btrfsFS{uuid: uuid, profiles: map[string][]string{}}
	if l, err := readTrim(fsys, dir+"label"); err == nil {
		f.label = l
	}
	ids, err := fsys.ReadDir(dir + "devinfo")
	if err != nil {
		return f, err
	}
	for _, id := range ids {
		if !devidRe.MatchString(id) || len(f.devs) == maxItems {
			continue
		}
		n, _ := strconv.ParseInt(id, 10, 64)
		d := btrfsDev{devid: n}
		if s, err := readTrim(fsys, dir+"devinfo/"+id+"/missing"); err == nil && s == "1" {
			d.missing = true
		}
		if s, err := readTrim(fsys, dir+"devinfo/"+id+"/replace_target"); err == nil && s == "1" {
			d.replace = true
		}
		if s, err := readTrim(fsys, dir+"devinfo/"+id+"/error_stats"); err == nil {
			d.errs = parseErrorStats(s)
		}
		f.devs = append(f.devs, d)
	}
	sort.Slice(f.devs, func(i, j int) bool { return f.devs[i].devid < f.devs[j].devid })
	if names, err := fsys.ReadDir(dir + "devices"); err == nil {
		var size int64
		known := true
		for _, n := range names {
			f.present = append(f.present, n)
			s, err := readTrim(fsys, dir+"devices/"+n+"/size")
			v := parseInt(s)
			if err != nil || v == nil || *v < 0 {
				known = false
				continue
			}
			size += *v * 512 // /sys/block sizes are in 512-byte sectors
		}
		if known && len(names) > 0 {
			f.sizeBytes = &size
		}
	}
	var used int64
	usedKnown := false
	for _, typ := range []string{"data", "metadata", "system", "mixed"} {
		sub, err := fsys.ReadDir(dir + "allocation/" + typ)
		if err != nil {
			continue
		}
		for _, p := range sub {
			switch p {
			case "single", "dup", "raid0", "raid1", "raid1c3", "raid1c4", "raid10", "raid5", "raid6":
				f.profiles[typ] = append(f.profiles[typ], p)
			}
		}
		if s, err := readTrim(fsys, dir+"allocation/"+typ+"/disk_used"); err == nil {
			if v := parseInt(s); v != nil && *v >= 0 {
				used += *v
				usedKnown = true
			}
		}
	}
	if usedKnown {
		f.usedBytes = &used
	}
	return f, nil
}

// profileText says the profiles as one word when data and metadata agree.
func (f btrfsFS) profileText() string {
	join := func(typ string) string { return strings.Join(f.profiles[typ], "+") }
	d, m := join("data"), join("metadata")
	switch {
	case d == "" && m == "":
		return join("mixed")
	case d == m || m == "":
		return d
	case d == "":
		return "metadata " + m
	}
	return "data " + d + ", metadata " + m
}

// redundantProfile reports whether every data and metadata profile keeps
// more than one copy on separate devices.
func (f btrfsFS) redundantProfile() bool {
	any := false
	for _, typ := range []string{"data", "metadata", "mixed"} {
		for _, p := range f.profiles[typ] {
			any = true
			switch p {
			case "raid1", "raid1c3", "raid1c4", "raid10", "raid5", "raid6":
			default:
				return false
			}
		}
	}
	return any
}

// parseBtrfsStats reads `btrfs --format json device stats`:
// {"__header": ..., "device-stats": [{"device": "/dev/sdb", "devid": 1, ...}]}.
// btrfs-progs may print numbers as strings; both are read.
func parseBtrfsStats(s string) (map[int64]string, error) {
	var doc struct {
		Stats []map[string]json.RawMessage `json:"device-stats"`
	}
	if err := json.Unmarshal([]byte(s), &doc); err != nil {
		return nil, err
	}
	if doc.Stats == nil {
		return nil, fmt.Errorf("no device list in the output")
	}
	out := map[int64]string{}
	for _, row := range doc.Stats {
		id := jsonInt(row["devid"])
		if id == nil || len(out) == maxItems {
			continue
		}
		out[*id] = jsonString(row["device"])
	}
	return out, nil
}

// parseBtrfsScrub reads btrfs-progs' scrub record: a "scrub status:1" line,
// then one line per device, "<fsid>:<devid>|key:value|...", written every
// five seconds while a scrub runs and once at its end (btrfs-progs
// cmds/scrub.c scrub_write_file). A record that is neither finished nor
// canceled is a scrub running, when the record moved in the last two
// minutes, else one that was interrupted (its process killed). Errors are
// read + csum + verify + super errors, as btrfs scrub status sums them.
func parseBtrfsScrub(s string, now time.Time) (*Check, int64) {
	ls := lines(s)
	if len(ls) == 0 || !strings.HasPrefix(ls[0], "scrub status:") {
		return nil, 0
	}
	var start, end int64
	var errs, corrected int64
	finished, canceled, devs := true, false, 0
	for _, l := range ls[1:] {
		parts := strings.Split(l, "|")
		if len(parts) < 2 || devs == maxItems {
			continue
		}
		kv := map[string]int64{}
		for _, p := range parts[1:] {
			k, v, ok := strings.Cut(p, ":")
			if !ok {
				continue
			}
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				kv[k] = n
			}
		}
		ts, ok := kv["t_start"]
		if !ok {
			continue
		}
		devs++
		if r := kv["t_resumed"]; r > ts {
			ts = r
		}
		if start == 0 || ts < start {
			start = ts
		}
		if e := ts + kv["duration"]; e > end {
			end = e
		}
		if kv["finished"] != 1 {
			finished = false
		}
		if kv["canceled"] == 1 {
			canceled = true
		}
		errs += kv["read_errors"] + kv["csum_errors"] + kv["verify_errors"] + kv["super_errors"]
		corrected += kv["corrected_errors"]
	}
	if devs == 0 || start <= 0 || start > 1<<40 || end > 1<<40 {
		return nil, 0
	}
	c := &Check{Kind: "scrub"}
	endT := time.Unix(end, 0)
	switch {
	case finished:
		c.finished = endT
		c.FinishedAt = ptr(endT.UTC().Format(time.RFC3339))
		c.Errors = ptr(errs)
	case canceled:
		c.canceled = true
	case now.Sub(endT) < 2*time.Minute:
		c.InProgress = true
	default:
		c.canceled = true
		c.interrupted = true
	}
	return c, corrected
}

// btrfsMountOf finds where a filesystem is mounted: the shortest mount
// point of a btrfs mount whose source is one of its devices.
func btrfsMountOf(mounts []mountEntry, t *blockTree, present []string) string {
	best := ""
	for _, m := range mounts {
		if m.fstype != "btrfs" {
			continue
		}
		name := strings.TrimPrefix(m.source, "/dev/")
		if n := t.lookup(m.source); n != nil {
			name = n.name
		}
		if !contains(present, name) {
			continue
		}
		if best == "" || len(m.mountpoint) < len(best) {
			best = m.mountpoint
		}
	}
	return best
}

func probeBtrfs(ctx context.Context, r system.Runner, fsys FS, t *blockTree, mounts []mountEntry, now time.Time) ([]Pool, Source) {
	src := Source{Name: "btrfs"}
	pools := []Pool{}
	// As with zpool: without the tool (btrfs-progs) the kind is absent.
	if !r.Has("btrfs") {
		return pools, src
	}
	uuids, err := fsys.ReadDir(btrfsSysDir)
	mountedAny := false
	for _, m := range mounts {
		if m.fstype == "btrfs" {
			mountedAny = true
		}
	}
	var unmounted []*blockNode
	for _, n := range t.nodes {
		if n.fstype == "btrfs" && btrfsUUIDRe.MatchString(n.uuid) {
			unmounted = append(unmounted, n)
		}
	}
	src.Available = true
	switch {
	case errors.Is(err, fs.ErrNotExist) && mountedAny:
		src.Error = "a Btrfs filesystem is mounted but /sys/fs/btrfs is missing"
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		src.Error = "couldn't read /sys/fs/btrfs: " + err.Error()
	}
	mountedUUID := map[string]bool{}
	for _, u := range uuids {
		if !btrfsUUIDRe.MatchString(u) {
			continue
		}
		if len(pools) == maxItems {
			src.Error = joinErr(src.Error, "only the first 256 Btrfs filesystems are shown")
			break
		}
		f, err := readBtrfsFS(fsys, u)
		if err != nil {
			src.Error = joinErr(src.Error, "couldn't read the devices of Btrfs filesystem "+u+": "+err.Error())
			continue
		}
		mountedUUID[u] = true
		f.mountpoint = btrfsMountOf(mounts, t, f.present)
		if b, err := fsys.ReadFile(btrfsScrubPrefix + u); err == nil {
			s, _ := clip(string(b))
			f.scrub, f.scrubRepaired = parseBtrfsScrub(s, now)
		} else if errors.Is(err, fs.ErrNotExist) {
			f.scrub = &Check{Kind: "scrub", never: true}
		} else {
			src.Error = joinErr(src.Error, "couldn't read the scrub record of "+u+": "+err.Error())
		}
		names := map[int64]string{}
		// A mount point diskyard cannot find or cannot put on a command line
		// is not a failed read: the devices are then named by their id.
		asked := false
		if k, ok := fsys.(Kernel); ok && f.mountpoint != "" {
			ids := make([]int64, 0, len(f.devs))
			for _, d := range f.devs {
				ids = append(ids, d.devid)
			}
			if got, err := k.BtrfsDevices(f.mountpoint, ids); err == nil {
				names, asked = got, true
			}
		}
		switch {
		case asked, f.mountpoint == "", !SafeMountpoint(f.mountpoint):
		case ctx.Err() != nil:
			f.statsErr = "timed out before naming the devices"
		default:
			res, err := r.Run(ctx, "btrfs", btrfsStatsArgs(f.mountpoint), "")
			switch {
			case err != nil:
				f.statsErr = "couldn't run btrfs device stats: " + err.Error()
			case res.Code != 0:
				f.statsErr = fmt.Sprintf("btrfs device stats failed (exit %d): %s", res.Code, firstLines(res.Stderr, 2))
			default:
				out, _ := clip(res.Stdout)
				names, err = parseBtrfsStats(out)
				if err != nil {
					f.statsErr = "couldn't read btrfs device stats output: " + err.Error()
				}
			}
		}
		if f.statsErr != "" {
			src.Error = joinErr(src.Error, "filesystem "+u+": "+f.statsErr)
		}
		pools = append(pools, btrfsPool(f, names, t, now))
	}
	// Filesystems lsblk sees that are not mounted: one entry per uuid.
	seen := map[string]*Pool{}
	sort.Slice(unmounted, func(i, j int) bool { return unmounted[i].name < unmounted[j].name })
	for _, n := range unmounted {
		if mountedUUID[n.uuid] {
			continue
		}
		p := seen[n.uuid]
		if p == nil {
			if len(pools) == maxItems {
				break
			}
			pools = append(pools, Pool{Name: n.uuid, Kind: "btrfs", UUID: n.uuid, State: "unknown", Members: []Member{},
				Summary: "Not mounted: mount it to see its devices, errors and scrubs."})
			p = &pools[len(pools)-1]
			seen[n.uuid] = p
		}
		if len(p.Members) < maxItems {
			p.Members = append(p.Members, Member{Name: n.name, Path: n.path, Disk: t.memberDisk(n.name), Role: "data", State: "unknown"})
		}
	}
	return pools, src
}

// btrfsPool turns a filesystem's record into a pool, with its summary and
// problems.
func btrfsPool(f btrfsFS, names map[int64]string, t *blockTree, now time.Time) Pool {
	p := Pool{Kind: "btrfs", Name: f.uuid, UUID: f.uuid, Members: []Member{}, Mountpoint: f.mountpoint,
		Profile: f.profileText(), SizeBytes: f.sizeBytes, UsedBytes: f.usedBytes, LastCheck: f.scrub}
	if btrfsLabelRe.MatchString(f.label) {
		p.Name = f.label
	}
	if p.SizeBytes != nil && p.UsedBytes != nil && *p.UsedBytes <= *p.SizeBytes {
		p.FreeBytes = ptr(*p.SizeBytes - *p.UsedBytes)
	}
	missing := 0
	for _, d := range f.devs {
		m := Member{Devid: ptr(d.devid), Role: "data", State: "healthy",
			WriteErrors: d.errs[0], ReadErrors: d.errs[1], FlushErrors: d.errs[2], ChecksumErrors: d.errs[3], GenerationErrors: d.errs[4]}
		name := names[d.devid]
		if n := t.lookup(name); n != nil && !d.missing {
			m.Name, m.Path, m.Disk = n.name, n.path, t.memberDisk(n.name)
		} else if devPathRe.MatchString(name) && !d.missing {
			m.Name, m.Path = strings.TrimPrefix(name, "/dev/"), name
		} else {
			m.Name = fmt.Sprintf("devid %d", d.devid)
		}
		switch {
		case d.missing:
			m.State = "missing"
			missing++
		case d.replace:
			m.State = "rebuilding"
		}
		p.Members = append(p.Members, m)
	}
	assessBtrfs(&p, f, missing, now)
	return p
}

func assessBtrfs(p *Pool, f btrfsFS, missing int, now time.Time) {
	label := "Btrfs filesystem " + p.Name
	n := len(p.Members)
	c := p.LastCheck
	redundant := f.redundantProfile()
	where := ""
	if p.Mountpoint != "" {
		where = " " + p.Mountpoint
	}
	switch {
	case missing > 0 && redundant:
		p.State = "degraded"
		what := fmt.Sprintf("%d of %d %s missing.", missing, n, plural(n, "device", "devices")+" "+plural(missing, "is", "are"))
		p.Summary = "Degraded: " + what
		p.addProblem("degraded", label+" is degraded: "+what+" Replace or reconnect "+plural(missing, "it.", "them."))
	case missing > 0:
		p.State = "failed"
		p.Summary = fmt.Sprintf("Failed: %d of %d %s missing and the %s profile keeps no second copy.", missing, n, plural(n, "device", "devices")+" "+plural(missing, "is", "are"), p.Profile)
		p.addProblem("failed", fmt.Sprintf("%s lost a device and keeps no second copy (%s). Reconnect the missing disk before anything else.", label, p.Profile))
	default:
		p.State = "healthy"
		devs := fmt.Sprintf("all %d %s present", n, plural(n, "device is", "devices are"))
		switch {
		case c != nil && c.InProgress:
			p.Summary = fmt.Sprintf("Healthy: %s and a scrub is running.", devs)
		case c != nil && c.never:
			p.Summary = fmt.Sprintf("Healthy: %s, but it has never been scrubbed.", devs)
		case c != nil && c.FinishedAt != nil && c.Errors != nil && *c.Errors > 0:
			p.Summary = fmt.Sprintf("Healthy: %s, but the scrub on %s found %d errors.", devs, dateText(c.finished.In(time.Local)), *c.Errors)
		case c != nil && c.FinishedAt != nil:
			p.Summary = fmt.Sprintf("Healthy: %s and the scrub on %s found no errors.", devs, dateText(c.finished.In(time.Local)))
		default:
			p.Summary = fmt.Sprintf("Healthy: %s.", devs)
		}
		if n > 1 && !redundant && f.profileText() != "" {
			p.Summary = strings.TrimSuffix(p.Summary, ".") + fmt.Sprintf(". With the %s profile, one failed disk loses data.", p.Profile)
		}
	}

	var withErrors []string
	for _, m := range p.Members {
		r, w, fl, k, g := deref(m.ReadErrors), deref(m.WriteErrors), deref(m.FlushErrors), deref(m.ChecksumErrors), deref(m.GenerationErrors)
		if r+w+fl+k+g > 0 {
			withErrors = append(withErrors, fmt.Sprintf("%s (%d read, %d write, %d flush, %d corruption, %d generation)", m.Name, r, w, fl, k, g))
		}
	}
	if len(withErrors) > 0 {
		clear := "btrfs device stats -z" + where
		p.addProblem("device-errors", fmt.Sprintf("%s has I/O or corruption errors on %s. Check %s cables and SMART data, run a scrub, then clear the counts with %s.", label, listText(withErrors), plural(len(withErrors), "that disk's", "those disks'"), clear))
	}
	if c == nil || c.InProgress || missing > 0 {
		return
	}
	switch {
	case c.never:
		p.addProblem("scrub-never", label+" has never been scrubbed. Start a scrub.")
	case c.interrupted:
		p.addProblem("scrub-canceled", "The last scrub of "+label+" didn't finish. Start a new one.")
	case c.canceled:
		p.addProblem("scrub-canceled", "The last scrub of "+label+" was canceled. Start a new one.")
	case c.FinishedAt != nil:
		if c.Errors != nil && *c.Errors > 0 {
			p.addProblem("scrub-errors", fmt.Sprintf("The %[2]s scrub of %[1]s found %[3]d errors. Run btrfs scrub status%[4]s to see how many were corrected.", label, dateText(c.finished.In(time.Local)), *c.Errors, where))
		}
		if now.Sub(c.finished) > staleScrub {
			p.addProblem("scrub-overdue", fmt.Sprintf("%s hasn't been scrubbed since %s. Start a scrub.", label, dateText(c.finished.In(time.Local))))
		}
	}
}

// BtrfsScrub is what a filesystem's scrub record says, for pool
// maintenance (internal/maint), which reads it while a scrub runs.
type BtrfsScrub struct {
	// Found is false when there is no record (never scrubbed here).
	Found      bool
	InProgress bool
	Canceled   bool
	Finished   time.Time
	Errors     *int64
	Corrected  int64
}

// ParseBtrfsScrub reads a scrub record (/var/lib/btrfs/scrub.status.UUID).
func ParseBtrfsScrub(s string, now time.Time) BtrfsScrub {
	c, corrected := parseBtrfsScrub(s, now)
	if c == nil {
		return BtrfsScrub{}
	}
	return BtrfsScrub{Found: true, InProgress: c.InProgress, Canceled: c.canceled, Finished: c.finished, Errors: c.Errors, Corrected: corrected}
}

// BtrfsScrubFile is the scrub record of a filesystem.
func BtrfsScrubFile(uuid string) string { return btrfsScrubPrefix + uuid }

// ValidBtrfsUUID reports whether s is a filesystem id as /sys names it.
func ValidBtrfsUUID(s string) bool { return btrfsUUIDRe.MatchString(s) }
