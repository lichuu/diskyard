# Cloud mirrors

A cloud mirror syncs one folder to cloud storage, such as Backblaze B2, an
S3-compatible service, Google Drive or OneDrive, using
[rclone](https://rclone.org) on a schedule.

**A mirror is not a backup.** It keeps no history, so a file deleted, damaged
or encrypted by ransomware is changed in the cloud too at the next run. For
older versions, use a [backup](backups.md).

Mirrors are in **Cloud mirrors** on the Backups page. Only an admin can run,
edit or remove one.

## Installing rclone

Mirrors need rclone 1.60 or later on the server. Install it as root:

- Debian, Ubuntu and Proxmox VE: `apt install rclone`
- Arch: `pacman -S rclone`

Debian 12 ships 1.60, which is enough. If your distribution's rclone is
older, install the current one from rclone.org.

## Storage

A mirror syncs to an rclone *remote*: a storage account and its settings.
Add one on the page or with `rclone config`.

### Backblaze B2 and S3 on the page

In **Cloud mirrors**, open **Cloud storage** and press **Add B2 or S3
storage**.

1. Enter a name, such as `b2` or `offsite`.
2. Choose **Backblaze B2** or **S3-compatible**. For S3, choose the provider
   (AWS, Cloudflare R2, Wasabi, MinIO, Ceph, DigitalOcean, Scaleway or
   another), and enter the endpoint and region from its docs.
3. Enter the keys. For B2, these are an application key's **keyID** and
   **applicationKey**.
4. Press **Add storage**.

Keys are stored in a file only root can read and never shown again. To change
one, press **Replace**. Use a key scoped to the mirror's bucket.

Storage in use by a mirror can't be removed until the mirror is.

### Other providers with rclone config

Google Drive, OneDrive, Dropbox, Box, pCloud and others sign in through a
browser. Set them up on the server as root:

```
rclone config
```

Choose `n` for a new remote, name it, pick the provider and follow the
prompts. On a server without a browser, answer `n` to "Use auto config?" and
rclone gives you a command to run on a computer that has one. The remote is
saved in root's rclone config, usually `/root/.config/rclone/rclone.conf`.

Press **Refresh** under **Cloud storage** to see a new remote. diskyard never
writes this file. If it's somewhere else, set `rclone_config` in
`/etc/diskyard/config.json` to its path and restart diskyard.

### Encrypted copies

To encrypt the copy, create a `crypt` remote with `rclone config` that wraps
another remote, and mirror to the crypt remote.

Keep a copy of the crypt passwords off the server. Without them the copy
can't be read.

## Adding a mirror

1. On the Backups page, press **Add a backup**, then **Mirror a folder**.
2. Enter a name and choose the **Folder**: a share or a folder inside one.
   (The config file allows any folder inside the share roots.)
3. Choose the **Storage**, and enter the **Path**, such as `bucket/folder`.
4. Choose when it runs.
5. Under **More**, you can set an **Upload limit** and **Excludes**, such as
   `*.tmp`.
6. Press **Add mirror**. It first runs at the next scheduled time, or press
   **Run now**.

New mirrors start as a copy.

## Copy and mirror

A mirror runs in one of two modes:

- **Copy** (`rclone copy`) copies new and changed files. It never deletes
  anything at the destination.
- **Mirror** (`rclone sync`) also deletes files at the destination that are
  gone from the folder.

### Dry run

**Dry run** shows how many files a run would copy, update and delete, and
the first 50 names, without changing anything. From a shell:

```
diskyard mirror check NAME
diskyard mirror check NAME --as-mirror
```

`--as-mirror` shows what a copy would delete in mirror mode.

### Switching a copy to a mirror

1. Press **Edit** and choose **Mirror**.
2. Press **Dry run as a mirror** and read the list.
3. Tick the box and press **Save**.

The dry run must match the saved settings and be under a day old. To change
the folder, destination or excludes too, save those first, then switch.

## The delete guard

Before every run and dry run, the folder is refused if it:

- is missing,
- is reached through a symbolic link,
- is empty, or
- is a mount point in `/etc/fstab` that isn't mounted.

In mirror mode, a run deletes at most 1,000 files at the destination, or the
mirror's **Delete limit** (0 to 1,000,000). Past the limit, rclone refuses
the rest and the run fails. To allow the deletions:

- On the page, press **Delete N files and run** on the mirror's card, and
  confirm. It runs once with the higher limit.
- From a shell: `diskyard mirror run NAME --allow-deletes N`

Check the folder first if you don't know why the files are gone.

## When a run fails

The card shows the last run and rclone's error. **History and log** shows
earlier runs and the end of the latest log. From a shell:

```
diskyard mirror show NAME
diskyard mirror log NAME
```

Common causes:

- **The folder was refused.** See [the delete guard](#the-delete-guard).
  Mount the disk or restore the files, then run it again.
- **The storage refused the keys.** Replace them under **Cloud storage**. For
  a remote from `rclone config`, run `rclone config reconnect NAME:` as root
  (Google Drive and OneDrive sign-ins expire).
- **The run stopped at the delete limit.** See above.

A failed run, or no good run within twice the schedule's interval ("Out of
date"), raises an alert. See [Alerts](alerts.md).

## Where it runs

Each run is the systemd unit `diskyard-mirror@NAME.service`, as root at low
CPU and disk priority, one at a time per mirror. **Stop** stops it; files
already copied stay.

`diskyard mirror run NAME` runs it in the terminal instead, as root. Ctrl-C
stops it.

## In the config file

Mirrors can also go in `/etc/diskyard/config.json`. One there wins over a
page mirror with the same name, and can only be changed in the file.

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

To report each run to Healthchecks, Uptime Kuma or Gatus, set `heartbeat`
and `env_file` as for a [backup job](backups.md#reporting-to-a-monitor). The env file can also
hold `RCLONE_CONFIG_<REMOTE>_<KEY>` variables for its remote. Any other
`RCLONE_` variable is refused.
