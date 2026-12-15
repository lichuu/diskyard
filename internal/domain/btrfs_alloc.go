package domain

import (
	"slices"
	"strings"
)

// Btrfs keeps space in chunks: a chunk is allocated for data or for metadata
// and then filled. Once every byte of the disks is in a chunk, full allocation
// alone is normal: data chunks have room inside them. The danger is metadata
// that is nearly full while no new metadata chunk can be allocated: then
// writes fail with "no space left" though the pool shows free space.

// BtrfsAllocation is how a mounted Btrfs filesystem's disks are divided into
// chunks, as `btrfs filesystem usage -b` reports it.
type BtrfsAllocation struct {
	// DeviceBytes is the size of every device together.
	DeviceBytes int64 `json:"deviceBytes"`
	// UnallocatedBytes is the space on the devices that is in no chunk, raw:
	// a RAID1 chunk takes room on two devices.
	UnallocatedBytes int64 `json:"unallocatedBytes"`
	// MetadataProfile is the metadata profile, lower case (dup, raid1);
	// absent when data and metadata share chunks (mixed block groups).
	MetadataProfile string `json:"metadataProfile,omitempty"`
	// MetadataTotalBytes is the size of the metadata chunks and
	// MetadataUsedBytes what is used in them, both as stored once.
	MetadataTotalBytes int64 `json:"metadataTotalBytes"`
	MetadataUsedBytes  int64 `json:"metadataUsedBytes"`
	// GlobalReserveBytes is the part of the metadata chunks Btrfs keeps back
	// for its own use when they are full.
	GlobalReserveBytes int64 `json:"globalReserveBytes"`
	// MetadataAllocatableBytes is how much metadata can still be put in new
	// chunks, as stored once, given what each device has unallocated and
	// how many devices the metadata profile needs (BtrfsAllocatable). At
	// most BtrfsAllocatableLimit.
	MetadataAllocatableBytes int64 `json:"metadataAllocatableBytes"`
	// MetadataLow says metadata is nearly full with no room for a new
	// chunk (BtrfsMetadataLow), judged by the console.
	MetadataLow bool `json:"metadataLow,omitempty"`
}

const (
	btrfsStripeLen = 64 << 10
	// btrfsDeviceStart is the start of every device, which Btrfs never
	// allocates.
	btrfsDeviceStart = 1 << 20
	// BtrfsAllocatableLimit is as far as BtrfsAllocatable counts: well past
	// any threshold, and it keeps the count short on large pools.
	BtrfsAllocatableLimit = 64 << 30

	// A metadata chunk is 1 GiB on a filesystem over 50 GiB and 256 MiB on a
	// smaller one, as the kernel sizes them.
	btrfsSmallFS        = 50 << 30
	btrfsSmallMetaChunk = 256 << 20
	btrfsMetaChunk      = 1 << 30

	// Metadata is nearly full when what is used of its chunks, with the
	// global reserve counted as used, reaches btrfsMetaFullPct; an alert
	// already raised stays until that falls under btrfsMetaHoldPct. Usage
	// moves in small steps as files come and go: ten points between the two
	// keep it from raising and clearing the alert by turns.
	btrfsMetaFullPct = 90
	btrfsMetaHoldPct = 80
	// Nothing is left to allocate when less than btrfsMetaChunksLow metadata
	// chunks can still be allocated; a raised alert stays until
	// btrfsMetaChunksHold can. One chunk is the danger: the next one that
	// metadata needs may not fit. Two to clear means a balance has to win
	// back real room, not one chunk the next copy uses again.
	btrfsMetaChunksLow  = 1
	btrfsMetaChunksHold = 2
)

// btrfsProfile is how a Btrfs profile lays out a chunk, as the kernel's
// btrfs_raid_array says: how many devices it takes (devsMin to devsMax,
// 0 for as many as have room, in steps of devsIncrement), how many stripes
// on each, and how many of the stripes are copies or parity.
type btrfsProfile struct {
	devsMin, devsMax, devsIncrement, devStripes, ncopies, nparity int
}

