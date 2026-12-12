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
	"diskyard/internal/store"
)

// Collector records host CPU, memory, disk, and network samples directly into
// SQLite rollup tables (raw/hourly/daily) — replacing v1's 1,927-LOC 10MB
// gzipped-JSON RRD file rewriter.
type Collector struct {
	store *store.Store
	host  driver.Host
	mock  bool

	readDiskstatsFn func() (string, error)
	readNetDevFn    func() (string, error)

	mu             sync.Mutex
	prevCPU        cpuCounters
	hasCPU         bool
	prevDisk       diskCounters
	hasDisk        bool
	prevNet        netCounters
	hasNet         bool
	lastPoolSample time.Time
	lastSnap       map[string]float64
	stopCh         chan struct{}
	doneCh         chan struct{}
}

type cpuCounters struct {
	total uint64
	idle  uint64
}

type diskCounters struct {
	sectors uint64
	at      time.Time
}

type netCounters struct {
	bytes uint64
	at    time.Time
}

var wholeDiskRe = regexp.MustCompile(`^(?:sd[a-z]+|vd[a-z]+|nvme\d+n\d+|hd[a-z]+|md\d+|dm-\d+)$`)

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
	if c.stopCh != nil {
		c.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	c.stopCh = stopCh
	c.doneCh = doneCh
	c.mu.Unlock()

	if c.mock {
		c.seedMockHistory(ctx)
	}
	c.sampleOnce(ctx, time.Now().UTC())

	go func() {
		defer close(doneCh)
		tick := time.NewTicker(15 * time.Second)
		prune := time.NewTicker(1 * time.Hour)
		defer tick.Stop()
		defer prune.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case t := <-tick.C:
				c.sampleOnce(context.Background(), t.UTC())
			case t := <-prune.C:
				_ = c.store.PruneOldMetrics(context.Background(), t.UTC())
			}
		}
	}()
}

func (c *Collector) Stop() {
	c.mu.Lock()
	ch := c.stopCh
	done := c.doneCh
	c.stopCh = nil
	c.mu.Unlock()
	if ch != nil {
		close(ch)
		<-done
	}
}

func (c *Collector) seedMockHistory(ctx context.Context) {
	now := time.Now().UTC()
	existing, _ := c.store.QueryMetrics(ctx, "raw", now.Add(-1*time.Hour).Unix())
	if len(existing["cpu_pct"]) >= 10 {
		return
	}
	for i := 30; i >= 1; i-- {
		ts := now.Add(-time.Duration(i) * 2 * time.Minute)
		phase := float64(i) * 0.35
		cpu := 14 + 9*math.Sin(phase) + 4*math.Cos(phase*2.1)
		mem := 42 + 4*math.Sin(phase*0.5)
		diskMB := math.Max(0.5, 22+18*math.Sin(phase*1.3))
		netMB := math.Max(0.2, 8+7*math.Cos(phase*0.9))
		c.writePoint(ctx, ts, "cpu_pct", cpu)
		c.writePoint(ctx, ts, "mem_pct", mem)
		c.writePoint(ctx, ts, "disk_mbps", diskMB)
		c.writePoint(ctx, ts, "net_mbps", netMB)
	}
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
	c.writePoint(ctx, now, "cpu_pct", cpu)
	c.writePoint(ctx, now, "mem_pct", mem)
	c.writePoint(ctx, now, "disk_mbps", diskMB)
	c.writePoint(ctx, now, "net_mbps", netMB)
	c.samplePoolsIfDue(ctx, now)
}

