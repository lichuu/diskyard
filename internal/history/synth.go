package history

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A pretend server for dev mode and the demo: counters that move by fixed
// formulas of the time, so the same moment always gives the same numbers.
// WriteFakeHost writes them as /proc and /sys files under a fake host's
// root, which the recorder then reads through its real parsers; Seed fills
// the past with the same formulas, so there is history to draw from the
// first page view. Nothing here runs on a real host.

// FakeDisk is one disk of the pretend server.
type FakeDisk struct {
	Name string
	// Read and Write are the typical bytes a second; Speed is what the disk
	// can move, so how busy it is follows from them. Zero for a disk that
	// sleeps.
	Read, Write, Speed float64
}

// FakeIface is one network interface of the pretend server.
type FakeIface struct {
	Name                     string
	In, Out                  float64 // typical bytes a second
	Physical, Member, Route  bool
	GlobalIPv6, Up, Loopback bool
}

// FakeModel is the pretend server.
type FakeModel struct {
	Disks    []FakeDisk
	Ifaces   []FakeIface
	CPUs     int
	MemTotal float64
	// CPU is the typical share of the processors in use, 0-1.
	CPU float64
}

// DemoModel is the demo's server: the demo's disks (sdd asleep), and a
// network as a Proxmox host has it, so the page shows what is left out.
func DemoModel() FakeModel {
	return FakeModel{
		Disks: []FakeDisk{
			{Name: "nvme0n1", Read: 9e6, Write: 14e6, Speed: 1.6e9},
			{Name: "sda", Read: 21e6, Write: 7e6, Speed: 210e6},
			{Name: "sdb", Read: 20e6, Write: 7e6, Speed: 210e6},
			{Name: "sdc", Read: 22e6, Write: 7.5e6, Speed: 210e6},
			{Name: "sdd"},
		},
		Ifaces: []FakeIface{
			{Name: "lo", In: 2e5, Out: 2e5, Loopback: true, Up: true, Route: false},
			{Name: "enp3s0", In: 9e6, Out: 4e6, Physical: true, Member: true, Up: true},
			{Name: "vmbr0", In: 7e6, Out: 3e6, Route: true, Up: true},
			{Name: "tap100i0", In: 1e6, Out: 5e5, Member: true, Up: true},
			{Name: "veth101i0", In: 3e5, Out: 2e5, Member: true, Up: true},
			{Name: "fwbr102i0", In: 1e5, Out: 1e5, Up: true},
			{Name: "tailscale0", In: 4e5, Out: 9e5, GlobalIPv6: true, Up: true},
		},
		CPUs: 8, MemTotal: 32e9, CPU: 0.14,
	}
}

// The rhythms the pretend numbers move in: a season, a few weeks, a week, a
// day, a few hours, and quicker swings, with amplitudes that add up to less
// than 1, so a rate is never negative and a counter never goes back. The
// slow ones keep the month and the year from being one regular zigzag.
var (
	periods = [...]float64{97 * 86400, 23 * 86400, 7 * 86400, 86400, 3 * 3600 * 1.37, 1700, 290, 70}
	amps    = [...]float64{0.08, 0.06, 0.07, 0.27, 0.12, 0.12, 0.1, 0.08}
)

// hashName is FNV-1a of name, without allocating.
func hashName(name string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(name); i++ {
		h ^= uint64(name[i])
		h *= 1099511628211
	}
	return h
}

// wave is a value that moves around 1 (between 0.1 and 1.9) with a day's
// rhythm and quicker swings, the same for the same name and time.
func wave(name string, t float64) float64 {
	seed := hashName(name)
	v := 1.0
	for i, p := range periods {
		phase := float64((seed>>(i*8))&0xff) / 256 * 2 * math.Pi
		v += amps[i] * math.Sin(2*math.Pi*t/p+phase)
	}
	return v
}

// waveIntegral is the integral of wave from 0 to t.
func waveIntegral(name string, t float64) float64 {
	seed := hashName(name)
	v := t
	for i, p := range periods {
		phase := float64((seed>>(i*8))&0xff) / 256 * 2 * math.Pi
		v += amps[i] * p / (2 * math.Pi) * (math.Cos(phase) - math.Cos(2*math.Pi*t/p+phase))
	}
	return v
}

// keys lists every series the recorder makes from the model.
func (m FakeModel) keys() []Key {
	var out []Key
	for _, d := range m.Disks {
		out = append(out, Key{GroupDisk, d.Name, "read"}, Key{GroupDisk, d.Name, "write"}, Key{GroupDisk, d.Name, "busy"})
	}
	out = append(out, Key{GroupDisk, "", "read"}, Key{GroupDisk, "", "write"})
	for _, n := range m.shownIfaces() {
		out = append(out, Key{GroupNet, n.Name, "in"}, Key{GroupNet, n.Name, "out"})
	}
	return append(out, Key{GroupNet, "", "in"}, Key{GroupNet, "", "out"},
		Key{GroupSystem, "", "cpu"}, Key{GroupSystem, "", "load"}, Key{GroupSystem, "", "memory"})
}

