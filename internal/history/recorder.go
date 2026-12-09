// Package history keeps a record of how the server has been doing: disk and
// network throughput, how busy the disks and the processor are, memory, and
// space used, at four resolutions from the last hour to the last two years.
// Everything is read from /proc and /sys (no command runs to sample), kept
// in fixed rings in memory, and saved to one file so a restart keeps it.
package history

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// FS is how the recorder reaches the host's files. The app gives it the
// host root (System), so the fake host's DIR/proc/diskstats stands in for
// /proc/diskstats.
type FS interface {
	// ReadInto reads the whole file into buf (grown when too small) and
	// returns the filled part.
	ReadInto(path string, buf []byte) ([]byte, error)
	ReadDirNames(path string) ([]string, error)
	Exists(path string) bool
}

// Key names one series: a group (disk, net, system, space, clients), the
// thing measured (a disk, an interface, a pool; "" for the server as a
// whole) and the metric.
type Key struct {
	Group   string `json:"group"`
	Subject string `json:"subject"`
	Metric  string `json:"metric"`
}

// The groups and metrics.
const (
	GroupDisk    = "disk"
	GroupNet     = "net"
	GroupSystem  = "system"
	GroupSpace   = "space"
	GroupClients = "clients"
)

// Unit is the series' unit: "B/s", "%", "B", or "" for a plain number.
func (k Key) Unit() string {
	switch k.Metric {
	case "read", "write", "in", "out":
		return "B/s"
	case "busy", "cpu":
		return "%"
	case "memory", "used":
		return "B"
	}
	return ""
}

// Caps on what is recorded, so the memory held and the file saved are
// bounded whatever the host has. A subject past its group's cap is not
// recorded and the view says so.
const (
	MaxDisks      = 32
	MaxInterfaces = 16
	MaxPools      = 16
)

// MaxSeries is the most series there can be: three per disk and two per
// interface, the totals of each, three for the system, one per pool, one
// for the SMB clients.
const MaxSeries = 3*MaxDisks + 2 + 2*MaxInterfaces + 2 + 3 + MaxPools + 1

// Reading is a value from outside /proc: space used by a pool (from the
// storage view diskyard already keeps) or the SMB clients connected.
type Reading struct {
	Key      Key
	Value    float64
	Capacity float64
}

type diskState struct {
	read, write, busy *series
	prev              diskCounters
	have, seen        bool
}

type ifaceState struct {
	in, out    *series
	rx, tx     uint64
	have, seen bool
}

// Recorder samples the host and keeps the history. Sample is called every
// SampleEvery seconds by Run; tests call it with their own clock.
type Recorder struct {
	FS FS
	// Extra, when set, gives the readings that come from elsewhere at each
	// sample; it must be cheap (it reads what is already in memory).
	Extra func() []Reading
	// SeedDays is set by Seed: a pool or the SMB clients first read later
	// get a made-up past of that many days too (dev mode, the demo).
	SeedDays int
	seedAt   time.Time

	mu     sync.Mutex
	series map[Key]*series
	// since is when this history began: the first sample ever, kept in the
	// file across restarts.
	since time.Time
	prev  time.Time

	disks      map[string]*diskState
	ifaces     map[string]*ifaceState
	members    time.Time
	disksCut   bool
	ifacesCut  bool
	poolsCut   bool
	cpuPrev    cpuTimes
	cpuHave    bool
	errs       map[string]string
	buf        []byte
	scratch    [][]byte
	memberMore int // members refreshed every this many seconds
}

// New makes an empty recorder reading through fs.
func New(fs FS) *Recorder {
	return &Recorder{
		FS: fs, series: map[Key]*series{}, disks: map[string]*diskState{},
		ifaces: map[string]*ifaceState{}, errs: map[string]string{},
		buf: make([]byte, 0, 16<<10), scratch: make([][]byte, 0, 24), memberMore: 60,
	}
}

// Since is when the history began; zero before the first sample.
func (r *Recorder) Since() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.since
}

// get returns the series for k, making it when there is room: a group at
// its cap gives up the subject whose newest value is the oldest and that
// is not being recorded now. ok is false when there is no room.
func (r *Recorder) get(k Key) *series {
	if s := r.series[k]; s != nil {
		return s
	}
	if len(r.series) >= MaxSeries {
		return nil
	}
	if limit := groupCap(k.Group); limit > 0 && k.Subject != "" {
		subjects := map[string]int64{}
		for key, s := range r.series {
			if key.Group == k.Group && key.Subject != "" {
				if u := s.newestUnix(); u >= subjects[key.Subject] {
					subjects[key.Subject] = u
				}
			}
		}
		if _, known := subjects[k.Subject]; !known && len(subjects) >= limit {
			victim, oldest := "", int64(math.MaxInt64)
			for name, u := range subjects {
				if r.current(k.Group, name) {
					continue
				}
				if u < oldest || (u == oldest && name < victim) {
					victim, oldest = name, u
				}
			}
			if victim == "" {
				return nil
			}
			for key := range r.series {
				if key.Group == k.Group && key.Subject == victim {
					delete(r.series, key)
				}
			}
		}
	}
	s := newSeries(k)
	r.series[k] = s
	return s
}

