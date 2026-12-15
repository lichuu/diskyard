package alerts_test

import (
	"context"
	"strings"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
)

// A Btrfs pool whose metadata is nearly full while no metadata chunk can be
// allocated raises a warning; either alone does not. Once raised it holds
// until metadata is under 80% or two chunks fit, so a pool near the limits
// does not raise and clear it by turns. A pool also low on space gets both.
func TestBtrfsMetadataAlert(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := newMutableHost()
	eng := alerts.NewEngine(st, host, nil)
	eng.Confirm = 1
	const key = "pool:btrfs:data:metadata"
	const mib = 1 << 20
	set := func(metaPct, allocatableMiB, usedPct int64) {
		// 20 GiB: 256 MiB metadata chunks.
		host.SetReport(domain.StorageReport{Pools: []domain.Pool{{
			Kind: "btrfs", Name: "data", State: "online", Mountpoint: "/mnt/data",
			SizeBytes: 20 << 30, UsedBytes: usedPct * (20 << 30) / 100, FreeBytes: (100 - usedPct) * (20 << 30) / 100,
			Allocation: &domain.BtrfsAllocation{
				DeviceBytes: 20 << 30, UnallocatedBytes: allocatableMiB * 2 * mib, MetadataProfile: "dup",
				MetadataTotalBytes: 1000 * mib, MetadataUsedBytes: metaPct*10*mib - 10*mib, GlobalReserveBytes: 10 * mib,
				MetadataAllocatableBytes: allocatableMiB * mib,
			},
		}}})
	}
	expect := func(step string, want ...string) map[string]string {
		t.Helper()
		active, err := eng.Evaluate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, a := range active {
			if strings.HasPrefix(a.Key, "pool:btrfs:data:") {
				got[a.Key] = a.Message
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %v, want %v", step, got, want)
		}
		for _, k := range want {
			if _, ok := got[k]; !ok {
				t.Fatalf("%s: %v, want %v", step, got, want)
			}
		}
		return got
	}

	set(50, 0, 60)
	expect("fully allocated, metadata half full")
	set(95, 2048, 60)
	expect("metadata nearly full with room to allocate")
	set(95, 100, 60)
	if msg := expect("nearly full and nothing to allocate", key)[key]; msg != "Pool data (btrfs) has its metadata 95% full and no room to allocate more (200.0 MiB unallocated). Writes may fail with no space left. Start a balance." {
		t.Fatalf("message %q", msg)
	}
	set(85, 100, 60)
	expect("held at 85%", key)
	set(95, 300, 60)
	expect("held with room for one chunk", key)
	set(95, 600, 60)
	expect("cleared with room for two chunks")
	set(85, 100, 60)
	expect("not raised again at 85%")
	set(95, 100, 60)
	expect("raised again", key)
	set(75, 100, 60)
	expect("cleared under 80%")

	set(95, 100, 96)
	expect("low on space too", key, "pool:btrfs:data:space")
}
