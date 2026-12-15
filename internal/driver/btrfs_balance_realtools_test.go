//go:build realtools

package driver

// A Btrfs filesystem with no unallocated space and nearly full metadata, on
// a real kernel: what the inventory reads for the alert, then the balance
// plan freeing room, stopped once and then run to its end. And RAID1 on two
// devices of unequal size, with room left on one only, which can allocate no
// metadata. This changes the disks it runs on: run it only as root in the
// Debian 13 test VM, with test/btrfs_balance_realtools.sh, which makes the
// filesystems on two named spare disks and wipes them again. It needs one of
//
//	DISKYARD_BTRFS_BALANCE=/mnt/dybal   a 3 GiB single-device filesystem labelled dybal
//	DISKYARD_BTRFS_RAID1=/mnt/dyraid    RAID1 labelled dyraid, devid 1 at 1 GiB and devid 2 at 3 GiB

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func balSh(t *testing.T, cmd string) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	return string(out)
}

// fillUntilFull writes files of size bytes into dir until the filesystem
// says it is full, and returns how many it wrote.
func fillUntilFull(t *testing.T, dir string, size, most int) int {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte(i*7 + i/251)
	}
	n := 0
	for ; n < most; n++ {
		err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%07d", n)), buf, 0o644)
		if errors.Is(err, syscall.ENOSPC) {
			break
		}
		if err != nil {
			t.Fatalf("write %s file %d: %v", dir, n, err)
		}
	}
	return n
}

func allocationOf(t *testing.T, h *LinuxHost, name, mp string) domain.BtrfsAllocation {
	t.Helper()
	balSh(t, "btrfs filesystem sync "+mp)
	p := poolOf(t, h, "btrfs", name)
	if p.Allocation == nil {
		t.Fatalf("no allocation read for %s: %+v\n%s", name, p, balSh(t, "btrfs filesystem usage -b "+mp))
	}
	a := *p.Allocation
	t.Logf("%s: unallocated %d MiB, metadata %s %d of %d MiB + reserve %d MiB (%.1f%%), metadata allocatable %d MiB",
		name, a.UnallocatedBytes>>20, a.MetadataProfile, a.MetadataUsedBytes>>20, a.MetadataTotalBytes>>20, a.GlobalReserveBytes>>20,
		domain.BtrfsMetadataUsedPct(a), a.MetadataAllocatableBytes>>20)
	return a
}

