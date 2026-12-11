package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
)

// mountEntry is one line of /proc/mounts.
type mountEntry struct {
	source, mountpoint, fstype string
}

// readMounts reads /proc/mounts. The entries are used for mergerfs and to
// find where a ZFS pool or an md array is mounted.
func readMounts(fsys FS) ([]mountEntry, error) {
	data, err := fsys.ReadFile(mountsPath)
	if err != nil {
		return nil, err
	}
	s, _ := clip(string(data))
	return parseMounts(s), nil
}

func parseMounts(s string) []mountEntry {
	var out []mountEntry
	for _, line := range lines(s) {
		f := strings.Fields(line)
		if len(f) < 3 || len(out) == 16*maxItems {
			continue
		}
		out = append(out, mountEntry{source: unescapeMount(f[0]), mountpoint: unescapeMount(f[1]), fstype: f[2]})
	}
	return out
}

// unescapeMount undoes the kernel's octal escapes in /proc/mounts (\040 for a
// space, \011 tab, \012 newline, \134 backslash). Anything else is kept.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// mergerfsBranchesAttr is where mergerfs says its branches: an extended
// attribute of the control file .mergerfs at the top of the mount, as
// "/mnt/disk1=RW:/mnt/disk2=RW" (mergerfs's runtime interface).
const (
	mergerfsControl      = "/.mergerfs"
	mergerfsBranchesAttr = "user.mergerfs.branches"
)

// parseMergerfsBranches reads the branches attribute: directories joined by
// colons, each with "=MODE" or "=MODE,MINFREESPACE" after it. nil when any
// branch is not an absolute path.
func parseMergerfsBranches(s string) []string {
	var out []string
	for _, b := range strings.Split(strings.TrimRight(s, "\x00\n"), ":") {
		if i := strings.LastIndex(b, "="); i > 0 {
			b = b[:i]
		}
		if b == "" {
			continue
		}
		if !strings.HasPrefix(b, "/") {
			return nil
		}
		out = append(out, b)
	}
	return out
}

// probeMergerfs lists fuse.mergerfs mounts. The branches and the pool's
// size come from the kernel where fsys can ask it (Kernel). Otherwise the
// branches are the mount's source field split at colons, as written:
// mergerfs may show globs or a name given with fsname there, and by default
// it shortens the list by dropping the branches' common prefix, so they are
// not always paths.
func probeMergerfs(fsys FS, mounts []mountEntry, mountsErr error) ([]Pool, Source) {
	src := Source{Name: "mergerfs"}
	pools := []Pool{}
	if mountsErr != nil {
		src.Error = "couldn't read the mount table: " + mountsErr.Error()
		return pools, src
	}
	for _, m := range mounts {
		if m.fstype != "fuse.mergerfs" {
			continue
		}
		src.Available = true
		if len(pools) == maxItems {
			break
		}
		p := Pool{
			Name: m.mountpoint, Kind: "mergerfs", State: "unknown", Members: []Member{}, Mountpoint: m.mountpoint,
			Summary: "Branches aren't checked. See each branch's disk above.",
		}
		branches, paths := strings.Split(m.source, ":"), false
		if k, ok := fsys.(Kernel); ok {
			if v, err := k.Xattr(strings.TrimSuffix(m.mountpoint, "/")+mergerfsControl, mergerfsBranchesAttr); err == nil {
				if b := parseMergerfsBranches(v); len(b) > 0 {
					branches, paths = b, true
				}
			}
			if size, used, free, err := k.Space(m.mountpoint); err == nil && size > 0 {
				p.SizeBytes, p.UsedBytes, p.FreeBytes = &size, &used, &free
			}
		}
		for _, b := range branches {
			if b == "" {
				continue
			}
			if len(p.Members) == maxItems {
				src.Error = joinErr(src.Error, "mergerfs mount "+m.mountpoint+" has more than 256 branches. Only the first 256 are shown.")
				break
			}
			mem := Member{Name: b, Role: "branch", State: "unknown"}
			if paths {
				mem.Path = b
			}
			p.Members = append(p.Members, mem)
		}
		pools = append(pools, p)
	}
	return pools, src
}

