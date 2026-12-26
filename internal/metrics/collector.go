package metrics

import (
	"bufio"
	"context"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// Collector records host CPU, memory, disk, and network samples directly into
// SQLite rollup tables (raw/hourly/daily) — replacing v1's 1,927-LOC 10MB
// gzipped-JSON RRD file rewriter.
type Collector struct {
	store *store.Store
	host  driver.Host
	mock  bool

	// version and jobs are set by Attach; /metrics reports them.
	version string
	jobs    *jobs.Engine

	readDiskstatsFn func() (string, error)
	readNetDevFn    func() (string, error)
	readCPUStatFn   func() (string, error)
	physicalIfaceFn func(name string) bool

	mu             sync.Mutex
	prevCPU        cpuCounters
	hasCPU         bool
	prevDisk       diskCounters
	hasDisk        bool
	prevNet        netCounters
	hasNet         bool
	lastPoolSample time.Time
	lastSnap       map[string]float64
	cancel         context.CancelFunc
	doneCh         chan struct{}
}

type cpuCounters struct {
	total uint64
	idle  uint64
}

// diskCounters and netCounters keep per-device counters so a device that
// appears (hotplug), disappears, or resets/wraps its counter only drops its
// own delta for one sample instead of zeroing or spiking the whole host.
type diskCounters struct {
	sectors map[string]uint64
	at      time.Time
}

type netCounters struct {
	bytes map[string]uint64
	at    time.Time
}

// wholeDiskRe matches physical whole-disk block devices only. Stacked virtual
// devices (md RAID, device-mapper/LVM/LUKS, loop, zram) are excluded: their
// I/O is also accounted on the member disks, so counting them would double
// (md on sd) or triple (dm on md on sd) the reported throughput.
var wholeDiskRe = regexp.MustCompile(`^(?:sd[a-z]+|vd[a-z]+|xvd[a-z]+|hd[a-z]+|nvme\d+n\d+|mmcblk\d+)$`)

func NewCollector(st *store.Store, host driver.Host, mock bool) *Collector {
	return &Collector{
		store:    st,
		host:     host,
		mock:     mock,
		lastSnap: make(map[string]float64),
	}
}

func (c *Collector) Start(ctx context.Context) {
	c.mu.Lock()
	if c.cancel != nil {
		c.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	c.cancel = cancel
	c.doneCh = doneCh
	c.mu.Unlock()

	if c.mock {
		c.seedMockHistory(ctx)
		c.sampleOnce(ctx, time.Now().UTC())
	}

	go func() {
		defer close(doneCh)
		defer cancel()
		// A slow storage agent must not delay the first HTTP request.
		if !c.mock && ctx.Err() == nil {
			c.sampleOnce(ctx, time.Now().UTC())
		}
		tick := time.NewTicker(15 * time.Second)
		prune := time.NewTicker(1 * time.Hour)
		defer tick.Stop()
		defer prune.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case t := <-tick.C:
				c.sampleOnce(ctx, t.UTC())
			case t := <-prune.C:
				_ = c.store.PruneOldMetrics(ctx, t.UTC())
			}
		}
	}()
}

func (c *Collector) Stop() {
	c.mu.Lock()
	cancel, done := c.cancel, c.doneCh
	c.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
		c.mu.Lock()
		if c.doneCh == done {
			c.cancel, c.doneCh = nil, nil
		}
		c.mu.Unlock()
	}
}

