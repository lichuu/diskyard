# Diskyard

Manage Linux file shares, disks, snapshots and backups from a web console, the command line or an MCP client.

## Try it locally

From the repository root, with Docker, Make, Node.js and npm installed, run

```bash
make ui build
./bin/diskyard dev --listen 127.0.0.1:8480
```

Open [the console](http://127.0.0.1:8480) with password `dev-password`. The demo uses a simulated host. Keep it on localhost.

## Install on a new Debian or Ubuntu server

Build the amd64 package, install it on the server, then start the agent and set an admin password.

```bash
make package
sudo apt install ./dist/diskyard_2.0.0-dev_amd64.deb
sudo systemctl enable --now diskyardd
sudo -u _diskyard /usr/local/bin/diskyard setup
systemd-ask-password 'New Diskyard admin password' | sudo -u _diskyard /usr/local/bin/diskyard passwd
sudo systemctl enable --now diskyard-web
sudo -u _diskyard /usr/local/bin/diskyard status
```

`setup` adds an include line to Samba's `smb.conf`. The package creates the `_diskyard` account the web console runs as. It also installs two settings files, and upgrades keep your edits to them:

| File | What it sets | Apply a change with |
| --- | --- | --- |
| `/etc/diskyard/diskyard.env` | The console's listen address, HTTPS certificate and key, secure cookies and trusted proxies | `sudo systemctl restart diskyard-web` |
| `/etc/diskyard/agent.json` | The folders shares and new pools may use (`shareRoots`, default `/srv` and `/mnt`), folders outside them that backups may read (`backupRoots`), and the Samba and NFS files | `sudo systemctl restart diskyardd` |

`agent.json` must stay owned by root and writable by root only. Creating a share outside `shareRoots` fails with an error that names this file. If a setting is wrong, the service doesn't start, and `journalctl -u diskyard-web` (or `-u diskyardd`) names the setting and the file. A `--listen`, `--tls-cert`, `--tls-key`, `--secure-cookies` or `--trusted-proxies` flag added to `ExecStart` in a drop-in overrides the file.

### First sign-in

By default the console listens on `127.0.0.1:8480`, so only the server itself can reach it. From your workstation, run `ssh -L 8480:127.0.0.1:8480 you@server` and open <http://127.0.0.1:8480>. Sign in with the password you set with `passwd`.

To choose the password in the browser, skip `passwd`. After starting the web service, run `sudo -u _diskyard diskyard setup-code` and enter the code within one hour.

### HTTPS

To serve HTTPS directly, for example with certbot's certificate on port 443, set these lines in `diskyard.env` and restart `diskyard-web`:

```
DISKYARD_LISTEN=0.0.0.0:443
DISKYARD_TLS_CERT=/etc/letsencrypt/live/nas.example.com/fullchain.pem
DISKYARD_TLS_KEY=/etc/letsencrypt/live/nas.example.com/privkey.pem
```

A key that only root can read is fine. Before the console starts, the unit copies the certificate and key, as root, to a folder only `_diskyard` can read. Sign-in cookies are always HTTPS-only. The console reads the certificate when it starts, so restart it after each renewal, for example with `certbot renew --deploy-hook "systemctl restart diskyard-web"`.

The console never listens on every interface unless you name `0.0.0.0` or `[::]`. A listen address with no host, such as `:8480`, is refused.

### Reverse proxy

Leave the console on `127.0.0.1:8480` and point the proxy there, passing the `Host` header through. With Caddy:

```
nas.example.com {
    reverse_proxy 127.0.0.1:8480
}
```

Set `DISKYARD_TRUSTED_PROXIES=127.0.0.1,::1` so Diskyard takes the browser's address from `X-Forwarded-For`, and sign-in limits count each browser, not the proxy. It trusts that header only from the addresses listed. Caddy and Traefik set it by default; nginx needs `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`.

### Remove

Removing the package stops and disables the services. `/var/lib/diskyard` (database and key) stays. `/etc/diskyard` stays too, but purging deletes the two settings files the package installed.

## Coming from Unraid

Diskyard reads an Unraid flash drive's config folder (`ident.cfg`, `passwd`,
`smbpasswd`, `shares/*.cfg`) and turns its shares into diskyard shares:

```bash
diskyard import unraid --from /boot/config               # preview first
diskyard import unraid --from /boot/config --apply --passwords-from /boot/config/smbpasswd
```

Shares land under `--root` (default `/mnt/user`), never more open than on
Unraid; a share that lived only on the fast pool keeps its pool folder. Share
users keep their passwords from `smbpasswd` when it has them, and the rest are
listed to set with `diskyard user add`. A share whose limits diskyard
cannot keep is refused until acknowledged with `--accept-dropped NAME`. The
console imports the same way from **Shares → Import**.

Unraid writes share files as user 99 and group 100 (`users`), readable and
writable by everyone, and containers often expect that. With
`--keep-ownership` (**Keep Unraid ownership** in the console) new files over
SMB get the same owner, group and modes (0666, folders 0777), whoever
connects; who may connect, read or write does not change, and files already
there are left as they are. Debian has no account with ID 99, so the import
creates `unraid-nobody` (no password, no login, not a share user) only when
confirmed with `--create-owner`; an existing account with ID 99 is used
instead. Unraid's public and read-only NFS exports map every client to 99:100
either way, as they did on Unraid.

## Back up Diskyard's own configuration

Diskyard keeps its state in `/var/lib/diskyard`. `diskyard.db` holds shares, jobs, accounts and alert routes. `master.key` decrypts the secrets stored in the database, so keep it with the database and as private. Your settings are in `/etc/diskyard`. Stop the console for a consistent copy:

```bash
sudo systemctl stop diskyard-web
sudo tar -czf diskyard-backup.tgz /var/lib/diskyard/diskyard.db* /var/lib/diskyard/master.key /etc/diskyard
sudo systemctl start diskyard-web
```

To restore, stop both services, put the files back with the same owners (`_diskyard` for `/var/lib/diskyard`, root for `/etc/diskyard`), and start them again.

**Export Backup** on the System page (Configuration Backup & Recovery) downloads the shares, schedules, alert routes, mounts and account links as JSON, without stored secrets. Keep both private, and keep separate backups of your data.

## Preview folder placement

In **Storage → Disks & Pools → Preview placement**, enter the proposed client path and the existing physical folders on each tier. The preview scans directory metadata and reports conflicts, skipped files and estimated space. It cannot move files, mount a pool or enable caching. An open-file check is a point-in-time observation. Redundancy is reported as unknown.

For the CLI, save a rule like this as `rule.json` and run `diskyard storage preview rule.json` with local agent access.

```json
{
  "clientPath": "/srv/imports",
  "primary": {"directories": ["/mnt/fast/imports"], "reserveBytes": 16777216},
  "secondary": {"directories": ["/mnt/archive/imports"], "reserveBytes": 16777216},
  "direction": "to_secondary"
}
```

Use distinct mounted ext4, XFS or Btrfs filesystems beneath allowed share roots. The web API and MCP require `storage:write`. Demo mode never reads host files.

## SnapRAID and mergerfs

mergerfs presents several disks as one folder. SnapRAID protects files as of the last successful sync. Keep an independent backup of important data.

On Debian or Ubuntu, install the optional tools before using **Storage**. Install `xfsprogs` too if you choose XFS.

```bash
sudo apt install snapraid mergerfs
```

### Choose how to create a pool

- **Blank disks** — Select SnapRAID and choose data and parity disks. Each parity disk must be at least as large as the largest data disk. Diskyard formats these disks, configures SnapRAID and mounts a mergerfs pool. Run **Sync** after adding files, then schedule sync and scrub jobs. Nothing is protected before the first sync.
- **Existing filesystems** — Select mergerfs and enter the mounted paths. Each branch must be a writable data mount listed in `/etc/fstab` under an allowed share root. Diskyard joins the folders without formatting them. You can add another mounted disk later. Check for duplicate relative paths, since one file can hide another. Pooling disks alone adds no parity and does not import Unraid settings.