// probeSnapraid lists the disks in /etc/snapraid.conf. It never runs
// snapraid: "snapraid status" takes the array's lock and reads every content
// file, which is not a status check to run behind a person's back.
func probeSnapraid(fsys FS) ([]Pool, Source) {
	src := Source{Name: "snapraid"}
	pools := []Pool{}
	data, err := fsys.ReadFile(snapraidConf)
	if errors.Is(err, fs.ErrNotExist) {
		return pools, src
	}
	src.Available = true
	if err != nil {
		src.Error = "couldn't read " + snapraidConf + ": " + err.Error()
		return pools, src
	}
	s, cut := clip(string(data))
	if cut {
		src.Error = clipNote
	}
	members, membersCut := parseSnapraidConf(s)
	if membersCut {
		src.Error = joinErr(src.Error, "the SnapRAID configuration lists more than 256 disks. Only the first 256 are shown.")
	}
	p := Pool{
		Name: "snapraid", Kind: "snapraid", State: "unknown", Members: members,
		Summary: "Sync and scrub state isn't shown. Run snapraid status on the server to see it.",
	}
	if k, ok := fsys.(Kernel); ok {
		snapraidUnmounted(&p, k)
	}
	pools = append(pools, p)
	return pools, src
}

// snapraidUnmounted marks the disks that are not mounted: a data disk's
// directory, or the directory of a parity file, that is on the root
// filesystem or is not there at all. Such a member is "missing", and the
// array degraded with the problem pool:snapraid:snapraid:unmounted: a sync
// would be refused (internal/maint), and anything written there meanwhile
// lands on the system disk.
func snapraidUnmounted(p *Pool, k Kernel) {
	var gone []string
	for i := range p.Members {
		m := &p.Members[i]
		dir := strings.TrimSuffix(m.Path, "/")
		if m.Role == "parity" {
			dir = parentDir(dir)
		}
		if !strings.HasPrefix(dir, "/") {
			continue
		}
		what := "data disk"
		if m.Role == "parity" {
			what = "parity disk"
		}
		if _, err := k.Device(dir); errors.Is(err, fs.ErrNotExist) {
			m.State = "missing"
			gone = append(gone, fmt.Sprintf("%s %s (%s)", what, m.Name, dir))
			continue
		}
		if onRoot, known := onRootFilesystem(k, dir); known && onRoot {
			m.State = "missing"
			gone = append(gone, fmt.Sprintf("%s %s (%s)", what, m.Name, dir))
		}
	}
	if len(gone) == 0 {
		return
	}
	is := "isn't"
	if len(gone) > 1 {
		is = "aren't"
	}
	p.State = "degraded"
	p.Summary = "Not mounted: " + strings.Join(gone, ", ") + "."
	p.addProblem("unmounted", "SnapRAID "+strings.Join(gone, " and ")+" "+is+" mounted. Mount "+plural(len(gone), "it", "them")+" before the next sync.")
}

var parityKeyRe = regexp.MustCompile(`^(?:[2-6]-)?parity$|^z-parity$`)

// parseSnapraidConf reads parity and data lines: "parity PATH", "2-parity
// PATH" to "6-parity PATH" ("z-parity" is the old name of the third),
// "data NAME PATH" and its old spelling "disk NAME PATH". Comments start with
// "#"; every other directive is skipped.
func parseSnapraidConf(s string) (members []Member, cut bool) {
	members = []Member{}
	for _, line := range lines(s) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(members) == maxItems {
			cut = true
			break
		}
		f := strings.Fields(line)
		key := f[0]
		rest := strings.TrimSpace(line[len(key):])
		switch {
		case parityKeyRe.MatchString(key) && rest != "":
			members = append(members, Member{Name: key, Path: rest, Role: "parity", State: "unknown"})
		case (key == "data" || key == "disk") && len(f) >= 3:
			path := strings.TrimSpace(rest[len(f[1]):])
			members = append(members, Member{Name: f[1], Path: path, Role: "data", State: "unknown"})
		}
	}
	return members, cut
}

// probeMD reads /proc/mdstat. mdadm itself is not run.
func probeMD(fsys FS, mounts []mountEntry) ([]Pool, Source) {
	src := Source{Name: "mdadm"}
	pools := []Pool{}
	data, err := fsys.ReadFile(mdstatPath)
	if errors.Is(err, fs.ErrNotExist) {
		return pools, src
	}
	src.Available = true
	if err != nil {
		src.Error = "could not read " + mdstatPath + ": " + err.Error()
		return pools, src
	}
	s, cut := clip(string(data))
	if cut {
		src.Error = clipNote
	}
	for _, a := range parseMdstat(s) {
		p := a.pool()
		p.Mountpoint = findMountAny(mounts, "/dev/"+a.name)
		if a.membersCut {
			src.Error = joinErr(src.Error, "array "+a.name+" has more than 256 members. Only the first 256 are shown.")
		}
		pools = append(pools, p)
	}
	return pools, src
}

func findMountAny(mounts []mountEntry, source string) string {
	for _, m := range mounts {
		if m.source == source {
			return m.mountpoint
		}
	}
	return ""
}

type mdMember struct {
	name  string
	index int
	flags string // e.g. "F", "S", "W", "J", "R"
}

