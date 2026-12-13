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
