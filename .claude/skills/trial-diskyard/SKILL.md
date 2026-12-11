---
name: trial-diskyard
description: Run diskyard's real-machine trial - install it under its sandboxed systemd unit on throwaway Debian, Ubuntu and Arch VMs, then create users and shares through the API and connect over real SMB and NFS. Use after changing the systemd unit, command execution, NFS or account handling, before a release, or when asked to test on real machines or on Proxmox.
---

# Real-machine trial

`test/trial.sh` is 50 checks run as root on a fresh machine: it installs Samba
and the NFS server, installs diskyard the way the README says, then signs in
with real SMB clients and mounts real NFS exports. It changes the machine it
runs on. It only ever runs on a machine made for it and destroyed afterwards.

## On a Proxmox VE host

    make build
    DISKYARD_TRIAL_PVE=root@<host> ./test/proxmox-trial.sh            # all three
    DISKYARD_TRIAL_PVE=root@<host> ./test/proxmox-trial.sh arch       # one

Ask the user for the host if it is not known; it is never written into the
repository. Starting VMs on someone's hypervisor needs their say-so each time
unless they already asked for this run.

What it does: creates one VM at a time (ids 9101 to 9103, 1 GB of memory, a
cloud image, cloud-init), runs the trial inside over ssh from the host, and
destroys the VM whether the trial passed or not. Images are cached in
`/root/diskyard-trial` on the host. Nothing is installed on the host itself.
Requirements are listed at the top of `test/proxmox-trial.sh`.

A run takes about three minutes per system, longer the first time while
images download. It prints the FAIL lines and a final `every system passed`
or `FAILED`; exit status follows.

## Reading a failure

- `FAIL` lines are followed by the last lines of the failing command's output.
- The end of each run prints diskyard's journal. `permission denied`,
  `operation not permitted` or `read-only file system` there means the systemd
  sandbox in `packaging/diskyard.service` is blocking something the code needs:
  fix the unit or the code, never loosen the unit without saying why in it.
- The disk health checks print each disk's answer from smartctl, read
  through `diskyard-smart.service`. QEMU disks have no SMART, so every disk
  must read `unsupported` with an empty error, and `/api/health` must not
  list `storage:unreadable`. "No such device" or "Operation not permitted"
  means the helper's sandbox (`packaging/diskyard-smart.service`) blocks
  smartctl. Any other `unknown` means smartctl answered in a way the parser
  does not recognise as "no SMART": the run prints smartctl's raw JSON and
  exit status for the first disk; make that a fixture in
  `internal/storage/testdata/` and fix `parseSmart` or `diskHealth`.
- `no guest agent`: the VM never came up on the network. Check the bridge has
  DHCP and the snippet storage is enabled.
- Arch upgrades its kernel on first boot; the VM script reboots it before the
  trial so the NFS modules match. `mount.nfs: No such device` means that
  reboot did not happen.

## Afterwards

Confirm nothing was left behind:

    ssh root@<host> 'qm list | grep diskyard-trial; lvs | grep -E "vm-910[123]"'

Both should print nothing.

## Elsewhere

Without Proxmox, copy `diskyard`, `packaging/diskyard.service`,
`packaging/diskyard-smart.service` and `test/trial.sh` into one directory on any fresh throwaway VM and run
`sh trial.sh` as root. Containers will not do: the kernel NFS server cannot
export an overlay file system.

## Proxmox Backup Server

`test/pbs-trial.sh` installs a real Proxmox Backup Server on a throwaway Debian
VM and has the sandboxed service read it. It needs more memory than the default:

    DISKYARD_TRIAL_SCRIPT=pbs-trial.sh DISKYARD_TRIAL_MEMORY=2048 \
    DISKYARD_TRIAL_PVE=root@your-pve-host ./test/proxmox-trial.sh debian

Run it after changing anything in `internal/backup` that touches `pbs`.

## Pool maintenance

`test/maintenance-trial.sh` builds an md raid1 on loop devices (all three
systems), SnapRAID on three ext4 loop filesystems (Debian and Ubuntu; Arch is
skipped, SnapRAID is AUR-only there) and a mirrored ZFS pool (Ubuntu only),
then starts, stops and schedules checks, syncs and scrubs through the API and
`diskyard-maintenance@.service`. It corrupts one md member and one ZFS vdev on
purpose, so only ever on a throwaway VM:

    DISKYARD_TRIAL_SCRIPT=maintenance-trial.sh DISKYARD_TRIAL_MEMORY=2048 \
    DISKYARD_TRIAL_PVE=root@your-pve-host ./test/proxmox-trial.sh debian ubuntu arch

