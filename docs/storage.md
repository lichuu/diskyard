# Disks and pools

The Storage page shows each disk's SMART health and each pool: ZFS, mdadm,
SnapRAID, mergerfs, Btrfs and LVM. It can start a scrub, check or sync, but
doesn't otherwise change your pools. For a failed disk, it shows the commands
to replace it, for you to run. It also lists
[folders from other servers](remote-folders.md).

## What it shows

Each pool has a state (healthy, degraded, failed or unknown), a sentence on
what to do, its size, its members and its last scrub or check. A problem also
shows at the top of the page and can send an alert.

- **Btrfs**: the profile (raid1, or data and metadata separately when they
  differ), each device's write, read, flush, corruption and generation error
  counts, missing devices and the last scrub. Only mounted filesystems are
  read.
- **LVM**: each volume group's size, free space and physical volumes, and its
  logical volumes with their layout and mount point. A RAID volume shows its
  health and sync progress. A thin pool shows how full its data and metadata
  are.

- **SnapRAID**: the data and parity disks from `/etc/snapraid.conf`, and the
  last sync and scrub diskyard ran. A disk that isn't mounted is a problem.
- **mergerfs**: the pool's size and the folders it joins, each with its disk.

A share's page names the pool its folder is on.

### When LVM is not shown

The packaged service can't open the disks, so `diskyard-smart.service` reads
LVM for it, along with disk health. LVM is skipped, with a note under the
pools, when:

- **A disk is asleep.** Reading LVM would wake it, so it waits.
- **The reader hasn't reported lately.** Check
  `journalctl -u diskyard-smart.service`. `sudo diskyard storage` in a
  terminal reads LVM directly.

### SnapRAID and mergerfs

diskyard reads these arrays and runs their syncs and scrubs. It doesn't create
them: you write `/etc/snapraid.conf` and the line that mounts the pool.

- **Sharing a pool folder over NFS** needs a filesystem id, a number of your
  choice that no other share uses. Set it in the share's NFS settings, under
  Filesystem id. A folder on one of the disks doesn't need one.
- **Snapshots and size limits** don't work on a pool folder. They need ZFS
  or a Btrfs subvolume.
- **A disk that isn't mounted** leaves an empty folder where it should be.
  The page reports it and syncs are refused until it's mounted again.

### Thin pools

A full thin pool stops or fails writes to every volume in it. The page raises
a problem at 80 % metadata or 90 % data, and a critical one from 95 %. To make
room:

```sh
sudo lvextend -L +50G vg0/data
sudo lvextend --poolmetadatasize +1G vg0/data
```

### Btrfs scrubs

diskyard doesn't start Btrfs scrubs. It raises a problem when a filesystem has
never been scrubbed or the last scrub is more than 35 days old. Start one by
its mount point:

```sh
sudo btrfs scrub start /srv
sudo btrfs scrub status /srv
```

## Replace a disk

A member that failed, is missing, has errors or sits on a disk SMART warns
about gets a **How to replace this disk** button.

1. **Connect the new disk.** It must be in no pool, be empty (no partitions,
   filesystem or mount) and be at least as large as the old one.
2. **Choose it.** Each disk shows its size, model and serial, so you can match
   it to its label. Disks that can't be used are under **Disks not offered**,
   with the reason.
3. **Run the steps** as root, in order. Each command has a **Copy** button.
   The warnings say which step erases a disk or can't be undone.

The same from a terminal:

```sh
sudo diskyard storage replace tank ata-EXAMPLE_SERIAL1
sudo diskyard storage replace tank ata-EXAMPLE_SERIAL1 sdk
```

The first lists the disks that can replace it. The second prints the steps.
Use the member name from `diskyard storage --json`.

| Kind | Steps |
|---|---|
| ZFS | `zpool replace`, then follow the resilver with `zpool status` |
| mdadm | remove the old member, copy the partition table if the members are partitions, add the new one, follow `/proc/mdstat` |
| Btrfs | `btrfs replace start`, mounting degraded first if needed, then a balance that restores the second copy |
| SnapRAID | mount the new disk where the old one was, then `snapraid fix` for that disk, a check and a sync |

**diskyard runs none of these.** It builds commands only from what it read,
and refuses any name or path that would need quoting.

### Cases it does not write out

For these, the dialog says why and names the documentation to read:

- LVM. The right commands depend on each logical volume's layout, and the
  wrong one on a group with a missing disk loses data.
- A mergerfs branch. mergerfs keeps no copy. If the disk is also a SnapRAID
  disk, use the SnapRAID array's replace.
- A pool or array with no second copy (a ZFS single-disk vdev, an md raid0, a
  Btrfs single profile). There's nothing to rebuild from.
- A ZFS cache or log device, and an md array that is still rebuilding.

## Add a disk

Each pool that can grow has a **How to add a disk** button.

| Kind | What it does |
|---|---|
| ZFS of mirrors | adds a new mirror of two disks (pick two) |
| ZFS on one disk | attaches the disk, making a mirror |
| ZFS with one raidz vdev | expands it by one disk (OpenZFS 2.3 or later). This can't be undone: a disk never leaves a raidz vdev again |
| mdadm raid1, raid5, raid6 | adds the disk and grows the array, then the filesystem |
| Btrfs | `btrfs device add`, then an optional balance |
| SnapRAID | the `data` line for `/etc/snapraid.conf`, then a sync |
| mergerfs | the new branch list for the line that mounts the pool |

```sh
sudo diskyard storage add srv sdk
```

Good to know:

- Once a ZFS pool has a raidz vdev, no vdev can be removed from it. The steps
  say so before the command.
- Every SnapRAID parity disk must be at least as large as the largest data
  disk. The steps warn when the new disk is larger.
- diskyard doesn't edit `/etc/snapraid.conf` or `/etc/fstab`. It shows the
  line to add.

## For assistants

The MCP tool `get_disk_guidance` returns the same steps, and `get_storage`
says which members need replacing. Both only read. An assistant should show
you the steps, not run them. See [Assistants](assistants.md).

[Back to the README](../README.md)
