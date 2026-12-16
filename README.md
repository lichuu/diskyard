# Diskyard

Diskyard manages a Linux file server: SMB and NFS shares, disks and pools (ZFS, Btrfs, Linux RAID, LVM, SnapRAID and mergerfs), snapshots, backups and alerts. Use it from a web console, the command line or an MCP client.

## Supported systems

Diskyard runs on Linux with systemd. The release packages are for Debian and Ubuntu. Arch Linux and NixOS can build it from this repository. See [Install](docs/install.md#supported-systems) for the services and the packages it uses.

## Install

Download `diskyard_<version>_<arch>.deb` from the GitHub releases page, then:

```bash
sudo apt install ./diskyard_<version>_amd64.deb
sudo systemctl enable --now diskyardd
sudo -u _diskyard /usr/local/bin/diskyard setup
systemd-ask-password 'New Diskyard admin password' | sudo -u _diskyard /usr/local/bin/diskyard passwd
sudo systemctl enable --now diskyard-web
```

The console listens on `127.0.0.1:8480`. Reach it through an SSH tunnel and sign in as `admin`; see [First sign-in](docs/install.md#first-sign-in).

### Build from source

With Docker, Make, Node.js and npm installed:

```bash
make package
sudo apt install ./dist/diskyard_<version>_amd64.deb
```

Then continue with `systemctl enable --now diskyardd` as above. See [Build from source](docs/install.md#build-from-source) for ARM, Arch Linux and NixOS.

## Documentation

The [documentation](docs/README.md) is also in the console under **Docs**.

- [Install and first sign-in](docs/install.md), [HTTPS and reverse proxy](docs/https.md), [Single sign-on](docs/sso.md), [Accounts, API keys and MCP](docs/accounts.md)
- [Shares](docs/shares.md), [Storage](docs/storage.md), [SnapRAID and mergerfs](docs/snapraid.md), [Folder placement](docs/folders.md)
- [Jobs](docs/jobs.md), [Restoring files](docs/restore.md), [Alerts](docs/alerts.md), [Importing from Unraid](docs/unraid.md)
- [Backing up Diskyard](docs/backup-diskyard.md), [Upgrading](docs/upgrade.md), [Configuration files](docs/configuration.md), [Command line](docs/cli.md), [Troubleshooting](docs/troubleshooting.md)

A running server serves its API reference at `/api/docs`. `diskyard --help` lists the commands.

## Development

The demo runs the console against a simulated server, with no root and no commands run on the machine:

```bash
make ui build
./bin/diskyard dev --listen 127.0.0.1:8480
```

Open <http://127.0.0.1:8480> and sign in with the password `dev-password`. Keep it on localhost.

`make check` runs the Go tests, `go vet` and `gofmt`, the Go and npm vulnerability checks, the UI type check and unit tests, the disposable Debian integration tests and the browser tests. Go runs in the `golang` Docker image. `make test` runs the Go tests alone, `make ui` the UI checks and build, `make browser` the browser tests. The pages in `docs/` are built into the console by `ui/vite-plugin-docs.mjs`, and the build fails on a link to a page or heading that does not exist.

## Licence

Apache License 2.0. See [LICENSE](LICENSE).
