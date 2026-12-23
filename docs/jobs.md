# Jobs

Backups, snapshots and upkeep are jobs, under **Protection → Jobs** or `diskyard job`. **New job** asks what you are after (**Backup**, **Snapshots** or **Maintenance**), then how, then only the fields that choice needs. Jobs run in `diskyard-web`; whatever needs root runs in the agent.

## Which shares are backed up

**Shares**, at the top of **Protection → Jobs**, lists every share by the state of its backup. A notice in the bell or on the Overview about shares opens its group here.

| Group | What to do |
| --- | --- |
| Backup failing | **Show job** goes to the backup job. |
| Backup check failing, never made or out of date | **Check now** runs the **Verify a backup** jobs of the repositories these shares are backed up to. Without such a job, **Add a check** creates one. **Restore** opens the backups of a share, except while its check is failing. |
| Not backed up | **Back up** creates a backup job for the share, with the repository filled in when all backup jobs use the same one. A share that already has a backup job shows **Show job** instead. **No backup needed** stops the reminders. |
| Backed up | **Restore** opens the backups of the share. |
| No backup needed | **Needs a backup** turns the reminders on again. |

A check is out of date when it is older than the backup's present settings, or is overdue, stopped or paused. A share backed up only by another tool, which a **Monitor another backup** job watches, has no **Restore**, and Diskyard can check that backup only when the tool is restic.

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

Beside its title, **Protection** shows the shares that need something, or else whether every job's latest run succeeded or how many failed. A scheduled job that has not succeeded for longer than its schedule plus a grace period (at least two hours) raises an [alert](alerts.md).

## The source check

Before a backup, mirror, replication, snapshot or pull touches its destination, it checks that the folder it reads (for a pull, the folder it fills) is really there. A disk or pool that is not mounted leaves an empty folder behind, and backing that up would let retention age out the real backups; syncing it would delete the copy. The job refuses to run when:

1. the folder is under an `/etc/fstab` mount point that is not mounted, or on a ZFS dataset that is not mounted;
2. the folder does not exist;
3. the filesystem it was on at the job's last successful run is no longer mounted there, or a different one is;
4. the folder is empty although the job saw data in it before. A sync mirror refuses an empty folder always.

A new, empty share is backed up until it first holds something. From then on an empty folder stops the job until its disk is mounted again, or until you put a file in it if it is meant to be empty.

## Backups

### restic and Rustic

