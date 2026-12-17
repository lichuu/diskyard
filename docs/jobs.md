# Jobs

Backups, snapshots and upkeep are jobs, under **Protection → Jobs** or `diskyard job`. **New job** asks what you are after (**Backup**, **Snapshots** or **Maintenance**), then how, then only the fields that choice needs. Jobs run in `diskyard-web`; whatever needs root runs in the agent.

## Schedules

A job runs on a schedule, by hand (**Run now**, `diskyard job trigger ID`), or both. The schedule is a 5-field cron expression in the server's time zone, such as `30 2 * * *` for 02:30 every day, or a shortcut such as `@daily`. The console offers **Every night** (02:00), **Every week** (Sunday 03:00), **Every month** (the 1st, 03:00), **Every hour** and **Custom**. An empty schedule means by hand only.

```bash
sudo -u _diskyard diskyard job schedule ID "30 2 * * *"
sudo -u _diskyard diskyard job pause ID
sudo -u _diskyard diskyard job resume ID
```

A paused job does not run on its schedule but can still be run by hand.

### Missed runs

When a scheduled time passed while Diskyard was not running (the server was off, asleep or being upgraded), the job runs once when Diskyard is back, however many times were missed. Its log says which time was missed. A paused job owes nothing, and neither does a job changed or created after the missed time. Times that passed while the job's previous run was still going are skipped.

Stopping `diskyard-web` asks each running tool to stop, records the runs as interrupted and exits. An interrupted run counts as missed from its start.

### Runs and logs

Each run ends **Successful**, **Failed** or **Stopped**. **Last log** on a job's card shows the newest run's output; **History** lists the runs. From the command line:

```bash
sudo -u _diskyard diskyard job runs ID
sudo -u _diskyard diskyard job log RUN_ID
```

**Protection** shows whether every job's latest run succeeded or how many failed. A scheduled job that has not succeeded for longer than its schedule plus a grace period (at least two hours) raises an [alert](alerts.md).

## The source check

Before a backup, mirror, replication, snapshot or pull touches its destination, it checks that the folder it reads (for a pull, the folder it fills) is really there. A disk or pool that is not mounted leaves an empty folder behind, and backing that up would let retention age out the real backups; syncing it would delete the copy. The job refuses to run when:

1. the folder is under an `/etc/fstab` mount point that is not mounted, or on a ZFS dataset that is not mounted;
2. the folder does not exist;
3. the filesystem it was on at the job's last successful run is no longer mounted there, or a different one is;
4. the folder is empty although the job saw data in it before. A sync mirror refuses an empty folder always.

A new, empty share is backed up until it first holds something. From then on an empty folder stops the job until its disk is mounted again, or until you put a file in it if it is meant to be empty.

## Backups

### restic

**Back up a share (restic)** backs up a share, or fixed folders, to a restic repository.

