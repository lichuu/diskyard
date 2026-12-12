//go:build realtools

package driver

// Runs storage plans with the real tools on loop devices. It changes the
// machine it runs on: run it only as root in a throwaway privileged
// container, with DISKYARD_LOOPS naming six blank loop devices of the same
// size, e.g. (see test/storage_realtools.sh):
//
//	go test -c -tags realtools -o storage.test ./internal/driver
//	DISKYARD_LOOPS="/dev/loop0 ... /dev/loop5" ./storage.test -test.v

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

type realRig struct {
	t     *testing.T
	h     *LinuxHost
	loops []string
}

func (r realRig) sh(cmd string) string {
	r.t.Helper()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		r.t.Fatalf("%s: %v\n%s", cmd, err, out)
	}
	return string(out)
}

func (r realRig) ok(cmd string) bool {
	return exec.Command("sh", "-c", cmd).Run() == nil
}

// udev fills in what lsblk shows as FSTYPE. A container runs no udev (one
// there would act on the host's devices too), so the rig writes the same
// records from blkid before each plan (and MDADM_NO_UDEV=1 stops mdadm
// waiting for a udev that is not there to make /dev/mdN).
func (r realRig) udev() {
	if _, err := os.Stat("/run/udev/control"); err == nil {
		return
	}
	r.sh(`mkdir -p /run/udev/data; for d in ` + strings.Join(r.loops, " ") + ` /dev/md[0-9]*; do
	  [ -b "$d" ] || continue
	  mm=$(lsblk -dno MAJ:MIN "$d" | tr -d ' ')
	  blkid -p -o udev "$d" 2>/dev/null | sed 's/^/E:/' > /run/udev/data/b$mm || true
	done`)
}

func (r realRig) run(req domain.StorageOpRequest) domain.StoragePlan {
	r.t.Helper()
	ctx := context.Background()
	r.udev()
	p, err := r.h.PlanStorageOp(ctx, req)
	if err != nil {
		r.t.Fatalf("plan %+v: %v", req, err)
	}
	var log strings.Builder
	if err := r.h.ExecuteStoragePlan(ctx, domain.ExecutePlanRequest{PlanID: p.PlanID, ConfirmPhrase: p.ConfirmPhrase}, &log); err != nil {
		r.t.Fatalf("execute %s: %v\n%s", p.Summary, err, log.String())
	}
	r.t.Logf("%s\n%s", p.Summary, log.String())
	return p
}

func (r realRig) refuse(req domain.StorageOpRequest, want string) {
	r.t.Helper()
	r.udev()
	if _, err := r.h.PlanStorageOp(context.Background(), req); err == nil || !strings.Contains(err.Error(), want) {
		r.t.Fatalf("plan %+v: err = %v, want %q", req, err, want)
	}
}

