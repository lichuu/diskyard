package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/system"
)

var (
	zpoolListArgs   = []string{"list", "-H", "-p", "-o", "name,size,alloc,free,health"}
	zpoolStatusArgs = []string{"status", "-p"}
)

// probeZFS reads every imported pool. zpool is only run when the ZFS kernel
// module is already loaded: libzfs otherwise runs modprobe itself, and
// loading a kernel module is a change to the host.
func probeZFS(ctx context.Context, r system.Runner, fsys FS, mounts []mountEntry, now time.Time, loc *time.Location) ([]Pool, Source) {
	src := Source{Name: "zfs"}
	pools := []Pool{}
	if !r.Has("zpool") {
		return pools, src
	}
	src.Available = true
	if _, err := fsys.ReadFile(zfsModulePath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			src.Error = "the ZFS kernel module is not loaded, so no pool is imported; diskyard does not load it"
		} else {
			src.Error = "could not tell whether the ZFS kernel module is loaded: " + err.Error()
		}
		return pools, src
	}
	if ctx.Err() != nil {
		src.Error = "not read because the time ran out"
		return pools, src
	}
	res, err := r.Run(ctx, "zpool", zpoolListArgs, "")
	if err != nil {
		src.Error = "could not list the ZFS pools: " + err.Error()
		return pools, src
	}
	if res.Code != 0 {
		src.Error = fmt.Sprintf("zpool list failed (exit %d): %s", res.Code, firstLines(res.Stderr, 2))
		return pools, src
	}
	listOut, cut := clip(res.Stdout)
	if cut {
		src.Error = joinErr(src.Error, clipNote)
	}
	list := parseZpoolList(listOut)

	if ctx.Err() != nil {
		src.Error = joinErr(src.Error, "the pool details were not read because the time ran out")
		return zfsPools(list, nil, mounts, now), src
	}
	res, err = r.Run(ctx, "zpool", zpoolStatusArgs, "")
	var status []zstatus
	switch {
	case err != nil:
		src.Error = joinErr(src.Error, "could not read the pool details: "+err.Error())
	case res.Code != 0:
		src.Error = joinErr(src.Error, fmt.Sprintf("zpool status failed (exit %d): %s", res.Code, firstLines(res.Stderr, 2)))
	default:
		statusOut, cut := clip(res.Stdout)
		if cut {
			src.Error = joinErr(src.Error, clipNote)
		}
		status = parseZpoolStatus(statusOut, loc)
	}
	pools = zfsPools(list, status, mounts, now)
	for _, p := range pools {
		if p.membersCut {
			src.Error = joinErr(src.Error, "pool "+p.Name+" has more than 256 members; only the first 256 are shown")
		}
	}
	return pools, src
}

type zlist struct {
	name              string
	size, alloc, free *int64
	health            string
}

// parseZpoolList reads `zpool list -H -p`: one pool per line, tab-separated,
// sizes in bytes ("-" where unknown, as for a faulted pool).
func parseZpoolList(s string) []zlist {
	var out []zlist
	for _, line := range lines(s) {
		f := strings.Split(line, "\t")
		if len(f) < 5 || f[0] == "" || len(out) == maxItems {
			continue
		}
		out = append(out, zlist{name: f[0], size: parseInt(f[1]), alloc: parseInt(f[2]), free: parseInt(f[3]), health: strings.TrimSpace(f[4])})
	}
	return out
}

func parseInt(s string) *int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

type zstatus struct {
	name       string
	state      string
	scan       []string
	members    []Member
	check      *Check
	dataErrors *int64 // from the "errors:" line; nil when unreadable
	cut        bool   // more than maxItems members
}

// statusKeyRe matches a top-level key of zpool status ("  pool: tank",
// " state: ONLINE", "errors: ..."). Keys are right-aligned with spaces;
// config lines and continuations start with a tab and never match.
var statusKeyRe = regexp.MustCompile(`^ *([a-z_]+): ?(.*)$`)

type zline struct {
	depth  int
	fields []string
}