func (c *Collector) samplePoolsIfDue(ctx context.Context, now time.Time) {
	if c.host == nil {
		return
	}
	c.mu.Lock()
	if !c.lastPoolSample.IsZero() && now.Sub(c.lastPoolSample) < 5*time.Minute {
		c.mu.Unlock()
		return
	}
	c.lastPoolSample = now
	c.mu.Unlock()

	stor, err := c.host.InspectStorage(ctx)
	if err != nil {
		return
	}
	var totalSize, totalUsed int64
	for _, p := range stor.Pools {
		if p.SizeBytes <= 0 {
			continue
		}
		pct := clampPct(100.0 * float64(p.UsedBytes) / float64(p.SizeBytes))
		c.writePoint(ctx, now, fmt.Sprintf("pool_used_pct:%s:%s", p.Kind, p.Name), pct)
		totalSize += p.SizeBytes
		totalUsed += p.UsedBytes
	}
	if totalSize > 0 {
		aggPct := clampPct(100.0 * float64(totalUsed) / float64(totalSize))
		c.writePoint(ctx, now, "storage_used_pct", aggPct)
	}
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

func (c *Collector) writePoint(ctx context.Context, now time.Time, series string, val float64) {
	c.mu.Lock()
	c.lastSnap[series] = val
	c.mu.Unlock()
	rawTS := now.Truncate(15 * time.Second).Unix()
	hourTS := now.Truncate(time.Hour).Unix()
	dayTS := now.Truncate(24 * time.Hour).Unix()
	_ = c.store.InsertMetric(ctx, rawTS, "raw", series, val, val)
	_ = c.store.InsertMetric(ctx, hourTS, "hourly", series, val, val)
	_ = c.store.InsertMetric(ctx, dayTS, "daily", series, val, val)
}

func (c *Collector) Query(ctx context.Context, rangeKey string) (domain.MetricsHistory, error) {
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
	series, err := c.store.QueryMetrics(ctx, tier, since.Unix())
	if err != nil {
		return domain.MetricsHistory{}, err
	}
	return domain.MetricsHistory{Range: rangeKey, Series: series}, nil
}

// RenderPrometheus renders standard Prometheus text exposition metrics for GET /metrics.
func (c *Collector) RenderPrometheus(ctx context.Context) string {
	var b strings.Builder
	b.WriteString("# HELP diskyard_up Diskyard server availability.\n# TYPE diskyard_up gauge\ndiskyard_up 1\n")

	c.mu.Lock()
	snap := make(map[string]float64, len(c.lastSnap))
	for k, v := range c.lastSnap {
		snap[k] = v
	}
	c.mu.Unlock()
	for k, v := range snap {
		if strings.HasPrefix(k, "pool_used_pct:") {
			continue
		}
		fmt.Fprintf(&b, "# TYPE diskyard_%s gauge\ndiskyard_%s %.2f\n", k, k, v)
	}

	if shares, err := c.store.ListShares(ctx); err == nil {
		fmt.Fprintf(&b, "# TYPE diskyard_shares_total gauge\ndiskyard_shares_total %d\n", len(shares))
	}
	if alerts, err := c.store.ListAlerts(ctx, false); err == nil {
		fmt.Fprintf(&b, "# TYPE diskyard_alerts_active gauge\ndiskyard_alerts_active %d\n", len(alerts))
	}
	if stor, err := c.host.InspectStorage(ctx); err == nil {
		fmt.Fprintf(&b, "# TYPE diskyard_disks_total gauge\ndiskyard_disks_total %d\n", len(stor.Disks))
		fmt.Fprintf(&b, "# TYPE diskyard_pools_total gauge\ndiskyard_pools_total %d\n", len(stor.Pools))
		for _, p := range stor.Pools {
			healthy := 0
			if p.State == "online" {
				healthy = 1
			}
			fmt.Fprintf(&b, "diskyard_pool_healthy{kind=%q,pool=%q} %d\n", p.Kind, p.Name, healthy)
			fmt.Fprintf(&b, "diskyard_pool_used_bytes{kind=%q,pool=%q} %d\n", p.Kind, p.Name, p.UsedBytes)
			fmt.Fprintf(&b, "diskyard_pool_size_bytes{kind=%q,pool=%q} %d\n", p.Kind, p.Name, p.SizeBytes)
			if p.SizeBytes > 0 {
				fmt.Fprintf(&b, "diskyard_pool_used_pct{kind=%q,pool=%q} %.2f\n", p.Kind, p.Name, clampPct(100.0*float64(p.UsedBytes)/float64(p.SizeBytes)))
			}
		}
		for _, d := range stor.Disks {
			if d.TempC != nil {
				fmt.Fprintf(&b, "diskyard_disk_temperature_celsius{disk=%q} %d\n", d.Name, *d.TempC)
			}
		}
	}
	return b.String()
}

func (c *Collector) readCPUPct() float64 {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0
	}
	fields := strings.Fields(sc.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0
	}
	var total, idle uint64
	for i, s := range fields[1:] {
		v, _ := strconv.ParseUint(s, 10, 64)
		total += v
		if i == 3 || i == 4 {
			idle += v
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasCPU {
		c.prevCPU = cpuCounters{total: total, idle: idle}
		c.hasCPU = true
		return 0
	}
	dt := total - c.prevCPU.total
	di := idle - c.prevCPU.idle
	c.prevCPU = cpuCounters{total: total, idle: idle}
	if dt == 0 {
		return 0
	}
	return 100.0 * float64(dt-di) / float64(dt)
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
	sectors := parseProcDiskstats(raw)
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
	if dt <= 0 || sectors < prev {
		return 0
	}
	return float64(sectors-prev) * 512.0 / dt / 1e6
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
	totalBytes := parseProcNetDev(raw)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasNet {
		c.prevNet = netCounters{bytes: totalBytes, at: now}
		c.hasNet = true
		return 0
	}
	dt := now.Sub(c.prevNet.at).Seconds()
	prev := c.prevNet.bytes
	c.prevNet = netCounters{bytes: totalBytes, at: now}
	if dt <= 0 || totalBytes < prev {
		return 0
	}
	return float64(totalBytes-prev) / dt / 1e6
}

// parseProcDiskstats sums read and written sectors across whole-disk block devices
// from /proc/diskstats, ignoring partitions so I/O is not double-counted.
func parseProcDiskstats(raw string) uint64 {
	var total uint64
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
		total += readSectors + writeSectors
	}
	return total
}

// parseProcNetDev sums RX and TX bytes across all non-loopback interfaces from /proc/net/dev.
func parseProcNetDev(raw string) uint64 {
	var total uint64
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
		total += rxBytes + txBytes
	}
	return total
}
