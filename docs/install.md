# Install and first sign-in

## Supported systems

Diskyard runs on Linux with systemd. The release packages are for Debian and Ubuntu. Arch Linux and NixOS can build it from this repository.

Two services make up a server:

| Service | Runs as | Does |
| --- | --- | --- |
| `diskyardd` | root | The agent: runs every command that needs root (Samba, NFS, disks, pools, mounts, Rustic, restic). It listens only on the Unix socket `/run/diskyard/agent.sock` and accepts root and `_diskyard`. |
| `diskyard-web` | `_diskyard` | The web console, the API, the MCP endpoint, alerts and the job scheduler. It has no root rights and asks the agent for everything else. |

The package needs `samba` and recommends `nfs-kernel-server`, `smartmontools`, `rclone`, and Rustic or `restic` for backups. Install the tools for the storage you use: `zfsutils-linux`, `btrfs-progs`, `mdadm`, `lvm2`, `xfsprogs`, `snapraid`, `mergerfs`.

**Backups** use Rustic, or restic: one of them is enough. Debian and Ubuntu do not package Rustic, so `apt` installs `restic`. To use Rustic, [install it with its checksum](jobs.md#rustic); new backup jobs then use it, and restic can be removed once no backup job uses it.

## Install from a release package

Download `diskyard_<version>_<arch>.deb` from the GitHub releases page, for example `diskyard_<version>_amd64.deb` for a 64-bit PC. Then:

```bash
sudo apt install ./diskyard_<version>_amd64.deb
sudo systemctl enable --now diskyardd
sudo -u _diskyard /usr/local/bin/diskyard setup
systemd-ask-password 'New Diskyard admin password' | sudo -u _diskyard /usr/local/bin/diskyard passwd
sudo systemctl enable --now diskyard-web
sudo -u _diskyard /usr/local/bin/diskyard status
```

`setup` adds an include line for `/etc/samba/diskyard.conf` to `/etc/samba/smb.conf`. `passwd` creates the admin account `admin` with the password read from standard input, at least 8 characters. `status` prints the state of Samba, NFS and the shares as JSON.

The package:

- installs `diskyard` and `diskyardd` in `/usr/local/bin`;
- installs `diskyardd.service` and `diskyard-web.service`;
- creates the system account `_diskyard` and `/var/lib/diskyard`, readable by it only;
- installs [`/etc/diskyard/diskyard.env`](configuration.md#diskyardenv) and [`/etc/diskyard/agent.json`](configuration.md#agentjson). Upgrades keep your edits to both.

Run the `diskyard` command as `_diskyard` (`sudo -u _diskyard diskyard …`). It opens the database in `/var/lib/diskyard`, and a file the command creates there as root cannot be read by the console afterwards.

## Build from source

With Docker and Make installed, from the repository root:

```bash
make package
sudo apt install ./dist/diskyard_<version>_amd64.deb
```

`make package ARCH=arm64` builds for 64-bit ARM. Go and npm run in Docker. Then continue with `systemctl enable --now diskyardd` as above.

On Arch Linux, `make package-arch` builds a package with `makepkg` from `packaging/arch/PKGBUILD`. On NixOS, the flake in the repository provides a package and an experimental module; see `packaging/nix/README.md`.

## First sign-in

The console listens on `127.0.0.1:8480`: only the server itself can reach it. From your workstation, open a tunnel and browse to it:

```bash
ssh -L 8480:127.0.0.1:8480 admin@nas.example.com
```

Open <http://127.0.0.1:8480> and sign in as `admin` with the password you set with `passwd`.

To choose the admin's name and password in the browser instead, skip `passwd`. Once `diskyard-web` runs, print a one-time setup code and enter it on the sign-in page within one hour:

```bash
sudo -u _diskyard diskyard setup-code
```

To reach the console from other machines, see [HTTPS and reverse proxy](https.md). A sign-in ends after 12 hours.

## Try the demo

`diskyard dev` runs the console against a simulated server. It needs no root, runs no commands on the machine and keeps its database in `.dev/v2`:

```bash
make ui build
./bin/diskyard dev --listen 127.0.0.1:8480
```

Sign in as `admin` with the password `dev-password`. Keep it on localhost.

## Remove

```bash
sudo apt remove diskyard
```

Removing the package stops and disables both services. `/var/lib/diskyard` (database and key) and `/etc/diskyard` stay. `apt purge` deletes the two settings files the package installed; the database stays.
