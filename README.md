# Diskyard

Diskyard is a web console for running a NAS on a Linux server you already have. Install the package on Debian or Ubuntu and you can manage disks, shares, snapshots and backups from a browser. It leaves the rest of the machine alone.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img alt="The Overview: a failing disk and a share without a backup are named at the top, above activity graphs, pool space and what is backed up" src="docs/images/overview-light.png">
</picture>

[Try the demo](#try-it) · [Install](#install) · [Documentation](docs/README.md)

## Why Diskyard

A lot of NAS software wants to be the whole operating system. Diskyard is one package that runs next to your containers and whatever else is on the server.

It uses standard tools underneath: ZFS, Btrfs, Linux RAID, LVM, SnapRAID and mergerfs for pools, Samba and NFS for shares, and restic repositories for backups. If you remove Diskyard, all of that keeps working.

You can bring an existing setup with you. Shares can be imported from `smb.conf`, `/etc/exports` or an Unraid flash drive, and any you don't import stay as you wrote them. Disks that already have files on them can be mounted without formatting.

The first page lists what needs attention, such as a share with no backup, a backup that stopped running or a disk that is starting to fail. You can get alerts for these too.

## Features

### Storage

Create, grow, repair and scrub pools, including a ZFS mirror next to a set of mismatched disks joined with mergerfs and protected by SnapRAID. Each disk shows its SMART health, its temperature and what it's used for.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/storage-dark.png">
  <img alt="Storage: three pools with their use, and each disk with its size, temperature and role" src="docs/images/storage-light.png">
</picture>

Before changing anything, Diskyard checks the disks again and shows you the exact commands it will run. If a disk is going to be erased, you have to type a phrase to confirm.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/plan-dark.png">
  <img alt="The plan for a ZFS mirror: the zpool command with both disks, a warning that they will be erased, and a phrase to type" src="docs/images/plan-light.png">
</picture>

### Backups

Back up with Rustic or restic to a disk, a server or cloud storage, copy to cloud storage with rclone, or pull from other machines over SSH. ZFS and Btrfs shares can also be snapshotted and replicated.

Every job checks that its source is really there before it runs, so a disk that failed to mount doesn't get backed up as an empty folder. A verify job checks the repository, then restores a random file and reads it back.

To restore, browse a backup or snapshot in the console and pick a file, a folder or the whole thing. It goes into a new folder unless you choose otherwise.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/protection-dark.png">
  <img alt="Protection: nightly backups of four shares and a weekly cloud copy, each with its last result" src="docs/images/protection-light.png">
</picture>

### Shares

SMB and NFS shares with users and permissions, a recycle bin and Time Machine support. Snapshots show up under Previous Versions in Windows Explorer.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/shares-dark.png">
  <img alt="Shares: one share is open and shows its Mac, Linux and Windows addresses and who may use it" src="docs/images/shares-light.png">
</picture>

### Phone

The console can be installed as an app on your phone, with alerts as push notifications.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/phone-dark.png">
  <img alt="Overview, Storage and Protection on a phone" src="docs/images/phone-light.png">
</picture>

### Everything else

- Single sign-on with any OpenID Connect provider, admin and viewer accounts, and an audit log of every change.
- The web process doesn't run as root. Privileged work goes through a separate agent that only accepts operations it knows, in folders you allow.
- Alerts by email, ntfy, Discord, Slack, Telegram, Pushover, Gotify, Apprise, webhook or push notification, plus Prometheus metrics.
- A command line, an HTTP API and an MCP server, all with the same rules as the console.

## Try it

The demo runs the real console against a simulated server, so it doesn't need root and changes nothing on your machine. You need Docker and Make. In a clone of this repository, run:

```bash
make ui build
./bin/diskyard dev --listen 127.0.0.1:8480
```

Open <http://127.0.0.1:8480> and sign in with the password `dev-password`. The screenshots above are from the demo.

## Install

On Debian or Ubuntu, download `diskyard_<version>_<arch>.deb` from the releases page, then:

```bash
sudo apt install ./diskyard_<version>_amd64.deb
sudo systemctl enable --now diskyardd
sudo -u _diskyard diskyard setup
systemd-ask-password 'New Diskyard admin password' | sudo -u _diskyard diskyard passwd
sudo systemctl enable --now diskyard-web
```

The console only listens on `127.0.0.1:8480`, so use an SSH tunnel or set up [HTTPS](docs/https.md) to reach it, then sign in as `admin`. The [install guide](docs/install.md) has more detail and covers ARM, Arch Linux, NixOS and building from source.

## Examples

You can do all of this in the console too.

Share a folder that Alice can write to and Bob can only read, and keep deleted files for 30 days. With `--dry-run` it only prints the Samba and NFS configuration:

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

Export the same folder over NFS, read-only, to one network:

```bash
sudo -u _diskyard diskyard share edit photos --nfs 192.0.2.0/24,ro
```

See what would come over from Unraid. This lists each share, who can use it and anything that can't be imported. Add `--apply` to do the import:

```console
$ sudo -u _diskyard diskyard import unraid --from /boot/config
SHARE    FOLDER             SMB     WHO CAN USE IT                    NFS
films    /mnt/user/films    yes     everyone (read and write)         -
papers   /mnt/user/papers   yes     ann (read and write), sam (read)  192.0.2.10 rw, 192.0.2.0/24 ro
…
Nothing was imported. To import: diskyard import unraid --from /boot/config --apply
```

Restore one folder from last night's backup, next to the original:

```bash
sudo -u _diskyard diskyard backup snapshots nightly
sudo -u _diskyard diskyard backup restore nightly 1a2b3c4d /srv/photos/2026
```

Use the command line from another machine with an API key:

```bash
export DISKYARD_URL=https://nas.example.com DISKYARD_TOKEN=dky_…
diskyard job list
```

Give an AI assistant access to the server through MCP over SSH. It's read-only unless you add `--allow-changes`:

```bash
ssh admin@nas.example.com sudo -u _diskyard diskyard mcp
```

## Limitations

Diskyard doesn't manage containers or virtual machines and has no app store, but it runs fine alongside Docker or Proxmox. It needs systemd. The releases page has packages for Debian and Ubuntu (x86-64 and 64-bit ARM) and for Arch Linux (x86-64), and NixOS can build it from this repository.

## Documentation

The [documentation](docs/README.md) is also built into the console, under **Docs**. The API reference is at `/api/docs` on a running server.

- Set up: [install](docs/install.md), [HTTPS and reverse proxy](docs/https.md), [single sign-on](docs/sso.md), [accounts, API keys and MCP](docs/accounts.md), [importing from Unraid](docs/unraid.md)
- Use: [shares](docs/shares.md), [storage](docs/storage.md), [SnapRAID and mergerfs](docs/snapraid.md), [folder placement](docs/folders.md), [jobs](docs/jobs.md), [restoring files](docs/restore.md), [alerts](docs/alerts.md)
- Run: [command line](docs/cli.md), [configuration files](docs/configuration.md), [backing up Diskyard](docs/backup-diskyard.md), [upgrading](docs/upgrade.md), [troubleshooting](docs/troubleshooting.md)

## Development

`make check` runs all the checks: Go tests, `go vet`, `gofmt`, vulnerability checks, UI checks and unit tests, integration tests in a throwaway Debian container, and browser tests. `make test`, `make ui` and `make browser` run parts of it. Go and the UI build run in Docker; the browser tests need Node.js 22 and npm.

The pages in `docs/` are built into the console, and the build fails on a link to a page or heading that does not exist. `make screenshots` retakes the screenshots above from the demo.

## Licence

Apache License 2.0. See [LICENSE](LICENSE).
