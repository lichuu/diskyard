# SnapRAID disk-loss drill

This opt-in test needs a Proxmox VE host with SSH access as root, a bridge
named `vmbr0` with DHCP, `local-lvm` storage, cloud-init snippet support and
a root SSH key for the guest. It uses one Debian 13 VM with 2 GiB of RAM.

From the repository root, run

```sh
make package VERSION=2.0.0
DISKYARD_TRIAL_PVE=root@your-pve-host test/snapraid-trial/trial
```

The runner refuses an occupied VM ID (9101) or existing local-lvm volumes
for that ID. It uses virtual disks only. It checks the VM name and run-specific
owner tag before cleanup. If ownership cannot be verified, inspect the host
before retrying. The image and staged files stay cached under
`/root/diskyard-trial`. Never run the guest checks directly on a server.

The guest installs the checksum-verified package and uses Diskyard's API to
create a three-data, two-parity array. It writes 2,850 files directly to
the branches and 300 through mergerfs. It keeps SHA-256 manifests outside
the array and checks every branch and the pooled view after each recovery.

The runner powers down the VM and removes one virtual disk, then later
removes two together. Each time, it attaches blank replacements, checks that
sync is refused while disks are missing, and requests recovery through
Diskyard. It verifies the files before requesting sync. It then checks
scrub results, reboots, and recreates the mergerfs pool from the recovered
filesystems without formatting them. This covers synced files and offline
disk loss. It does not simulate live removal during writes.

For a separate adoption rehearsal, run

```sh
DISKYARD_TRIAL_PVE=root@your-pve-host test/snapraid-trial/trial adopt-btrfs
```

This creates two Btrfs partitions starting at sector 64 on disposable
virtual disks, plus two parity disks. It
checks the populated partition read-only, pools both existing mounts, and
syncs with the second disk empty. It verifies parity, file hashes, hard
links and ownership, then removes the second content copy to prove that
an unexpectedly empty disk blocks sync. It reboots to verify the pool,
files and parity again. This tests Btrfs adoption without
requiring any physical Unraid disks.

See `.dev/snapraid-trial/logs/debian.log` for the full run. Override
`DISKYARD_TRIAL_LOGDIR` to keep separate runs. Confirm cleanup with

```sh
ssh root@your-pve-host 'qm list | grep 9101; pvesm list local-lvm --vmid 9101'
```

## Cache feasibility experiment

Run `DISKYARD_TRIAL_PVE=root@your-pve-host test/snapraid-trial/trial cache`
with the same disposable VM prerequisites as above. This mode runs the guest
fixture instead of detaching disks. It needs CIFS and NFS kernel support.
The guest exports a temporary mergerfs mount to loopback over SMB 3.1.1 and
NFS 4.2. VM destruction discards the fixture and services.

**A pass reproduces data loss in an intentionally unsafe mover.** It also
requires the control to preserve every byte. Neither case implements a
Diskyard mover. The three ext4 images model placement only. They share one
virtual disk and cannot measure an SSD speedup.

1. Open a file locally, over SMB, over NFS, then through all three at once.
   Write 64 KiB. Copy, verify and unlink the source while the writers are
   open. Each writer adds 32 KiB at a distinct offset and calls fsync.
   Verify those bytes independently through the original file descriptor.
2. Repeat each case with the copy delayed until all writers close. Disconnect
   and remount both clients. Check the exact bytes through both clients,
   the pool and the destination. An immediate reopen can mask missing data.
3. Rename a file during a copy and reuse its old name. Verify the staged
   copy matches the renamed file while the old name identifies a new file.
4. With first-found placement and a 16 MiB free-space threshold, fill each
   of the first two branches below the threshold. Check new files land on
   successive branches and an append stays on the original device. Fill it
   completely and require an out-of-space error.

The control knows when every writer has closed. A live service would have
to prevent new opens and renames during the handoff too. Until that is
proven, keep automatic moves disabled. This experiment does not run parity
sync or establish crash recovery.
