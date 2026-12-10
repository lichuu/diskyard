# Datasets, limits and snapshots

A share's folder can be its own ZFS dataset or Btrfs subvolume. The share can
then have a size limit and snapshots, which Windows shows as Previous
Versions.

## A folder of its own, with a limit

When a share's folder doesn't exist yet, the page asks whether to create a
plain folder, a ZFS dataset or a Btrfs subvolume. From a terminal:

```sh
sudo diskyard folder add /mnt/tank/media --as dataset --limit 500G
```

`--as subvolume` creates a Btrfs subvolume. `diskyard volume options PATH`
shows what a new folder at that path can be, and why not.

To change the limit, open the share and click **Set limit** (or **Change
limit**). In a terminal, `none` removes it:

```sh
sudo diskyard volume limit media 750G
```

Good to know:

- A ZFS dataset can only be created inside another dataset's folder.
- A dataset's limit is its `refquota`. Snapshots don't count against it.
- A Btrfs subvolume can have a limit only if Btrfs quotas are already on.
  diskyard never turns them on.
- Existing folders aren't converted, and deleting a share doesn't delete its
  dataset or subvolume.

## Snapshots

### Schedule snapshots

Open the share. Under its snapshots, an admin clicks **Schedule snapshots**
and picks one:

| Choice | Keeps |
| --- | --- |
| Every hour | 24 hourly snapshots. |
| Every hour and every day | 24 hourly and 7 daily. |
| Every day and every week | 14 daily and 8 weekly. |
| Custom | As many of each kind as you set. |

**Time of day** moves the daily, weekly and monthly snapshots. **Save
schedule** applies it at once. **Change schedule** and **Turn off** are in the
same place. Turning a schedule off deletes no snapshots.

A renamed share keeps its schedule. Deleting a share removes it. In a
terminal, `sudo diskyard snapshot unschedule media` turns it off.

#### In the config file

A schedule in the config file wins over one set on the page for the same
share, and can't be edited on the page.

1. Add the share to a `snapshots` list in `/etc/diskyard/config.json`,
   inside the outer `{ }`:

   ```json
   "snapshots": [
     { "share": "media",
       "keep": { "hourly": 24, "daily": 7, "weekly": 4, "monthly": 6 } }
   ]
   ```

2. Restart diskyard:

   ```sh
   sudo systemctl restart diskyard
   ```

`keep` sets which snapshots are taken and how many of each to keep. Omitted
periods aren't taken.

| In `keep` | Taken |
| --- | --- |
| `frequent` | Every 15 minutes. |
| `hourly` | On the hour. |
| `daily` | Every day at 00:00. |
| `weekly` | On Sunday at 00:00. |
| `monthly` | On the 1st at 00:00. |

To move them, add `"at": "03:00"` (time of day), `"weekday": "sat"` (weekly)
or `"day_of_month": 15` (monthly, 1 to 28) next to `keep`. Times are in the
server's time zone.

Scheduled snapshots run in `diskyard-snapshot@.service`.

### Take a manual snapshot

Open the share, click **See snapshots**, then **Take snapshot**. Or:

```sh
sudo diskyard snapshot take media
sudo diskyard snapshot list media
```

### Restore a file from a snapshot

1. Open the share and click **See snapshots**.
2. Click **Browse** next to a snapshot from before the file was lost or
   changed.
3. Open folders until you find the file or folder.
4. Click **Restore**, then **Restore** again to confirm.

The file is restored to its original folder. Nothing is overwritten: if the
name is taken, the snapshot's date is added, as in
`report (from 2026-03-01 02-00).docx`. Ownership, permissions, times,
extended attributes (Windows ACLs too) and links are kept.

From a terminal:

```sh
sudo diskyard snapshot list media
sudo diskyard snapshot ls media diskyard-daily_2026-03-01_02.00.00Z Films
sudo diskyard snapshot restore media diskyard-daily_2026-03-01_02.00.00Z "Films/Holiday.mkv"
```

Put `--` before a path that starts with a dash.

- Only admins can browse or restore. Other users see only the list.
- One restore runs at a time per share. It keeps running if you close the
  page.
- Free space is checked first. On Btrfs a restore takes almost no space.
- You can't roll a whole share back.

Restores run in `diskyard-restore@.service`.

### What gets deleted

- Scheduled snapshots are named `diskyard-<period>_<UTC time>`. The oldest
  are deleted once there are more than `keep` allows.
- Manual snapshots stay until you delete them.
- Snapshots made by another tool are shown and never touched.

### Snapshots on other machines

Snapshots are read-only to every client.

| From | How |
| --- | --- |
| Windows | Turn on **Show snapshots as Previous Versions** in the share (`--previous-versions`). Snapshots appear in the folder's Properties. |
| NFS, on ZFS | Turn on **Let NFS clients browse snapshots** in the share (`--nfs-snapshots`). They're under `.zfs/snapshot` in the mount. The export gets `crossmnt`. |
| NFS, on Btrfs | Nothing to turn on. Each is a read-only subvolume in `.snapshots` inside the share's folder. |


[Back to the README](../README.md)
