# <img src="docs/logo.svg" width="34" height="34" alt="" align="top"> diskyard

diskyard is a web console for a Linux file server. You install it on a server
you already run, open a page in your browser, and from there you:

- **share folders** with other computers over SMB (Windows, macOS, phones)
  and NFS (Linux machines, hypervisors), and choose who may reach each one;
- **see whether the storage is healthy**: the disks, and the ZFS, mdadm,
  SnapRAID or mergerfs pools built on them;
- **see whether your backups are recent**, and have diskyard run them if you
  want;
- **get told** when a disk, a pool or a backup needs attention.

Everything the page does is also a command (`diskyard share add ...`) and a
tool an AI assistant can call.

![The Shares page: each share's folder and who may reach it over SMB and NFS](docs/screenshots/shares.png)

It is not a NAS operating system like TrueNAS, Unraid or OpenMediaVault. It is
one program for Debian, Ubuntu, Arch or a Proxmox host, and it does not take
the machine over: it writes two config files of its own and leaves everything
else as you set it up.

**Status: early, before 1.0.** It runs as root and writes Samba and NFS
configuration. Read [DESIGN.md](DESIGN.md) before trusting it with a server,
and keep it behind a reverse proxy.

## Try it without installing anything

The demo is a pretend server with sample shares, disks and backups. It runs no
system command, needs no password, and refuses to run as root:

    make build                               # needs only Docker
    ./diskyard demo --listen 127.0.0.1:8481  # then open http://127.0.0.1:8481

The screenshots here are of the demo, so everything in them is sample data.

## What you can do with it

### Shares

![The share editor, with the exact lines that will be written shown beside the form](docs/screenshots/share-editor.png)

- Make a share from a folder: who may reach it over SMB (everyone, everyone
  read-only with chosen writers, or chosen people only) and over NFS (which
  machines or networks, read-only or not).
- Add the people who sign in to SMB shares. They get a name and a password
  for the shares and cannot log in to the server.
- With single sign-on, let people set their own share password: they sign
  in through your provider and see only their own share account. See
  [Share accounts people manage themselves](docs/install.md#share-accounts-people-manage-themselves).
- See the exact lines diskyard will write before you save.
- Take over shares the server already has: it reads your `smb.conf` and
  `/etc/exports`, shows what it found, and tells you which lines to remove
  afterwards.
- See who is connected right now, and disconnect them before changing or
  deleting a share.
- Per share: a recycle bin, Windows permissions, a log of who created,
  renamed or deleted what, and Previous Versions from snapshots.
- Set who may open a folder: its owner, its group, everyone else and an
  access list, with a warning when the share lets someone in and the folder
  does not. See [Folder permissions](docs/permissions.md).
- Let Macs back up to a share with Time Machine. This is a beta: it is tested
  against real Samba but not yet with a real Mac. See
  [Time Machine](docs/time-machine.md).
- Give a share a ZFS dataset or Btrfs subvolume of its own, with a size limit
  and scheduled snapshots, and copy a file or folder back from a snapshot.
  See [Datasets, limits and snapshots](docs/snapshots.md).

### Storage

![The Storage page: pools, their members and the last scrub](docs/screenshots/storage.png)

- Every disk with its SMART health, temperature and age.
- ZFS, mdadm, SnapRAID, mergerfs, Btrfs and LVM, with what is wrong said in
  a sentence.
- Start a scrub, check or sync from the page or on a schedule, with history.
- When a disk fails, the exact commands that replace it, for you to run. See
  [Disks and pools](docs/storage.md).
- Mount a share or export of another server (SMB or NFS) at a folder here,
  and see when it goes away. See
  [Folders from other servers](docs/remote-folders.md).
- Charts of how hard the disks, network, processor and memory have been
  working and how full each pool is getting, kept for up to two years with no
  database. See [Performance](docs/performance.md).

### Backups

![The Backups page: one backup that is recent and one that is stale](docs/screenshots/backups.png)

- Watch restic, Borg, Kopia and Proxmox Backup Server backups, whoever runs
  them: whether each is recent and which shares it covers.
- Have diskyard run restic backups itself, on a schedule, with a test restore.
- Get a file or folder back from a restic backup: browse its snapshots on the
  page and restore beside what is there now, never over it.
- Keep a copy of a folder at Backblaze B2, S3 or any other rclone remote, on
  a schedule. A mirror is not a backup: it has no history. See
  [Cloud mirrors](docs/mirrors.md).
- Send a share's snapshots to another pool or another server (ZFS or
  Btrfs), each run sending only what changed. See
  [Replication](docs/replication.md).

All of these are set up on the Backups page, and snapshot schedules on each share.
See [Backups](docs/backups.md).

### Alerts and monitoring

- Alerts to ntfy, Discord, Slack, Gotify, Pushover, Telegram, Apprise, any
  webhook or email, and as notifications in your browser or on your phone.
- A health check and Prometheus metrics, and a heartbeat to Gatus, Uptime
  Kuma or Healthchecks.

See [Alerts and monitoring](docs/alerts.md).

### On a phone

<img src="docs/screenshots/phone.png" width="280" alt="The Shares page on a phone, with a bar of sections at the bottom">

Over HTTPS the page installs as an app from the browser and can send alerts
as notifications. See [Installing diskyard](docs/install.md#the-page-as-an-app).

### Command line, scripts and AI assistants

Everything the page does, the command line does, against the same lock and
the same audit log. `diskyard help` lists the commands; the common ones:

    diskyard status
    diskyard share add scans --path /srv/scans --rw scanner --ro reader
    diskyard share add media --path /srv/media --public --dry-run   # show, change nothing
    echo 'a long password' | diskyard user add scanner
    diskyard storage; diskyard backups; diskyard clients; diskyard log

Most commands take `--json`. Scripts use the HTTP API with an API key. AI
assistants use MCP, over SSH, with a key, or by signing in through a browser;
they can only read until you allow changes. See
[Scripts and AI assistants](docs/assistants.md).

## What it will not do

- Create, grow or repair a pool, or format a disk. It reports on storage and
  runs routine scrubs; building it stays with you.
- Edit your `smb.conf`, `/etc/exports` or `/etc/fstab`. It owns the files it
  generates (`/etc/samba/diskyard.conf`, `/etc/exports.d/diskyard.exports`
  and a systemd mount unit for each folder from another server) and nothing
  else. `diskyard setup` adds one `include =` line to `smb.conf`, once.
- Run anything through a shell, or run any program outside a fixed list.
- Save a change Samba rejects: the file is checked with `testparm` first, and a
  failed NFS reload is rolled back.

## Install

You need Debian 12 or later (including Proxmox VE), Ubuntu 24.04 or later,
or Arch, with Samba and, for NFS, the kernel NFS server.

**From a package.** Each release has a `.deb`, an Arch package and a
tarball for amd64 and arm64, with `SHA256SUMS`. (There is no release yet;
until the first one, build from source, or build the packages yourself with
`make package VERSION=0.1.0`.) Download the one for your system and
`SHA256SUMS`, then:

    sha256sum --check --ignore-missing SHA256SUMS
    sudo apt install ./diskyard_1.2.3_amd64.deb     # or: sudo pacman -U diskyard-1.2.3-1-x86_64.pkg.tar.zst
    sudo diskyard passwd                            # sets the admin password, writes /etc/diskyard/config.json
    sudo diskyard setup                             # adds the include line to smb.conf
    sudo systemctl enable --now diskyard

The package installs Samba with it and starts nothing by itself.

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
give it a certificate (`tls_cert` and `tls_key` in the config) and let it
serve HTTPS itself, then sign in with the admin password. Shares may only
live under the `share_roots` in the config (`/mnt` and `/srv` by default);
see `packaging/config.example.json`.

The recycle bin uses a Samba module that Ubuntu 24.04 and Debian 12 keep in
a separate package: `apt install samba-vfs-modules` (the `.deb` recommends
it).

[Installing diskyard](docs/install.md) has the rest: the packages, what each
unit is for, the reverse proxy or HTTPS with a certbot certificate, the
sandbox, single sign-on with Pocket ID or another OpenID Connect provider,
and removing diskyard.

## Documentation

The same pages are in the app, under Help, for the version you are running.

| Page | What is in it |
| --- | --- |
| [Installing diskyard](docs/install.md) | The units, the reverse proxy, the sandbox, single sign-on, the page as a phone app |
| [Backups](docs/backups.md) | Watching restic, Borg, Kopia and Proxmox Backup Server; running restic backups and getting files back |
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

Dev mode runs no system command and touches nothing outside `.dev/`. For UI
work, `npm run dev` in `ui/` serves it with hot reload against `make dev`.
The integration tests run against real Samba on Debian trixie, Ubuntu 24.04
and Arch.

This project is written with heavy AI assistance (design and review by one
model, implementation by another, directed and checked by a person). The
design is deliberately small so that a person can read all of it.

## Roadmap

Not built yet, roughly in this order:

1. Reading LVM from the service itself. Today its sandbox hides the disks
   LVM needs to open, so the page points to `sudo diskyard storage`.

## Licence

Apache-2.0. See `LICENSE`.
