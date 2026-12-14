//go:build realtools

package driver

// Takes over two real disks that already hold files, the way a move from
// Unraid does: a Btrfs disk and an XFS disk whose log still holds the last
// changes. It changes the machine it runs on; run it only on the shared test
// VM through test/adopt_disks_realtools.sh, which names three spare disks in
// DISKYARD_ADOPT_DISKS and puts the machine back afterwards.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func TestRealAdoptDisks(t *testing.T) {
	disks := strings.Fields(os.Getenv("DISKYARD_ADOPT_DISKS"))
	if len(disks) != 3 {
		t.Skip("DISKYARD_ADOPT_DISKS must name three blank spare disks")
	}
	storagePollInterval = 200 * time.Millisecond
	r := realRig{t: t, h: NewLinux(), loops: disks}
	btr, xfs, par := disks[0], disks[1], disks[2]
	const sums = "/root/dyadopt.sums"

	// Files on both disks, written and checkpointed the ordinary way. The
	// XFS disk then gets one more file that only its log holds: the
	// filesystem is shut down after the fsync, as a power cut would leave it.
	r.sh("mkfs.btrfs -q -f -L dyadopt1 " + btr + " && mkfs.xfs -q -f -L dyadopt2 " + xfs + " && udevadm settle")
	r.sh(`set -e; mkdir -p /root/dyadopt-prep
	mount ` + btr + ` /root/dyadopt-prep
	mkdir -p /root/dyadopt-prep/photos && head -c 3M /dev/urandom > /root/dyadopt-prep/photos/one.jpg && head -c 1M /dev/urandom > /root/dyadopt-prep/notes.txt
	(cd /root/dyadopt-prep && sha256sum photos/one.jpg notes.txt | sed 's|  |  /mnt/dyadopt1/|') > ` + sums + `
	umount /root/dyadopt-prep
	mount ` + xfs + ` /root/dyadopt-prep
	mkdir -p /root/dyadopt-prep/films && head -c 4M /dev/urandom > /root/dyadopt-prep/films/two.mkv
	(cd /root/dyadopt-prep && sha256sum films/two.mkv | sed 's|  |  /mnt/dyadopt2/|') >> ` + sums + `
	umount /root/dyadopt-prep && mount ` + xfs + ` /root/dyadopt-prep
	head -c 1M /dev/urandom > /root/dyadopt-prep/late.bin && xfs_io -c fsync /root/dyadopt-prep/late.bin
	sha256sum /root/dyadopt-prep/late.bin | sed 's| .*|  /mnt/dyadopt2/late.bin|' > /root/dyadopt.late
	xfs_io -x -c shutdown /root/dyadopt-prep && umount /root/dyadopt-prep && rmdir /root/dyadopt-prep`)
	// The XFS log is dirty: a plain read-only mount would replay it.
	r.sh("! xfs_repair -n " + xfs + " > /root/dyadopt.repair 2>&1; grep -qi 'log' /root/dyadopt.repair")

	// What must not change while the files are only looked at: every byte
	// of both disks, the Btrfs superblock generation and log root, and the
	// XFS log region on its own.
	const xfsLog = `sh -c 'd=$1; f() { xfs_db -r -c "sb 0" -c "p $1" $d | awk "{print \$3}"; }
	  bs=$(f blocksize); lb=$(f logblocks); da=$(xfs_db -r -c "convert fsb $(f logstart) daddr" $d | sed "s/.*(\([0-9]*\)).*/\1/")
	  test -n "$da" -a -n "$lb" && echo "xfs log at sector $da, $lb blocks: $(dd if=$d bs=512 skip=$da count=$((lb*bs/512)) status=none | sha256sum)"' -`
	state := func() string {
		return r.sh("sha256sum " + btr + " " + xfs + "; btrfs inspect-internal dump-super " + btr +
			" | grep -E '^(generation|log_root|log_root_level|chunk_root_generation)\\s'; " + xfsLog + " " + xfs)
	}
	before := state()
	t.Logf("before the look:\n%s", before)

	t.Run("look read-only", func(t *testing.T) {
		r.t = t
		p := r.run(domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Layout: "readonly", Devices: []string{btr}, Mountpoint: "/mnt/dyadopt1"})
		if !strings.Contains(strings.Join(p.Warnings, " "), "Nothing is written to the disk") {
			t.Fatalf("plan warnings %q", p.Warnings)
		}
		r.run(domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Layout: "readonly", Devices: []string{xfs}, Mountpoint: "/mnt/dyadopt2"})
		// Mounting and reading every file changed nothing on either disk.
		r.sh("find /mnt/dyadopt1 /mnt/dyadopt2 -type f -exec cat {} + > /dev/null")
		if after := state(); after != before {
			t.Fatalf("looking at the files changed the disks:\nbefore\n%s\nafter\n%s", before, after)
		}
		r.sh("findmnt -no OPTIONS /mnt/dyadopt1 | grep -Eq '^ro,.*nologreplay' && findmnt -no OPTIONS /mnt/dyadopt2 | grep -Eq '^ro,.*norecovery'")
		r.sh("sha256sum -c " + sums)
		r.sh("! grep -q dyadopt /etc/fstab")
		r.refuse(domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Layout: "readonly", Devices: []string{btr}, Mountpoint: "/mnt/dyadopt3"}, "already")
		r.refuse(domain.StorageOpRequest{Action: "create_pool", Kind: "mergerfs", Pool: "dylook", Branches: []string{"/mnt/dyadopt1"}, Mountpoint: "/srv/dylook"}, "read-only")
		r.refuse(domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "dyadopt", Devices: []string{btr, xfs}, ParityDevices: []string{par}, Keep: []string{btr, xfs}}, "start using it first")
	})

	t.Run("start using them", func(t *testing.T) {
		r.t = t
		p := r.run(domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Layout: "readwrite", Devices: []string{btr}, Mountpoint: "/mnt/dyadopt1", Compression: "zstd"})
		w := strings.Join(p.Warnings, " ")
		if !strings.Contains(w, "This writes to the disk") || !strings.Contains(w, "full parity check") {
			t.Fatalf("plan warnings %q", p.Warnings)
		}
		r.run(domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Layout: "readwrite", Devices: []string{xfs}, Mountpoint: "/mnt/dyadopt2"})
		r.sh("grep -Eq '^UUID=[0-9a-f-]{36} /mnt/dyadopt1 btrfs defaults,nofail,compress=zstd 0 0$' /etc/fstab")
		r.sh("grep -Eq '^UUID=[0-9a-f-]{36} /mnt/dyadopt2 xfs defaults,nofail 0 2$' /etc/fstab")
		r.sh("! grep dyadopt /etc/fstab | grep -q degraded")
		r.sh("findmnt -no OPTIONS /mnt/dyadopt1 | grep -q '^rw,' && findmnt -no OPTIONS /mnt/dyadopt2 | grep -q '^rw,'")
		// The log was replayed now: the file only it held is back.
		r.sh("sha256sum -c " + sums + " && sha256sum -c /root/dyadopt.late")
		r.sh("umount /mnt/dyadopt1 /mnt/dyadopt2 && mount -a && findmnt /mnt/dyadopt1 && findmnt /mnt/dyadopt2 && sha256sum -c " + sums)
	})

	t.Run("snapraid keeps them", func(t *testing.T) {
		r.t = t
		// A disk with files is never formatted: not by a request that
		// forgets to keep it, and not by a forged mkfs step.
		r.refuse(domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "dyadopt", Devices: []string{btr, xfs}, ParityDevices: []string{par}, Keep: []string{btr}}, "never formatted")
		r.refuse(domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "dyadopt", Devices: []string{btr}, ParityDevices: []string{xfs}, Keep: []string{btr}}, "holds files")
		var log strings.Builder
		err := runStorageStep(context.Background(), domain.StorageStep{Program: "mkfs.ext4", Args: []string{"-q", "-F", xfs}}, &log)
		if err == nil || !strings.Contains(err.Error(), "nothing was formatted") {
			t.Fatalf("a forged mkfs over a disk with files: %v\n%s", err, log.String())
		}
		r.sh("sha256sum -c " + sums)

		p := r.run(domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "dyadopt", Devices: []string{btr, xfs}, ParityDevices: []string{par}, Keep: []string{btr, xfs}, Mountpoint: "/srv/dyadopt"})
		fates := map[string]string{}
		for _, d := range p.Disks {
			fates[d.Mountpoint] = d.Role + " " + d.Fate + " " + d.Serial
		}
		if fates["/mnt/dyadopt1"] != "data kept DYAGENT1" || fates["/mnt/dyadopt2"] != "data kept DYAGENT2" || fates["/mnt/parity1"] != "parity erased DYAGENT3" || len(fates) != 3 {
			t.Fatalf("plan disks %+v", p.Disks)
		}
		for _, s := range p.Steps {
			if strings.Contains(s.Program, "snapraid") && slicesContains(s.Args, "sync") {
				t.Fatalf("the plan syncs on its own: %+v", s)
			}
		}
		r.sh("grep -q '^data dyadopt1 /mnt/dyadopt1/$' /etc/snapraid.conf && grep -q '^data dyadopt2 /mnt/dyadopt2/$' /etc/snapraid.conf")
		r.sh("grep -q '^content /mnt/dyadopt1/snapraid.content$' /etc/snapraid.conf && grep -q '^content /mnt/dyadopt2/snapraid.content$' /etc/snapraid.conf && grep -q '^content /var/snapraid/snapraid.content$' /etc/snapraid.conf")
		r.sh("grep -q '^parity /mnt/parity1/snapraid.parity$' /etc/snapraid.conf")
		r.sh("sha256sum -c " + sums + " && sha256sum -c /root/dyadopt.late")
		r.sh("findmnt -t fuse.mergerfs /srv/dyadopt && test -s /srv/dyadopt/photos/one.jpg && test -s /srv/dyadopt/films/two.mkv")

		// The first sync is a job of its own; then a lost file comes back.
		r.run(domain.StorageOpRequest{Action: "sync_array", Kind: "snapraid", Pool: "snapraid"})
		r.sh("rm /mnt/dyadopt1/photos/one.jpg && sync")
		r.run(domain.StorageOpRequest{Action: "fix_array", Kind: "snapraid", Pool: "snapraid", TargetMember: "dyadopt1"})
		r.sh("sha256sum -c " + sums + " && sha256sum -c /root/dyadopt.late")
	})
}

func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