func TestRealBtrfsBalance(t *testing.T) {
	mp := os.Getenv("DISKYARD_BTRFS_BALANCE")
	if mp == "" {
		t.Skip("DISKYARD_BTRFS_BALANCE must name a mounted 3 GiB Btrfs filesystem labelled dybal")
	}
	const name = "dybal"
	ctx := context.Background()
	h := NewLinux()

	// Data first: 8 MiB files until no chunk can be allocated. Nine in ten
	// then go: the data chunks are about a tenth full and stay allocated.
	// This comes before the small files, because the kernel reserves data
	// space for every write, also for one that ends up inline.
	big := fillUntilFull(t, filepath.Join(mp, "big"), 8<<20, 10000)
	for i := 0; i < big; i++ {
		if i%10 != 0 {
			_ = os.Remove(filepath.Join(mp, "big", fmt.Sprintf("f%07d", i)))
		}
	}
	balSh(t, "btrfs filesystem sync "+mp)
	// Then small files, stored inline in metadata, until metadata is full too.
	small := fillUntilFull(t, filepath.Join(mp, "small"), 1500, 2_000_000)
	t.Logf("wrote %d files of 8 MiB and %d of 1500 bytes", big, small)
	// Some small files go, so the balance has metadata to work with: from
	// full to between 90% and 95%, the band the alert raises in.
	a := allocationOf(t, h, name, mp)
	for next := small - 1; domain.BtrfsMetadataUsedPct(a) >= 95 && next >= 0; {
		for stop := max(0, next-1999); next >= stop; next-- {
			_ = os.Remove(filepath.Join(mp, "small", fmt.Sprintf("f%07d", next)))
		}
		a = allocationOf(t, h, name, mp)
	}
	t.Logf("btrfs filesystem usage -b before:\n%s", balSh(t, "btrfs filesystem usage -b "+mp))

	// --- the alert's inputs ---
	chunk := int64(256 << 20)
	if a.UnallocatedBytes >= chunk || a.MetadataAllocatableBytes >= chunk || !domain.BtrfsMetadataLow(a, false) {
		t.Fatalf("expected no room for a metadata chunk and metadata 90-95%% full, so the alert raises: %+v (%.1f%%)", a, domain.BtrfsMetadataUsedPct(a))
	}

	// --- started, it is the pool's activity, holds the pool, and stops ---
	req := domain.StorageOpRequest{Action: "balance_pool", Kind: "btrfs", Pool: name}
	p, err := h.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	t.Logf("plan: %s (confirm %q)", p.Summary, p.ConfirmPhrase)
	for _, s := range p.Steps {
		t.Logf("  %s: %s %s", s.Description, s.Program, strings.Join(s.Args, " "))
	}
	if p.Destructive || p.ConfirmPhrase != "balance "+name || len(p.Steps) != 3 {
		t.Fatalf("plan: %+v", p)
	}
	scrub, err := h.PlanStorageOp(ctx, domain.StorageOpRequest{Action: "scrub_pool", Kind: "btrfs", Pool: name})
	if err != nil {
		t.Fatalf("scrub plan: %v", err)
	}
	again, err := h.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatalf("second balance plan: %v", err)
	}
	op, err := h.StartStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	for _, other := range []domain.StoragePlan{scrub, again} {
		if _, err := h.StartStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: other.PlanID, ConfirmPhrase: other.ConfirmPhrase}); !errors.Is(err, domain.ErrStorageBusy) {
			if cur, _ := h.GetStorageOperation(ctx, op.ID); cur.Status == "running" {
				t.Fatalf("%s while a balance runs: %v", other.Action, err)
			}
			t.Logf("the balance ended before %s could be tried", other.Action)
		}
	}
	seen := false
	for i := 0; i < 100 && !seen; i++ {
		if cur, _ := h.GetStorageOperation(ctx, op.ID); cur.Status != "running" {
			break
		}
		if pa := poolOf(t, h, "btrfs", name).Activity; pa != nil && pa.What == "balance" {
			t.Logf("pool activity: %s", pa.Label())
			seen = true
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !seen {
		t.Log("the balance was not caught running between its steps (not a failure)")
	}
	if _, err := h.StopStorageOperation(ctx, op.ID); err != nil {
		t.Logf("stop: %v", err)
	}
	var stopped domain.StorageOperation
	for i := 0; i < 600; i++ {
		if stopped, _ = h.GetStorageOperation(ctx, op.ID); stopped.Status != "running" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("stopped run: %s: %s\n%s", stopped.Status, stopped.Result, stopped.Log)
	if stopped.Status != "stopped" && stopped.Status != "ok" {
		t.Fatalf("a stopped balance ended %s: %s", stopped.Status, stopped.Result)
	}
	if out := balSh(t, "btrfs balance status "+mp+" || true"); !strings.Contains(out, "No balance found") {
		t.Fatalf("a balance still runs after the stop:\n%s", out)
	}
	if pa := poolOf(t, h, "btrfs", name).Activity; pa != nil {
		t.Fatalf("the pool is still busy after the stop: %+v", pa)
	}

	// --- run to its end, it gives back room for metadata ---
	p, err = h.PlanStorageOp(ctx, req)
	if err != nil {
		t.Fatalf("plan again: %v", err)
	}
	var log strings.Builder
	if err := h.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}, &log); err != nil {
		t.Fatalf("balance: %v\n%s", err, log.String())
	}
	t.Logf("balance log:\n%s", log.String())
	if !strings.Contains(log.String(), "Done, had to relocate") {
		t.Fatalf("no balance result in the log")
	}
	t.Logf("btrfs filesystem usage -b after:\n%s", balSh(t, "btrfs filesystem usage -b "+mp))
	after := allocationOf(t, h, name, mp)
	if after.UnallocatedBytes < a.UnallocatedBytes+2*chunk || domain.BtrfsMetadataLow(after, true) {
		t.Fatalf("after the balance: %+v, before %+v", after, a)
	}
}

func TestRealBtrfsRAID1OneDeviceRoom(t *testing.T) {
	mp := os.Getenv("DISKYARD_BTRFS_RAID1")
	if mp == "" {
		t.Skip("DISKYARD_BTRFS_RAID1 must name a mounted Btrfs RAID1 filesystem labelled dyraid on two devices of unequal size")
	}
	const name = "dyraid"
	h := NewLinux()
	n := fillUntilFull(t, filepath.Join(mp, "big"), 8<<20, 10000)
	t.Logf("wrote %d files of 8 MiB", n)
	out := balSh(t, "btrfs filesystem usage -b "+mp)
	t.Logf("btrfs filesystem usage -b:\n%s", out)
	a := allocationOf(t, h, name, mp)
	// Room on the larger device only: RAID1 can put no chunk there.
	if a.UnallocatedBytes < 1<<30 || a.MetadataAllocatableBytes != 0 || a.MetadataProfile != "raid1" {
		t.Fatalf("expected over 1 GiB unallocated on one device and no metadata allocatable: %+v", a)
	}
	if got := parseBtrfsUsage(out); got == nil || got.MetadataAllocatableBytes != 0 {
		t.Fatalf("parsed: %+v", got)
	}
}