var btrfsProfiles = map[string]btrfsProfile{
	"single":  {devsMin: 1, devsMax: 1, devsIncrement: 1, devStripes: 1, ncopies: 1},
	"dup":     {devsMin: 1, devsMax: 1, devsIncrement: 1, devStripes: 2, ncopies: 2},
	"raid0":   {devsMin: 1, devsMax: 0, devsIncrement: 1, devStripes: 1, ncopies: 1},
	"raid1":   {devsMin: 2, devsMax: 2, devsIncrement: 2, devStripes: 1, ncopies: 2},
	"raid1c3": {devsMin: 3, devsMax: 3, devsIncrement: 3, devStripes: 1, ncopies: 3},
	"raid1c4": {devsMin: 4, devsMax: 4, devsIncrement: 4, devStripes: 1, ncopies: 4},
	"raid10":  {devsMin: 2, devsMax: 0, devsIncrement: 2, devStripes: 1, ncopies: 2},
	"raid5":   {devsMin: 2, devsMax: 0, devsIncrement: 1, devStripes: 1, ncopies: 1, nparity: 1},
	"raid6":   {devsMin: 3, devsMax: 0, devsIncrement: 1, devStripes: 1, ncopies: 1, nparity: 2},
}

// BtrfsAllocatable is how many bytes, as stored once, chunks of a profile can
// still hold when each device has the given bytes unallocated. It allocates
// as the kernel does, a chunk at a time: each chunk goes on the devices with
// the most room, as many as the profile takes, and is as large as the
// smallest of them allows. So a RAID1 profile with room on one device only
// can allocate nothing, however much room that device has. It counts up to
// limit (0: BtrfsAllocatableLimit) and returns -1 for a profile it does not
// know.
func BtrfsAllocatable(profile string, unallocated []int64, limit int64) int64 {
	prof, ok := btrfsProfiles[strings.ToLower(profile)]
	if !ok {
		return -1
	}
	if limit <= 0 {
		limit = BtrfsAllocatableLimit
	}
	free := make([]int64, 0, len(unallocated))
	for _, u := range unallocated {
		free = append(free, max(0, u-btrfsDeviceStart))
	}
	// Chunks of a whole metadata chunk at most; the last ones are smaller.
	const step = btrfsSmallMetaChunk
	var total int64
	for total < limit {
		slices.SortFunc(free, func(a, b int64) int {
			switch {
			case a > b:
				return -1
			case a < b:
				return 1
			}
			return 0
		})
		n := 0
		for n < len(free) && free[n] >= int64(btrfsStripeLen*prof.devStripes) {
			n++
		}
		if prof.devsMax > 0 {
			n = min(n, prof.devsMax)
		}
		n -= n % prof.devsIncrement
		if n < prof.devsMin {
			break
		}
		stripe := int64(step)
		for _, f := range free[:n] {
			stripe = min(stripe, f/int64(prof.devStripes))
		}
		stripe -= stripe % btrfsStripeLen
		if stripe <= 0 {
			break
		}
		for i := range free[:n] {
			free[i] -= stripe * int64(prof.devStripes)
		}
		dataStripes := (n*prof.devStripes - prof.nparity) / prof.ncopies
		total += stripe * int64(dataStripes)
	}
	return min(total, limit)
}

// btrfsMetaChunkSize is the size of a metadata chunk on a filesystem of this
// size.
func btrfsMetaChunkSize(deviceBytes int64) int64 {
	if deviceBytes > btrfsSmallFS {
		return btrfsMetaChunk
	}
	return btrfsSmallMetaChunk
}

// BtrfsMetadataUsedPct is the share of the metadata chunks in use, the
// global reserve counted as used: what is left for files' metadata.
func BtrfsMetadataUsedPct(a BtrfsAllocation) float64 {
	if a.MetadataTotalBytes <= 0 {
		return 0
	}
	return min(100, float64(a.MetadataUsedBytes+a.GlobalReserveBytes)*100/float64(a.MetadataTotalBytes))
}

// BtrfsMetadataLow says metadata is nearly full while there is no room left
// for a new metadata chunk: writes may soon fail for lack of space though
// the pool shows free space. Either alone is no problem. raised says the
// alert is raised already: it then holds to the looser limits, so a pool
// near a limit does not raise and clear it by turns.
func BtrfsMetadataLow(a BtrfsAllocation, raised bool) bool {
	if a.MetadataTotalBytes <= 0 || a.MetadataProfile == "" || a.MetadataAllocatableBytes < 0 {
		return false
	}
	pct, chunks := float64(btrfsMetaFullPct), int64(btrfsMetaChunksLow)
	if raised {
		pct, chunks = btrfsMetaHoldPct, btrfsMetaChunksHold
	}
	return BtrfsMetadataUsedPct(a) >= pct && a.MetadataAllocatableBytes < chunks*btrfsMetaChunkSize(a.DeviceBytes)
}

// BtrfsMetadataKey is the alert key of a Btrfs pool whose metadata is
// nearly full with nothing left to allocate.
func BtrfsMetadataKey(name string) string {
	return "pool:btrfs:" + name + ":metadata"
}