func (m FakeModel) shownIfaces() []FakeIface {
	var out []FakeIface
	for _, n := range m.Ifaces {
		if !n.Loopback && Shown(n.Name, n.Member, n.Physical, n.Up, n.Route || n.GlobalIPv6) {
			out = append(out, n)
		}
	}
	return out
}

// rate is the value of series k at time t.
func (m FakeModel) rate(k Key, t float64) float64 {
	switch k.Group {
	case GroupDisk:
		var sum float64
		for _, d := range m.Disks {
			if k.Subject != "" && d.Name != k.Subject {
				continue
			}
			r := d.Read * wave(d.Name+"r", t)
			w := d.Write * wave(d.Name+"w", t)
			switch k.Metric {
			case "read":
				sum += r
			case "write":
				sum += w
			case "busy":
				if d.Speed > 0 {
					sum += math.Min(100, (r+w)/d.Speed*100)
				}
			}
		}
		return sum
	case GroupNet:
		var sum float64
		for _, n := range m.shownIfaces() {
			if k.Subject != "" && n.Name != k.Subject {
				continue
			}
			if k.Metric == "in" {
				sum += n.In * wave(n.Name+"i", t)
			} else {
				sum += n.Out * wave(n.Name+"o", t)
			}
		}
		return sum
	}
	cpu := m.CPU * wave("cpu", t)
	switch k.Metric {
	case "cpu":
		return cpu * 100
	case "load":
		return math.Round(cpu*float64(m.CPUs)*1.3*100) / 100
	}
	return m.memUsed(t)
}

func (m FakeModel) memUsed(t float64) float64 {
	return m.MemTotal * (0.42 + 0.05*(wave("mem", t)-1))
}

// WriteFakeHost writes the model's /proc and /sys files at time now under
// root, each replaced whole.
func WriteFakeHost(root string, m FakeModel, now time.Time) error {
	t := float64(now.UnixNano()) / 1e9
	put := func(rel, content string) error {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		tmp := p + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, p)
	}
	mkdir := func(rel string) error { return os.MkdirAll(filepath.Join(root, rel), 0o755) }

	// Disks, with a partition and the kinds of device the history leaves out.
	var ds strings.Builder
	line := func(major, minor int, name string, sr, sw, ticks uint64) {
		fmt.Fprintf(&ds, "%4d %7d %s %d 0 %d 0 %d 0 %d 0 0 %d %d 0 0 0 0 0 0\n", major, minor, name, sr/8, sr, sw/8, sw, ticks, ticks)
	}
	for i, d := range m.Disks {
		sr := uint64(d.Read * waveIntegral(d.Name+"r", t) / 512)
		sw := uint64(d.Write * waveIntegral(d.Name+"w", t) / 512)
		var ticks uint64
		if d.Speed > 0 {
			ticks = uint64((d.Read*waveIntegral(d.Name+"r", t) + d.Write*waveIntegral(d.Name+"w", t)) / d.Speed * 1000)
		}
		line(8, i*16, d.Name, sr, sw, ticks)
		line(8, i*16+1, partName(d.Name), sr/2, sw/2, ticks/2)
		if err := put("sys/block/"+d.Name+"/size", "15628053168\n"); err != nil {
			return err
		}
	}
	for _, x := range []string{"loop0", "zram0", "dm-0"} {
		line(7, 0, x, 1000, 1000, 10)
		if err := put("sys/block/"+x+"/size", "2048\n"); err != nil {
			return err
		}
	}

	// Network: /proc/net/dev, the routes, the IPv6 addresses and sysfs.
	var nd strings.Builder
	nd.WriteString("Inter-|   Receive                                                |  Transmit\n")
	nd.WriteString(" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n")
	var routes strings.Builder
	routes.WriteString("Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n")
	var inet6 strings.Builder
	for i, n := range m.Ifaces {
		rx := uint64(n.In * waveIntegral(n.Name+"i", t))
		tx := uint64(n.Out * waveIntegral(n.Name+"o", t))
		fmt.Fprintf(&nd, "%6s: %d %d 0 0 0 0 0 0 %d %d 0 0 0 0 0 0\n", n.Name, rx, rx/900, tx, tx/900)
		if n.Route {
			fmt.Fprintf(&routes, "%s\t000002C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n", n.Name)
		}
		if n.Loopback {
			inet6.WriteString("00000000000000000000000000000001 01 80 10 80       lo\n")
		} else {
			fmt.Fprintf(&inet6, "fe80000000000000000000000000%04x %02x 40 20 80 %8s\n", i, i+1, n.Name)
		}
		if n.GlobalIPv6 {
			fmt.Fprintf(&inet6, "20010db8000000000000000000000%03x %02x 40 00 80 %8s\n", i, i+1, n.Name)
		}
		base := "sys/class/net/" + n.Name
		state := "down"
		if n.Up {
			state = "up"
		}
		if n.Loopback {
			state = "unknown"
		}
		if err := put(base+"/operstate", state+"\n"); err != nil {
			return err
		}
		if n.Physical {
			if err := mkdir(base + "/device"); err != nil {
				return err
			}
		}
		if n.Member {
			if err := put(base+"/master", "vmbr0\n"); err != nil {
				return err
			}
		}
	}

	// Processor, load and memory.
	cpus := float64(m.CPUs)
	total := 100 * cpus * t
	busy := 100 * cpus * m.CPU * waveIntegral("cpu", t)
	idle := total - busy
	stat := fmt.Sprintf("cpu  %d 0 %d %d %d 0 0 0 0 0\nintr 0\nctxt 0\nbtime 0\nprocesses 0\n",
		uint64(busy*0.8), uint64(busy*0.2), uint64(idle*0.98), uint64(idle*0.02))
	load := m.rate(Key{GroupSystem, "", "load"}, t)
	used := m.memUsed(t)
	mem := fmt.Sprintf("MemTotal:       %d kB\nMemFree:        %d kB\nMemAvailable:   %d kB\nBuffers:           0 kB\n",
		uint64(m.MemTotal/1024), uint64((m.MemTotal-used)/2048), uint64((m.MemTotal-used)/1024))
	for _, f := range []struct{ rel, content string }{
		{"proc/diskstats", ds.String()},
		{"proc/net/dev", nd.String()},
		{"proc/net/route", routes.String()},
		{"proc/net/if_inet6", inet6.String()},
		{"proc/stat", stat},
		{"proc/loadavg", fmt.Sprintf("%.2f %.2f %.2f 1/300 4242\n", load, load*0.9, load*0.8)},
		{"proc/meminfo", mem},
	} {
		if err := put(f.rel, f.content); err != nil {
			return err
		}
	}
	return nil
}