Run it after changing `internal/maint`, `internal/app/maintenance.go`, the
md writer or command allowlist in `internal/system/maint.go`, or either unit.
It takes about ten minutes per system (a schedule two minutes ahead, and a
throttled sync that outlives a restart of diskyard).

## Datasets, limits and snapshots

`test/snapshot-trial.sh` makes two Btrfs loop filesystems (one with quotas)
and an ext4 one on every system, and a ZFS pool on Ubuntu, then makes
subvolumes and a dataset through the API (`diskyard-volume@.service`), sets
and removes limits and checks the kernel enforces them, takes and deletes
snapshots, reads an old file through Samba's Previous Versions (`allinfo`,
`@GMT` paths) and over NFS v4 and v3 (with snapshot browsing off and on,
and that a write into a snapshot is refused), and lets the daemon start a
scheduled run (`diskyard-snapshot@.service`) that prunes by retention:

    DISKYARD_TRIAL_SCRIPT=snapshot-trial.sh DISKYARD_TRIAL_MEMORY=2048 \
    DISKYARD_TRIAL_PVE=root@your-pve-host ./test/proxmox-trial.sh debian ubuntu arch

Run it after changing `internal/snap`, `internal/system/volume*.go`,
`internal/app/volumes.go`, the shadow_copy2 or crossmnt rendering, or either
unit. About six minutes per system; it ends with "N passed, M failed".

## SnapRAID and mergerfs

`test/array-trial.sh` needs five empty extra disks, which
`DISKYARD_TRIAL_DISKS=5` adds to the VM (1 GB each, serial numbers
`DYTRIAL1` to `5`). It makes three Btrfs data disks and two parity disks,
pools the data disks with mergerfs, and checks the storage report as root
and through the sandboxed service (Btrfs devices named, the pool's branches,
disks and size, a data disk that is not mounted), a share of the pool over
SMB and NFS v3 and v4 (refused without a filesystem id), a share of one
disk's folder, a sync and a scrub through `diskyard-maintenance@.service`,
and `snapraid fix` onto a wiped data disk, compared byte for byte. It
starts by mounting the data disks read-only with the block devices set
read-only and checks the superblock did not change:

    DISKYARD_TRIAL_SCRIPT=array-trial.sh DISKYARD_TRIAL_DISKS=5 DISKYARD_TRIAL_MEMORY=2048 \
    DISKYARD_TRIAL_PVE=root@your-pve-host ./test/proxmox-trial.sh debian

Run it after changing `internal/storage` (files, btrfs, kernel), the
exports refusals in `internal/system/exportfs.go` or either unit. About
four minutes. Arch is skipped: SnapRAID and mergerfs are AUR-only there.
Passed on Debian 13 (87 checks); not yet run on Ubuntu.

## Btrfs, LVM and disk guidance

`test/storage-trial.sh` makes five RAM-backed SCSI disks (`scsi_debug`; loop
devices would not do, as the storage report lists only real disks), a Btrfs
raid1 and an LVM volume group with a raid1 volume and a thin pool filled
past 90 %. It reads them with `diskyard storage --json` as root and through
the sandboxed service (Btrfs must be read there; LVM through
`diskyard-smart.service`, the same groups as the terminal's read, active
volumes and thin figures, plus groups on an md array and a device-mapper
device, and a PV on a loop device the helper must name and refuse),
deletes a disk from each, checks the problems, then runs
the commands `diskyard storage replace` prints for the missing Btrfs device
and checks the filesystem is healthy again with no single-copy chunks:

    DISKYARD_TRIAL_SCRIPT=storage-trial.sh DISKYARD_TRIAL_MEMORY=3072 \
    DISKYARD_TRIAL_PVE=root@your-pve-host ./test/proxmox-trial.sh debian ubuntu arch

Run it after changing `internal/storage` (blockdev, btrfs, lvm, lvmfile,
guide), the service unit or `diskyard-smart.service`. A kernel without `scsi_debug` skips the whole trial and says so.
Not yet run.
