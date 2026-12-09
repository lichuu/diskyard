# Backups

diskyard does two separate things with backups:

- **Watch** backups made by restic, Borg, Kopia or Proxmox Backup Server,
  whoever runs them: it says whether each is recent and which shares it
  covers, and raises an alert when one goes stale.
- **Run** restic backups itself, on a schedule, with a test restore.

Both are set up in `/etc/diskyard/config.json`. The page shows them and has
buttons to run and test a job; it does not edit them yet.

## Watching backups

Add a `backups` list to `/etc/diskyard/config.json` and restart diskyard.
Passwords and keys go in a file only root can read (`chmod 600`), as
`NAME=VALUE` lines, never in the config itself.

    "backups": [
      { "name": "offsite", "kind": "restic", "repository": "s3:s3.example.com/bucket",
        "env_file": "/etc/diskyard/offsite.env", "max_age_hours": 48 },
      { "name": "local", "kind": "borg", "repository": "/srv/borg" },
      { "name": "pbs", "kind": "pbs", "repository": "backup@pbs@pbs.example.com:store",
        "env_file": "/etc/diskyard/pbs.env", "backup_id": "host/nas" },
      { "name": "kopia", "kind": "kopia", "repository": "/etc/diskyard/kopia.config",
        "env_file": "/etc/diskyard/kopia.env" }
    ]

The env file holds what the tool itself reads: `RESTIC_PASSWORD` and the
storage keys for restic, `BORG_PASSPHRASE` for Borg, `KOPIA_PASSWORD` for Kopia,
`PBS_PASSWORD` and `PBS_FINGERPRINT` for Proxmox Backup Server. A backup is stale when its newest
snapshot is older than `max_age_hours` (36 by default).

The service checks backups from inside its sandbox, where root's home directory
is out of reach, so some things differ from running the tool by hand:

- An unencrypted Borg repository is refused until its env file has
  `BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes`. Encrypted ones need nothing.
- A Borg repository reached over SSH needs a key and a known-hosts file kept
  outside root's home, named in the env file:
  `BORG_RSH=ssh -i /etc/diskyard/borg_key -o UserKnownHostsFile=/etc/diskyard/known_hosts -o BatchMode=yes`
- A restic repository reached over SFTP takes its key from ssh's own config,
  so name the key and known-hosts file for that host in
  `/etc/ssh/ssh_config.d/`, again outside root's home.
- A Borg repository that uses a key file needs `BORG_KEY_FILE` pointing at an
  exported copy of the key (`borg key export`).
- A Borg repository that has moved is refused until the env file has
  `BORG_RELOCATED_REPO_ACCESS_IS_OK=yes` for one check; then remove the line.
- Kopia is read through a connection file of diskyard's own, so `repository`
  is that file's path, not the repository's address. Make it once:
  `kopia repository connect ... --config-file /etc/diskyard/kopia.config --readonly --no-persist-credentials`
- Proxmox Backup Server needs `PBS_FINGERPRINT` in the env file; a fingerprint
  accepted earlier at a prompt is not seen.

## Running backups

diskyard can run a restic backup itself. Add a `job` to a restic entry in the
`backups` list and restart diskyard:

    { "name": "offsite", "kind": "restic", "repository": "s3:s3.example.com/bucket",
      "env_file": "/etc/diskyard/offsite.env",
      "job": {
        "schedule": { "at": "02:30" },
        "tags": ["nightly"],
        "sources": [
          { "path": "/srv/documents", "require_content": true },
          { "lvm_snapshot": "vg0/vm-101-disk-0" },
          { "pull": "backup@192.0.2.20:/var/backups/db-*.sql.gz", "pick": "latest" }
        ],
        "excludes": ["*.tmp"],
        "retention": { "keep_daily": 7, "keep_weekly": 4, "keep_monthly": 6, "prune_on": "sun" },
        "verify": { "schedule": { "at": "12:00", "day_of_month": 1 },
                    "read_data_subset": "5%", "restore_sample": true },
        "heartbeat": { "kind": "gatus", "url_env": "GATUS_URL", "token_env": "GATUS_TOKEN",
                       "endpoint": "backups_offsite" }
      } }

What a source can be:

- `path`: a folder on this machine. With `require_content`, the run stops
  before backing anything up if the folder is empty or does not answer, so an
  unmounted disk is never recorded as "everything was deleted".
- `lvm_snapshot`: a thin volume. diskyard snapshots it, mounts the snapshot
  read-only, backs that up and removes it, also after a failed or stopped run.
- `pull`: a folder on another machine, copied here over SSH with rsync first.
  `"pick": "latest"` takes the newest match of a pattern.

`diskyard backup plan NAME` prints every step and the exact commands without
running anything. `diskyard backup run NAME` and `diskyard backup verify NAME`
run one by hand; the Backups page has the same two buttons, the history and
the log.

A job runs in its own systemd unit, not inside the web service, so a long
upload carries on when diskyard restarts. Install the units once (the
third runs the Backups page's SSH test, as root, so it uses root's keys):

    sudo cp packaging/diskyard-backup@.service packaging/diskyard-backup-verify@.service packaging/diskyard-backup-ssh@.service /etc/systemd/system/
    sudo systemctl daemon-reload

Things to know:

- A missed run is caught up once when diskyard starts again.
- The heartbeat address and token are named by variable in the env file, never
  written in the config. The env file may use `export NAME=value` lines, and
  values in single or double quotes as a shell reads them; a double-quoted
  value a shell would expand (`$VAR`, `$(...)`, backticks) is refused, so put
  such a value in single quotes. A value without quotes is taken literally.
- restic's exit code 3 (some files could not be read) is shown as a warning
  and reported as a failure; the snapshot is kept.
- The verify step checks the repository and restores one random file as a
  test, then removes it.
- To take over an existing repository without breaking its history, keep the
  same `host`, `tags` and paths: `mount` on a snapshot source and `into` on a
  pull source set where they appear.
- Only restic jobs for now, and LVM snapshots need thin volumes.


[Back to the README](../README.md)