// parseZpoolStatus reads the text of `zpool status -p`. The JSON form needs
// OpenZFS 2.3, newer than Debian 12 and Ubuntu 24.04 ship. Lines it does not
// recognise are skipped.
func parseZpoolStatus(s string, loc *time.Location) []zstatus {
	var out []zstatus
	var cur *zstatus
	var config []zline
	key := ""
	finish := func() {
		if cur != nil {
			cur.members, cur.cut = zfsMembers(config)
			cur.check = parseScan(cur.scan, loc)
			out = append(out, *cur)
		}
		cur, config = nil, nil
	}
	for _, line := range lines(s) {
		if m := statusKeyRe.FindStringSubmatch(line); m != nil {
			key = m[1]
			val := strings.TrimSpace(m[2])
			if key == "pool" {
				finish()
				if len(out) == maxItems {
					break
				}
				cur = &zstatus{name: val}
				continue
			}
			if cur == nil {
				continue
			}
			switch key {
			case "state":
				cur.state = val
			case "scan", "scrub": // "scrub:" in very old releases
				cur.scan = []string{val}
			case "errors":
				cur.dataErrors = parseDataErrors(val)
			}
			continue
		}
		if cur == nil || !strings.HasPrefix(line, "\t") {
			continue
		}
		switch key {
		case "scan", "scrub":
			if len(cur.scan) < 8 {
				cur.scan = append(cur.scan, strings.TrimSpace(line))
			}
		case "config":
			rest := line[1:]
			fields := strings.Fields(rest)
			if len(fields) == 0 || (fields[0] == "NAME" && len(fields) > 1 && fields[1] == "STATE") {
				continue
			}
			if len(config) <= 4*maxItems {
				indent := len(rest) - len(strings.TrimLeft(rest, " "))
				config = append(config, zline{depth: indent / 2, fields: fields})
			}
		}
	}
	finish()
	return out
}

var dataErrorsRe = regexp.MustCompile(`^(\d+) data errors?`)

func parseDataErrors(v string) *int64 {
	if strings.HasPrefix(v, "No known data errors") {
		return ptr(int64(0))
	}
	if m := dataErrorsRe.FindStringSubmatch(v); m != nil {
		return parseInt(m[1])
	}
	return nil
}

var zfsSections = map[string]string{
	"logs": "log", "cache": "cache", "spares": "spare", "special": "data", "dedup": "data",
}

// zfsMembers turns the config tree into leaf devices. A line is a group
// (mirror-0, raidz2-0, draid1:...-0, spare-2, replacing-1) when the next line
// is indented deeper, and a device otherwise. The pool's own line and the
// section headers ("logs", "cache", "spares", "special", "dedup") are at
// depth 0.
func zfsMembers(config []zline) ([]Member, bool) {
	members := []Member{}
	index := map[string]int{}
	role := "data"
	group := ""
	cut := false
	for i, l := range config {
		name := l.fields[0]
		if l.depth <= 1 {
			group = ""
		}
		if l.depth == 0 {
			if r, ok := zfsSections[name]; ok && len(l.fields) == 1 {
				role = r
			} else {
				role = "data"
			}
			continue
		}
		if i+1 < len(config) && config[i+1].depth > l.depth {
			if l.depth == 1 {
				group = name
			}
			continue // a group
		}
		m := Member{Name: name, Role: role, State: "unknown", Group: group}
		if len(l.fields) > 1 {
			m.State = zfsMemberState(l.fields[1])
		}
		if len(l.fields) > 4 {
			m.ReadErrors, m.WriteErrors, m.ChecksumErrors = parseInt(l.fields[2]), parseInt(l.fields[3]), parseInt(l.fields[4])
		}
		note := strings.Join(l.fields[min(len(l.fields), 5):], " ")
		if strings.Contains(note, "(resilvering)") || strings.Contains(note, "(repairing)") {
			m.State = "rebuilding"
		}
		if role == "spare" {
			// A spare in use is listed twice: inside the vdev it stands in
			// for (spare-N), and in the spares section as INUSE. Keep the
			// first, which has its real state and error counts.
			if j, ok := index[name]; ok {
				members[j].Role = "spare"
				continue
			}
		}
		if len(members) == maxItems {
			cut = true
			break
		}
		index[name] = len(members)
		members = append(members, m)
	}
	return members, cut
}

func zfsMemberState(s string) string {
	switch s {
	case "ONLINE", "INUSE":
		return "healthy"
	case "DEGRADED":
		return "degraded"
	case "FAULTED":
		return "failed"
	case "UNAVAIL", "REMOVED":
		return "missing"
	case "OFFLINE":
		return "offline"
	case "AVAIL":
		return "spare"
	}
	return "unknown"
}

