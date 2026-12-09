# Backups

diskyard does two separate things with backups:

- **It watches backups** made by restic, Borg, Kopia or Proxmox Backup
  Server, whoever runs them. The Backups page says whether each one is recent
  and which shares it covers, and you get an alert when one goes stale.
- **It runs restic backups** itself, on a schedule, and tests that they can
  be restored.

An admin sets both up on the Backups page. They can also be set in
`/etc/diskyard/config.json`, for the few things the page does not offer.
When the config file and the page both have a backup with the same name, the
config file's is the one in use.

## Watching backups

Use this for a backup that something else already makes: a timer, a cron
job, another machine.

1. On the Backups page, press **Add a backup**, then **Something else runs
   it, diskyard watches**.
2. Choose the kind (restic, Borg, Kopia or Proxmox Backup Server), give it a
   name, and say where the repository is.
3. Type the password, and for cloud storage its keys. The boxes change with
   the kind and the repository.
4. Press **Test**. diskyard reads the repository the way its check does and
   says what it found, or the tool's own error. Nothing is saved yet.
5. Press **Add backup**. The check reads it at once.

Passwords are kept in a file only root can read, beside diskyard's state.
They are never shown again: an edit shows "Set" with a **Replace** button,
and leaving it alone keeps the password. If you change where the repository
is, type its password again; a password is only sent to the place it was
typed for.

The page takes a repository that is a folder on this server, `sftp:`,
`rest:`, `s3:`, `b2:` or `azure:` for restic, a folder or an SSH address for
Borg, and `user@realm@host:datastore` for Proxmox Backup Server. Anything
else, such as an `rclone:` repository, goes in the config file, since it can
start other programs.

### In the config file instead

1. **Put the passwords in a file only root can read.** One `NAME=VALUE` on
   each line. Passwords never go in the config itself.

   ```sh
   sudo touch /etc/diskyard/offsite.env
   sudo chmod 600 /etc/diskyard/offsite.env
   ```

   For a restic repository on S3 storage the file looks like this:

   ```
   RESTIC_PASSWORD=the-repository-password
   AWS_ACCESS_KEY_ID=the-storage-key-id
   AWS_SECRET_ACCESS_KEY=the-storage-key
   ```

2. **Add the backup to the config.** In `/etc/diskyard/config.json`, inside
   the outer `{ }`:

   ```json
   "backups": [
     { "name": "offsite", "kind": "restic",
       "repository": "s3:s3.example.com/bucket",
       "env_file": "/etc/diskyard/offsite.env" }
   ]
   ```

3. **Restart diskyard.**

   ```sh
   sudo systemctl restart diskyard
   ```

The backup is now on the Backups page, marked as set in the config file, and
cannot be changed there. To manage it on the page instead, remove it from
the config, restart diskyard, and add it on the page. `sudo diskyard backups`
checks every backup from a terminal and prints the same thing.

### What goes in the password file

| Tool | Lines |
| --- | --- |
| restic | `RESTIC_PASSWORD`, and the keys for the storage it uses |
| Borg | `BORG_PASSPHRASE` |
| Kopia | `KOPIA_PASSWORD` |
| Proxmox Backup Server | `PBS_PASSWORD` and `PBS_FINGERPRINT` |

### The settings of a backup

| Setting | What it is |
| --- | --- |
| `name` | What the page calls it. The same rules as a share's name. |
| `kind` | `restic`, `borg`, `kopia` or `pbs`. |
| `repository` | Where the backup is, as you would give it to the tool. For Kopia see below. |
| `env_file` | The password file from step 1. |
| `max_age_hours` | How old the newest snapshot may be before the backup counts as stale. 36 if left out. |
| `host` | restic and Kopia: count only snapshots taken on this host. Use it when several machines back up to one repository, so a machine that stopped is not hidden by one that did not. |
| `namespace` | Proxmox Backup Server: the namespace to look in. |
| `backup_id` | Proxmox Backup Server: count only one backup group, written `type/id`, such as `host/nas`, `vm/101` or `ct/108`. |

### An example for each tool

