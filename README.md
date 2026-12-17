# Diskyard

Turn a Linux server you already have into a NAS. Diskyard adds a web console for shares, disks, snapshots and backups to a plain Debian or Ubuntu install, and leaves the rest of the machine to you.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img alt="The Overview: a failing disk and a share without a backup are named at the top, above activity graphs, pool space and what is backed up" src="docs/images/overview-light.png">
</picture>

[Try the demo](#try-it) · [Install](#install) · [Documentation](docs/README.md)

## Why Diskyard

- **It is not an operating system.** It is one package on the server you run now, next to your containers and everything else on it.
- **Your data does not depend on it.** Pools are ordinary ZFS, Btrfs, Linux RAID, LVM, SnapRAID and mergerfs. Shares are ordinary Samba and NFS. Backups are ordinary restic repositories. Remove Diskyard and all of it still works.
- **It shows you the commands first.** A storage change starts as a plan. If it erases a disk, you type a phrase to confirm.
- **It tells you what is not protected.** Shares with no backup, backups that stopped running, and disks with early signs of failure are on the first page and in your alerts.
- **It moves in with what you have.** It imports shares from `smb.conf`, `/etc/exports` or an Unraid flash drive, and mounts disks that already hold files without formatting them. Shares you wrote by hand stay as they are until you import them.

## What it does

### Plans before it touches a disk

Create, grow, repair and scrub pools. Diskyard looks at the machine again, works out the steps and shows the exact commands. Nothing has run at this point:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/plan-dark.png">
  <img alt="The plan for a ZFS mirror: the zpool command with both disks, a warning that they will be erased, and a phrase to type" src="docs/images/plan-light.png">
</picture>

### Backups that notice when something is wrong

Back up to anything restic supports, with restic or Rustic, copy to cloud storage with rclone, pull from other machines over SSH, and snapshot or replicate ZFS and Btrfs shares.

- **An unmounted disk does not wipe out your backups.** Before a job runs, it checks that the source is really there. It refuses to back up the empty folder a missing disk leaves behind.
- **Backups are tested by restoring.** A verify job checks the repository, restores a random file and reads it back.
- **Restores are in the console.** Browse a backup or snapshot and restore one file or all of it, into a new folder unless you say otherwise.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/protection-dark.png">
  <img alt="Protection: nightly backups of four shares and a weekly cloud copy, each with its last result" src="docs/images/protection-light.png">
</picture>

### Disks and pools of every kind on one page

Mix a ZFS mirror with different-sized disks joined by mergerfs and protected by SnapRAID parity. See SMART health, temperature and what each disk is for.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/storage-dark.png">
  <img alt="Storage: three pools with their use, and each disk with its size, temperature and role" src="docs/images/storage-light.png">
</picture>

### Shares for Windows, Mac and Linux

SMB and NFS with users and permissions, a recycle bin, Time Machine, and snapshots in Windows Explorer's Previous Versions.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/shares-dark.png">
  <img alt="Shares: one share is open and shows its Mac, Linux and Windows addresses and who may use it" src="docs/images/shares-light.png">
</picture>

### On your phone too

Install the console as an app and get alerts as push notifications.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/phone-dark.png">
  <img alt="Overview, Storage and Protection on a phone" src="docs/images/phone-light.png">
</picture>

### And

- Single sign-on with any OpenID Connect provider, admin and viewer accounts, and an audit log of every change.
- The web process has no root rights. A separate agent does the privileged work, and accepts only the operations it knows, inside the folders you allow.
- Alerts by email, ntfy, Discord, Slack, Telegram, Pushover, Gotify, Apprise, webhook or push notification, and Prometheus metrics.
- A command line, an HTTP API and an MCP server that follow the same rules as the console.

## Try it

The demo is the real console on a simulated server. It needs no root and changes nothing on your machine. With Docker, Make, Node.js and npm installed, in a clone of this repository:

```bash
make ui build
./bin/diskyard dev --listen 127.0.0.1:8480
```

Open <http://127.0.0.1:8480> and sign in with the password `dev-password`. The pictures above come from it.

## Install

On Debian or Ubuntu, download `diskyard_<version>_<arch>.deb` from the releases page, then:

```bash
sudo apt install ./diskyard_<version>_amd64.deb
sudo systemctl enable --now diskyardd
sudo -u _diskyard diskyard setup
systemd-ask-password 'New Diskyard admin password' | sudo -u _diskyard diskyard passwd
sudo systemctl enable --now diskyard-web
```

The console listens on `127.0.0.1:8480` only. Reach it through an SSH tunnel, or set up [HTTPS](docs/https.md), and sign in as `admin`. [Install](docs/install.md) has the details, and covers ARM, Arch Linux, NixOS and building from source.

## Examples

Everything here also works in the console.

**Share a folder.** Alice may write, Bob may read, and deleted files are kept for 30 days. `--dry-run` prints the Samba and NFS configuration and changes nothing:

```console
$ sudo -u _diskyard diskyard share create photos --path /srv/photos \
    --access private --users alice:rw,bob:ro --recycle --recycle-days 30 --dry-run
…
[photos]
    path = /srv/photos
    browseable = yes
    guest ok = no
    read only = yes
    valid users = alice bob
    write list = alice
    vfs objects = recycle
…
```

**Export it over NFS**, read-only, to one network:

```bash
sudo -u _diskyard diskyard share edit photos --nfs 192.0.2.0/24,ro
```

**Move from Unraid.** This lists every share, who may use it and what cannot be carried over. Add `--apply` to import:

```console
$ sudo -u _diskyard diskyard import unraid --from /boot/config
SHARE    FOLDER             SMB     WHO CAN USE IT                    NFS
films    /mnt/user/films    yes     everyone (read and write)         -
papers   /mnt/user/papers   yes     ann (read and write), sam (read)  192.0.2.10 rw, 192.0.2.0/24 ro
…
Nothing was imported. To import: diskyard import unraid --from /boot/config --apply
```

**Get one folder back** from last night's backup, beside the original:

```bash
sudo -u _diskyard diskyard backup snapshots nightly
sudo -u _diskyard diskyard backup restore nightly 1a2b3c4d /srv/photos/2026
```

**Run it from another machine** with an API key:

```bash
export DISKYARD_URL=https://nas.example.com DISKYARD_TOKEN=dky_…
diskyard job list
```

**Let an assistant look at your server.** This is an MCP server over SSH, read-only unless you add `--allow-changes`:

```bash
ssh admin@nas.example.com sudo -u _diskyard diskyard mcp
```

## What it does not do

Diskyard does not manage containers or virtual machines, and has no app store. Run Docker, Proxmox or whatever you like beside it. It needs systemd. The packages are for Debian and Ubuntu; Arch Linux and NixOS build from this repository.

## Documentation

The [documentation](docs/README.md) is also in the console under **Docs**. A running server has its API reference at `/api/docs`.

- **Set up:** [install](docs/install.md), [HTTPS and reverse proxy](docs/https.md), [single sign-on](docs/sso.md), [accounts, API keys and MCP](docs/accounts.md), [importing from Unraid](docs/unraid.md)
- **Use:** [shares](docs/shares.md), [storage](docs/storage.md), [SnapRAID and mergerfs](docs/snapraid.md), [folder placement](docs/folders.md), [jobs](docs/jobs.md), [restoring files](docs/restore.md), [alerts](docs/alerts.md)
- **Run:** [command line](docs/cli.md), [configuration files](docs/configuration.md), [backing up Diskyard](docs/backup-diskyard.md), [upgrading](docs/upgrade.md), [troubleshooting](docs/troubleshooting.md)

## Development

`make check` runs everything: Go tests, `go vet`, `gofmt`, vulnerability checks, UI checks and unit tests, integration tests in a throwaway Debian container, and browser tests. `make test`, `make ui` and `make browser` run parts of it. Go runs in the `golang` Docker image.

The pages in `docs/` are built into the console, and the build fails on a link to a page or heading that does not exist. `make screenshots` retakes the pictures above from the demo.

## Licence

Apache License 2.0. See [LICENSE](LICENSE).
