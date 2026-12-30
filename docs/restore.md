# Restoring files

Where a lost or damaged file comes back from depends on what kept it. In order of speed:

1. the share's [recycle bin](shares.md#recycle-bin), for files deleted over SMB;
2. a [snapshot](jobs.md#snapshots) of the share, for a share on ZFS or Btrfs;
3. a [restic backup](jobs.md#restic-and-rustic).

## From the recycle bin

Deleted files are in `.recycle/<user>` inside the share, with their folders. Move them back over SMB or on the server.

## From a snapshot

Under **Protection → Snapshots**, choose a share and a snapshot, then **Browse files**. **Restore** on a file or folder puts it beside the current one, or in the folder you name inside the share. Nothing is overwritten.

From the command line:

```bash
sudo -u _diskyard diskyard snapshot list media
sudo -u _diskyard diskyard snapshot ls media auto-3f9a1c2b4d5e6f70_20261211-020000 /photos
sudo -u _diskyard diskyard snapshot restore media auto-3f9a1c2b4d5e6f70_20261211-020000 /photos/2026
```

On Windows, a share with [Previous versions](shares.md#previous-versions) shows the same snapshots in Explorer.

## From a restic backup

**Restore** on a backup job's card lists the job's backups, newest first. Choose one, browse it, and pick a file or folder, or **Restore everything…**:

- **Into a new folder** (the default) restores beside the original. Nothing is overwritten.
- **Over the original** replaces the current files. The current version is kept beside it; files added since the backup stay only in that kept copy. A folder that is a mount point, or has another disk or dataset mounted somewhere in it, cannot be replaced as a whole: restore what is inside it, or restore into a new folder.

Diskyard restores only into the share roots. It reads the backup with the program of the job, or with Rustic where restic is not installed; `--engine rustic` or `--engine restic` on the commands below chooses one. Both read every backup, whichever made it. A backup made with Rustic does not hold the owner and permissions of the backed-up folder itself: a whole share gets those of the folder that is there now, or is open to `root` only when there is none.

A restore is listed in the job's history but does not count as a run of the job.

From the command line:

```bash
sudo -u _diskyard diskyard backup snapshots nightly
sudo -u _diskyard diskyard backup ls nightly 1a2b3c4d /srv/media/photos
sudo -u _diskyard diskyard backup restore nightly 1a2b3c4d /srv/media/photos/2026
sudo -u _diskyard diskyard backup restore nightly 1a2b3c4d /srv/media --in-place --yes-overwrite
```

`--to DIR` creates the restore folder in another folder. A snapshot ID is the short (8) or full (64) hexadecimal ID.

## Without Diskyard

A backup needs only Rustic or restic and the repository's password, whichever of the two made it. If the server is lost, restore from any machine:

```bash
rustic -r /mnt/usb/nas snapshots
rustic -r /mnt/usb/nas restore latest /tmp/restore
```

or with restic, which has one form of address for every kind of storage:

```bash
restic -r sftp:backup@192.0.2.20:/srv/restic snapshots
restic -r sftp:backup@192.0.2.20:/srv/restic restore latest --target /tmp/restore
```

Keep the repository password somewhere other than the server it protects. To bring Diskyard's own settings back, see [Backing up Diskyard](backup-diskyard.md).