func (r realRig) wait(cmd string) {
	r.t.Helper()
	for i := 0; i < 120; i++ {
		if r.ok(cmd) {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	r.t.Fatalf("timed out waiting for: %s", cmd)
}

func TestRealTools(t *testing.T) {
	loops := strings.Fields(os.Getenv("DISKYARD_LOOPS"))
	if len(loops) < 6 {
		t.Skip("DISKYARD_LOOPS must name six blank loop devices")
	}
	loopDisksAllowed = true
	storagePollInterval = 200 * time.Millisecond
	r := realRig{t: t, h: NewLinux(), loops: loops}
	L := loops

	t.Run("mdadm", func(t *testing.T) {
		r.t = t
		r.run(domain.StorageOpRequest{Action: "create_pool", Kind: "mdadm", Pool: "md100", Layout: "raid1", Devices: L[:2], Mountpoint: "/srv/md"})
		r.sh("findmnt /srv/md && echo kept > /srv/md/file")
		r.sh("grep -E '^UUID=[0-9a-f-]{36} /srv/md ext4 defaults,nofail 0 2$' /etc/fstab")
		r.sh("grep -E '^ARRAY /dev/md100 metadata=1.2 UUID=' " + r.h.mdConf())
		r.refuse(domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: L[:1]}, "md100 is mounted at /srv/md")
		r.refuse(domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "x", Layout: "single", Devices: L[:1]}, "can't be used")

		// After a restart the array is assembled under its name from
		// mdadm.conf and mounted from fstab.
		r.sh("umount /srv/md && mdadm --stop /dev/md100 && mdadm --assemble --scan && mount -a")
		r.sh("grep -q '^md100 : active raid1' /proc/mdstat && grep -q kept /srv/md/file")

		// A new mirror resyncs first; a scrub is refused until it ends.
		r.wait("test \"$(cat /sys/block/md100/md/sync_action)\" = idle")
		r.run(domain.StorageOpRequest{Action: "scrub_pool", Kind: "mdadm", Pool: "md100"})

		// A dead member: the array runs degraded; a new disk rebuilds it.
		r.sh("mdadm /dev/md100 --fail " + L[1] + " && mdadm /dev/md100 --remove " + L[1])
		r.refuse(domain.StorageOpRequest{Action: "add_disk", Kind: "mdadm", Pool: "md100", Devices: L[1:2]}, "wipe it first")
		r.run(domain.StorageOpRequest{Action: "add_disk", Kind: "mdadm", Pool: "md100", Devices: L[2:3]})
		r.wait("grep -A2 '^md100' /proc/mdstat | grep -q '\\[UU\\]'")
		// A member that dropped out and came back is re-added.
		r.sh("mdadm /dev/md100 --fail " + L[2] + " && mdadm /dev/md100 --remove " + L[2])
		r.run(domain.StorageOpRequest{Action: "readd_disk", Kind: "mdadm", Pool: "md100", Devices: L[2:3]})
		r.wait("grep -A2 '^md100' /proc/mdstat | grep -q '\\[UU\\]'")
		// Grow a mirror by a disk.
		r.run(domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: L[1:2]})
		r.run(domain.StorageOpRequest{Action: "add_disk", Kind: "mdadm", Pool: "md100", Devices: L[1:2]})
		r.sh("test $(cat /sys/block/md100/md/raid_disks) = 3")
		r.wait("grep -A2 '^md100' /proc/mdstat | grep -q '\\[UUU\\]'")
		// Replace a working member.
		r.run(domain.StorageOpRequest{Action: "replace_disk", Kind: "mdadm", Pool: "md100", TargetMember: L[1], Devices: L[3:4]})
		r.wait("grep -A2 '^md100' /proc/mdstat | grep -q '\\[UUU\\]'")

		r.run(domain.StorageOpRequest{Action: "destroy_pool", Kind: "mdadm", Pool: "md100"})
		r.sh("! findmnt /srv/md && ! grep -q /srv/md /etc/fstab && ! grep -q md100 " + r.h.mdConf() + " && ! test -e /sys/block/md100")
		for _, d := range []string{L[0], L[2], L[3]} {
			r.sh("test -z \"$(wipefs -n " + d + ")\"")
		}
		r.run(domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: L[1:2]})
	})

	t.Run("lvm", func(t *testing.T) {
		r.t = t
		r.run(domain.StorageOpRequest{Action: "create_pool", Kind: "lvm", Pool: "tvg", Devices: L[:1], Mountpoint: "/srv/lvm"})
		r.sh("findmnt /srv/lvm && echo kept > /srv/lvm/file && grep -E '^UUID=[0-9a-f-]{36} /srv/lvm ext4 defaults,nofail 0 2$' /etc/fstab")
		r.sh("umount /srv/lvm && vgchange -an tvg && vgchange -ay tvg && mount -a && grep -q kept /srv/lvm/file")
		before := r.sh("findmnt -bno SIZE /srv/lvm")
		r.run(domain.StorageOpRequest{Action: "add_disk", Kind: "lvm", Pool: "tvg", Devices: L[1:2]})
		if after := r.sh("findmnt -bno SIZE /srv/lvm"); after <= before {
			t.Fatalf("the volume did not grow: %s -> %s", before, after)
		}
		r.run(domain.StorageOpRequest{Action: "destroy_pool", Kind: "lvm", Pool: "tvg"})
		r.sh("! findmnt /srv/lvm && ! grep -q /srv/lvm /etc/fstab && ! vgs tvg")
		r.sh("test -z \"$(wipefs -n " + L[0] + ")\" && test -z \"$(wipefs -n " + L[1] + ")\"")
	})

	t.Run("btrfs", func(t *testing.T) {
		r.t = t
		r.run(domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "tbtr", Layout: "raid1", Devices: L[:2], Mountpoint: "/srv/btr"})
		r.sh("findmnt /srv/btr && echo kept > /srv/btr/file && grep -E '^UUID=[0-9a-f-]{36} /srv/btr btrfs defaults,nofail 0 0$' /etc/fstab")
		r.sh("btrfs filesystem df /srv/btr | grep -q 'Data, RAID1'")
		r.sh("umount /srv/btr && mount -a && grep -q kept /srv/btr/file")
		r.run(domain.StorageOpRequest{Action: "scrub_pool", Kind: "btrfs", Pool: "tbtr", Mountpoint: "/mnt/wrong"})
		r.run(domain.StorageOpRequest{Action: "replace_disk", Kind: "btrfs", Pool: "tbtr", TargetMember: L[1], Devices: L[2:3]})
		// Asks the mounted filesystem (filesystem show scans for devices, which
		// needs udev).
		r.sh("btrfs device stats /srv/btr | grep -q " + L[2])
		r.run(domain.StorageOpRequest{Action: "add_disk", Kind: "btrfs", Pool: "tbtr", Devices: L[1:2]})
		r.run(domain.StorageOpRequest{Action: "destroy_pool", Kind: "btrfs", Pool: "tbtr"})
		r.sh("! findmnt /srv/btr && ! grep -q /srv/btr /etc/fstab")
		for _, d := range L[:3] {
			r.sh("test -z \"$(wipefs -n " + d + ")\"")
		}
	})

	t.Run("snapraid and mergerfs", func(t *testing.T) {
		r.t = t
		r.run(domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "pool", Devices: L[:2], ParityDevices: L[2:3]})
		r.sh("findmnt /mnt/disk1 && findmnt /mnt/disk2 && findmnt /mnt/parity1 && findmnt -t fuse.mergerfs /srv/pool")
		r.sh("grep -q '^data d1 /mnt/disk1/$' /etc/snapraid.conf && grep -q '^parity /mnt/parity1/snapraid.parity$' /etc/snapraid.conf")
		r.sh("grep -q '^/mnt/disk1:/mnt/disk2 /srv/pool fuse.mergerfs ' /etc/fstab")
		r.sh("mkdir -p /srv/pool/media && head -c 3M /dev/urandom > /srv/pool/media/one.bin && head -c 2M /dev/urandom > /srv/pool/media/two.bin && sha256sum /srv/pool/media/*.bin > /root/sums")
		r.sh("umount /srv/pool && umount /mnt/disk1 /mnt/disk2 /mnt/parity1 && mount -a && findmnt /srv/pool && sha256sum -c /root/sums")
		r.run(domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "snapraid"})
		r.run(domain.StorageOpRequest{Action: "scrub_pool", Kind: "snapraid", Pool: "snapraid"})

		// Add a disk: a new data disk in SnapRAID and a new branch of the pool.
		r.run(domain.StorageOpRequest{Action: "add_disk", Kind: "snapraid", Pool: "snapraid", Devices: L[3:4]})
		r.sh("findmnt /mnt/disk3 && grep -q '^data d3 /mnt/disk3/$' /etc/snapraid.conf && getfattr -n user.mergerfs.branches --only-values /srv/pool/.mergerfs | grep -q /mnt/disk3")
		r.sh("grep -q '^/mnt/disk1:/mnt/disk2:/mnt/disk3 /srv/pool ' /etc/fstab")
		r.sh("head -c 1M /dev/urandom > /mnt/disk3/three.bin")
		r.run(domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "snapraid"})

		// The disk holding d1 dies: its folder is left empty.
		disk := strings.TrimSpace(r.sh("findmnt -no SOURCE /mnt/disk1"))
		r.sh("umount /mnt/disk1 && wipefs -aq " + disk)
		r.run(domain.StorageOpRequest{Action: "replace_disk", Kind: "snapraid", Pool: "snapraid", TargetMember: "d1", Devices: L[4:5]})
		r.sh("findmnt -no SOURCE /mnt/disk1 | grep -q " + L[4] + " && sha256sum -c /root/sums")
		r.sh("test -s /mnt/disk1/snapraid.content && ! grep -q \"$(blkid -s UUID -o value " + disk + " 2>/dev/null || echo none)\" /etc/fstab")
		r.sh("umount /srv/pool /mnt/disk1 && mount -a && sha256sum -c /root/sums")

		// Take a branch out of the pool.
		r.run(domain.StorageOpRequest{Action: "remove_disk", Kind: "mergerfs", Pool: "pool", TargetMember: "/mnt/disk3"})
		r.sh("! getfattr -n user.mergerfs.branches --only-values /srv/pool/.mergerfs | grep -q /mnt/disk3 && grep -q '^/mnt/disk1:/mnt/disk2 /srv/pool ' /etc/fstab")
		r.run(domain.StorageOpRequest{Action: "destroy_pool", Kind: "mergerfs", Pool: "pool"})
		r.sh("! findmnt /srv/pool && ! grep -q /srv/pool /etc/fstab && test -s /mnt/disk1/media/one.bin -o -s /mnt/disk2/media/one.bin")
	})
}

func (h *LinuxHost) mdConf() string { return linuxStorageEnv{}.MdadmConfPath() }
