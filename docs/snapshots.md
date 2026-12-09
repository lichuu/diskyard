# Datasets, limits and snapshots

A share's folder can be a ZFS dataset or a Btrfs subvolume of its own. The
share can then have a size limit and snapshots, which Windows shows as
Previous Versions.

## A folder of its own, with a limit

Choose it when the folder is made. On the page, a share whose folder does
not exist yet asks what to make it as: a plain folder, a ZFS dataset or a
Btrfs subvolume. From a terminal:

```sh
sudo diskyard folder add /mnt/tank/media --as dataset --limit 500G
```

`--as subvolume` makes a Btrfs subvolume. `diskyard volume options PATH`
says what a new folder at that path could be, and why not.

To change the limit later, open the share on the page, or (with `none` to
remove it):

```sh
sudo diskyard volume limit media 750G
```

Good to know:

- A ZFS dataset can only be made inside a dataset's own folder.
- A dataset's limit is its `refquota`. It caps the share's own files, and
  snapshots do not count against it.
- A Btrfs subvolume can have a limit only when Btrfs quotas are already on.
  diskyard never turns them on.
- An existing folder is never converted.
- Deleting a share never deletes its dataset or subvolume.

## Snapshots

### Take them on a schedule

Open the share on the page. Under its snapshots, an admin presses **Take
snapshots on a schedule** and picks one:

| Choice | Keeps |
| --- | --- |
| Every hour | The last day of hourly snapshots. |
| Every hour and every day | A day of hourly and a week of daily snapshots. |
| Every day and every week | Two weeks of daily and two months of weekly snapshots. |
| Something else | As many of each kind as you say. |

The page says the schedule in a sentence, such as "Every hour, keeping 24;
every day at 00:00, keeping 7.", and when the next one is taken. "Time of
day" under it moves the daily, weekly and monthly snapshots. **Save schedule**
puts it in force at once; the first snapshot is taken at the next due time.
**Change schedule** and **Turn off** are in the same place, and in "See
snapshots". Turning it off deletes nothing. When a share's folder cannot have
snapshots, the page says why instead.

A renamed share keeps its schedule; a deleted share's schedule goes with it.
From a terminal, `sudo diskyard snapshot unschedule media` turns off a
schedule set on the page.

#### In the config file instead

A schedule in the config file is shown on the page as set in the config file,
and wins over one set on the page for the same share. To manage it on the
page instead, remove the share from the config's list, restart diskyard, and
set it on the page.

1. **Add the share to a `snapshots` list** in `/etc/diskyard/config.json`,
   inside the outer `{ }`:

   ```json
   "snapshots": [
     { "share": "media",
       "keep": { "hourly": 24, "daily": 7, "weekly": 4, "monthly": 6 } }
   ]
   ```

2. **Restart diskyard.**

   ```sh
   sudo systemctl restart diskyard
   ```

`keep` says which snapshots are taken and how many of each stay. A period
you leave out is not taken.

| In `keep` | Taken |
| --- | --- |
| `frequent` | Every 15 minutes. |
| `hourly` | On the hour. |
| `daily` | Every day at 00:00. |
| `weekly` | On Sunday at 00:00. |
| `monthly` | On the 1st at 00:00. |

To move them, add `"at": "03:00"` for the time of day, `"weekday": "sat"`
for the weekly one and `"day_of_month": 15` (1 to 28) for the monthly one,
beside `keep`. Times are in the server's time zone.

The schedule is run by `diskyard-snapshot@.service`, which is installed with
diskyard.

### Take one by hand

Open the share on the page and choose "Take a snapshot now", or:

```sh
sudo diskyard snapshot take media
sudo diskyard snapshot list media
```

### What diskyard deletes

- Scheduled snapshots are named `diskyard-<period>_<UTC time>`. diskyard
  deletes the oldest of these once there are more than `keep` allows.
- A snapshot taken by hand stays until someone deletes it.
- Snapshots made by other tools are shown and never touched.

### Reaching snapshots from other machines

Snapshots are read-only to every client.

| From | How |
| --- | --- |
| Windows | Turn on Previous Versions in the share (`--previous-versions`). The snapshots appear in the folder's Properties. |
| NFS, on ZFS | Turn on "let NFS clients browse snapshots" in the share (`--nfs-snapshots`). They are under `.zfs/snapshot` in the mount. The export gets `crossmnt`. |
| NFS, on Btrfs | Nothing to turn on. They are in `.snapshots` inside the share's folder. |

On Btrfs, each snapshot is a read-only subvolume in `.snapshots` inside the
share's folder.


[Back to the README](../README.md)