type mdArray struct {
	name     string
	active   bool
	level    string // "raid1", "raid5", "linear", ""
	members  []mdMember
	blocks   *int64 // 1 KiB blocks
	disks    int    // [n/m]: n, 0 when not shown
	up       int    // [n/m]: m
	progress string // "recovery", "resync", "check", "repair", "reshape", ""
	percent  *float64

	membersCut bool
}

var (
	mdHeadRe     = regexp.MustCompile(`^(md[A-Za-z0-9_]*)\s*:\s*(.*)$`)
	mdMemberRe   = regexp.MustCompile(`^([^\[\]\s]+)\[([0-9]+)\]((?:\([A-Z]\))*)$`)
	mdBlocksRe   = regexp.MustCompile(`^([0-9]+) blocks`)
	mdCountRe    = regexp.MustCompile(`\[([0-9]+)/([0-9]+)\]`)
	mdProgressRe = regexp.MustCompile(`\b(recovery|resync|check|repair|reshape)\s*=\s*([0-9]+(?:\.[0-9]+)?)%`)
	mdPendingRe  = regexp.MustCompile(`\b(recovery|resync|check|repair|reshape)\s*=\s*(DELAYED|PENDING)`)
)

// parseMdstat reads /proc/mdstat: an "mdN : ..." line per array, then
// indented lines with its size, member map and any progress, up to a blank
// line or the next array.
func parseMdstat(s string) []mdArray {
	var out []mdArray
	var cur *mdArray
	flush := func() {
		if cur != nil {
			out = append(out, *cur)
		}
		cur = nil
	}
	for _, line := range lines(s) {
		if m := mdHeadRe.FindStringSubmatch(line); m != nil {
			flush()
			if len(out) == maxItems {
				break
			}
			cur = parseMdHead(m[1], m[2])
			continue
		}
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if cur == nil || (line[0] != ' ' && line[0] != '\t') {
			continue
		}
		t := strings.TrimSpace(line)
		if m := mdBlocksRe.FindStringSubmatch(t); m != nil {
			cur.blocks = parseInt(m[1])
		}
		if m := mdCountRe.FindStringSubmatch(t); m != nil {
			n, err1 := strconv.Atoi(m[1])
			u, err2 := strconv.Atoi(m[2])
			if err1 == nil && err2 == nil && n > 0 && u >= 0 && u <= n {
				cur.disks, cur.up = n, u
			}
		}
		if m := mdProgressRe.FindStringSubmatch(t); m != nil {
			cur.progress = m[1]
			if f, err := strconv.ParseFloat(m[2], 64); err == nil && f >= 0 && f <= 100 {
				cur.percent = &f
			}
		} else if m := mdPendingRe.FindStringSubmatch(t); m != nil {
			cur.progress = m[1]
		}
	}
	flush()
	return out
}

func parseMdHead(name, rest string) *mdArray {
	a := &mdArray{name: name}
	for i, tok := range strings.Fields(rest) {
		switch {
		case i == 0:
			a.active = tok == "active"
		case strings.HasPrefix(tok, "("):
			// "(read-only)", "(auto-read-only)"
		case a.level == "" && a.active && !strings.Contains(tok, "["):
			a.level = tok
		default:
			if m := mdMemberRe.FindStringSubmatch(tok); m != nil {
				if len(a.members) == maxItems {
					a.membersCut = true
					continue
				}
				idx, err := strconv.Atoi(m[2])
				if err != nil {
					continue
				}
				a.members = append(a.members, mdMember{name: m[1], index: idx, flags: strings.NewReplacer("(", "", ")", "").Replace(m[3])})
			}
		}
	}
	return a
}

// mdTolerance is how many members an array of this level can lose; -1 when
// it cannot be told from mdstat.
func mdTolerance(level string, disks int) int {
	switch level {
	case "raid1":
		return disks - 1
	case "raid4", "raid5":
		return 1
	case "raid6":
		return 2
	case "raid10":
		// It depends on which members are missing; one is always survivable.
		return 1
	}
	return -1
}