```json
"backups": [
  { "name": "offsite", "kind": "restic",
    "repository": "s3:s3.example.com/bucket",
    "env_file": "/etc/diskyard/offsite.env", "max_age_hours": 48 },

  { "name": "local", "kind": "borg", "repository": "/srv/borg",
    "env_file": "/etc/diskyard/local.env" },

  { "name": "pbs", "kind": "pbs",
    "repository": "backup@pbs@pbs.example.com:store",
    "env_file": "/etc/diskyard/pbs.env", "backup_id": "host/nas" },

  { "name": "kopia", "kind": "kopia",
    "repository": "/etc/diskyard/kopia.config",
    "env_file": "/etc/diskyard/kopia.env" }
]
```

`packaging/config.backups.example.json` has every setting.

### When a check fails that works by hand

diskyard checks backups from inside its sandbox, where root's home directory
is out of reach. Anything the tool normally finds there has to be named.

**Borg**

- *The repository is not encrypted.* It is refused until the password file
  has `BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes`. An encrypted
  repository needs nothing.
- *The repository is reached over SSH.* Keep a key and a known-hosts file
  outside root's home and name them in the password file:

  ```
  BORG_RSH=ssh -i /etc/diskyard/borg_key -o UserKnownHostsFile=/etc/diskyard/known_hosts -o BatchMode=yes
  ```

- *The repository uses a key file.* Export the key with `borg key export`
  and point `BORG_KEY_FILE` at the copy.
- *The repository has moved.* Add `BORG_RELOCATED_REPO_ACCESS_IS_OK=yes`
  for one check, then remove the line.

**restic over SFTP**

restic takes its key from ssh's own config. Name the key and the known-hosts
file for that host in a file under `/etc/ssh/ssh_config.d/`, again outside
root's home.

**Kopia**

diskyard reads Kopia through a connection file of its own, so `repository`
is the path of that file, not the repository's address. Make the file once:

```sh
kopia repository connect ... --config-file /etc/diskyard/kopia.config --readonly --no-persist-credentials
```

**Proxmox Backup Server**

`PBS_FINGERPRINT` must be in the password file. A fingerprint you accepted
earlier at a prompt is not seen.

## Running backups

diskyard can make a restic backup itself, on a schedule.

A job runs in its own systemd unit, not inside the web service, so a long
upload carries on when diskyard restarts. The package installs the units; for
a hand install, copy them once:

```sh
sudo cp packaging/diskyard-backup@.service packaging/diskyard-backup-verify@.service packaging/diskyard-backup-ssh@.service /etc/systemd/system/
sudo systemctl daemon-reload
```

On the Backups page, press **Add a backup**, then **diskyard runs it**. Four
steps follow:

1. **Where it goes.** A name, the repository and its password. **Test**
   reads the repository before anything is saved. For a new repository, run
   `restic init` on it once first.
2. **What it backs up.** Folders inside the share roots, and patterns to
   leave out. "Fail if it is empty or does not answer" is ticked for each
   folder, so a disk that is not mounted is not recorded as "everything was
   deleted".
3. **When.** The time and the days, and how many snapshots to keep.
4. **Checks.** A scheduled test that reads the data back or restores a file,
   and a monitor (Gatus, Healthchecks or Uptime Kuma) to report each run to.

Press **Add backup**. Nothing runs yet: the first run is at its next
scheduled time, or press **Run now**. **Edit** changes any of it later;
**Delete** removes the job and moves its history aside, to
`/var/lib/diskyard/backup-removed/`, so a new job with the same name starts
fresh.

Commands to run before and after a backup, LVM snapshot sources, folders
copied from another machine, an exclude file, and folders outside the share
roots are set in the config file only, since each can start other programs
or reach places a share cannot.

### A job in the config file

1. **Install the units**, as above.

2. **Add a `job` to a restic backup** in the `backups` list. The smallest
   useful one backs a folder up every night and keeps a week of days:

   ```json
   { "name": "offsite", "kind": "restic",
     "repository": "s3:s3.example.com/bucket",
     "env_file": "/etc/diskyard/offsite.env",
     "job": {
       "schedule": { "at": "02:30" },
       "sources": [
         { "path": "/srv/documents", "require_content": true }
       ],
       "retention": { "keep_daily": 7, "prune_on": "sun" }
     } }
   ```

3. **Restart diskyard.**

   ```sh
   sudo systemctl restart diskyard
   ```

4. **Read the plan before the first run.** This prints every step and the
   exact commands, and runs nothing:

   ```sh
   sudo diskyard backup plan offsite
   ```

