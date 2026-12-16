# SnapRAID and mergerfs

mergerfs presents several disks as one folder. SnapRAID keeps parity of the data disks on one or more parity disks, so a failed data disk can be rebuilt.

SnapRAID protects files as of the last successful sync. A file added or changed since then is not protected, and changing or deleting files after a sync can make other files harder to recover. Parity is no backup: keep an independent [backup](jobs.md#backups) of important data.

On Debian or Ubuntu, install the tools before you use them. Install `xfsprogs` too if you choose XFS.

```bash
sudo apt install snapraid mergerfs
```

## Create a pool

- **Blank disks**: choose **SnapRAID** and pick data and parity disks. Each parity disk must be at least as large as the largest data disk. Diskyard formats these disks (ext4 or XFS), writes `/etc/snapraid.conf`, mounts the data disks and a mergerfs pool over them. Nothing is protected before the first sync: run **Sync** after adding files, then schedule sync and scrub jobs.
- **Existing filesystems**: choose **mergerfs** and enter the mounted folders. Each must be a writable data mount listed in `/etc/fstab` under a share root. Diskyard joins the folders without formatting them, and you can add another mounted disk later. Check for the same relative path on two disks: one file hides the other. Pooling disks adds no parity.

### Keep disks that hold files

A new SnapRAID array can keep disks that were [mounted read-write](storage.md#disks-that-already-hold-files) as they are. The plan lists every disk as **Kept as is** or **ERASED** with its model, size and serial, and only the disks marked **ERASED** are formatted, after you type the confirmation. Diskyard writes `/etc/snapraid.conf` with a content file on each data disk and on the system disk. The first sync is a job you start yourself; until it finishes, nothing is protected.

## Sync and scrub

- **Sync** updates parity to the files as they are now. Schedule it with a **SnapRAID sync** [job](jobs.md#maintenance), for example every night.
- **Scrub** reads data and parity and checks them against each other. Schedule it with a **Scrub a pool** job.

A sync or scrub waits while another storage operation runs on the array, and starts when it is free.

Diskyard allows an empty data disk on the first sync only if it is a real mount with its own configured content file and none of the configured parity or content files exist yet. If a disk that held files appears empty, stop and check its mount and content file before syncing.

To configure SnapRAID by hand against existing mounts instead, keep a content file on each data disk and another on the system disk.

## Replace a failed data disk

1. Pause scheduled syncs and stop writes. Check which disks are missing and that the parity disks are online.
2. In **Storage**, choose **Replace disk** on the SnapRAID array. Pair each missing disk with a blank disk large enough for its files. For two failed disks, select both in one operation; that needs at least two parity disks.
3. Check the disk identities in the plan before you confirm. Diskyard formats the replacements, restores their mounts, then rebuilds and checks the selected data together.
4. Check the recovered files, and who owns them: SnapRAID restores contents and times, not owners and permissions. Do this before running **Sync** and resuming the schedules. The sync makes the rebuilt state the new recovery point. Files added since the previous sync need a backup to come back.

See the [SnapRAID manual](https://www.snapraid.it/manual) for recovery by hand.

## Alerts

A missing disk or errors in the data raise a critical alert. An array with every disk present that needs a sync, or could not be checked, raises a warning. See [Alerts and notifications](alerts.md).
