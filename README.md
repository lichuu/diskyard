# <img src="docs/logo.svg" width="34" height="34" alt="" align="top"> diskyard

diskyard is a web console for a Linux file server. Install it on a server you
already run, then manage SMB and NFS shares, check disks, pools and backups,
and get alerts from your browser. Everything the page does is also a command
and a tool an AI assistant can call.

![The Shares page: each share's folder and who may reach it over SMB and NFS](docs/screenshots/shares.png)

It isn't a NAS operating system like TrueNAS, Unraid or OpenMediaVault. It's
one program for Debian, Ubuntu, Arch or a Proxmox host. It writes its own
config files and leaves the rest of the system alone.

**Status: early, before 1.0.** It runs as root and writes Samba and NFS
configuration. Read [DESIGN.md](DESIGN.md) before trusting it with a server,
and keep it behind a reverse proxy.

## Try it without installing anything

The demo is a pretend server with sample shares, disks and backups. It runs no
system commands, needs no password and refuses to run as root:

    make build                               # needs only Docker
    ./diskyard demo --listen 127.0.0.1:8481  # then open http://127.0.0.1:8481

The screenshots here are of the demo.

## What you can do with it

### Shares

![The share editor, with the exact lines that will be written shown beside the form](docs/screenshots/share-editor.png)

- Share a folder over SMB (everyone, read-only with chosen writers, or chosen
  people) and NFS (chosen machines or networks, read-only or not).
- Add share users: a name and password for shares, no server login.
- With single sign-on, people set their own share password. See
  [Share accounts people manage themselves](docs/install.md#share-accounts-people-manage-themselves).
- Preview the exact lines that will be written before you save.
- Import existing shares from `smb.conf` and `/etc/exports`.
- See who's connected, and disconnect them before changing or deleting a share.
- Per share: recycle bin, Windows permissions, audit log, Previous Versions.
- Set a folder's owner, group and access list, with a warning when the share
  and the folder disagree. See [Folder permissions](docs/permissions.md).
- Time Machine for Macs (beta: tested against real Samba, not yet with a real
  Mac). See [Time Machine](docs/time-machine.md).
- A ZFS dataset or Btrfs subvolume per share, with a size limit, scheduled
  snapshots and restore from a snapshot. See
  [Datasets, limits and snapshots](docs/snapshots.md).

### Storage

![The Storage page: pools, their members and the last scrub](docs/screenshots/storage.png)

- Every disk with its SMART health, temperature and age.
- ZFS, mdadm, SnapRAID, mergerfs, Btrfs and LVM, with any problem in one
  sentence.
- Scrubs, checks and syncs, manual or scheduled, with history.
- The exact commands to replace a failed disk, for you to run. See
  [Disks and pools](docs/storage.md).
- Mount an SMB share or NFS export from another server. See
  [Folders from other servers](docs/remote-folders.md).
- Charts of disk, network, processor, memory and pool use, kept for up to two
  years. See [Performance](docs/performance.md).

### Backups

![The Backups page: one backup that is up to date and one that is out of date](docs/screenshots/backups.png)

- Watch restic, Borg, Kopia and Proxmox Backup Server backups, whoever runs
  them.
- Schedule restic backups, with a test restore.
- Restore files from a restic backup, next to what's there now, never over it.
- Mirror a folder to Backblaze B2, S3 or any rclone remote. A mirror keeps no
  history, so it isn't a backup. See [Cloud mirrors](docs/mirrors.md).
- Replicate a share's snapshots to another pool or server (ZFS or Btrfs),
  sending only what changed. See [Replication](docs/replication.md).

Set these up on the Backups page, and snapshot schedules on each share. See
[Backups](docs/backups.md).

### Alerts and monitoring

- Alerts to ntfy, Discord, Slack, Gotify, Pushover, Telegram, Apprise, any
  webhook or email, and browser or phone notifications.
- A health check, Prometheus metrics, and a heartbeat to Gatus, Uptime Kuma or
  Healthchecks.

See [Alerts and monitoring](docs/alerts.md).

### On a phone

<img src="docs/screenshots/phone.png" width="280" alt="The Shares page on a phone, with a bar of sections at the bottom">

Over HTTPS, the page installs as an app and can show alerts as notifications. See [Installing diskyard](docs/install.md#the-page-as-an-app).

### Command line, scripts and AI assistants

The command line does everything the page does, with the same lock and audit
log. `diskyard help` lists the commands. Common ones:

    diskyard status
    diskyard share add scans --path /srv/scans --rw scanner --ro reader
    diskyard share add media --path /srv/media --public --dry-run   # show, change nothing
    echo 'a long password' | diskyard user add scanner
    diskyard storage; diskyard backups; diskyard clients; diskyard log

Most commands take `--json`. Scripts use the HTTP API with an API key. AI
assistants use MCP over SSH, with a key, or by signing in through a browser.
They're read-only until you allow changes. See
[Scripts and AI assistants](docs/assistants.md).

## What it will not do

- Create, grow or repair a pool, or format a disk.
- Edit your `smb.conf`, `/etc/exports` or `/etc/fstab`. It owns only the files
  it generates (`/etc/samba/diskyard.conf`, `/etc/exports.d/diskyard.exports`
  and a mount unit for each folder from another server). `diskyard setup`
  adds one `include =` line to `smb.conf`, once.
- Run anything through a shell, or any program outside a fixed list.
- Save a config Samba rejects. Files are checked with `testparm` first, and a
  failed NFS reload is rolled back.

## Install

You need Debian 12 or later (including Proxmox VE), Ubuntu 24.04 or later,
or Arch, with Samba and, for NFS, the kernel NFS server.

**From a package.** Each release has a `.deb`, an Arch package and a
tarball for amd64 and arm64, with `SHA256SUMS`. There's no release yet: build
from source, or build the packages with `make package VERSION=0.1.0`. Download
the one for your system and `SHA256SUMS`, then:

    sha256sum --check --ignore-missing SHA256SUMS
    sudo apt install ./diskyard_1.2.3_amd64.deb     # or: sudo pacman -U diskyard-1.2.3-1-x86_64.pkg.tar.zst
    sudo diskyard passwd                            # sets the admin password, writes /etc/diskyard/config.json
    sudo diskyard setup                             # adds the include line to smb.conf
    sudo systemctl enable --now diskyard

The package installs Samba and starts nothing on its own.

**From source**, as root:

    make build                         # needs only Docker; or: go build ./cmd/diskyard
    install -m 0755 diskyard /usr/local/bin/
    diskyard passwd                   # sets the admin password, writes /etc/diskyard/config.json
    diskyard setup                    # adds the include line to smb.conf
    install -m 0644 packaging/diskyard.service packaging/diskyard-smart.service \
        packaging/diskyard-maintenance@.service packaging/diskyard-volume@.service \
        packaging/diskyard-snapshot@.service packaging/diskyard-restore@.service \
        packaging/diskyard-backup-restore@.service packaging/diskyard-remote@.service \
        packaging/diskyard-mirror@.service packaging/diskyard-replicate@.service \
        /etc/systemd/system/
    systemctl daemon-reload
    systemctl enable --now diskyard

It listens on `127.0.0.1:8480`. Put a TLS reverse proxy in front of it, or
set `tls_cert` and `tls_key` in the config to serve HTTPS directly. Then sign
in with the admin password. Shares must live under the config's `share_roots`
(`/mnt` and `/srv` by default); see `packaging/config.example.json`.

On Ubuntu 24.04 and Debian 12, the recycle bin needs
`apt install samba-vfs-modules` (the `.deb` recommends it).

[Installing diskyard](docs/install.md) covers the rest: packages, units,
reverse proxy or HTTPS with certbot, the sandbox, single sign-on with Pocket ID
or another OpenID Connect provider, and uninstalling.

## Documentation

The same pages are in the app under Help, for the version you're running.

| Page | What is in it |
| --- | --- |
| [Installing diskyard](docs/install.md) | The units, the reverse proxy, the sandbox, single sign-on, the page as a phone app |
| [Backups](docs/backups.md) | Watching restic, Borg, Kopia and Proxmox Backup Server; running restic backups and restoring files |
| [Replication](docs/replication.md) | Copies of a share's snapshots on another server or pool, setting up the far server, what to do when the copy has changed |
| [Cloud mirrors](docs/mirrors.md) | Copying a folder to cloud storage with rclone, the delete limit, what a failed run looks like |
| [Datasets, limits and snapshots](docs/snapshots.md) | A dataset or subvolume per share, size limits, scheduled snapshots |
| [Folder permissions](docs/permissions.md) | Owner, group and access lists of a folder, changing everything inside, what the warnings mean |
| [Disks and pools](docs/storage.md) | What the Storage page reads, Btrfs and LVM, the steps to replace or add a disk |
| [Folders from other servers](docs/remote-folders.md) | Mounting an SMB share or NFS export of another machine, and what happens when it is off |
| [Performance](docs/performance.md) | What each chart means, how long history is kept, what a gap means |
| [Time Machine (beta)](docs/time-machine.md) | Backing up Macs to a share, and making the server findable |
| [Alerts and monitoring](docs/alerts.md) | Where alerts go, the health check, Prometheus metrics, heartbeats |
| [Scripts and AI assistants](docs/assistants.md) | API keys, MCP, and apps that sign in with OAuth |
| [DESIGN.md](DESIGN.md) | Every decision and the reasoning behind it |

## Develop

    make dev      # http://127.0.0.1:8480 against a fake host in .dev/run; password "dev-password"
    make ui       # rebuild the web UI (Svelte, in ui/) into internal/web/static
    make test     # unit tests
    make vet lint
    make integration   # real Samba on three distributions, in containers

Dev mode runs no system commands and touches nothing outside `.dev/`. For UI
work, `npm run dev` in `ui/` serves it with hot reload against `make dev`.
Integration tests run against real Samba on Debian trixie, Ubuntu 24.04 and
Arch.

This project is written with heavy AI assistance: one model designs and
reviews, another implements, and a person directs and checks. The design is
kept small enough for one person to read.

## Roadmap

Not built yet, roughly in this order:

1. Reading LVM from the service itself. Its sandbox hides the disks LVM
   needs, so for now the page points to `sudo diskyard storage`.

## Licence

Apache-2.0. See `LICENSE`.
