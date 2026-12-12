package metrics

import (
	"context"
	"time"
)

// Test exports for black-box tests in package metrics_test.
var (
	ParseProcDiskstats = parseProcDiskstats
	ParseProcNetDev    = parseProcNetDev
	ParseProcStatCPU   = parseProcStatCPU
	SelectNetIfaces    = selectNetIfaces
	ParseNetDevIfaces  = parseProcNetDevIfaces
)

func (c *Collector) SetPhysicalIfaceForTest(fn func(string) bool) {
	c.physicalIfaceFn = fn
}

func (c *Collector) SetCPUStatReaderForTest(fn func() (string, error)) {
	c.readCPUStatFn = fn
}

func (c *Collector) ReadCPUPctForTest() float64 {
	return c.readCPUPct()
}

func (c *Collector) SetProcReadersForTest(diskstats, netdev func() (string, error)) {
	c.readDiskstatsFn = diskstats
	c.readNetDevFn = netdev
}

func (c *Collector) SampleOnceForTest(ctx context.Context, now time.Time) {
	c.sampleOnce(ctx, now)
}