- **The repository must exist.** Diskyard never runs `restic init`. Create it first, for example `restic -r sftp:backup@192.0.2.20:/srv/restic init`, and give the job the same address and password. A repository in a folder on this machine must be inside the [`shareRoots`](configuration.md#agentjson).
- The password and the storage credentials of the repository's backend (S3 keys, a B2 key, an SSH key, …) are stored encrypted and passed only to the restic process.
- A job that backs up a share follows the share when its folder changes. Folders outside the share roots can be backed up only when they are under `backupRoots` in [`agent.json`](configuration.md#agentjson).
- **Diskyard's settings** adds a consistent copy of Diskyard's database and master key to the backup; see [Backing up Diskyard](backup-diskyard.md).
- Exclude patterns are restic's `--exclude` patterns.
- A lock left by a killed run is removed before the next run.

#### Retention

Keep daily, weekly and monthly sets how many of each restic keeps (`restic forget --keep-daily …`). It applies only to this job's snapshots, which carry the tag of the job, grouped by host and tags: snapshots of other jobs or tools in the same repository are never deleted. With no keep value set, nothing is forgotten. The data of forgotten snapshots is removed (`--prune`) after every run, or at most once a week if you choose so.

#### Commands before and after

A restic job can run commands before and after the backup, for example to stop a database and start it again. They run as root in the agent, so they are off unless root sets `"allowBackupHooks": true` in `agent.json`, and only an admin can set them on a job.

- Each command is an absolute program path and its arguments. There is no shell.
- The commands see only `LC_ALL=C`, `PATH=/usr/sbin:/usr/bin:/sbin:/bin`, `HOME=/root` and `DISKYARD_BACKUP` (the job's name), and are stopped after an hour.
- The commands before run in order; the first that fails stops the run.
- The commands after run whenever the commands before were reached, after a failure or a stop too.

#### LVM snapshots

A restic job can back up thin LVM volumes through a read-only snapshot, taken just before the backup and removed after it. It needs `"allowLVMSnapshots": true` in `agent.json`. A snapshot left by a crashed run is removed at the start of the next.

#### Reading with Rustic

[Rustic](https://rustic.cli.rs) reads restic repositories too. Diskyard can use it, if you choose, to check a backup, list its snapshots and files and restore from it. It is optional and read-only: restic still makes every backup and removes old snapshots, and Rustic is never asked to write.

- Install the `rustic` program in `/usr/bin`; the agent runs tools only from fixed folders.
- Set `"engine": "rustic"` on a **Verify a backup** job. Browsing and restoring take `?engine=rustic` in the API (`engine` in the body of a restore) and `--engine rustic` in `diskyard backup snapshots|ls|restore`. Without it, restic reads.
- Rustic reads local, rclone, S3 and B2 repositories, with the same addresses and credentials as restic. For B2, Diskyard looks up the bucket's ID with the repository's key. It refuses SFTP (it cannot be held to the host keys Diskyard trusts) and the other backends.
- Rustic reads no `rustic.toml`: not in root's config folder, not in `/etc/rustic`, not in the current folder. Diskyard gives it an empty profile of its own and only the variables the repository needs.
- Rustic does not check what it restored. When a check restores a file, Diskyard compares it byte for byte with the backup.
- A check that reads a subset reads at least what restic would read. Rustic can only split the packs into numbered groups, so a percentage or a size becomes a group that holds at least that share of the packs, and at least one pack of file data. `100%`, `1/1` and a size of the whole repository read every pack, and so does any subset of a repository too small to split. The job log says which group was read and how many packs it holds.

### Cloud copy (rclone)

**Copy a share to cloud storage (rclone)** copies a share to a remote set up under **Protection → Cloud storage** (S3, B2, SFTP, WebDAV and others).

- **Copy** (the default) never deletes at the destination.
- **Sync** deletes at the destination what is gone from the share, at most the number of files you allow per run (0: none). A sync refuses an empty share.
- A dry run shows what would change.

An SFTP remote is saved only once its server's host key is trusted: scan it in the form, and trust it if the fingerprint matches the one on the server. rclone then refuses any other server. A remote imported from root's rclone config is checked the same way, unless it names a `known_hosts_file` of its own.

A cloud copy is not versioned: a file damaged in the share is copied damaged. Use restic for versions.

### Pull over SSH

**Pull from another machine over SSH** copies a folder of another machine into a folder here with `rsync` over SSH, as `_diskyard`. The job form shows the other machine's host keys: pin one only if its fingerprint matches the one on that machine (`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`). Pinned keys are kept in `/var/lib/diskyard/known_hosts`, and SSH refuses any other key. **Test connection** checks that the source folder can be read. The destination must be inside the share roots, and `_diskyard` must be able to write to it (`setfacl -m u:_diskyard:rwx FOLDER`). The service can write only under `/srv` and `/mnt`: for a share root elsewhere, run `systemctl edit diskyard-web` and add `[Service]` and `ReadWritePaths=/that/root`. Options: delete files gone from the source, a bandwidth limit, excludes.

### Who can use a stored password

A stored password or key is only sent to the address it was given for. Someone with the `jobs:run` scope who is not an admin has to type it again to point a job at another repository or server, and cannot name another job's secret. Someone who can only read sees repository, ping and report addresses without the credentials in them.

## Snapshots

**Snapshot a share** takes ZFS or Btrfs snapshots of a share whose folder is a dataset or subvolume, and keeps the newest *N* of this job's snapshots. Snapshots are named `<label>_<YYYYMMDD-HHMMSS>` in UTC, so Windows [Previous versions](shares.md#previous-versions) lists them. **Protection → Snapshots** lists them; **Take snapshot** or `diskyard snapshot create SHARE` takes one by hand.

A snapshot is on the same disks as the data. It protects against deleted and overwritten files, not against a failed pool.

**Replicate snapshots to another pool** sends a share's ZFS snapshots with `zfs send` to a dataset on another pool, here or on another machine over SSH. A copy on this machine must be mounted inside the [`shareRoots`](configuration.md#agentjson). The copy keeps the job's newest 14 snapshots unless you choose another number, so it can be rolled back past a deletion that reached it. A replication job deletes only the snapshots it made itself (`repl-<job id>-<time>`).

## Maintenance

| Job | Does |
| --- | --- |
| **Scrub a pool** | Scrubs a ZFS, Btrfs, mdadm or SnapRAID pool. |
| **SnapRAID sync** | Updates SnapRAID parity. See [SnapRAID and mergerfs](snapraid.md). |
| **Verify a backup** | Runs `restic check`, optionally reading a subset of the data (`1/10`, `5%`, `500M`), and restores one random file of the latest snapshot (up to 50 MB by default) to prove it reads back. Can ping Gatus or Healthchecks with the result. It can use [Rustic](#reading-with-rustic) instead of restic. |
| **Monitor another backup** | Checks, read-only, that a restic, Borg, Kopia or Proxmox Backup Server repository has a snapshot younger than the age you set. For backups made by other tools. |
| **Empty a recycle bin** | Deletes files older than *N* days from a share's recycle bin. A share with a recycle bin retention gets one automatically. |
| **Move finished files to slow storage** | See [Folder placement](folders.md#scheduled-moves). |

A scrub, sync or move waits while another operation runs on the same pool or array, checks again every 30 seconds, and starts when it is free.

## Change a job

**Edit** changes a job's settings. `diskyard job rename ID NAME` renames it and keeps its ID, history and snapshots. Deleting a job stops its run and deletes the job; the backups, snapshots and copies it made stay where they are.