func partName(disk string) string {
	if strings.HasPrefix(disk, "nvme") || strings.HasPrefix(disk, "mmcblk") {
		return disk + "p1"
	}
	return disk + "1"
}

// Seed fills the history with the model's past for the given number of
// days before now (at most two years), as if diskyard had been recording
// all along. Pools are seeded when their first reading arrives (SeedDays).
func (r *Recorder) Seed(m FakeModel, now time.Time, days int) {
	if days <= 0 {
		return
	}
	if days > 730 {
		days = 730
	}
	from := now.Add(-time.Duration(days) * 24 * time.Hour)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.SeedDays, r.seedAt = days, now
	if r.since.IsZero() || from.Before(r.since) {
		r.since = from.UTC().Truncate(time.Second)
	}
	for _, k := range m.keys() {
		s := r.get(k)
		if s == nil {
			continue
		}
		if k == (Key{GroupSystem, "", "memory"}) {
			s.capacity = m.MemTotal
		}
		fill(s, from, now, func(t float64) float64 { return m.rate(k, t) })
	}
}

// fill writes f's values into every bucket of every tier that ends between
// from and now (only buckets that end by now, so the live samples go into
// the one in progress).
func fill(s *series, from, now time.Time, f func(t float64) float64) {
	for i, spec := range tierSpecs {
		t := &s.tiers[i]
		lastB := floorDiv(now.Unix(), spec.step) - 1
		firstB := floorDiv(from.Unix(), spec.step) + 1
		if lastB-firstB >= int64(spec.size) {
			firstB = lastB - int64(spec.size) + 1
		}
		if firstB > lastB {
			continue
		}
		if lastB > t.last {
			t.advance(spec, lastB)
		}
		samples := int(spec.step / SampleEvery)
		if samples > 24 {
			samples = 24
		}
		for b := firstB; b <= lastB; b++ {
			var sum float64
			peak := math.Inf(-1)
			for j := 0; j < samples; j++ {
				x := float64(b*spec.step) + (float64(j)+0.5)*float64(spec.step)/float64(samples)
				v := f(x)
				sum += v
				peak = math.Max(peak, v)
			}
			idx := mod(b, int64(spec.size))
			t.mean[idx] = float32(sum / float64(samples))
			if t.max != nil {
				t.max[idx] = float32(peak)
			}
		}
		t.n = 1
	}
}

// seedReading fills the past of a pool's space or the SMB clients when it
// is first read on a seeded recorder: space grows steadily towards the
// value read now, clients follow the working day. Called with r.mu held.
func (r *Recorder) seedReading(s *series, x Reading) {
	from := r.seedAt.Add(-time.Duration(r.SeedDays) * 24 * time.Hour)
	end := float64(r.seedAt.Unix())
	switch x.Key.Group {
	case GroupSpace:
		perDay := x.Capacity * 0.0008
		v := x.Value
		fill(s, from, r.seedAt, func(t float64) float64 {
			return math.Max(0, v-perDay*(end-t)/86400+x.Capacity*0.0004*(wave(x.Key.Subject, t)-1))
		})
	case GroupClients:
		fill(s, from, r.seedAt, func(t float64) float64 {
			return math.Max(0, math.Round(3*wave("clients", t)-0.5))
		})
	}
}
