package alerts

import (
	"testing"
	"time"

	"diskyard/internal/domain"
)

// A Btrfs filesystem without a label gets a generated name, which means
// nothing to the owner: the alert names it by its mount folder instead, and
// the alert key keeps the real name so nothing already raised is lost.
func TestPoolAlertNamesAGeneratedPoolByItsFolder(t *testing.T) {
	const gib = int64(1) << 30
	full := func(name, mount string) domain.Pool {
		return domain.Pool{
			Kind: "btrfs", Name: name, State: "online", Mountpoint: mount,
			SizeBytes: 500 * gib, UsedBytes: 490 * gib, FreeBytes: 10 * gib,
		}
	}
	for _, tc := range []struct {
		pool    domain.Pool
		key     string
		message string
	}{
		{full("btrfs-5509e150", "/mnt/cache"), "pool:btrfs:btrfs-5509e150:space", "Pool cache (btrfs) is 98% full (10.0 GiB free)."},
		{full("btrfs-5509e150", "/mnt/cache/"), "pool:btrfs:btrfs-5509e150:space", "Pool cache (btrfs) is 98% full (10.0 GiB free)."},
		// Not mounted: there is no better name to give.
		{full("btrfs-5509e150", ""), "pool:btrfs:btrfs-5509e150:space", "Pool btrfs-5509e150 (btrfs) is 98% full (10.0 GiB free)."},
		// A name the owner chose stays.
		{full("media", "/mnt/cache"), "pool:btrfs:media:space", "Pool media (btrfs) is 98% full (10.0 GiB free)."},
		{full("btrfs-backup", "/mnt/b"), "pool:btrfs:btrfs-backup:space", "Pool btrfs-backup (btrfs) is 98% full (10.0 GiB free)."},
	} {
		var g gathered
		poolProblems(tc.pool, time.Now(), domain.DefaultAlertLimits(), false, &g)
		if len(g.problems) != 1 {
			t.Fatalf("%s at %q: got %d problems, want 1: %+v", tc.pool.Name, tc.pool.Mountpoint, len(g.problems), g.problems)
		}
		p := g.problems[0]
		if p.Key != tc.key || p.Message != tc.message || p.Level != "critical" {
			t.Errorf("%s at %q: got %q %q %q, want %q %q critical", tc.pool.Name, tc.pool.Mountpoint, p.Key, p.Message, p.Level, tc.key, tc.message)
		}
	}
}