5. **Run it once by hand**, with "Run now" on the Backups page or:

   ```sh
   sudo diskyard backup run offsite
   ```

The Backups page shows the next run, the history and the log of each job.

### What to back up

`sources` is a list. Everything in it goes into one snapshot.

| Source | What it backs up |
| --- | --- |
| `"path": "/srv/documents"` | A folder or file on this machine, as it is. |
| `"lvm_snapshot": "vg0/vm-101-disk-0"` | A thin LVM volume. diskyard snapshots it, mounts the snapshot read-only, backs that up and removes it, also after a run that failed or was stopped. |
| `"pull": "backup@192.0.2.20:/var/backups/"` | A folder on another machine, copied here first with rsync over SSH. |

Two more settings go with a source:

- `"require_content": true` stops the run before anything is backed up if
  the folder is empty or does not answer within 30 seconds. Without it, a
  disk that is not mounted would be recorded as "everything was deleted".
- `"pick": "latest"` on a `pull` source makes the last part of the address a
  pattern, such as `/var/backups/db-*.sql.gz`, and copies only the newest
  match.

The Backups page has a button that tests the SSH connection of every `pull`
source; `sudo diskyard backup test-ssh NAME` does the same.

To leave things out, list patterns in `"excludes": ["*.tmp"]`, or name a
file of patterns in `"exclude_file"`.

### When it runs

| Schedule | Runs |
| --- | --- |
| `{ "at": "02:30" }` | Every day at 02:30. |
| `{ "at": "02:30", "days": ["mon", "thu"] }` | On those days. |
| `{ "at": "12:00", "day_of_month": 1 }` | Once a month, on a day from 1 to 28. |

`diskyard schedule preview --at 02:30 --days mon,thu` lists the next runs.
A run that was missed while diskyard was stopped is caught up once when it
starts again.

### What to keep

`retention` says how many snapshots stay: `keep_last`, `keep_daily`,
`keep_weekly`, `keep_monthly` and `keep_yearly`, each a count. Older
snapshots are forgotten after every backup.

Forgetting a snapshot does not free its space. That happens on the day named
in `prune_on`: a weekday such as `"sun"`, or `"daily"`. Without `prune_on`
space is never freed.

### Testing that the backup can be restored

Add `verify` to the job and diskyard checks the repository on a schedule of
its own:

```json
"verify": { "schedule": { "at": "12:00", "day_of_month": 1 },
            "read_data_subset": "5%", "restore_sample": true }
```

- `read_data_subset` reads that much of the stored data back and checks it
  (`"5%"`, `"1/5"` or `"500M"`). Without it only the structure is checked.
- `restore_sample` restores one random file from the newest snapshot, checks
  it and removes it. `"sample_under": ["/srv/documents"]` picks the file
  from those folders only.

`sudo diskyard backup verify NAME` and "Test now" on the Backups page run
it now.

### Telling a monitor that it ran

Add `heartbeat` to the job and diskyard reports every run to Gatus,
Healthchecks or Uptime Kuma, so a backup that stops running shows up as a
missed check.

```json
"heartbeat": { "kind": "gatus", "url_env": "GATUS_URL",
               "token_env": "GATUS_TOKEN", "endpoint": "backups_offsite" }
```

The address and the token are secrets, so the config only names the
variables. The values go in the job's password file:

```
GATUS_URL=https://status.example.com
GATUS_TOKEN=the-endpoint-token
```

| Setting | What it is |
| --- | --- |
| `kind` | `gatus`, `healthchecks` or `uptime-kuma`. |
| `url_env` | The variable with the address: Gatus's own address, or the whole check address for Healthchecks and Uptime Kuma. |
| `token_env` | Gatus: the variable with the endpoint's token. |
| `endpoint` | Gatus: the external endpoint's key. |
| `verify_endpoint` | Gatus: a second endpoint for the verify runs. |
| `verify_url_env` | Healthchecks and Uptime Kuma: a second check address for the verify runs. Without it, verify runs are not reported. |

### Other settings of a job

| Setting | What it does |
| --- | --- |
| `tags` | Tags on the snapshots the job makes, such as `["nightly"]`. |
| `host` | The host name recorded on the snapshots. Left out, it is the backup's own `host`, or else this machine's name. |
| `limit_upload_kib` | The most it may upload, in KiB a second. |
| `before`, `after` | Commands to run before the backup and after it, for example to stop and start a service. Each is a list that starts with the program's full path: `[["/usr/bin/systemctl", "stop", "example-app.service"]]`. There is no shell. |

