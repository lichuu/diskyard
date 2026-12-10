# Backups

The Backups page can watch backups made by restic, Borg, Kopia or Proxmox
Backup Server and alert you when one goes stale. It can also schedule restic
backups and test that they restore.

An admin sets both up on the Backups page. A few options are only in
`/etc/diskyard/config.json`, which wins if both have a backup with the same
name.

## Watching backups

Use this for a backup that another tool makes.

1. On the Backups page, press **Add a backup**, then **Watch a backup**.
2. Choose the kind, give it a name, and enter the repository.
3. Enter the password, and the storage keys for a cloud repository.
4. Press **Test** to read the repository without saving.
5. Press **Add backup**.

Passwords are stored in a file only root can read and never shown again. To
change one, press **Replace**. If you change the repository, enter its
password again.

The page accepts these repositories:

- restic: a folder on the server, `sftp:`, `rest:`, `s3:`, `b2:` or `azure:`
- Borg: a folder or an SSH address
- Proxmox Backup Server: `user@realm@host:datastore`

Anything else, such as `rclone:`, goes in the config file.

### In the config file instead

1. **Put the passwords in a file only root can read**, one `NAME=VALUE` per
   line.

   ```sh
   sudo touch /etc/diskyard/offsite.env
   sudo chmod 600 /etc/diskyard/offsite.env
   ```

   For a restic repository on S3 storage:

   ```
   RESTIC_PASSWORD=the-repository-password
   AWS_ACCESS_KEY_ID=the-storage-key-id
   AWS_SECRET_ACCESS_KEY=the-storage-key
   ```

2. **Add the backup** to `/etc/diskyard/config.json`, inside the outer `{ }`:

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

The backup shows on the page but can't be edited there. To manage it on the
page, remove it from the config, restart, and add it on the page.
`sudo diskyard backups` checks every backup from a terminal.

### What goes in the password file

| Tool | Lines |
| --- | --- |
| restic | `RESTIC_PASSWORD`, and the keys for its storage |
| Borg | `BORG_PASSPHRASE` |
| Kopia | `KOPIA_PASSWORD` |
| Proxmox Backup Server | `PBS_PASSWORD` and `PBS_FINGERPRINT` |

### The settings of a backup

| Setting | What it is |
| --- | --- |
| `name` | The name on the page. Same rules as a share name. |
| `kind` | `restic`, `borg`, `kopia` or `pbs`. |
| `repository` | The repository, as you'd give it to the tool. For Kopia, see below. |
| `env_file` | The password file from step 1. |
| `max_age_hours` | How old the newest snapshot can be before the backup is out of date. Default 36. |
| `host` | restic and Kopia: count only snapshots from this host, when several machines share a repository. |
| `namespace` | Proxmox Backup Server: the namespace to look in. |
| `backup_id` | Proxmox Backup Server: count only one backup group, as `type/id`, such as `host/nas`, `vm/101` or `ct/108`. |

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

### When a check fails but works manually

Checks run in a sandbox that can't reach root's home directory, so anything
the tool finds there has to be named.

**Borg**

- *Unencrypted repository:* add
  `BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes` to the password file. An
  encrypted repository needs nothing.
- *Repository over SSH:* keep a key and a known-hosts file outside root's
  home and name them in the password file:

  ```
  BORG_RSH=ssh -i /etc/diskyard/borg_key -o UserKnownHostsFile=/etc/diskyard/known_hosts -o BatchMode=yes
  ```

- *Key file repository:* export the key with `borg key export` and point
  `BORG_KEY_FILE` at the copy.
- *Moved repository:* add `BORG_RELOCATED_REPO_ACCESS_IS_OK=yes` for one
  check, then remove it.

**restic over SFTP**

restic takes its key from ssh's config. Set the key and known-hosts file for
that host in a file under `/etc/ssh/ssh_config.d/`, outside root's home.

**Kopia**

`repository` is the path of a Kopia connection file, not the repository
address. Create it once:

```sh
kopia repository connect ... --config-file /etc/diskyard/kopia.config --readonly --no-persist-credentials
```

**Proxmox Backup Server**

`PBS_FINGERPRINT` must be in the password file.

## Running backups

Each run is its own systemd unit, so a long upload keeps going if diskyard
restarts. The package installs the units. For a manual install, copy them
once:

```sh
sudo cp packaging/diskyard-backup@.service packaging/diskyard-backup-verify@.service packaging/diskyard-backup-ssh@.service /etc/systemd/system/
sudo systemctl daemon-reload
```

1. On the Backups page, press **Add a backup**, then **Schedule a backup**.
2. **Repository.** A name, the repository and its password. For a new
   repository, run `restic init` once first.
3. **Folders.** Folders inside the share roots, and **Excludes**. Keep "Fail
   if empty or unreachable" ticked so an unmounted disk isn't backed up as
   empty.
4. **Schedule.** The time and days, and which snapshots to keep.
5. **Checks.** A scheduled test, and a monitor to report each run to.
6. Press **Add backup**.

It first runs at the next scheduled time, or press **Run now**. **Delete**
removes the schedule, password and keys; the repository and snapshots stay.
The job's history moves to `/var/lib/diskyard/backup-removed/`.

Only the config file can set commands before and after a backup, LVM snapshot
sources, folders pulled from another machine, an exclude file, and folders
outside the share roots.

### A job in the config file

1. **Install the units**, as above.

2. **Add a `job` to a restic backup** in the `backups` list:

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

4. **Check the plan.** This prints the exact commands and runs nothing:

   ```sh
   sudo diskyard backup plan offsite
   ```

5. **Run it once**, with **Run now** on the Backups page or:

   ```sh
   sudo diskyard backup run offsite
   ```

The Backups page shows each job's next run, history and log.

### Sources

Everything in `sources` goes into one snapshot.

| Source | What it backs up |
| --- | --- |
| `"path": "/srv/documents"` | A folder or file on the server. |
| `"lvm_snapshot": "vg0/vm-101-disk-0"` | A thin LVM volume, through a read-only snapshot that's removed afterwards, even if the run fails. |
| `"pull": "backup@192.0.2.20:/var/backups/"` | A folder on another machine, copied here first with rsync over SSH. |

- `"require_content": true` stops the run if the folder is empty or doesn't
  answer within 30 seconds.
- `"pick": "latest"` on a `pull` source treats the last part of the address
  as a pattern, such as `/var/backups/db-*.sql.gz`, and copies only the
  newest match.

**Test SSH** on the job's card, or `sudo diskyard backup test-ssh NAME`,
tests every `pull` source's connection.

To exclude files, list patterns in `"excludes": ["*.tmp"]`, or name a file
of patterns in `"exclude_file"`.

### Schedule

| Schedule | Runs |
| --- | --- |
| `{ "at": "02:30" }` | Every day at 02:30. |
| `{ "at": "02:30", "days": ["mon", "thu"] }` | On those days. |
| `{ "at": "12:00", "day_of_month": 1 }` | Once a month, on day 1 to 28. |

`diskyard schedule preview --at 02:30 --days mon,thu` lists the next runs.
A run missed while diskyard was stopped runs once when it starts again.

### Retention

`retention` sets how many snapshots to keep: `keep_last`, `keep_daily`,
`keep_weekly`, `keep_monthly` and `keep_yearly`, each a count. Older
snapshots are forgotten after every backup.

Space is only freed by pruning, on the day set in `prune_on`: a weekday such
as `"sun"`, or `"daily"`. Without `prune_on`, space is never freed.

### Testing restores

Add `verify` to the job to test the repository on its own schedule:

```json
"verify": { "schedule": { "at": "12:00", "day_of_month": 1 },
            "read_data_subset": "5%", "restore_sample": true }
```

- `read_data_subset` reads that much of the stored data and checks it
  (`"5%"`, `"1/5"` or `"500M"`). Without it, only the structure is checked.
- `restore_sample` restores one random file from the newest snapshot, checks
  it and deletes it. `"sample_under": ["/srv/documents"]` picks the file from
  those folders only.

**Test now** on the Backups page, or `sudo diskyard backup verify NAME`,
runs it now.

### Reporting to a monitor

Add `heartbeat` to the job to report every run to Gatus, Healthchecks or
Uptime Kuma.

```json
"heartbeat": { "kind": "gatus", "url_env": "GATUS_URL",
               "token_env": "GATUS_TOKEN", "endpoint": "backups_offsite" }
```

The config names the variables; the values go in the password file:

```
GATUS_URL=https://status.example.com
GATUS_TOKEN=the-endpoint-token
```