func groupCap(g string) int {
	switch g {
	case GroupDisk:
		return MaxDisks
	case GroupNet:
		return MaxInterfaces
	case GroupSpace:
		return MaxPools
	}
	return 0
}

// current reports whether subject is being recorded now.
func (r *Recorder) current(group, subject string) bool {
	switch group {
	case GroupDisk:
		return r.disks[subject] != nil
	case GroupNet:
		return r.ifaces[subject] != nil
	}
	return false
}

// read reads one file into the shared buffer, noting a failure under the
// file's name (and clearing it on success).
func (r *Recorder) read(path string) ([]byte, bool) {
	data, err := r.FS.ReadInto(path, r.buf[:0])
	if err != nil {
		r.errs[path] = err.Error()
		return nil, false
	}
	if cap(data) > cap(r.buf) {
		r.buf = data[:0]
	}
	if _, had := r.errs[path]; had {
		delete(r.errs, path)
	}
	return data, true
}

// maxRate is the most bytes a second one disk or interface is believed to
// move; a larger figure is a counter that wrapped or was reset in a way the
// numbers alone do not show, and is dropped rather than drawn as a spike.
const maxRate = 1e12

// Sample reads the host once at now and adds what it found. The rates are
// over the time since the previous sample; the first sample after a start,
// one after a pause longer than 2.5 sample periods, and any counter that
// went backwards (a reboot, a disk unplugged and back) add no rate: a gap,
// not a spike or a negative value.
func (r *Recorder) Sample(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	unix := now.Unix()
	if r.since.IsZero() {
		r.since = now.UTC().Truncate(time.Second)
	}
	dt := now.Sub(r.prev).Seconds()
	valid := !r.prev.IsZero() && dt >= 1 && dt <= 2.5*SampleEvery
	if !r.prev.IsZero() && now.Before(r.prev) {
		valid = false
	}
	r.prev = now
	if r.members.IsZero() || now.Sub(r.members) >= time.Duration(r.memberMore)*time.Second || now.Before(r.members) {
		r.refreshMembers()
		r.members = now
	}

	// Disks.
	if data, ok := r.read("/proc/diskstats"); ok {
		var sumR, sumW float64
		any := false
		parseDiskstats(data, r.scratch, func(name []byte, c diskCounters) {
			d := r.disks[string(name)]
			if d == nil {
				return
			}
			d.seen = true
			if d.have && valid && c.sectorsRead >= d.prev.sectorsRead && c.sectorsWritten >= d.prev.sectorsWritten && c.ioTicks >= d.prev.ioTicks {
				rd := float64(c.sectorsRead-d.prev.sectorsRead) * 512 / dt
				wr := float64(c.sectorsWritten-d.prev.sectorsWritten) * 512 / dt
				busy := math.Min(100, float64(c.ioTicks-d.prev.ioTicks)/(dt*1000)*100)
				if rd <= maxRate && wr <= maxRate {
					addTo(d.read, unix, rd)
					addTo(d.write, unix, wr)
					addTo(d.busy, unix, busy)
					sumR += rd
					sumW += wr
					any = true
				}
			}
			d.prev, d.have = c, true
		})
		for _, d := range r.disks {
			if !d.seen {
				d.have = false // gone: when it comes back, it starts again
			}
			d.seen = false
		}
		if any {
			addTo(r.get(Key{GroupDisk, "", "read"}), unix, sumR)
			addTo(r.get(Key{GroupDisk, "", "write"}), unix, sumW)
		}
	} else {
		for _, d := range r.disks {
			d.have = false
		}
	}

	// Network.
	if data, ok := r.read("/proc/net/dev"); ok {
		var sumIn, sumOut float64
		any := false
		parseNetDev(data, r.scratch, func(name []byte, rx, tx uint64) {
			n := r.ifaces[string(name)]
			if n == nil {
				return
			}
			n.seen = true
			if n.have && valid && rx >= n.rx && tx >= n.tx {
				in := float64(rx-n.rx) / dt
				out := float64(tx-n.tx) / dt
				if in <= maxRate && out <= maxRate {
					addTo(n.in, unix, in)
					addTo(n.out, unix, out)
					sumIn += in
					sumOut += out
					any = true
				}
			}
			n.rx, n.tx, n.have = rx, tx, true
		})
		for _, n := range r.ifaces {
			if !n.seen {
				n.have = false
			}
			n.seen = false
		}
		if any {
			addTo(r.get(Key{GroupNet, "", "in"}), unix, sumIn)
			addTo(r.get(Key{GroupNet, "", "out"}), unix, sumOut)
		}
	} else {
		for _, n := range r.ifaces {
			n.have = false
		}
	}

	// Processor, load, memory.
	if data, ok := r.read("/proc/stat"); ok {
		if t, ok := parseStat(data, r.scratch); ok {
			if r.cpuHave && valid && t.total > r.cpuPrev.total && t.idle >= r.cpuPrev.idle && t.total-r.cpuPrev.total >= t.idle-r.cpuPrev.idle {
				dTotal := float64(t.total - r.cpuPrev.total)
				dIdle := float64(t.idle - r.cpuPrev.idle)
				addTo(r.get(Key{GroupSystem, "", "cpu"}), unix, (dTotal-dIdle)/dTotal*100)
			}
			r.cpuPrev, r.cpuHave = t, true
		} else {
			r.errs["/proc/stat"] = "it has no cpu line"
			r.cpuHave = false
		}
	} else {
		r.cpuHave = false
	}
	if data, ok := r.read("/proc/loadavg"); ok {
		if v, ok := parseLoadavg(data, r.scratch); ok {
			addTo(r.get(Key{GroupSystem, "", "load"}), unix, v)
		}
	}
	if data, ok := r.read("/proc/meminfo"); ok {
		if total, avail, ok := parseMeminfo(data, r.scratch); ok {
			if s := r.get(Key{GroupSystem, "", "memory"}); s != nil {
				s.capacity = float64(total)
				s.add(unix, float64(total-avail))
			}
		}
	}

	// Space used and clients, from what diskyard already holds.
	if r.Extra != nil {
		pools := 0
		r.poolsCut = false
		for _, x := range r.Extra() {
			if x.Key.Group == GroupSpace {
				if pools >= MaxPools {
					r.poolsCut = true
					continue
				}
				pools++
			}
			fresh := r.series[x.Key] == nil
			if s := r.get(x.Key); s != nil {
				if fresh && r.SeedDays > 0 {
					r.seedReading(s, x)
				}
				if x.Capacity > 0 {
					s.capacity = x.Capacity
				}
				s.add(unix, x.Value)
			}
		}
	}
}

