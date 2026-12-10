# Cloud mirrors

A cloud mirror keeps a copy of one folder at a cloud provider, such as
Backblaze B2, an S3-compatible service, Google Drive or OneDrive. diskyard
runs [rclone](https://rclone.org) on a schedule to keep the copy up to date.

**A mirror is not a backup.** It keeps no history. When a file here is
deleted, damaged or encrypted by ransomware, the next run copies that change
to the cloud too. A mirror helps when this server is lost: the files are
still out there. To get back yesterday's version of a file, you need a
backup with snapshots. See [Backups](backups.md).

Mirrors are on the Backups page, under the backups, in **Cloud mirrors**.
Everyone signed in sees how each one is doing; only an admin can run, check,
change or remove one.

## Installing rclone

diskyard needs rclone 1.60 or later on the server. Install it as root:

- Debian, Ubuntu and Proxmox VE: `apt install rclone`
- Arch: `pacman -S rclone`

Debian 12 ships 1.60, which is enough. If your distribution's rclone is
older, install the current one from rclone.org.

Until rclone is installed, the Cloud mirrors section says so and no mirror
can run.

## Storage

A mirror sends its copy to a *remote*: rclone's name for a storage account
and its settings. There are two ways to have one.

### Backblaze B2 and S3 on the page

In **Cloud mirrors**, open **Cloud storage** and press **Add B2 or S3
storage**.

1. Give it a name, such as `b2` or `offsite`. Mirrors use it as
   `NAME:bucket/folder`.
2. Choose **Backblaze B2** or **S3-compatible**. For S3, choose the provider
   (AWS, Cloudflare R2, Wasabi, MinIO, Ceph, DigitalOcean, Scaleway or
   another), and type its endpoint and region as its documentation gives
   them.
3. Type the key ID and the secret key. For B2 these are an application key's
   **keyID** and **applicationKey**.
4. Press **Add storage**.

The keys are kept on this server in a file only root can read. They are
never shown again: an edit shows "Set" with a **Replace** button, and leaving
it alone keeps the key. Make a key that reaches only the bucket the mirror
uses, so a leaked key cannot touch anything else.

Storage that a mirror uses cannot be removed until the mirror is.

### Other providers with rclone config

Google Drive, OneDrive, Dropbox, Box, pCloud and many others sign in through
a browser, which the page cannot do for you. Set them up once on the server,
as root:

```
rclone config
```

Choose `n` for a new remote, give it a name, pick the provider and follow
the prompts. On a server with no browser, answer `n` to "Use auto config?"
and rclone tells you the command to run on a computer that has one. The
remote is saved in root's rclone config, usually
`/root/.config/rclone/rclone.conf`.

diskyard reads that file's list of remotes with `rclone listremotes` and
never writes it. Press **Look again** under **Cloud storage** to see a
remote you just made. If the file is somewhere else, set `rclone_config` in
`/etc/diskyard/config.json` to its path and restart diskyard.

### Encrypted copies

To keep the copy encrypted, so the provider cannot read it, make a `crypt`
remote with `rclone config` that wraps another remote, and mirror to the
crypt remote. diskyard treats it like any other remote; rclone encrypts
each file on the way out.

Keep the crypt passwords somewhere other than this server too. Without them
the copy cannot be read, and they are only in the rclone config.

## Adding a mirror

1. On the Backups page, press **Add a backup**, then **Mirror a folder to
   cloud storage**.
2. Give it a name, and choose the folder: a share's folder, or a folder
   inside one, reached without a symbolic link. (A mirror in the config file
   may name any folder inside the share roots.)
3. Choose the storage, and type the path there, such as `bucket/folder`.
4. Choose when it runs.
5. Under **More**, you can set an upload limit and patterns to leave out,
   such as `*.tmp`.
6. Press **Add mirror**. It first runs at its next scheduled time; press
   **Run now** to start it at once.

A new mirror is always a copy. See below for making it a mirror.

## Copy and mirror

A mirror runs in one of two modes:

- **Copy** (`rclone copy`) copies new and changed files. Nothing is ever
  deleted at the destination: a file deleted here stays there.
- **Mirror** (`rclone sync`) also deletes at the destination the files gone
  from the folder, so the destination matches the folder.

Copy is the safe choice, and the one the page starts with. Mirror keeps the
destination tidy, and is also how a mistake here becomes a mistake there.

### Check what would change

**Check what would change** runs the same rclone command with `--dry-run`:
nothing at the destination changes. It reports how many files would be
copied, updated and deleted, and the names of the first 50. From a shell:

```
diskyard mirror check NAME
diskyard mirror check NAME --as-mirror
```

`--as-mirror` checks a copy as it would run in mirror mode: what it would
delete.

### Switching a copy to a mirror

On the page, a copy becomes a mirror only after you have seen what it would
delete:

1. Press **Edit** and choose **Mirror**.
2. Press **Check what would change as a mirror** and read the list.
3. Tick the box and press **Save**.

The check must be for the settings being saved and less than a day old. If
you also change the folder, the destination or the patterns to leave out,
save those first with the mirror still a copy, then switch it.

## The delete guard

diskyard does what it can so a run never wipes the copy at the destination.

Before every run and check, it refuses a folder that:

- is missing,
- is reached through a symbolic link,
- is empty, or
- is a mount point in `/etc/fstab` that is not mounted.

A disk that failed to mount at boot would otherwise look like a folder whose
files were all deleted.

In mirror mode, one run deletes at most 1,000 files at the destination,
unless the mirror sets another limit (**Most deletions in one run**, 0 to
1,000,000). rclone deletes files until it reaches the limit, then refuses
the rest, and the run fails. The run's result says how many deletions were
refused and how to allow them:

- On the page, the mirror's card shows **Allow N deletions and run**. It
  asks you to confirm, then runs once with the higher limit.
- From a shell: `diskyard mirror run NAME --allow-deletes N`

Allow it only when you know why the files went. If you did not expect them
to go, look at the folder first: something may have emptied it.

## When a run fails

The card shows the last run, how many files it copied and deleted, and, when
it failed, rclone's own words. Passwords and keys are removed from anything
shown. **History and log** shows earlier runs and checks, and the end of the
latest log. From a shell:

```
diskyard mirror show NAME
diskyard mirror log NAME
```

Common causes:

- **The folder was refused.** See [the delete guard](#the-delete-guard).
  Mount the disk, or put the files back, and run it again.
- **The storage refused the keys.** Replace them under **Cloud storage**, or
  for a remote from `rclone config`, run `rclone config reconnect NAME:` as
  root (Google Drive and OneDrive sign-ins expire).
- **The run stopped at the delete limit.** See above.

A failed run, or a mirror with no good run within twice its schedule's
interval ("Out of date"), raises an alert. See [Alerts](alerts.md).

## Where it runs

Each run is the systemd unit `diskyard-mirror@NAME.service`, which runs
`diskyard mirror run-unit` as root, at low CPU and disk priority. diskyard's
own web service only starts and stops it. Only one run of a mirror happens
at a time. **Stop** stops it; files copied so far stay copied.

`diskyard mirror run NAME` runs it in the terminal instead, as root;
Ctrl-C stops it.

## In the config file

Mirrors can also be listed in `/etc/diskyard/config.json`. A mirror there
wins over one on the page with the same name, and can only be changed in
the file.

```json
"mirrors": [
  {
    "name": "documents",
    "source": "/srv/documents",
    "destination": "offsite:documents",
    "mode": "mirror",
    "max_delete": 200,
    "schedule": {"at": "03:45", "days": ["mon", "thu"]},
    "limit_upload_kib": 4000,
    "excludes": ["*.tmp"]
  }
]
```

Only the config file can make a mirror report each run to Healthchecks,
Uptime Kuma or Gatus: set `heartbeat` and `env_file` as for a backup job.
The env file may also hold `RCLONE_CONFIG_<REMOTE>_<KEY>` variables for its
remote; any other `RCLONE_` variable is refused.