### Taking over a backup you already have

To carry on in an existing repository without breaking its history, the new
snapshots must look like the old ones: the same `host`, the same `tags` and
the same paths. For a path that diskyard makes itself, say where it should
be: `mount` on an `lvm_snapshot` source and `into` on a `pull` source.

### Things to know

- Only restic jobs for now, and LVM snapshots need thin volumes.
- A repository over SFTP takes its key from ssh's own config, set up by hand
  as described under "When a check fails that works by hand". The page's
  Test shows whether it works.
- When restic could not read some files (its exit code 3), the run is shown
  as a warning and reported as a failure. The snapshot is kept.
- The password file may use `export NAME=value` lines, and values in single
  or double quotes as a shell reads them. A value without quotes is taken as
  it is. A double-quoted value that a shell would expand (`$VAR`, `$(...)`,
  backticks) is refused; put it in single quotes.

## Getting files back

An admin can bring a file or folder back from any restic backup on the
Backups page: one diskyard runs, or one it only watches. A restic backup
must be what the snapshot is in; for Borg, Kopia and Proxmox Backup Server,
see [By hand, for other tools](#by-hand-for-other-tools).

1. On the backup's card, press **Get files back**. The backup's snapshots
   are listed, newest first, with the time, the host, the folders backed up
   and the tags.
2. Press a snapshot to open it. Folders open one level at a time.
3. Choose where it goes. It goes back to the folder it came from when that
   folder is still in a share. Otherwise, or if you want it somewhere else,
   press **Choose a folder** and pick a folder of a share.
4. Press **Restore** beside the file or folder. diskyard first checks that
   the share has room for it, then restic restores it. The progress shows on
   the card, and **Stop** stops it.
5. When it is done, the card says where it went and under what name.

From a terminal, as root:

```sh
sudo diskyard backup ls NAME                       # the snapshots
sudo diskyard backup ls NAME latest /srv/documents # one folder of the newest
sudo diskyard backup restore NAME latest /srv/documents/report.odt
sudo diskyard backup restore NAME 1a2b3c4d /srv/documents --to /srv/documents/restored
```

The restore runs in its own unit, `diskyard-backup-restore@.service`, so a
long one carries on when diskyard restarts. Without the unit the page says
it is missing; `diskyard backup restore` still works. For a hand install,
copy it like the others:

```sh
sudo cp packaging/diskyard-backup-restore@.service /etc/systemd/system/
sudo systemctl daemon-reload
```

### What never happens

- **Nothing is overwritten.** When a file or folder with that name is
  already there, the restored one goes beside it as
  `report (from backup 2026-03-01 02-00).odt`, with the snapshot's time.
- **Nothing is merged or deleted.** A folder is restored whole, under its
  own name or the one above; it is never mixed into the folder that is
  there.
- **Nothing goes outside the shares.** The folder must be in a share, and a
  link on the way to it is refused.
- **A stopped or failed restore leaves nothing.** restic writes into a
  hidden folder inside the destination, which is removed if the restore
  does not finish. A restore that was killed is cleaned up by the next one.
- **Links are not followed.** A link in the backup is restored as a link.
- **There is one restore per backup at a time.**

The password for the repository comes from the backup's password file, as
for every other restic command. It never shows on the page, in the log or in
the audit log. The audit log has every restore as `backup.restore`: who
asked, from which backup and snapshot, what, and where it went.

### By hand, for other tools

These restore into an empty folder you make first, so nothing is
overwritten. Copy what you need from there into the share yourself.

- **Borg**: `mkdir /srv/restore && cd /srv/restore`, then
  `borg extract REPOSITORY::ARCHIVE path/inside/the/archive`. `borg list
  REPOSITORY` shows the archives.
- **Kopia**: `kopia snapshot list`, then
  `kopia snapshot restore SNAPSHOT-ID/path/inside /srv/restore/name`.
- **Proxmox Backup Server**: `proxmox-backup-client snapshot list`, then
  `proxmox-backup-client restore SNAPSHOT ARCHIVE.pxar /srv/restore/name`.
  For a single file, the file browser in the Proxmox Backup Server web
  interface is quicker.


[Back to the README](../README.md)
