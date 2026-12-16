# Storage

**Storage → Disks & Pools** shows every disk with its SMART health and temperature, and every pool with its use. Changes to disks and pools are made in two steps: Diskyard first makes a plan from a fresh look at the machine and shows it, then runs it when you confirm. A plan that erases a disk lists the disk's model, size and serial and asks you to type a confirmation phrase.

Storage changes run in the agent, `diskyardd`. They go on when `diskyard-web` restarts. The ones in progress are under **Running now**, the finished ones under **Recent storage tasks**. The API and MCP need the `storage:write` scope for them.

A new pool is mounted in a folder inside the `shareRoots` of [`agent.json`](configuration.md#agentjson).

## The storage report

The page, the Overview, the alerts and the metrics read one storage report. The console keeps it for 45 seconds. A report up to 10 minutes old is shown while a new one is read behind it, so the page may show the state of up to a few minutes ago after a quiet spell. A change made through Diskyard drops the report at once. Plans and operations never use it: they always look again.

## Pools

| Kind | Layouts | Notes |
| --- | --- | --- |
| ZFS | mirror, single, RAIDZ1, RAIDZ2, RAIDZ3 | Needs `zfsutils-linux`. **More → Import ZFS pool** imports an existing pool; a pool can be exported. |
| Btrfs | RAID1, single, RAID1C3, RAID1C4, RAID10 | Data and metadata use the layout; with single, metadata keeps the Btrfs default. |
| Linux RAID (mdadm) | RAID1, RAID5, RAID6, RAID10 | At least two disks; formatted ext4 or XFS. |
| LVM | linear | Formatted ext4 or XFS. |
| SnapRAID | data and parity disks | See [SnapRAID and mergerfs](snapraid.md). |
| mergerfs | folders of mounted disks | See [SnapRAID and mergerfs](snapraid.md). |

What each pool offers depends on its kind: **Add disk**, **Attach disk** (ZFS), **Replace disk**, **Re-add disk** (mdadm), **Scrub**, **Balance** (Btrfs), **Sync** (SnapRAID), **Remove pool**. A scrub reads every block and repairs what redundancy allows; schedule one with a [job](jobs.md#maintenance).

RAID and parity keep a pool running when a disk fails. They are no backup: a deleted or encrypted file is gone from every disk at once. Back up what you cannot lose with a [backup job](jobs.md#backups).

## Disks that already hold files

A disk with a Btrfs, XFS or ext4 filesystem that is not mounted shows **Has files** on its card and is never offered as a blank disk. Diskyard takes it over in two steps, and never formats it:

1. **Mount read-only** mounts it, by UUID, in a folder under a share root, without replaying its journal or log (`ro,rescue=nologreplay` for Btrfs, `ro,norecovery` for XFS, `ro,noload` for ext4). Nothing is written to the disk and nothing is added to `/etc/fstab`. The newest changes, those only its journal holds, may be missing until step 2. **Unmount** undoes it.
2. **Mount read-write** mounts it read-write and adds an `/etc/fstab` line by UUID with `nofail` (and, for Btrfs, the compression you pick). This writes to the disk. If you go back to a system that kept block-level parity over it, such as Unraid, run a full parity check there. **Unmount** removes the line and unmounts it.

Diskyard refuses the disk the system runs from, a multi-disk filesystem with disks missing, a filesystem already mounted elsewhere, and a folder that is not empty or not under a share root. A disk mounted read-only can't join a mergerfs pool until it is mounted read-write.

From the command line:

```bash
sudo -u _diskyard diskyard storage adopt /dev/sdb --folder /mnt/disk1
sudo -u _diskyard diskyard storage adopt /dev/sdb --use
sudo -u _diskyard diskyard storage release /dev/sdb
```

Each asks for the plan's confirmation phrase, or takes it with `--confirm`.

## Wipe a disk

**Wipe** in a disk's menu erases it so it can be used in a pool. It is not offered for the system disk or a disk in use.

## Btrfs metadata and unallocated space

Btrfs allocates its disks in chunks for data and for metadata. A fully allocated pool is normal. When metadata is nearly full and no new metadata chunk fits, writes can fail with "no space left" while the pool still shows free space. A RAID1 metadata chunk needs room on two disks, so free space on one disk alone does not help.

A pool's details show its unallocated space and metadata use. Diskyard warns when metadata, with the global reserve, is at least 90% used and less than one metadata chunk (256 MiB, or 1 GiB on pools over 50 GiB) can still be allocated. The warning clears when use falls below 80% or two chunks fit.

### Balance

**Balance** on the pool, `diskyard storage balance POOL`, or the API's `balance_pool` action moves the data out of mostly empty data chunks (`btrfs balance start -dusage=0`, then 10, then 25) and leaves metadata alone. That returns their space to unallocated.

A balance is refused while a scrub, replace, balance or other operation runs on the pool, and can be stopped. If Btrfs has no room left to move data, the balance stops with "ran out of space"; delete files or add a disk and run it again.

## Remote mounts

**Storage → Remote mounts** mounts an SMB share (`//server/share`) or an NFS export (`server:/export`) of another machine in a folder inside the share roots, for example to back it up or to share it again. The password of an SMB mount is stored encrypted. Diskyard raises an alert when a remote mount is down.

## Disk health

Diskyard reads SMART with `smartctl`. A disk is **Failing** when it fails its SMART health check, and shows **Needs a look** at early signs of failure: reallocated or pending sectors, media errors or wear. Asleep disks are not woken to be read; what was known stays. See [Alerts](alerts.md) for the temperature and error limits.