**Back up a share (Rustic, restic)** backs up a share, or fixed folders, to a restic repository, with [Rustic](#rustic) or with restic. One of the two programs is enough: [Rustic](#rustic) does everything on this page alone.

- **The repository must exist.** Diskyard never creates one, and a backup to an empty place fails. Create it first, for example `rustic -r /mnt/backup/nas init` or `restic -r s3:https://s3.example.com/nas-backup init`, and give the job the same address and password. Both programs can use a repository either of them made. See [Create a repository](#create-a-repository). A repository in a folder on this machine must be inside the [`shareRoots`](configuration.md#agentjson).
- The password and the storage credentials of the repository's backend (S3 keys, a B2 key, an SSH key, …) are stored encrypted and passed only to the program that makes the backup. A new job for a repository whose password is saved uses that password when you leave the field empty.
- A job that backs up a share follows the share when its folder changes. Folders outside the share roots can be backed up only when they are under `backupRoots` in [`agent.json`](configuration.md#agentjson).
- **Diskyard's settings** adds a consistent copy of Diskyard's database and master key to the backup; see [Backing up Diskyard](backup-diskyard.md).
- Exclude patterns are restic's `--exclude` patterns, with either program.
- A lock left by a killed run is removed before the next run.

#### Retention

Keep daily, weekly and monthly sets how many of each are kept (as `restic forget --keep-daily …`). It applies only to this job's snapshots, which carry the tag of the job, grouped by host and tags: snapshots of other jobs or tools in the same repository are never deleted. With no keep value set, nothing is forgotten. The data of forgotten snapshots is removed (`--prune`) after every run, or at most once a week if you choose so.

#### Commands before and after

A backup job can run commands before and after the backup, for example to stop a database and start it again. They run as root in the agent, so they are off unless root sets `"allowBackupHooks": true` in `agent.json`, and only an admin can set them on a job.

- Each command is an absolute program path and its arguments. There is no shell.
- The commands see only `LC_ALL=C`, `PATH=/usr/sbin:/usr/bin:/sbin:/bin`, `HOME=/root` and `DISKYARD_BACKUP` (the job's name), and are stopped after an hour.
- The commands before run in order; the first that fails stops the run.
- The commands after run whenever the commands before were reached, after a failure or a stop too.

#### LVM snapshots

A backup job can back up thin LVM volumes through a read-only snapshot, taken just before the backup and removed after it. It needs `"allowLVMSnapshots": true` in `agent.json`. A snapshot left by a crashed run is removed at the start of the next.

#### Rustic

[Rustic](https://rustic.cli.rs) writes and reads the same repositories as restic. **Program** on a backup job chooses which of the two makes its backups, forgets old ones and prunes (`"engine": "restic"` or `"rustic"` in the API).

- **A new backup job uses Rustic** when the `rustic` program is installed and it can write the job's repository with the job's exclude patterns, and none of the job's folders is a symbolic link or below one. Otherwise it uses restic. The choice is made when the job is created and saved in it.
- **A job made before 2.1.0 stays on restic** until you change it.
- **A new check, and browsing and restoring,** use the program of the backup job that writes the repository.
- If the program of a backup job is not installed, the job fails. Diskyard does not write with the other one instead.
- Where restic is not installed, checks, monitoring, browsing and restoring read the repository with Rustic. So do they for an Azure repository with Debian's restic, which is built without Azure. A check says so in its log and its result.

**Install Rustic.** Debian and Ubuntu do not package it; Arch Linux (`rustic`) does, and [Diskyard for NixOS](https://github.com/lichuu/diskyard/tree/main/packaging/nix) provides it: `pkgs.rustic` of NixOS 26.11 is too old. Download the archive for your processor from [its releases](https://github.com/rustic-rs/rustic/releases), compare its SHA-256 checksum with the one GitHub lists beside the file, and put the program in `/usr/bin`:

```bash
sha256sum rustic-v0.12.0-x86_64-unknown-linux-musl.tar.gz
tar -xzf rustic-v0.12.0-x86_64-unknown-linux-musl.tar.gz rustic
sudo install -o root -g root -m 755 rustic /usr/bin/rustic
```

Diskyard needs Rustic 0.12.0 or later: with 0.11 a backup is made, but browsing, restoring and pruning fail. `diskyard doctor` says which of the two programs it finds.

#### Create a repository

Rustic takes the password from `RUSTIC_PASSWORD`, or asks for it:

```bash
sudo rustic -r /mnt/backup/nas init
sudo rustic -r rclone:remote:backups/nas init
sudo rustic -r rest:https://user:password@backup.example.com:8000/nas/ init
```

`rclone:` uses the remotes of the `rclone.conf` of whoever runs it; for the ones set up in Diskyard add `RCLONE_CONFIG=/etc/diskyard/rclone.conf`. The other kinds of storage have settings of their own in Rustic. For S3, with the address the job gets as `s3:https://s3.example.com/nas-backup/nas`:

```bash
sudo env OPENDAL_ENDPOINT=https://s3.example.com OPENDAL_REGION=us-east-1 \
  OPENDAL_BUCKET=nas-backup OPENDAL_ROOT=/nas \
  OPENDAL_ACCESS_KEY_ID=… OPENDAL_SECRET_ACCESS_KEY=… \
  rustic -r opendal:s3 init
```

Rustic does not make the bucket or container: it must be there first. With restic the address is the one the job gets: `restic -r s3:https://s3.example.com/nas-backup/nas init`.

**Switch a job.** Open **Edit** on a backup, check or monitor job and change **Program**, or run `diskyard job program ID rustic`. The repository, its password, the job's snapshots and its retention stay as they are, and the next backup continues from the last one. Switch back the same way. A job that Rustic cannot do is refused with the reason. Diskyard never switches a job by itself.

**Repositories.** Rustic takes the addresses and the stored credentials of restic:

| Address | Rustic reaches it | Notes |
| --- | --- | --- |
| a folder, `rclone:` | itself, or through rclone | |
| `s3:` | itself | |
| `b2:` | itself | Diskyard looks up the bucket's ID with the repository's key. Tested with a real Backblaze bucket, with Object Lock on, through both its S3 address and its `b2:` address. |
| `rest:` | itself | `http` and `https` only. The certificate must be one the server's system trusts. |
| `azure:` | itself | Needs the account key or a SAS token stored with the repository. Tested with Microsoft's emulator, not with a real account. |
| `gs:` | itself | Needs a service account key or an access token stored with the repository. Other kinds of Google credentials are refused. Tested with an emulator, not with a real account. |
| `sftp:` | through rclone 1.54 or later | Needs an SSH key stored with the repository, and the server's host key trusted. |
| `swift:` | through rclone | Tested with OpenStack's test server and its simple login (v1), not with Keystone. A remote of type `swift` in your own `rclone.conf`, used as `rclone:`, needs `no_chunk = true`: without it restic cannot prune what Rustic wrote. |

SFTP goes through rclone because Rustic's own SFTP cannot be held to the host keys Diskyard trusts. A server whose host key is unknown or has changed is refused before anything is sent. Without a stored SSH key, only restic works: it then uses root's own SSH setup. A host key trusted for a server without its port does not count for another port, which `ssh` allows. rclone before 1.63 cannot be told which kind of host key to ask for: with such a version, 1.60 in Debian 13 included, trust the server's ECDSA key too, or it is refused with "key mismatch".

**The first prune.** The first time a job would prune with Rustic, Diskyard makes the backup and then has the repository checked: by `restic check` where restic is installed, and otherwise by Rustic's own check, which then also reads at least 1 GB of the packs, or all of a smaller repository. Only if that passes does it forget and prune. If the check fails or is interrupted, the backup is kept, no snapshot is removed and the run fails. The check is asked for again after the job has run with restic, after a run of the job that failed, and when the job writes to another repository than the one checked. Changing a job's program or repository and back, with no run between, does not ask for it.

**What Rustic's check finds.** Diskyard runs both programs' checks on copies of a repository with one thing wrong each. Both find missing and shortened packs, damaged folder data, and missing or damaged index and snapshot files; and, when they read the packs, damaged file contents. Two things differ:

- Packs that no snapshot uses are read by restic only. No existing backup needs them, but a later backup can use their data again until a prune deletes them. If such a pack is damaged, Rustic's check finds it only once a snapshot uses it.
- Rustic's check is made by the program that wrote the backups. restic's is a second opinion: keep restic installed if you want one, and set **Program** on a check to it.

**Pruning.** Rustic prunes in two steps. It first marks data that no snapshot needs, and deletes it in a prune at least six days later. It leaves up to 5 % unused data and rewrites at most 10 % of the repository per run, so the repository shrinks over several runs. Until marked data is deleted, `restic check` reports "additional files were found in the repo". That is not damage.

**One writer at a time.** Rustic neither takes nor respects restic's locks. Diskyard runs one job at a time on a repository. Before Rustic writes, Diskyard also looks for locks of a restic elsewhere, and waits up to 35 minutes for them. A lock that restic has not refreshed for 30 minutes is treated as left behind. Diskyard cannot detect:

- a restic that starts while Rustic is already writing, or one run with `--no-lock`;
- a Rustic that is not Diskyard's;
- two jobs that reach the same repository by different addresses, such as `b2:` and S3.

A REST server does not say when a lock was written. Diskyard then waits for any lock it finds, also one a crashed restic left; `restic unlock` removes those, or delete the files in `locks` on the server.

If another machine or your own scripts prune the repository, use restic for every job on it.

**Exclude patterns** are restic's, and mean the same. Diskyard refuses to save the few that Rustic cannot apply in exactly the same way:

- `?` and `[^…]`, unless a `*` is right beside them: `?*.tmp` and `[^.]*` work, `?.tmp` does not. Rustic counts bytes where restic counts characters, and would leave out other files;
- `[^…]` with characters other than ASCII;
- more than four `**` in a pattern;
- a pattern that matches a folder the job backs up.

**Differences from restic:**

- The owner, mode, times and ACL of the backed-up folder itself are not stored, only those of what is in it. When Diskyard restores the whole folder, it gives it the owner, permissions and ACL of the folder that is there now, or lets only `root` open it when there is none. Where the destination cannot hold ACLs, such as a mergerfs pool mounted with `xattr=nosys`, the folder gets the owner and permissions without the ACL. If those alone would let in more people than the ACL did, only `root` can open it. Restored without Diskyard, it belongs to `root` with mode `0755`: set its permissions before you let people in.
- An empty source folder does not appear in the snapshot.
- A source folder that is missing or a symbolic link, or is below one, fails the run. Diskyard refuses to save a Rustic job whose folder is a symbolic link or below one.
- A file that could not be read fails the run. The snapshot is kept without that file, and the log names it.
- A file name that is not UTF-8 is backed up and restored with its folder. As with restic, it is listed with a stand-in for the odd characters, so it cannot be restored alone.
- The log counts symbolic links as changed on every run.
- Sockets are stored; restic leaves them out.

**Configuration.** Rustic reads no `rustic.toml`: not in root's config folder, not in `/etc/rustic`, not in the current folder. Diskyard gives it an empty profile of its own and only the variables the repository needs. Its cache is in `/root/.cache/rustic`, which only root can open, and can be deleted at any time.

**Checks.** Rustic's usual cache would hide damage to the repository's own index and snapshot files, so each check starts with an empty one in `/var/tmp`, which is deleted afterwards. It holds the index and the folder records, not the file data. Rustic does not check what it restored. When a check restores a file, Diskyard compares it byte for byte with the backup. A check that reads a subset reads at least what restic would read: Rustic can only split the packs into numbered groups, so a percentage or a size becomes a group that holds at least that share of the packs, and at least one pack of file data. `100%`, `1/1` and a size of the whole repository read every pack, and so does any subset of a repository too small to split. The job log says which group was read and how many packs it holds.

### Size and cost

After each successful backup Diskyard measures the repository. The opened row of the job shows what is stored, what the last run added, about what it costs a month, when it was measured and how it grew. **Measure now** in the job's menu (admins) measures it at once. The size belongs to the repository: jobs that share one show the same size and cost, each with what its own last run added.

How it is measured depends on the address:

| Repository | Measured by | Old versions |
| --- | --- | --- |
| `s3:`, Backblaze B2's S3 endpoint included | listing every version of its files | counted; unknown when the server has no versions or refuses to list them to this key |
| `b2:` | listing every version of its files | counted |
| a folder on this machine | adding up its files | none |
| anything else | asking restic (`stats --mode raw-data`) or Rustic (`repoinfo`) | unknown |

**Old versions** are files that a prune deleted or replaced and that the provider still keeps, because the bucket has versioning, Object Lock or a lifecycle rule. The provider bills for them, and restic and Rustic cannot see them. On AWS, listing versions takes the permission `s3:ListBucketVersions`. Parts of unfinished uploads are not counted.

Measuring only reads. It is done by `diskyardd`, with the credentials and the network access the backup has. A failure is a line in the run's log and never fails the backup; the end of a run waits for it at most 5 minutes. Listing takes one request for every 1000 files.

**The cost** is an estimate: what is stored now and in old versions, less what is free, times the price. Set **Price per TB a month** and **Free (GB)** under **Storage login and price** when you edit the job. Sizes and prices count as providers do: 1 TB is 1000 GB, 1 GB is 1000³ bytes. For Backblaze B2 the list price of December 2026 is filled in ($6.95, 10 GB free); for other storage there is no cost until you set a price. The free allowance is taken off once per repository, while providers give it once per account: with several repositories in one account, leave it on one and set 0 on the others. Requests, downloads and minimum storage times are not counted.

One size a day is kept, for two years; the chart shows the last one.

When you add a backup job, the form shows the size of the share and its cost there, but only for a share that is a filesystem of its own (a ZFS dataset without others below it, or an ext4 or XFS disk). Other shares would have to be read in full to know.

### Cloud copy (rclone)

**Copy a share to cloud storage (rclone)** copies a share to a remote set up under **Protection → Cloud storage** (S3, B2, SFTP, WebDAV and others).

- **Copy** (the default) never deletes at the destination.
- **Sync** deletes at the destination what is gone from the share, at most the number of files you allow per run (0: none). A sync refuses an empty share.
- A dry run shows what would change.

An SFTP remote is saved only once its server's host key is trusted: scan it in the form, and trust it if the fingerprint matches the one on the server. rclone then refuses any other server. A remote imported from root's rclone config is checked the same way, unless it names a `known_hosts_file` of its own.

A cloud copy is not versioned: a file damaged in the share is copied damaged. Use a [backup](#restic-and-rustic) for versions.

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
| **Verify a backup** | Runs `rustic check` or `restic check`, optionally reading a subset of the data (`1/10`, `5%`, `500M`), and restores one random file of the latest snapshot (up to 50 MB by default) to prove it reads back. Can ping Gatus or Healthchecks with the result. **Program** chooses [Rustic](#rustic) or restic. |
| **Monitor another backup** | Checks, read-only, that a restic, Borg, Kopia or Proxmox Backup Server repository has a snapshot younger than the age you set. For backups made by other tools. A restic repository is listed with restic or [Rustic](#rustic). |
| **Empty a recycle bin** | Deletes files older than *N* days from a share's recycle bin. A share with a recycle bin retention gets one automatically. |
| **Move finished files to slow storage** | See [Folder placement](folders.md#scheduled-moves). |

A scrub, sync or move waits while another operation runs on the same pool or array, checks again every 30 seconds, and starts when it is free.

## Change a job

**Edit** changes a job's settings. `diskyard job program ID rustic` (or `restic`) changes the program a job uses for its restic repository; the API has `POST /api/v1/jobs/ID/program` and MCP `set_job_program`. `diskyard job rename ID NAME` renames it and keeps its ID, history and snapshots. Through the API (`PUT /api/v1/jobs/ID`) or the MCP tool `update_job`, send only what changes: a field left out keeps the job's current value. Leaving out the schedule keeps it, and `"schedule": ""` clears it so the job runs only by hand. A `spec` that is sent replaces the stored one as a whole, so send all of it. Deleting a job stops its run and deletes the job; the backups, snapshots and copies it made stay where they are.
