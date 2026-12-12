package metrics

import (
	"context"
	"time"
)

// Test exports for black-box tests in package metrics_test.
var (
	ParseProcDiskstats = parseProcDiskstats
	ParseProcNetDev    = parseProcNetDev
)

func (c *Collector) SetProcReadersForTest(diskstats, netdev func() (string, error)) {
	c.readDiskstatsFn = diskstats
	c.readNetDevFn = netdev
}

func (c *Collector) SampleOnceForTest(ctx context.Context, now time.Time) {
	c.sampleOnce(ctx, now)
}
