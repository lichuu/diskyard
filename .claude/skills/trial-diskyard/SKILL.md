---
name: trial-diskyard
description: Test diskyard on a real machine - install it under its packaged systemd units in a throwaway VM on a Proxmox VE host, then use real Samba and NFS clients, real disks, Linux RAID, ZFS, Btrfs, LVM, SnapRAID, mergerfs and SMART disk health. Use after changing the systemd units, the agent, command execution, storage or share handling, before a release, or when asked to test on Proxmox or on a real machine.
---

# Real-machine trial

`make test` and `test/integration.sh` run without systemd and without real
disks. This trial covers what they can't: the two packaged units as systemd
runs them, mounts made by the agent, kernel NFS, SMB clients, and storage
operations on real block devices.

## Run it

    make build
    DISKYARD_TRIAL_PVE=root@<host> .claude/skills/trial-diskyard/trial            # Debian 13
    DISKYARD_TRIAL_PVE=root@<host> .claude/skills/trial-diskyard/trial ubuntu     # Ubuntu 24.04
    DISKYARD_TRIAL_PVE=root@<host> .claude/skills/trial-diskyard/trial debian ubuntu

Ask the user for the host if you don't know it. It is never written into the
repository. Starting a VM on someone's hypervisor needs their say-so each
time, unless they asked for this run.

One VM at a time (id 9101 for Debian, 9102 for Ubuntu): 2 GB of memory, a
cloud image, six empty 1 GB disks, two 1 GB NVMe drives. The VM is destroyed when the run ends,
pass or fail. Images are cached in `/root/diskyard-trial` on the host and
nothing is installed on the host. Requirements are at the top of `trial`.

A run takes about five minutes. It prints each section, every `FAIL` with the
last lines of that command's output, and a final count. The full output,
including the passing checks and the services' journal, is in
`.dev/trial-<system>.log`. Exit status is 0 only when every check passed.

## The files

- `trial` - runs here. Copies the binaries, units and scripts to the host.
- `vm.sh` - runs on the host. Makes the VM, runs the checks, destroys it.
- `checks.sh` - runs in the VM as root. Add new checks here, next to the
  feature they belong to: `check NAME CMD...` must succeed, `refuse NAME
  CMD...` must fail. `api METHOD PATH [JSON]` calls the API with an admin
  key, and `plan JSON` plans, confirms and runs a storage operation.

## Reading a failure

- A `FAIL` is either a bug in diskyard or a wrong expectation in
  `checks.sh`. Read the indented output under it, then the same check in the
  full log, before deciding which. Don't weaken a check to make it pass.
- "permission denied", "operation not permitted" or "read-only file system"
  in the journal at the end means a unit's sandbox blocks something the code
  needs. Fix the code or the unit, and say why in the unit.
- "visible outside the agent" failing means the agent's unit has its own
  mount namespace, so Samba and NFS can't see what it mounts. Any of
  `ProtectHome`, `ProtectSystem`, `PrivateTmp`, `ReadOnlyPaths` and similar
  settings in `packaging/diskyardd.service` causes that.
- `no guest agent`: the VM never came up on the network. Check the bridge has
  DHCP and that storage `local` allows snippets.
- A `SKIP` line is neither a pass nor a fail: that system can't run the
  section. ZFS runs on Ubuntu only, which ships the kernel module built;
  on Debian it is in contrib and building it takes longer than the rest of
  the run.
- Disk health: QEMU's SCSI disks have no SMART, so they must show as
  `unknown`. `vm.sh` adds two emulated NVMe drives that do answer the health
  log, one healthy and one reporting a critical warning, which must show as
  `ok` and `failing`. Real ATA SMART attributes aren't covered.

To look around after a failure, add `DISKYARD_TRIAL_KEEP=1`: the VM stays up
and the run prints its address and how to destroy it.

## Afterwards

Confirm nothing was left behind:

    ssh root@<host> 'qm list | grep diskyard-trial; lvs | grep -E "vm-910[12]"'