| Setting | What it is |
| --- | --- |
| `kind` | `gatus`, `healthchecks` or `uptime-kuma`. |
| `url_env` | The variable with the URL: Gatus's base URL, or the full check URL for Healthchecks and Uptime Kuma. |
| `token_env` | Gatus: the variable with the endpoint token. |
| `endpoint` | Gatus: the external endpoint key. |
| `verify_endpoint` | Gatus: a second endpoint for test runs. |
| `verify_url_env` | Healthchecks and Uptime Kuma: a second check URL for test runs. Without it, test runs aren't reported. |

### Other job settings

| Setting | What it does |
| --- | --- |
| `tags` | Tags on the job's snapshots, such as `["nightly"]`. |
| `host` | The host name recorded on snapshots. Defaults to the backup's `host`, or the server's name. |
| `limit_upload_kib` | Upload limit, in KiB/s. |
| `before`, `after` | Commands to run before and after the backup, for example to stop and start a service. Each is a list starting with the program's full path: `[["/usr/bin/systemctl", "stop", "example-app.service"]]`. There's no shell. |

### Taking over an existing backup

New snapshots must match the old ones: the same `host`, `tags` and paths.
Set `mount` on an `lvm_snapshot` source and `into` on a `pull` source to
match the old paths.

### Limits

- Only restic jobs for now. LVM snapshots need thin volumes.
- SFTP repositories need ssh set up as in
  [When a check fails but works manually](#when-a-check-fails-but-works-manually).
- If restic couldn't read some files (exit code 3), the run shows a warning
  and is reported as a failure. The snapshot is kept.
- The password file accepts `export NAME=value` and quoted values. A
  double-quoted value a shell would expand (`$VAR`, `$(...)`, backticks) is
  refused; use single quotes.

## Restoring files

An admin can restore a file or folder from any restic backup on the Backups
page, scheduled or watched. For Borg, Kopia and Proxmox Backup Server, see
[By hand, for other tools](#by-hand-for-other-tools).

1. On the backup's card, press **Restore files**.
2. Press **Open** on a snapshot and browse to the file or folder.
3. Files go back to their original folder if it's still in a share. To
   restore somewhere else, press **Choose a folder**.
4. Press **Restore** beside the file or folder, and confirm. **Stop**
   cancels.
5. When it's done, the dialog shows where it went and under what name.

From a terminal, as root:

```sh
sudo diskyard backup ls NAME                       # the snapshots
sudo diskyard backup ls NAME latest /srv/documents # one folder of the newest
sudo diskyard backup restore NAME latest /srv/documents/report.odt
sudo diskyard backup restore NAME 1a2b3c4d /srv/documents --to /srv/documents/restored
```

Restores run in `diskyard-backup-restore@.service`. Without the unit, the
page can't restore but `diskyard backup restore` still works. For a manual
install, copy it like the others:

```sh
sudo cp packaging/diskyard-backup-restore@.service /etc/systemd/system/
sudo systemctl daemon-reload
```

### How restoring works

- **Nothing is overwritten.** If the name is taken, the restored copy goes
  beside it with the snapshot's time added, such as
  `report (from backup 2026-03-01 02-00).odt`.
- **Nothing is merged or deleted.** A folder is restored whole, never mixed
  into an existing folder.
- **Restores stay inside the shares.** A link on the way to the destination
  is refused, and links in the backup are restored as links.
- **A stopped or failed restore leaves nothing.** A killed restore is cleaned
  up by the next one.
- **One restore per backup at a time.**

The audit log records every restore as `backup.restore`: who, which backup
and snapshot, what, and where it went.

### By hand, for other tools

Restore into a new empty folder, then copy what you need into the share.

- **Borg**: `mkdir /srv/restore && cd /srv/restore`, then
  `borg extract REPOSITORY::ARCHIVE path/inside/the/archive`. `borg list
  REPOSITORY` lists the archives.
- **Kopia**: `kopia snapshot list`, then
  `kopia snapshot restore SNAPSHOT-ID/path/inside /srv/restore/name`.
- **Proxmox Backup Server**: `proxmox-backup-client snapshot list`, then
  `proxmox-backup-client restore SNAPSHOT ARCHIVE.pxar /srv/restore/name`.
  For a single file, the file browser in the Proxmox Backup Server web
  interface is quicker.


[Back to the README](../README.md)