func addTo(s *series, unix int64, v float64) {
	if s != nil {
		s.add(unix, v)
	}
}

// refreshMembers decides which disks and interfaces are recorded. It runs
// once a minute, not at every sample, since it reads a few files per disk
// and interface.
func (r *Recorder) refreshMembers() {
	// Disks: the whole disks in /sys/block (partitions are not listed
	// there), less the ones that are not physical disks.
	if names, err := r.FS.ReadDirNames("/sys/block"); err != nil {
		r.errs["/sys/block"] = err.Error()
	} else {
		delete(r.errs, "/sys/block")
		var keep []string
		for _, n := range names {
			if !PhysicalDiskName(n) || !validSubject(n) {
				continue
			}
			if data, err := r.FS.ReadInto("/sys/block/"+n+"/hidden", nil); err == nil && strings.TrimSpace(string(data)) == "1" {
				continue // a path of an NVMe multipath namespace
			}
			if data, err := r.FS.ReadInto("/sys/block/"+n+"/size", nil); err == nil && strings.TrimSpace(string(data)) == "0" {
				continue // an empty card reader or drive
			}
			keep = append(keep, n)
		}
		sort.Strings(keep)
		r.disksCut = len(keep) > MaxDisks
		if r.disksCut {
			keep = keep[:MaxDisks]
		}
		next := map[string]*diskState{}
		for _, n := range keep {
			d := r.disks[n]
			if d == nil {
				d = &diskState{}
			}
			d.read = r.get(Key{GroupDisk, n, "read"})
			d.write = r.get(Key{GroupDisk, n, "write"})
			d.busy = r.get(Key{GroupDisk, n, "busy"})
			next[n] = d
		}
		r.disks = next
	}

	// Interfaces: see Shown.
	data, err := r.FS.ReadInto("/proc/net/dev", nil)
	if err != nil {
		return // Sample notes it
	}
	var names []string
	parseNetDev(data, r.scratch, func(name []byte, _, _ uint64) { names = append(names, string(name)) })
	routes, _ := r.FS.ReadInto("/proc/net/route", nil)
	inet6, _ := r.FS.ReadInto("/proc/net/if_inet6", nil)
	addressed := addressedInterfaces(routes, inet6, r.scratch)
	var keep []string
	for _, n := range names {
		if !validSubject(n) || strings.ContainsRune(n, '/') {
			continue
		}
		base := "/sys/class/net/" + n
		up := false
		if s, err := r.FS.ReadInto(base+"/operstate", nil); err == nil {
			up = strings.TrimSpace(string(s)) == "up"
		}
		if Shown(n, r.FS.Exists(base+"/master"), r.FS.Exists(base+"/device"), up, addressed[n]) {
			keep = append(keep, n)
		}
	}
	sort.Strings(keep)
	r.ifacesCut = len(keep) > MaxInterfaces
	if r.ifacesCut {
		keep = keep[:MaxInterfaces]
	}
	next := map[string]*ifaceState{}
	for _, n := range keep {
		s := r.ifaces[n]
		if s == nil {
			s = &ifaceState{}
		}
		s.in = r.get(Key{GroupNet, n, "in"})
		s.out = r.get(Key{GroupNet, n, "out"})
		next[n] = s
	}
	r.ifaces = next
}