func zfsPoolState(s string) string {
	switch s {
	case "ONLINE":
		return "healthy"
	case "DEGRADED":
		return "degraded"
	case "FAULTED", "UNAVAIL", "SUSPENDED", "REMOVED":
		return "failed"
	}
	return "unknown"
}

var (
	percentRe    = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)% done`)
	scanErrorsRe = regexp.MustCompile(`with ([0-9]+) errors? on (.+)$`)
	scanCanceled = regexp.MustCompile(`^scrub canceled`)
	// zpool status -p prints exact bytes ("repaired 0"), without -p a size ("repaired 4.50M").
	scanRepairedRe = regexp.MustCompile(`^scrub repaired ([0-9]{1,20}(?:\.[0-9]{1,6})?)([BKMGTPE]?) in `)
	zpoolDateForm  = "Mon Jan _2 15:04:05 2006"
)

// parseScan reads the "scan:" lines. It returns nil for a text it does not
// recognise.
func parseScan(scan []string, loc *time.Location) *Check {
	if len(scan) == 0 {
		return nil
	}
	first := scan[0]
	all := strings.Join(scan, " ")
	c := &Check{Kind: "scrub"}
	if strings.HasPrefix(first, "resilver") {
		c.Kind = "rebuild"
	}
	switch {
	case first == "none requested":
		c.never = true
	case strings.Contains(first, "in progress since") || strings.HasPrefix(first, "scrub paused"):
		c.InProgress = true
		c.paused = strings.HasPrefix(first, "scrub paused")
		if m := percentRe.FindStringSubmatch(all); m != nil {
			if f, err := strconv.ParseFloat(m[1], 64); err == nil && f >= 0 && f <= 100 {
				c.PercentDone = &f
			}
		}
	case scanCanceled.MatchString(first):
		c.canceled = true
	case strings.HasPrefix(first, "scrub repaired") || strings.HasPrefix(first, "resilvered"):
		m := scanErrorsRe.FindStringSubmatch(first)
		if m == nil {
			return nil
		}
		c.Errors = parseInt(m[1])
		c.repaired = parseRepaired(first)
		t, err := time.ParseInLocation(zpoolDateForm, strings.TrimSpace(m[2]), loc)
		if err != nil {
			return c // the result without a date is still worth showing
		}
		c.finished = t
		c.FinishedAt = ptr(t.Format(time.RFC3339))
	default:
		return nil
	}
	return c
}

// findMount returns where source of type fstype is mounted, "" if nowhere.
func findMount(mounts []mountEntry, source, fstype string) string {
	for _, m := range mounts {
		if m.source == source && m.fstype == fstype {
			return m.mountpoint
		}
	}
	return ""
}

func zfsPools(list []zlist, status []zstatus, mounts []mountEntry, now time.Time) []Pool {
	pools := []Pool{}
	byName := map[string]*zstatus{}
	for i := range status {
		byName[status[i].name] = &status[i]
	}
	seen := map[string]bool{}
	add := func(l *zlist, st *zstatus) {
		p := Pool{Kind: "zfs", Members: []Member{}}
		health := ""
		if l != nil {
			p.Name, p.SizeBytes, p.UsedBytes, p.FreeBytes, health = l.name, l.size, l.alloc, l.free, l.health
		}
		if st != nil {
			p.Name = st.name
			if st.state != "" {
				health = st.state
			}
			p.Members, p.membersCut = st.members, st.cut
			p.LastCheck = st.check
		}
		p.Layout = zfsLayout(p.Members)
		p.State = zfsPoolState(health)
		p.Mountpoint = findMount(mounts, p.Name, "zfs")
		assessZFS(&p, st, now)
		pools = append(pools, p)
	}
	for i := range list {
		l := &list[i]
		seen[l.name] = true
		add(l, byName[l.name])
	}
	for i := range status {
		if !seen[status[i].name] {
			add(nil, &status[i])
		}
	}
	return pools
}

// zfsLayout is the kind of the pool's data vdevs: "mirror", "raidz1",
// "raidz2", "raidz3", "draid", "disk" (single-disk vdevs), "mixed" when they
// differ, "" when there are none.
func zfsLayout(members []Member) string {
	layout := ""
	for _, m := range members {
		if m.Role != "data" {
			continue
		}
		k := "disk"
		if m.Group != "" {
			k = zfsGroupKind(m.Group)
		}
		switch layout {
		case "", k:
			layout = k
		default:
			return "mixed"
		}
	}
	return layout
}

// zfsGroupKind is a top-level vdev's kind from its name: "mirror-0" is a
// mirror, "raidz2-1" a raidz2, "draid1:4d:6c:1s-0" a draid. A group being
// replaced or with a spare in use ("replacing-0", "spare-1") at the top
// stands for a single-disk vdev.
func zfsGroupKind(g string) string {
	switch {
	case strings.HasPrefix(g, "mirror-"):
		return "mirror"
	case strings.HasPrefix(g, "raidz1-"), strings.HasPrefix(g, "raidz-"):
		return "raidz1"
	case strings.HasPrefix(g, "raidz2-"):
		return "raidz2"
	case strings.HasPrefix(g, "raidz3-"):
		return "raidz3"
	case strings.HasPrefix(g, "draid"):
		return "draid"
	case strings.HasPrefix(g, "replacing-"), strings.HasPrefix(g, "spare-"):
		return "disk"
	}
	return "unknown"
}

// unhealthy lists the members that are not healthy, as "sdc (failed)".
func unhealthy(ms []Member) []string {
	var out []string
	for _, m := range ms {
		if m.State != "healthy" && m.State != "spare" && m.State != "unknown" {
			out = append(out, fmt.Sprintf("%s (%s)", m.Name, m.State))
		}
	}
	return out
}

func listText(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

func percentText(c *Check) string {
	if c == nil || c.PercentDone == nil {
		return ""
	}
	return fmt.Sprintf(" (%.1f%% done)", *c.PercentDone)
}

func dateText(t time.Time) string { return t.Format("2006-01-02") }

// assessZFS writes the summary and the problems of one ZFS pool.
func assessZFS(p *Pool, st *zstatus, now time.Time) {
	label := "ZFS pool " + p.Name
	bad := unhealthy(p.Members)
	c := p.LastCheck
	rebuilding := c != nil && c.Kind == "rebuild" && c.InProgress

	switch p.State {
	case "healthy":
		online := 0
		for _, m := range p.Members {
			if m.State == "healthy" {
				online++
			}
		}
		disks := fmt.Sprintf("all %d %s online", online, plural(online, "device is", "devices are"))
		switch {
		case st == nil:
			p.Summary = "Healthy; the pool's devices could not be read."
		case c != nil && c.InProgress && c.Kind == "scrub" && c.paused:
			p.Summary = fmt.Sprintf("Healthy: %s; a scrub is paused%s, resume it with zpool scrub.", disks, percentText(c))
		case c != nil && c.InProgress:
			p.Summary = fmt.Sprintf("Healthy: %s; a %s is running%s.", disks, map[string]string{"scrub": "scrub", "rebuild": "resilver"}[c.Kind], percentText(c))
		case c != nil && c.Kind == "scrub" && c.never:
			p.Summary = fmt.Sprintf("Healthy: %s, but it has never been scrubbed; start a scrub.", disks)
		case c != nil && c.Kind == "scrub" && c.FinishedAt != nil && c.Errors != nil && *c.Errors > 0:
			p.Summary = fmt.Sprintf("Healthy: %s, but the scrub on %s found %d errors.", disks, dateText(c.finished), *c.Errors)
		case c != nil && c.Kind == "scrub" && c.FinishedAt != nil:
			p.Summary = fmt.Sprintf("Healthy: %s; the last scrub, on %s, found no errors.", disks, dateText(c.finished))
		default:
			p.Summary = fmt.Sprintf("Healthy: %s.", disks)
		}
	case "degraded":
		var what string
		switch {
		case rebuilding:
			what = "resilvering" + percentText(c) + "; leave it running and do not remove any disk."
			p.Summary = "Degraded and " + what
			p.addProblem("degraded", label+" is degraded and "+what)
		case len(bad) > 0:
			what = fmt.Sprintf("%s; replace or reconnect %s.", listText(bad), plural(len(bad), "it", "them"))
			p.Summary = "Degraded: " + what
			p.addProblem("degraded", label+" is degraded: "+what)
		default:
			what = "run zpool status on the host to see which device is affected."
			p.Summary = "Degraded; " + what
			p.addProblem("degraded", label+" is degraded; "+what)
		}
	case "failed":
		if len(bad) > 0 {
			p.Summary = fmt.Sprintf("Failed: the pool cannot be used (%s); check those disks' cables and power before anything else.", listText(bad))
		} else {
			p.Summary = "Failed: the pool cannot be used; check its disks' cables and power before anything else."
		}
		p.addProblem("failed", label+" has failed and cannot be used; check its disks' cables and power before anything else.")
	default:
		p.Summary = "The pool's state is unknown; run zpool status on the host."
	}

	var withErrors []string
	for _, m := range p.Members {
		r, w, k := deref(m.ReadErrors), deref(m.WriteErrors), deref(m.ChecksumErrors)
		if r+w+k > 0 {
			withErrors = append(withErrors, fmt.Sprintf("%s (%d read, %d write, %d checksum)", m.Name, r, w, k))
		}
	}
	if len(withErrors) > 0 {
		p.addProblem("device-errors", fmt.Sprintf("%s has I/O or checksum errors on %s; check %s cables and SMART data, then clear the counts with zpool clear.", label, listText(withErrors), plural(len(withErrors), "that disk's", "those disks'")))
	}
	if st != nil && st.dataErrors != nil && *st.dataErrors > 0 {
		p.addProblem("data-errors", fmt.Sprintf("%s has permanent errors in %d %s; zpool status -v %s lists them, restore them from a backup.", label, *st.dataErrors, plural(int(min(*st.dataErrors, 2)), "file", "files"), p.Name))
	}
	if c != nil && c.Kind == "scrub" && !c.InProgress {
		switch {
		case c.never:
			p.addProblem("scrub-never", label+" has never been scrubbed; start a scrub.")
		case c.canceled:
			p.addProblem("scrub-canceled", "The last scrub of "+label+" was canceled; start a new one.")
		case c.FinishedAt != nil:
			if c.Errors != nil && *c.Errors > 0 {
				p.addProblem("scrub-errors", fmt.Sprintf("The last scrub of %s, on %s, found %d errors.", label, dateText(c.finished), *c.Errors))
			}
			if now.Sub(c.finished) > staleScrub {
				p.addProblem("scrub-overdue", fmt.Sprintf("%s was last scrubbed on %s, more than 35 days ago; start a scrub.", label, dateText(c.finished)))
			}
		}
	}
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// ZFSScan is what one pool's scan line in zpool status -p says, for pool
// maintenance (internal/maint), which reads it while a scrub runs.
type ZFSScan struct {
	// Found is false when the pool is not in the output.
	Found bool
	// State is the pool's state line ("ONLINE", "DEGRADED"...).
	State string
	// Kind is "scrub" or "rebuild" (a resilver); "" when the pool was
	// never scrubbed or the scan line was not understood.
	Kind       string
	InProgress bool
	Paused     bool
	Canceled   bool
	Never      bool
	// Percent is set while a scan runs, when zpool says.
	Percent *float64
	// Finished is when the last scan ended (zero when unknown) and Errors
	// how many errors it reported (nil when unknown).
	Finished time.Time
	Errors   *int64
	// DataErrors is the "errors:" line's count, nil when unreadable.
	DataErrors *int64
	// Repaired is how many bytes the last finished scrub repaired from
	// the pool's redundancy, nil when unknown.
	Repaired *int64
}

// parseRepaired reads how much a finished scrub repaired from its scan
// line: exact bytes, or a size with a 1024-based suffix.
func parseRepaired(first string) *int64 {
	m := scanRepairedRe.FindStringSubmatch(first)
	if m == nil {
		return nil
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return nil
	}
	f *= math.Pow(1024, float64(strings.Index("BKMGTPE", m[2])))
	if m[2] == "" {
		f = math.Trunc(f)
	}
	if f < 0 || f > math.MaxInt64/2 {
		return nil
	}
	n := int64(f)
	return &n
}

// ParseZFSScan reads pool's scan state out of the text of zpool status -p,
// in loc (zpool prints local times).
func ParseZFSScan(status, pool string, loc *time.Location) ZFSScan {
	for _, st := range parseZpoolStatus(status, loc) {
		if st.name != pool {
			continue
		}
		s := ZFSScan{Found: true, State: st.state, DataErrors: st.dataErrors}
		if c := st.check; c != nil {
			s.Kind, s.InProgress, s.Paused, s.Canceled, s.Never = c.Kind, c.InProgress, c.paused, c.canceled, c.never
			if s.Never {
				s.Kind = ""
			}
			s.Percent, s.Finished, s.Errors, s.Repaired = c.PercentDone, c.finished, c.Errors, c.repaired
		}
		return s
	}
	return ZFSScan{}
}
