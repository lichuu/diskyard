//go:build realtools

package driver

// Long storage operations with the real kernel: an md resync and check and a
// Btrfs scrub, slowed down so they are still running when looked at. Run by
// test/storage_realtools.sh on blank loop devices.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func (r realRig) start(h *LinuxHost, req domain.StorageOpRequest) domain.StorageOperation {
	r.t.Helper()
	p, err := h.PlanStorageOp(context.Background(), req)
	if err != nil {
		r.t.Fatalf("plan %+v: %v", req, err)
	}
	op, err := h.StartStoragePlan(context.Background(), domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase})
	if err != nil {
		r.t.Fatalf("start %s: %v", p.Summary, err)
	}
	return op
}

// until polls an operation until cond holds.
func (r realRig) until(h *LinuxHost, id, what string, cond func(domain.StorageOperation) bool) domain.StorageOperation {
	r.t.Helper()
	var op domain.StorageOperation
	for i := 0; i < 600; i++ {
		op, _ = h.GetStorageOperation(context.Background(), id)
		if cond(op) {
			return op
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.t.Fatalf("%s: %+v", what, op)
	return op
}

func poolOf(t *testing.T, h *LinuxHost, kind, name string) domain.Pool {
	t.Helper()
	rep, _ := h.InspectStorage(context.Background())
	for _, p := range rep.Pools {
		if p.Kind == kind && p.Name == name {
			return p
		}
	}
	t.Fatalf("no %s pool %s in %+v", kind, name, rep.Pools)
	return domain.Pool{}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRealToolsOperations(t *testing.T) {
	loops := strings.Fields(os.Getenv("DISKYARD_LOOPS"))
	if len(loops) < 3 {
		t.Skip("DISKYARD_LOOPS must name three blank loop devices")
	}
	loopDisksAllowed = true
	storagePollInterval = 200 * time.Millisecond
	L := loops
	dir1 := t.TempDir()
	h := NewLinux()
	h.UseStateDir(dir1)
	r := realRig{t: t, h: h, loops: loops}

	t.Run("mdadm resync, check, restart and stop", func(t *testing.T) {
		r.t = t
		op := r.start(h, domain.StorageOpRequest{Action: "create_pool", Kind: "mdadm", Pool: "md101", Layout: "raid1", Devices: L[:2], Mountpoint: "/srv/mdops"})
		// The array resyncs as soon as it exists; slow it down to watch it.
		r.wait("test -e /sys/block/md101/md/sync_speed_max")
		r.sh("echo 2000 > /sys/block/md101/md/sync_speed_max")
		r.until(h, op.ID, "create", func(o domain.StorageOperation) bool { return o.Status != "running" })
		if o, _ := h.GetStorageOperation(context.Background(), op.ID); o.Status != "ok" {
			t.Fatalf("create: %+v", o)
		}
		p := poolOf(t, h, "mdadm", "md101")
		if p.Activity == nil || p.Activity.What != "resync" || p.Activity.Percent == nil {
			t.Fatalf("the resync is not reported from the kernel: %+v", p.Activity)
		}
		t.Logf("pool activity: %s", p.Activity.Label())
		r.refuse(domain.StorageOpRequest{Action: "scrub_pool", Kind: "mdadm", Pool: "md101"}, "pool md101 is busy (Resync")

		// Let the resync finish, then a slow check.
		r.sh("echo system > /sys/block/md101/md/sync_speed_max")
		r.wait("grep -qx idle /sys/block/md101/md/sync_action")
		r.sh("echo 2000 > /sys/block/md101/md/sync_speed_max")
		chk := r.start(h, domain.StorageOpRequest{Action: "scrub_pool", Kind: "mdadm", Pool: "md101"})
		running := r.until(h, chk.ID, "check progress", func(o domain.StorageOperation) bool {
			return o.StepIndex == 2 && o.Progress != nil && o.Progress.Percent != nil
		})
		t.Logf("check: %s %+v", running.Step, *running.Progress)
		if _, err := h.StartStoragePlan(context.Background(), domain.ExecutePlanRequest{PlanID: "x"}); err == nil {
			t.Fatal("a plan that does not exist started")
		}

		// diskyardd restarts: a new host reads the record (copied, so the old
		// one, still running here, writes elsewhere) and finds the check from
		// the kernel, still running.
		dir2 := t.TempDir()
		copyFile(t, filepath.Join(dir1, storageOpsFile), filepath.Join(dir2, storageOpsFile))
		h2 := NewLinux()
		h2.UseStateDir(dir2)
		again := r.until(h2, chk.ID, "check after restart", func(o domain.StorageOperation) bool {
			return o.Status == "running" && o.Progress != nil && o.Progress.Percent != nil
		})
		t.Logf("after restart: %s %.1f%%", again.Step, *again.Progress.Percent)
		if a := poolOf(t, h2, "mdadm", "md101").Activity; a == nil || a.What != "check" {
			t.Fatalf("the check is not reported after the restart: %+v", a)
		}
		stopped, err := h2.StopStorageOperation(context.Background(), chk.ID)
		if err != nil || stopped.Status != "stopped" || !strings.Contains(stopped.Log, "mdadm --action=idle") {
			t.Fatalf("stop: %+v %v", stopped, err)
		}
		r.wait("grep -qx idle /sys/block/md101/md/sync_action")
		r.sh("echo system > /sys/block/md101/md/sync_speed_max")
		r.h = h2
		r.run(domain.StorageOpRequest{Action: "destroy_pool", Kind: "mdadm", Pool: "md101"})
		r.h = h
	})

	t.Run("btrfs scrub progress and stop", func(t *testing.T) {
		r.t = t
		r.run(domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "tops", Layout: "single", Devices: L[2:3], Mountpoint: "/srv/bops"})
		r.sh("head -c 200M /dev/urandom > /srv/bops/data && sync")
		uuid := strings.TrimSpace(r.sh("findmnt -no UUID /srv/bops"))
		r.sh("echo 4194304 > /sys/fs/btrfs/" + uuid + "/devinfo/1/scrub_speed_max")
		op := r.start(h, domain.StorageOpRequest{Action: "scrub_pool", Kind: "btrfs", Pool: "tops"})
		running := r.until(h, op.ID, "scrub progress", func(o domain.StorageOperation) bool {
			return o.Progress != nil && o.Progress.Percent != nil
		})
		t.Logf("scrub: %+v", *running.Progress)
		if a := poolOf(t, h, "btrfs", "tops").Activity; a == nil || a.What != "scrub" {
			t.Fatalf("the scrub is not reported: %+v", a)
		}
		r.refuse(domain.StorageOpRequest{Action: "scrub_pool", Kind: "btrfs", Pool: "tops"}, "pool tops is busy (Scrub")
		stopped, err := h.StopStorageOperation(context.Background(), op.ID)
		if err != nil || stopped.Status != "stopped" || !strings.Contains(stopped.Log, "btrfs scrub cancel") {
			t.Fatalf("stop: %+v %v", stopped, err)
		}
		if a := poolOf(t, h, "btrfs", "tops").Activity; a != nil {
			t.Fatalf("the scrub runs on after a stop: %+v", a)
		}
		r.sh("echo 0 > /sys/fs/btrfs/" + uuid + "/devinfo/1/scrub_speed_max")
		r.run(domain.StorageOpRequest{Action: "destroy_pool", Kind: "btrfs", Pool: "tops"})
	})
}
