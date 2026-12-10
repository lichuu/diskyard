# Disks and pools

The Storage page shows each disk with its SMART health, and each pool:
ZFS pools, mdadm arrays, a SnapRAID array, mergerfs mounts, Btrfs
filesystems and LVM volume groups. diskyard only reads them. When a disk
fails, it writes out the commands that replace it, for you to run.

The same page lists [folders from other servers](remote-folders.md): shares
and exports of other machines mounted here.

## What it shows

Each pool has a state (healthy, degraded, failed or unknown), one sentence
saying what to do, its size, its members and its last scrub or check. A
problem also shows at the top of the page and can send an alert.

- **Btrfs**: its profile (raid1, or data and metadata apart when they
  differ), each device's write, read, flush, corruption and generation
  error counts, missing devices and the last scrub. A filesystem is read
  only while it is mounted.
- **LVM**: each volume group's size, free space and physical volumes, and
  its logical volumes with their layout and where they are mounted. A RAID
  volume shows its health and how far it is in sync; a thin pool shows how
  full its data and metadata are.

A share's page names the pool its folder is on.

### When LVM is not shown

LVM's tools read the disks themselves, so diskyard holds back in two cases
and says so under the pools:

- **A disk is asleep.** Reading LVM would wake it, so it waits until the
  disk is awake.
- **diskyard's service cannot see the disks.** The packaged service runs in
  a sandbox without the disks. Run `sudo diskyard storage` in a terminal to
  see the volume groups.

### Thin pools

A thin pool that fills up stops or fails writes to every volume in it. The
page raises a problem when its metadata is 80 % full or its data 90 %, and
calls it critical from 95 %. To make room:

```sh
sudo lvextend -L +50G vg0/data
sudo lvextend --poolmetadatasize +1G vg0/data
```

### Btrfs scrubs

diskyard does not start Btrfs scrubs. It raises a problem when a
filesystem has never been scrubbed or the last scrub is more than 35 days
old. Start one by its mount point:

```sh
sudo btrfs scrub start /srv
sudo btrfs scrub status /srv
```

## Replace a disk

A member that failed, is missing, has errors, or sits on a disk SMART warns
about gets a **How to replace this disk** button.

1. **Connect the new disk.** It must be in no pool, have nothing on it (no
   partitions, filesystem or mount) and be at least as large as the old one.
2. **Choose it in the list.** Each disk shows its size, model and serial, so
   you can match it to its label. The ones that cannot be used are listed
   below, with the reason.
3. **Run the steps.** Each command has a Copy button. Read the warnings:
   they say which step erases a disk, or cannot be undone.

From a terminal, the same steps:

```sh
sudo diskyard storage replace tank ata-EXAMPLE_SERIAL1
sudo diskyard storage replace tank ata-EXAMPLE_SERIAL1 sdk
```

The first lists the disks that can be the new one; the second prints the
steps. A member's name is the one `diskyard storage --json` gives.

What the steps do, per kind:

| Kind | Steps |
|---|---|
| ZFS | `zpool replace`, then follow the resilver with `zpool status` |
| mdadm | remove the old member, copy the partition table if the members are partitions, add the new one, follow `/proc/mdstat` |
| Btrfs | `btrfs replace start`, mounting degraded first if needed, then a balance that restores the second copy |
| SnapRAID | mount the new disk where the old one was, then `snapraid fix` for that disk, a check and a sync |

**diskyard runs none of it.** It writes commands only from what it read,
and refuses any name or path it would have to quote.

### Cases it does not write out

For these the dialog says why and names the documentation to read instead:

- LVM: what to run depends on each logical volume's layout, and the wrong
  command on a group with a missing disk drops data.
- A mergerfs branch: mergerfs keeps no copy. If the disk is also a SnapRAID
  disk, use the SnapRAID array's replace.
- A pool or array with no second copy (a ZFS single-disk vdev, an md raid0,
  a Btrfs single profile): there is nothing to rebuild from.
- A ZFS cache or log device, and an md array that is still rebuilding.

## Add a disk

Each pool that can grow has a **How to add a disk** button.

| Kind | What it does |
|---|---|
| ZFS of mirrors | adds a new mirror of two disks (pick two) |
| ZFS on one disk | attaches the disk, making a mirror |
| ZFS with one raidz vdev | expands it by one disk (OpenZFS 2.3 or later). This cannot be undone: a disk never leaves a raidz vdev again |
| mdadm raid1, raid5, raid6 | adds the disk and grows the array, then the filesystem |
| Btrfs | `btrfs device add`, then an optional balance |
| SnapRAID | the `data` line for `/etc/snapraid.conf`, then a sync |
| mergerfs | the new branch list for the line that mounts the pool |

```sh
sudo diskyard storage add srv sdk
```

Good to know:

- A ZFS pool that has a raidz vdev can never have a vdev removed again.
  The steps say so before the command.
- Every SnapRAID parity disk must be at least as large as the largest data
  disk. The steps warn when the new disk is larger.
- diskyard does not edit `/etc/snapraid.conf` or `/etc/fstab`. It shows the
  line to put there.

## For assistants

The MCP tool `get_disk_guidance` returns the same steps, and
`get_storage` says which members need replacing. Both only read; an
assistant must show the steps to you, not run them. See
[Assistants](assistants.md).

[Back to the README](../README.md)