func (c *Collector) seedMockHistory(ctx context.Context) {
	now := time.Now().UTC()
	existing, _ := c.store.QueryMetrics(ctx, "raw", now.Add(-1*time.Hour).Unix())
	if len(existing["cpu_pct"]) >= 10 {
		return
	}
	var disks []domain.Disk
	if c.host != nil {
		if stor, err := c.host.InspectStorage(ctx); err == nil {
			disks = stor.Disks
		}
	}
	var batch metricBatch
	for i := 30; i >= 1; i-- {
		ts := now.Add(-time.Duration(i) * 2 * time.Minute)
		phase := float64(i) * 0.35
		cpu := 14 + 9*math.Sin(phase) + 4*math.Cos(phase*2.1)
		mem := 42 + 4*math.Sin(phase*0.5)
		diskMB := math.Max(0.5, 22+18*math.Sin(phase*1.3))
		netMB := math.Max(0.2, 8+7*math.Cos(phase*0.9))
		batch.add(ts, "cpu_pct", cpu)
		batch.add(ts, "mem_pct", mem)
		batch.add(ts, "disk_mbps", diskMB)
		batch.add(ts, "net_mbps", netMB)
		for n, d := range disks {
			if d.TempC != nil {
				batch.add(ts, DiskTempSeries(d), float64(*d.TempC)+math.Round(2*math.Sin(phase*0.6+float64(n))))
			}
		}
	}
	_ = c.store.InsertMetricSamples(ctx, batch)
}

func (c *Collector) sampleOnce(ctx context.Context, now time.Time) {
	var cpu, mem, diskMB, netMB float64
	if c.mock {
		phase := float64(now.Unix()%3600) / 120.0
		cpu = 16 + 8*math.Sin(phase)
		mem = 43 + 3*math.Cos(phase*0.4)
		diskMB = math.Max(1, 20+14*math.Sin(phase*1.7))
		netMB = math.Max(0.5, 9+6*math.Cos(phase*1.1))
	} else {
		cpu = c.readCPUPct()
		mem = readMemPct()
		diskMB = c.readDiskMBps(now)
		netMB = c.readNetMBps(now)
	}
	var batch metricBatch
	batch.add(now, "cpu_pct", cpu)
	batch.add(now, "mem_pct", mem)
	batch.add(now, "disk_mbps", diskMB)
	batch.add(now, "net_mbps", netMB)
	c.writeBatch(ctx, batch)
	c.samplePoolsIfDue(ctx, now)
}

func (c *Collector) samplePoolsIfDue(ctx context.Context, now time.Time) {
	if c.host == nil {
		return
	}
	c.mu.Lock()
	if elapsed := now.Sub(c.lastPoolSample); !c.lastPoolSample.IsZero() && elapsed >= 0 && elapsed < 5*time.Minute {
		c.mu.Unlock()
		return
	}
	c.lastPoolSample = now
	c.mu.Unlock()

	stor, err := c.host.InspectStorage(ctx)
	if err != nil {
		return
	}
	var batch metricBatch
	for _, d := range stor.Disks {
		if d.TempC != nil {
			batch.add(now, DiskTempSeries(d), float64(*d.TempC))
		}
	}
	var totalSize, totalUsed int64
	for _, p := range stor.Pools {
		if p.SizeBytes <= 0 {
			continue
		}
		pct := clampPct(100.0 * float64(p.UsedBytes) / float64(p.SizeBytes))
		batch.add(now, fmt.Sprintf("pool_used_pct:%s:%s", p.Kind, p.Name), pct)
		// The bytes too: a pool that gets a bigger or another disk changes its
		// percent without a file being written, and the Overview charts bytes.
		batch.add(now, fmt.Sprintf("pool_used_bytes:%s:%s", p.Kind, p.Name), float64(p.UsedBytes))
		totalSize += p.SizeBytes
		totalUsed += p.UsedBytes
	}
	if totalSize > 0 {
		aggPct := clampPct(100.0 * float64(totalUsed) / float64(totalSize))
		batch.add(now, "storage_used_pct", aggPct)
	} else {
		// A successful inspection with no measurable pools supersedes the
		// previous gauge. Its historical points still belong in the store.
		c.mu.Lock()
		delete(c.lastSnap, "storage_used_pct")
		c.mu.Unlock()
	}
	c.writeBatch(ctx, batch)
}

