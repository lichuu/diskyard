# Folder placement and moves

A folder rule lets one folder live on two kinds of storage: new files land on **fast storage** (an SSD) and finished files move to **slow storage** (disks). Clients keep using one folder, the rule's folder, whichever storage holds a file. Manage rules under **Storage → Folders**, or with `diskyard storage folder`.

A rule is a mergerfs mount of the rule's folder over the folders of both tiers. A new file goes to the first folder whose tier still has its **Keep free** amount free; an existing file is changed where it is.

## Requirements

- mergerfs installed. Different keep-free amounts on the two tiers need mergerfs 2.31.0 or later; an older mergerfs refuses such a rule.
- The tier folders on distinct mounted ext4, XFS or Btrfs filesystems inside the share roots. A tier folder in a Btrfs subvolume needs that subvolume mounted itself.

## A rule's life

1. **New folder rule** saves a draft: the rule's folder, the folders of fast storage and of slow storage, how much each keeps free, and what happens to finished files: **Keep files where they land**, **Move to slow storage when finished** or **Bring back to fast storage when there is room**. A draft changes nothing.
2. **Preview** scans the folders' metadata and reports conflicts (the same path on both tiers), skipped files and the estimated space. It moves nothing. A file an NFS client has closed can still show as open here, while the client keeps a hold on it; a move asks the client to let go first.
3. **Activate** plans the mount from the saved rule and runs it when you type the confirmation phrase.

An active rule offers:

| Action | Does |
| --- | --- |
| **Move files** | Moves the finished files to the other tier now. The folder is closed while files move: the clients of the shares at or under it are disconnected, and open files get 2 minutes to finish. An NFS client that has closed its files is asked first to let go of the hold it may keep on them, so it does not keep the folder busy. A share's NFS export is withdrawn too only when you tick **Also stop its NFS export meanwhile**: the server cannot see an NFSv3 client's unsent writes. Nothing is removed until its copy is checked. |
| **Pause** | Stops automatic moves; the folder is served as before. **Resume** starts them again. |
| **Drain** | Sends every new file to the tier you keep. Nothing moves; files already on the other side stay there. |
| **Detach** | Removes the mergerfs mount: the folder is served straight from the one tier that holds its files. |

Every action on a saved rule names the revision it was read at; a rule changed in the meantime is refused, and you start again from the current one.

## Scheduled moves

A **Move finished files to slow storage** [job](jobs.md) moves files on a schedule:

- With **Close this folder while files move**, a run closes the folder like **Move files** does, and only when it has a file to move. An NFS client's hold on a file it has closed does not count as use: the run asks the client to let go of it before deciding. Your consent is recorded with your name.
- Without it, a run moves files only while nothing uses the folder. Otherwise it is skipped and changes nothing; the job's history says why.
- A minimum age moves only files unchanged for that many hours, unless fast storage is under its keep-free amount: then the oldest files move first until it is back at its recovery target.

From the command line:

```bash
sudo -u _diskyard diskyard storage folder schedule RULE_ID "0 4 * * *" --min-age-hours 24
sudo -u _diskyard diskyard storage folder history RULE_ID
```

A file with `chattr +i` or `+a`, on itself or on its folder, stays where it is: the system lets nobody take it away. The preview lists it as "write protected". A file also stays when its folder on the other storage has `chattr +i`.

## On SnapRAID disks

When slow storage is a SnapRAID data disk, a moved file has no parity until the next sync. So each original stays on fast storage, out of sight, and its space comes back after a **Sync** that covers the file. Schedule the sync after the moves.

- A sync that fails, is refused or is interrupted removes no original.
- A file changed or deleted since it moved keeps its earlier copy for 7 days.
- A file the array excludes is never covered, so its original stays.
- Files do not move from a SnapRAID disk to storage without parity.

## Other pools over the same disks

A mergerfs pool that also shows a rule's folders, for example one pool over every disk, is kept out of them while files move. For the length of the move Diskyard puts an empty, read-only folder over each of the rule's folders on the disks. The pool then shows that folder empty and read-only, through every mount of it, container, share and export. Its other folders stay as they are. A file the pool already has open is waited for, as with the rule's own folder. The preview, the activation and the move each say which pools this applies to.

Because of such a pool, a scheduled move has to close the folder: without closing it, the pool always reaches the files and the run is skipped.

Limits:

- A pool built on one of the rule's folders itself, or on a folder inside one, cannot be kept out. Files do not move while it is mounted. Use a folder inside its disks.
- A container or bind mount of the disks themselves, not of a pool, still keeps files from moving.
- An NFS export of the pool stays published; only the folder in it is closed. If the server speaks NFSv3, the move needs the same approval as for the rule's own export.
- An NFS client that looks into the folder while it is closed may go on showing it empty, or a file in it missing, for up to about a minute after the folder reopens. The client keeps what it saw until it next checks the folder's attributes (Linux: after `acdirmin` to `acdirmax`, 30 to 60 s by default), and when the folder reopens Diskyard marks it and every folder below it as changed, so that check finds the change. The mount options `acdirmin` and `acdirmax`, or `actimeo`, shorten the wait. On a folder with so many subfolders that marking them takes more than a minute, Diskyard stops and says so in its log; a subfolder it did not reach shows its files again once something in it changes. A client of the rule's own export can see the same if it looks while open files are being waited for; once the export is withdrawn it gets an error instead, which it does not cache.
- Diskyard's backups, copies and SnapRAID runs wait while files move, and a move does not start while one of them runs. Tools outside Diskyard that read the pool or the disks meanwhile, such as a backup or `snapraid` from cron, see the folder empty.

## Preview from the command line

Save a rule as `rule.json`:

```json
{
  "clientPath": "/srv/imports",
  "primary": {"directories": ["/mnt/fast/imports"], "reserveBytes": 16777216},
  "secondary": {"directories": ["/mnt/archive/imports"], "reserveBytes": 16777216},
  "direction": "to_secondary"
}
```

```bash
sudo -u _diskyard diskyard storage preview rule.json
sudo -u _diskyard diskyard storage folder save rule.json
```

`direction` is `off`, `to_secondary` or `to_primary`. `preview` scans directory metadata only: it cannot move files, mount anything or enable caching. A check for open files is a point-in-time observation. Redundancy is reported as unknown.

**Storage → Disks & Pools → Preview placement** runs the same preview in the console. The demo (`diskyard dev`) never reads host files.
