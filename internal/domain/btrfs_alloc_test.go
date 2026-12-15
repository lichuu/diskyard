package domain_test

import (
	"testing"

	"diskyard/internal/domain"
)

const mib = 1024 * 1024

func TestBtrfsAllocatable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile string
		free    []int64
		want    int64 // within 2 MiB per device below: each device's first MiB is never allocated
	}{
		{"single, one device", "single", []int64{10 * gib}, 10 * gib},
		{"single uses every device in turn", "single", []int64{3 * gib, 1 * gib}, 4 * gib},
		{"dup stores two copies on one device", "dup", []int64{2 * gib}, 1 * gib},
		{"dup on the device with room", "DUP", []int64{0, 4 * gib}, 2 * gib},
		{"raid1, two equal devices", "raid1", []int64{4 * gib, 4 * gib}, 4 * gib},
		{"raid1, two unequal devices with room on one only", "RAID1", []int64{10 * gib, 0}, 0},
		{"raid1, two unequal devices", "raid1", []int64{10 * gib, 1 * gib}, 1 * gib},
		{"raid1, three devices share the copies", "raid1", []int64{5 * gib, 5 * gib, 5 * gib}, 7*gib + gib/2},
		{"raid1, one large and two small", "raid1", []int64{10 * gib, 1 * gib, 1 * gib}, 2 * gib},
		{"raid1c3 with room on two devices", "raid1c3", []int64{4 * gib, 4 * gib, 0}, 0},
		{"raid1c3 with room on three", "RAID1C3", []int64{4 * gib, 4 * gib, 2 * gib}, 2 * gib},
		{"raid1c4 with room on three of four", "raid1c4", []int64{4 * gib, 4 * gib, 4 * gib, 0}, 0},
		{"raid10 on three devices uses two at a time", "raid10", []int64{4 * gib, 4 * gib, 4 * gib}, 6 * gib},
		{"raid10 with room on one", "raid10", []int64{8 * gib, 0, 0, 0}, 0},
		{"raid0 stripes then goes on alone", "raid0", []int64{2 * gib, 6 * gib}, 8 * gib},
		{"raid5 keeps one stripe for parity", "raid5", []int64{4 * gib, 4 * gib, 4 * gib}, 8 * gib},
		{"raid5 on two devices", "raid5", []int64{4 * gib, 4 * gib, 0}, 4 * gib},
		{"raid6 with room on two", "raid6", []int64{4 * gib, 4 * gib, 0}, 0},
		{"raid6 on four", "raid6", []int64{4 * gib, 4 * gib, 4 * gib, 4 * gib}, 8 * gib},
		{"under a megabyte is nothing", "single", []int64{mib / 2}, 0},
		{"no devices", "raid1", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.BtrfsAllocatable(tc.profile, tc.free, 0)
			slack := int64(2 * mib * len(tc.free))
			if got > tc.want || got < tc.want-slack {
				t.Fatalf("BtrfsAllocatable(%s, %v) = %d (%.3f GiB), want %.3f GiB", tc.profile, tc.free, got, float64(got)/gib, float64(tc.want)/gib)
			}
		})
	}
	if got := domain.BtrfsAllocatable("raid7", []int64{gib}, 0); got != -1 {
		t.Fatalf("unknown profile = %d, want -1", got)
	}
	if got := domain.BtrfsAllocatable("single", []int64{1 << 50}, 0); got != domain.BtrfsAllocatableLimit {
		t.Fatalf("a huge device = %d, want the limit %d", got, int64(domain.BtrfsAllocatableLimit))
	}
	if got := domain.BtrfsAllocatable("raid1", []int64{8 * gib, 8 * gib}, 3*gib); got != 3*gib {
		t.Fatalf("limit 3 GiB = %d", got)
	}
}

func TestBtrfsMetadataLow(t *testing.T) {
	// A 20 GiB filesystem: 256 MiB metadata chunks.
	small := func(usedPct float64, allocatable int64) domain.BtrfsAllocation {
		return domain.BtrfsAllocation{
			DeviceBytes: 20 * gib, MetadataProfile: "dup",
			MetadataTotalBytes: 1 * gib, MetadataUsedBytes: int64(usedPct*gib/100) - 16*mib, GlobalReserveBytes: 16 * mib,
			MetadataAllocatableBytes: allocatable,
		}
	}
	// A 4 TB filesystem: 1 GiB metadata chunks.
	large := func(usedPct float64, allocatable int64) domain.BtrfsAllocation {
		a := small(usedPct, allocatable)
		a.DeviceBytes = 4000 * gib
		return a
	}
	for _, tc := range []struct {
		name   string
		a      domain.BtrfsAllocation
		raised bool
		want   bool
	}{
		{"metadata nearly full, nothing to allocate", small(95, 0), false, true},
		{"fully allocated alone is no problem", small(50, 0), false, false},
		{"metadata nearly full with room for a chunk", small(95, 300*mib), false, false},
		{"just past the limits", small(90.5, 255*mib), false, true},
		{"a chunk on a large pool is 1 GiB", large(95, 600*mib), false, true},
		{"room for a chunk on a large pool", large(95, 1*gib), false, false},
		{"the global reserve counts as used", domain.BtrfsAllocation{DeviceBytes: 20 * gib, MetadataProfile: "dup", MetadataTotalBytes: gib, MetadataUsedBytes: 400 * mib, GlobalReserveBytes: 540 * mib}, false, true},
		// Held: an alert raised stays until usage falls under 80% or two chunks fit.
		{"raised, usage down to 85%", small(85, 0), true, true},
		{"raised, usage under 80%", small(79, 0), true, false},
		{"not raised at 85%", small(85, 0), false, false},
		{"raised, room for one chunk", small(95, 300*mib), true, true},
		{"raised, room for two chunks", small(95, 512*mib), true, false},
		{"mixed block groups are not judged", domain.BtrfsAllocation{DeviceBytes: gib, MetadataTotalBytes: gib, MetadataUsedBytes: gib}, false, false},
		{"no metadata read", domain.BtrfsAllocation{DeviceBytes: gib}, false, false},
		{"unknown profile", func() domain.BtrfsAllocation { a := small(99, -1); return a }(), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.BtrfsMetadataLow(tc.a, tc.raised); got != tc.want {
				t.Fatalf("BtrfsMetadataLow(%+v, %v) = %v, want %v (used %.1f%%)", tc.a, tc.raised, got, tc.want, domain.BtrfsMetadataUsedPct(tc.a))
			}
		})
	}
}