// DiskTempSeries names a disk's temperature history. It goes by serial number:
// sda can be another disk after a restart.
func DiskTempSeries(d domain.Disk) string {
	if d.Serial != "" {
		return "disk_temp_c:" + d.Serial
	}
	return "disk_temp_c:" + d.Name
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

type metricBatch []store.MetricSample

func (batch *metricBatch) add(at time.Time, series string, value float64) {
	*batch = append(*batch, store.MetricSample{At: at, Series: series, Value: value})
}

func (c *Collector) writeBatch(ctx context.Context, batch metricBatch) {
	// Prometheus gets individual pools and disks from a fresh inspection.
	// Keep only host gauges here so removed disks do not accumulate.
	c.mu.Lock()
	for _, sample := range batch {
		if _, ok := sampledHelp[sample.Series]; ok {
			c.lastSnap[sample.Series] = sample.Value
		}
	}
	c.mu.Unlock()
	_ = c.store.InsertMetricSamples(ctx, batch)
}

// Selection narrows a history query; the zero value asks for everything.
type Selection struct {
	Prefix string   // only series whose name starts with this
	Series []string // only these series
	Points int      // thin each series to at most about this many points
}

func (c *Collector) Query(ctx context.Context, rangeKey string) (domain.MetricsHistory, error) {
	return c.QuerySelection(ctx, rangeKey, Selection{})
}

func (c *Collector) QuerySelection(ctx context.Context, rangeKey string, sel Selection) (domain.MetricsHistory, error) {
	now := time.Now().UTC()
	tier := "raw"
	since := now.Add(-1 * time.Hour)
	switch rangeKey {
	case "24h":
		tier = "raw"
		since = now.Add(-24 * time.Hour)
	case "7d":
		tier = "hourly"
		since = now.Add(-7 * 24 * time.Hour)
	case "30d":
		tier = "daily"
		since = now.Add(-30 * 24 * time.Hour)
	case "90d":
		tier = "daily"
		since = now.Add(-90 * 24 * time.Hour)
	case "1y":
		tier = "daily"
		since = now.Add(-365 * 24 * time.Hour)
	case "2y":
		tier = "daily"
		since = now.Add(-730 * 24 * time.Hour)
	default:
		rangeKey = "1h"
	}
	series, err := c.store.QueryMetricSeries(ctx, tier, since.Unix(), sel.Prefix, sel.Series)
	if err != nil {
		return domain.MetricsHistory{}, err
	}
	if sel.Points > 0 {
		for name, pts := range series {
			series[name] = thin(pts, int64(now.Sub(since).Seconds()), sel.Points)
		}
	}
	return domain.MetricsHistory{Range: rangeKey, Series: series}, nil
}

// thin keeps at most about limit of the points of a span of seconds: the
// lowest and the highest of each stretch of time, and the newest. They are
// points as stored, not means, so a line through them keeps its peaks and
// still ends at the latest value. Stretches start at fixed times, so the same
// points are kept from one call to the next.
func thin(pts []domain.MetricPoint, span int64, limit int) []domain.MetricPoint {
	if len(pts) <= limit {
		return pts
	}
	// Two points a stretch, one stretch more for the cut ones at both ends,
	// and the newest point.
	stretches := int64(max(1, (limit-1)/2-1))
	width := max(1, (span+stretches-1)/stretches)
	out := make([]domain.MetricPoint, 0, limit)
	for i := 0; i < len(pts); {
		low, high, end := i, i, i+1
		for ; end < len(pts) && pts[end].TS/width == pts[i].TS/width; end++ {
			if pts[end].Mean < pts[low].Mean {
				low = end
			}
			// The last of equals: a flat stretch keeps two points like any
			// other, for charts that space points evenly.
			if pts[end].Max >= pts[high].Max {
				high = end
			}
		}
		out = append(out, pts[min(low, high)])
		if low != high {
			out = append(out, pts[max(low, high)])
		}
		i = end
	}
	if last := pts[len(pts)-1]; out[len(out)-1].TS != last.TS {
		out = append(out, last)
	}
	return out
}

func (c *Collector) readCPUPct() float64 {
	var raw string
	if c.readCPUStatFn != nil {
		var err error
		if raw, err = c.readCPUStatFn(); err != nil {
			return 0
		}
	} else {
		b, err := os.ReadFile("/proc/stat")
		if err != nil {
			return 0
		}
		raw = string(b)
	}
	total, idle, ok := parseProcStatCPU(raw)
	if !ok {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasCPU {
		c.prevCPU = cpuCounters{total: total, idle: idle}
		c.hasCPU = true
		return 0
	}
	prev := c.prevCPU
	c.prevCPU = cpuCounters{total: total, idle: idle}
	// iowait is not monotonic on some kernels (it can go backwards on
	// NO_HZ systems), so guard every subtraction against unsigned underflow.
	if total <= prev.total {
		return 0
	}
	dt := total - prev.total
	var di uint64
	if idle > prev.idle {
		di = idle - prev.idle
	}
	if di > dt {
		di = dt
	}
	return clampPct(100.0 * float64(dt-di) / float64(dt))
}

// parseProcStatCPU returns the aggregate busy+idle jiffies and the idle
// (idle+iowait) jiffies from the first line of /proc/stat. Only user..steal
// are summed: guest and guest_nice are already included in user and nice.
func parseProcStatCPU(raw string) (total, idle uint64, ok bool) {
	line, _, _ := strings.Cut(raw, "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	vals := fields[1:]
	if len(vals) > 8 {
		vals = vals[:8]
	}
	for i, s := range vals {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		total += v
		if i == 3 || i == 4 {
			idle += v
		}
	}
	return total, idle, true
}

func readMemPct() float64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	var total, avail float64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.ParseFloat(fields[1], 64)
		switch fields[0] {
		case "MemTotal:":
			total = v
		case "MemAvailable:":
			avail = v
		}
	}
	if total <= 0 {
		return 0
	}
	return 100.0 * (total - avail) / total
}

func (c *Collector) readDiskMBps(now time.Time) float64 {
	var (
		raw string
		err error
	)
	if c.readDiskstatsFn != nil {
		raw, err = c.readDiskstatsFn()
	} else {
		var b []byte
		b, err = os.ReadFile("/proc/diskstats")
		raw = string(b)
	}
	if err != nil {
		return 0
	}
	sectors := parseProcDiskstatsDevices(raw)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasDisk {
		c.prevDisk = diskCounters{sectors: sectors, at: now}
		c.hasDisk = true
		return 0
	}
	dt := now.Sub(c.prevDisk.at).Seconds()
	prev := c.prevDisk.sectors
	c.prevDisk = diskCounters{sectors: sectors, at: now}
	if dt <= 0 {
		return 0
	}
	return float64(sumCounterDeltas(prev, sectors)) * 512.0 / dt / 1e6
}

func (c *Collector) readNetMBps(now time.Time) float64 {
	var (
		raw string
		err error
	)
	if c.readNetDevFn != nil {
		raw, err = c.readNetDevFn()
	} else {
		var b []byte
		b, err = os.ReadFile("/proc/net/dev")
		raw = string(b)
	}
	if err != nil {
		return 0
	}
	isPhysical := c.physicalIfaceFn
	if isPhysical == nil {
		isPhysical = sysfsPhysicalIface
	}
	counters := selectNetIfaces(parseProcNetDevIfaces(raw), isPhysical)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasNet {
		c.prevNet = netCounters{bytes: counters, at: now}
		c.hasNet = true
		return 0
	}
	dt := now.Sub(c.prevNet.at).Seconds()
	prev := c.prevNet.bytes
	c.prevNet = netCounters{bytes: counters, at: now}
	if dt <= 0 {
		return 0
	}
	return float64(sumCounterDeltas(prev, counters)) / dt / 1e6
}

// sumCounterDeltas adds each device's increase since prev. A device that is
// new (no baseline yet) or whose counter went backwards (reset on re-plug or a
// 32-bit wrap) contributes nothing for this sample rather than its whole
// lifetime total or an unsigned-underflow spike.
func sumCounterDeltas(prev, cur map[string]uint64) uint64 {
	var total uint64
	for dev, v := range cur {
		p, ok := prev[dev]
		if !ok || v < p {
			continue
		}
		total += v - p
	}
	return total
}

// parseProcDiskstatsDevices returns read+written sectors per physical
// whole-disk block device from /proc/diskstats (see wholeDiskRe).
func parseProcDiskstatsDevices(raw string) map[string]uint64 {
	out := make(map[string]uint64)
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 {
			continue
		}
		if !wholeDiskRe.MatchString(fields[2]) {
			continue
		}
		readSectors, err1 := strconv.ParseUint(fields[5], 10, 64)
		writeSectors, err2 := strconv.ParseUint(fields[9], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out[fields[2]] = readSectors + writeSectors
	}
	return out
}

// parseProcDiskstats sums read and written sectors across physical whole-disk
// block devices, ignoring partitions and stacked md/dm devices so I/O is not
// double-counted.
func parseProcDiskstats(raw string) uint64 {
	var total uint64
	for _, v := range parseProcDiskstatsDevices(raw) {
		total += v
	}
	return total
}

// parseProcNetDevIfaces returns RX+TX bytes per non-loopback interface from
// /proc/net/dev.
func parseProcNetDevIfaces(raw string) map[string]uint64 {
	out := make(map[string]uint64)
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		iface, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		iface = strings.TrimSpace(iface)
		if iface == "" || iface == "lo" {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 9 {
			continue
		}
		rxBytes, err1 := strconv.ParseUint(fields[0], 10, 64)
		txBytes, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out[iface] = rxBytes + txBytes
	}
	return out
}

// virtualIfacePrefixes name interfaces whose traffic is also carried by a
// physical NIC (bridges, veth pairs, tunnels), so counting them double-counts.
var virtualIfacePrefixes = []string{
	"veth", "docker", "br-", "virbr", "vnet", "tap", "tun", "wg", "tailscale", "zt",
	"cni", "flannel", "cali", "vxlan", "kube", "podman", "lxcbr", "ifb", "dummy",
}

func isVirtualIfaceName(name string) bool {
	if name == "lo" {
		return true
	}
	for _, p := range virtualIfacePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// sysfsPhysicalIface reports whether /sys/class/net/<name> is backed by a
// hardware (or virtio) device. Bridges, bonds, VLANs, veth and tunnels have no
// "device" link.
func sysfsPhysicalIface(name string) bool {
	if name == "" || strings.ContainsAny(name, "/\x00") || name == "." || name == ".." {
		return false
	}
	_, err := os.Stat("/sys/class/net/" + name + "/device")
	return err == nil
}

// selectNetIfaces keeps physical NICs only. When none is identifiable (for
// example inside a container where eth0 is a veth), it falls back to every
// interface whose name is not a well-known virtual one.
func selectNetIfaces(all map[string]uint64, isPhysical func(string) bool) map[string]uint64 {
	out := make(map[string]uint64)
	for name, v := range all {
		if isPhysical(name) {
			out[name] = v
		}
	}
	if len(out) > 0 {
		return out
	}
	for name, v := range all {
		if !isVirtualIfaceName(name) {
			out[name] = v
		}
	}
	return out
}

// parseProcNetDev sums RX and TX bytes across non-loopback, non-virtual
// interfaces from /proc/net/dev.
func parseProcNetDev(raw string) uint64 {
	var total uint64
	for _, v := range selectNetIfaces(parseProcNetDevIfaces(raw), func(string) bool { return false }) {
		total += v
	}
	return total
}