func (a mdArray) pool() Pool {
	p := Pool{Name: a.name, Kind: "mdadm", State: "unknown", Members: []Member{}}
	label := "mdadm array " + a.name
	if a.active && a.blocks != nil {
		p.SizeBytes = ptr(*a.blocks * 1024)
	}
	missing := a.disks - a.up
	rebuilding := a.progress == "recovery" || (a.progress == "reshape" && missing > 0)
	failedMembers := []string{}
	for _, m := range a.members {
		mem := Member{Name: m.name, Role: "data", State: "healthy"}
		if devPathRe.MatchString("/dev/" + m.name) {
			mem.Path = "/dev/" + m.name
		}
		switch {
		case strings.Contains(m.flags, "F"):
			mem.State = "failed"
			failedMembers = append(failedMembers, m.name)
		case strings.Contains(m.flags, "S"):
			mem.Role, mem.State = "spare", "spare"
		case strings.Contains(m.flags, "J"):
			mem.Role = "log"
		case strings.Contains(m.flags, "R"):
			mem.State = "rebuilding"
		case rebuilding && a.disks > 0 && m.index >= a.disks:
			// The device being rebuilt onto has a slot number past the
			// array's member count; a heuristic, as mdstat does not say.
			mem.State = "rebuilding"
		}
		if !a.active {
			mem.State = "unknown"
			if mem.Role == "spare" {
				// Inactive arrays list every member as (S): they are not in
				// use, not hot spares.
				mem.Role = "data"
			}
		}
		p.Members = append(p.Members, mem)
	}
	// mdstat does not list a member that is gone, only the count; each
	// empty slot is shown as a missing member, so it can be replaced like
	// any other.
	if a.active && a.disks > 0 && !rebuilding {
		for i := 0; i < missing && len(p.Members) < maxItems; i++ {
			p.Members = append(p.Members, Member{Name: "missing", Role: "data", State: "missing"})
		}
	}
	p.Layout = a.level

	switch a.progress {
	case "recovery":
		p.LastCheck = &Check{Kind: "rebuild", InProgress: true, PercentDone: a.percent}
	case "resync", "reshape":
		p.LastCheck = &Check{Kind: "sync", InProgress: true, PercentDone: a.percent}
	case "check", "repair":
		p.LastCheck = &Check{Kind: "check", InProgress: true, PercentDone: a.percent}
	}

	n := len(a.members)
	switch {
	case !a.active:
		p.State = "failed"
		p.Summary = "Inactive, usually because members are missing. Check that all its disks are connected."
		p.addProblem("inactive", label+" is inactive. Check that all its disks are connected.")
	case a.disks > 0 && missing > 0:
		tol := mdTolerance(a.level, a.disks)
		lost := fmt.Sprintf("%d of %d members %s missing", missing, a.disks, plural(missing, "is", "are"))
		switch {
		case tol >= 0 && missing > tol:
			p.State = "failed"
			p.Summary = fmt.Sprintf("Failed: %s, more than %s can lose. Don't write to it, and check the missing disks' cables and power.", lost, a.level)
			p.addProblem("failed", fmt.Sprintf("%s has failed: %s, more than %s can lose. Don't write to it.", label, lost, a.level))
		case rebuilding:
			p.State = "degraded"
			p.Summary = "Degraded and rebuilding" + mdPercent(a.percent) + ". Leave it running and don't remove any disk."
			p.addProblem("degraded", label+" is degraded and rebuilding"+mdPercent(a.percent)+". Leave it running and don't remove any disk.")
		default:
			p.State = "degraded"
			p.Summary = fmt.Sprintf("Degraded: %s. Add a replacement disk.", lost)
			p.addProblem("degraded", fmt.Sprintf("%s is degraded: %s. Add a replacement disk.", label, lost))
		}
	case a.disks == 0 && len(failedMembers) > 0:
		// RAID 0 and linear have no member map and no redundancy.
		p.State = "failed"
		p.Summary = fmt.Sprintf("Failed: %s has no redundancy and member %s has failed.", a.level, listText(failedMembers))
		p.addProblem("failed", fmt.Sprintf("%s has failed: member %s failed and %s has no redundancy.", label, listText(failedMembers), a.level))
	case a.disks == 0:
		p.State = "healthy"
		p.Summary = fmt.Sprintf("Running on %d %s with no redundancy (%s). Keep a backup.", n, plural(n, "member", "members"), a.level)
	default:
		p.State = "healthy"
		switch a.progress {
		case "check", "repair":
			p.Summary = fmt.Sprintf("Healthy: all %d members are in sync. A %s is running%s.", a.disks, a.progress, mdPercent(a.percent))
		case "resync", "reshape":
			p.Summary = fmt.Sprintf("Healthy: all %d members are present. A %s is running%s.", a.disks, a.progress, mdPercent(a.percent))
		default:
			p.Summary = fmt.Sprintf("Healthy: all %d members are in sync.", a.disks)
		}
	}
	if a.active && len(failedMembers) > 0 && a.disks > 0 && missing == 0 {
		p.addProblem("failed-member", fmt.Sprintf("%s still lists failed member %s. Remove it from the array and replace the disk.", label, listText(failedMembers)))
	}
	return p
}

func mdPercent(f *float64) string {
	if f == nil {
		return ""
	}
	return fmt.Sprintf(" (%.1f%% done)", *f)
}