### Disks that already hold files

A disk with a Btrfs, XFS or ext4 filesystem that is not mounted shows
**Has files** on its card and is never offered as a blank disk. Diskyard
takes it over in two steps, and never formats it:

1. **Use the files on it** mounts it read-only, by UUID, in a folder under
   a share root, without replaying its journal or log (`ro,rescue=nologreplay`
   for Btrfs, `ro,norecovery` for XFS, `ro,noload` for ext4). Nothing is
   written to the disk and nothing is added to `/etc/fstab`. The newest
   changes, those only its journal holds, may be missing until step 2.
   **Unmount** undoes it.
2. **Start using it** mounts it read-write and adds an fstab line by UUID
   with `nofail` (and, for Btrfs, the compression you pick). This writes to
   the disk. If you go back to a system that kept block-level parity over it,
   such as Unraid, run a full parity check there. **Unmount** removes the
   line and unmounts it.

Diskyard refuses the disk the system runs from, a multi-disk filesystem
with disks missing, a filesystem already mounted elsewhere, and a folder
that is not empty or not under a share root. A read-only disk can't join a
mergerfs pool until you start using it.

A new SnapRAID array can then keep disks you started using as they are:
the plan lists every disk as **Kept as is** or **ERASED** with its model,
size and serial, and only the parity disks are formatted, after you type
the confirmation. Diskyard writes `/etc/snapraid.conf` with a content file
on each data disk and on the system disk. The first sync is a job you
start yourself; until it finishes, nothing is protected. From the command
line the steps are `diskyard storage adopt DEVICE --folder DIR`, then
`diskyard storage adopt DEVICE --use`, and `diskyard storage release DEVICE`.

To configure SnapRAID by hand against existing mounts instead, keep a
content file on each data disk and another on the system disk. Diskyard allows an empty data disk on the first sync only if it is
an actual mount with its own configured content copy and none of the
configured parity or content files exist yet. If an established disk
appears empty, stop and check the mount and its content file before syncing.

### Recover a failed data disk

1. Pause scheduled sync and stop writes. Check which members are missing and confirm the parity disks are online. Changing or deleting files on surviving disks after the last sync can also affect recovery.
2. In **Storage**, choose **Replace** on the SnapRAID array. Pair each missing disk with a blank disk large enough for its files. For two failed disks, select both in one operation. This requires at least two parity disks.
3. Review the disk identities in the plan before confirming. Diskyard formats the replacements, restores their mounts, then rebuilds and checks the selected data together.
4. Verify the recovered files before running **Sync** and resuming schedules. Sync updates the recovery point. Files added since the previous sync need another backup.

See the [SnapRAID recovery instructions](https://www.snapraid.it/manual).

## Btrfs metadata and unallocated space

Btrfs allocates its disks in chunks for data and for metadata. A fully
allocated pool is normal. When metadata is nearly full and no new metadata
chunk fits, writes can fail with "no space left" while the pool still shows
free space. A RAID1 metadata chunk needs room on two disks, so free space on
one disk alone does not help.

A pool's details show its unallocated space and metadata use. Diskyard warns
when metadata, with the global reserve, is at least 90% used and less than
one metadata chunk (256 MiB, or 1 GiB on pools over 50 GiB) can still be
allocated. The warning clears when use falls below 80% or two chunks fit.

**Balance** on the pool, `diskyard storage balance POOL`, or the API's
`balance_pool` action moves the data out of mostly empty data chunks
(`btrfs balance start -dusage=0`, then 10, then 25) and leaves metadata
alone. It is refused while a scrub, replace, balance or other operation runs
on the pool, and can be stopped. If Btrfs has no room left to move data, the balance stops with
"ran out of space"; delete files or add a disk and run it again.

## Testing

Run `make check` for the Go, UI and disposable Debian integration checks. The API reference is at `/api/docs` on a running server. Use `diskyard --help` for commands and `diskyard share create --help` for share previews.
