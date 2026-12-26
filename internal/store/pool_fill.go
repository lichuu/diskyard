package store

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// Pool usage series, as the metrics collector names them: the prefix, then
// "kind:name".
const (
	poolUsedPct   = "pool_used_pct:"
	poolUsedBytes = "pool_used_bytes:"
)

// PoolUsageHistories returns the kept usage of every pool, by "kind:name":
// readings of the last day, hourly means of the last week and daily means of
// the last year, as the Overview asks for them.
func (s *Store) PoolUsageHistories(ctx context.Context, now time.Time) (map[string]domain.PoolUsageHistory, error) {
	out := map[string]domain.PoolUsageHistory{}
	for _, t := range []struct {
		tier  string
		since time.Duration
		set   func(*domain.PoolUsageHistory) *domain.UsageSeries
	}{
		{"raw", 24 * time.Hour, func(h *domain.PoolUsageHistory) *domain.UsageSeries { return &h.Raw }},
		{"hourly", 7 * 24 * time.Hour, func(h *domain.PoolUsageHistory) *domain.UsageSeries { return &h.Hourly }},
		{"daily", 365 * 24 * time.Hour, func(h *domain.PoolUsageHistory) *domain.UsageSeries { return &h.Daily }},
	} {
		// "pool_used_" up to, not including, "pool_used`": the index reads
		// only the pools' series.
		rows, err := s.reader(ctx).QueryContext(ctx,
			`SELECT series, ts, mean FROM metrics WHERE tier = ? AND series >= 'pool_used_' AND series < 'pool_used`+"`"+`' AND ts >= ? ORDER BY series, ts`,
			t.tier, now.Add(-t.since).Unix())
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var series string
			var pt domain.MetricPoint
			if err := rows.Scan(&series, &pt.TS, &pt.Mean); err != nil {
				rows.Close()
				return nil, err
			}
			var pool string
			var pct bool
			switch {
			case strings.HasPrefix(series, poolUsedBytes):
				pool = strings.TrimPrefix(series, poolUsedBytes)
			case strings.HasPrefix(series, poolUsedPct):
				pool, pct = strings.TrimPrefix(series, poolUsedPct), true
			default:
				continue
			}
			h := out[pool]
			ser := t.set(&h)
			if pct {
				ser.Pct = append(ser.Pct, pt)
			} else {
				ser.Bytes = append(ser.Bytes, pt)
			}
			out[pool] = h
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// EstimatePoolFill sets each pool's FullInSeconds from its kept usage
// (domain.PoolUsageLine and PoolFullIn). A pool whose filling alert is
// raised is judged as holding, so one large copy does not end it. LVM
// volume groups and mdadm arrays report no filesystem use and get none. It
// also says whether a Btrfs pool's metadata is low (domain.BtrfsMetadataLow),
// held the same way while its alert is raised. The pools, and their
// allocation, are copied first: rep may share them with a remembered report.
func (s *Store) EstimatePoolFill(ctx context.Context, rep *domain.StorageReport, now time.Time) error {
	rep.Pools = slices.Clone(rep.Pools)
	hist, err := s.PoolUsageHistories(ctx, now)
	if err != nil {
		return err
	}
	states, err := s.ListAlertStates(ctx)
	if err != nil {
		return err
	}
	raised := map[string]bool{}
	for _, a := range states {
		raised[a.Key] = a.Raised
	}
	for i := range rep.Pools {
		p := &rep.Pools[i]
		p.FullInSeconds = nil
		if p.Allocation != nil {
			a := *p.Allocation
			a.MetadataLow = p.Kind == "btrfs" && domain.BtrfsMetadataLow(a, raised[domain.BtrfsMetadataKey(p.Name)])
			p.Allocation = &a
		}
		if p.Kind == "lvm" || p.Kind == "mdadm" || p.SizeBytes <= 0 {
			continue
		}
		line := domain.PoolUsageLine(hist[p.Kind+":"+p.Name], p.SizeBytes, p.UsedBytes, now.Unix())
		if t, ok := domain.PoolFullIn(line, p.SizeBytes, raised[domain.PoolFillingKey(p.Kind, p.Name)]); ok {
			secs := int64(math.Round(t))
			p.FullInSeconds = &secs
		}
	}
	return nil
}