// PhysicalDiskName reports whether a name in /sys/block is a disk whose
// throughput the history records. Left out: loop, ram and zram devices,
// device-mapper (LVM, LUKS, multipath: the disks under them already count
// every byte, so including them would count it twice), md arrays (the same),
// ZFS volumes (zd), network block devices, optical and floppy drives, the
// hidden per-path devices of NVMe multipath (nvme0c0n1), and the boot and
// RPMB partitions of eMMC.
func PhysicalDiskName(n string) bool {
	for _, p := range []string{"loop", "ram", "zram", "dm-", "md", "zd", "nbd", "sr", "fd"} {
		if strings.HasPrefix(n, p) {
			return false
		}
	}
	if strings.HasPrefix(n, "mmcblk") && (strings.Contains(n, "boot") || strings.Contains(n, "rpmb")) {
		return false
	}
	if strings.HasPrefix(n, "nvme") {
		// nvme0n1 is a namespace; nvme0c1n1 one path to it.
		rest := strings.TrimLeft(n[4:], "0123456789")
		if strings.HasPrefix(rest, "c") {
			return false
		}
	}
	return n != ""
}

// Shown decides which network interfaces are recorded. Never loopback, and
// never an interface that is a member of a bridge or bond (it has a
// "master"): on a Proxmox host that leaves out every tap and veth of a guest
// and the physical port under vmbr0, whose traffic the bridge carries. Of
// the rest, one is shown when it holds an address (a route in the main
// table, or an IPv6 address that is not link-local) or when it is a physical
// device that is up.
func Shown(name string, member, physical, up, hasAddress bool) bool {
	if name == "lo" || member {
		return false
	}
	return hasAddress || (physical && up)
}

// addressedInterfaces reads which interfaces hold an address: those named
// in /proc/net/route (an IPv4 address gives a route to its own network),
// and those with an IPv6 address whose scope is not link (0x20) or host
// (0x10) in /proc/net/if_inet6.
func addressedInterfaces(routes, inet6 []byte, scratch [][]byte) map[string]bool {
	out := map[string]bool{}
	first := true
	lines(routes, func(line []byte) {
		if first {
			first = false // the header
			return
		}
		f := fields(line, scratch)
		if len(f) >= 8 {
			out[string(f[0])] = true
		}
	})
	lines(inet6, func(line []byte) {
		f := fields(line, scratch)
		if len(f) != 6 {
			return
		}
		switch string(f[3]) {
		case "20", "10":
			return
		}
		out[string(f[5])] = true
	})
	return out
}

// validSubject keeps names fit to show and store: printable, at most 64
// bytes.
func validSubject(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f || c == '�' {
			return false
		}
	}
	return true
}

// Notes says what the history leaves out right now, as sentences.
func (r *Recorder) notes() []string {
	var out []string
	if r.disksCut {
		out = append(out, "Only the first 32 disks, by name, are recorded.")
	}
	if r.ifacesCut {
		out = append(out, "Only the first 16 network interfaces, by name, are recorded.")
	}
	if r.poolsCut {
		out = append(out, "Only the first 16 pools are recorded.")
	}
	paths := make([]string, 0, len(r.errs))
	for p := range r.errs {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		out = append(out, p+" could not be read: "+r.errs[p])
	}
	return out
}
