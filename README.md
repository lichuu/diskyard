# Diskyard

Manage Linux file shares, disks, snapshots and backups from a web console, the command line or an MCP client.

**Already running V1?** [Preview the upgrade](#upgrade-from-v1) before replacing the installed package. V1 and V2 write to the same Samba and NFS files.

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
| `/etc/diskyard/agent.json` | The folders shares and new pools may use (`shareRoots`, default `/srv` and `/mnt`) and the Samba and NFS files | `sudo systemctl restart diskyardd` |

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

Removing the package stops and disables the services. `/var/lib/diskyard` (database, key and migration rollback archives) stays. `/etc/diskyard` stays too, but purging deletes the two settings files the package installed.

## Upgrade from V1

1. Keep a copy of the V1 installer, service files and configuration. Back up the server's data separately. Build V2 with `make package`, then preview from the build directory on the V1 server.

   ```bash
   sudo ./bin/diskyard migrate --dry-run
   ```

   Compare the report against your shares, access rules, schedules and credentials. Resolve blockers and review skipped settings before continuing. For nonstandard locations, pass the same `--from` and `--config` options to both migration commands.

   The report also lists what goes outside the database. V1's `listen`, `tls_cert`, `tls_key`, `secure_cookies` and `trusted_proxies` go to `/etc/diskyard/diskyard.env`, so the console answers at V1's address. V1's `listen` of `:8480` becomes `0.0.0.0:8480`. V1's `share_roots` and Samba and NFS file paths go to `/etc/diskyard/agent.json`. Both files are written only when V1 differs from V2's defaults, and the rollback restores them.

2. Wait for running jobs to finish. Stop V1 and any separately scheduled V1 tasks. Keep the web console offline during migration.

   ```bash
   sudo systemctl disable --now diskyard.service
   sudo apt install ./dist/diskyard_2.0.0-dev_amd64.deb
   sudo systemctl enable --now diskyardd
   sudo /usr/local/bin/diskyard migrate --apply
   ```

   **Save the rollback directory printed by the command.** It contains sensitive files. This step can change live shares immediately. Check the host sync result separately from the database migration result. Stop here if the host failed to apply the configuration. If the migration wrote `agent.json`, it leaves the shares alone: run `sudo systemctl restart diskyardd`, and `diskyard-web` applies them when it starts in step 3.

3. Set a new admin password because the V1 password hash cannot be reused. Check the Samba include and host state before opening the console.

   ```bash
   systemd-ask-password 'New Diskyard admin password' | sudo -u _diskyard /usr/local/bin/diskyard passwd
   sudo -u _diskyard /usr/local/bin/diskyard status
   sudo systemctl enable --now diskyard-web
   ```

4. Check that `includeActive` and `inSync` are true for a Samba installation. Test read and write access from a client, re-enter the credentials listed in the report, replace V1 API keys and verify job schedules. Restore a sample file before relying on a backup. V1 snapshot names use a different timestamp format and won't appear in Windows Previous Versions under V2.

**Jobs marked for review cannot run, even manually.** V2 skips mirrors with no matching share path. Check exclusions before copying files and retention before pruning snapshots. If the proposed behavior is safe, submit the reviewed job settings through `PUT /api/v1/jobs/{id}` with `migrationReview` removed from the spec. Otherwise leave the job disabled.

### Roll back

Stop V2 and use its binary to restore the saved files **before** reinstalling V1. Replace the example path with the exact directory printed during migration.

```bash
sudo systemctl disable --now diskyard-web diskyardd
sudo /usr/local/bin/diskyard migrate --rollback /path/to/v1-backup-directory
```

Check the restored files and reload results. Reinstall the saved V1 package or binary and units, then re-enable `diskyard.service` and any tasks you stopped. Rollback restores configuration, not changes to user files or disks.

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

For existing disks, configure SnapRAID separately against the individual
mounts. Keep a content file on each data disk and another on the system
disk. Diskyard allows an empty data disk on the first sync only if it is
an actual mount with its own configured content copy and none of the
configured parity or content files exist yet. If an established disk
appears empty, stop and check the mount and its content file before syncing.

### Recover a failed data disk

1. Pause scheduled sync and stop writes. Check which members are missing and confirm the parity disks are online. Changing or deleting files on surviving disks after the last sync can also affect recovery.
2. In **Storage**, choose **Replace** on the SnapRAID array. Pair each missing disk with a blank disk large enough for its files. For two failed disks, select both in one operation. This requires at least two parity disks.
3. Review the disk identities in the plan before confirming. Diskyard formats the replacements, restores their mounts, then rebuilds and checks the selected data together.
4. Verify the recovered files before running **Sync** and resuming schedules. Sync updates the recovery point. Files added since the previous sync need another backup.

See the [SnapRAID recovery instructions](https://www.snapraid.it/manual) and the [disposable disk-loss drill](test/snapraid-trial/README.md).

## Testing

Run `make check` for the Go, UI and disposable Debian integration checks. The API reference is at `/api/docs` on a running server. Use `diskyard --help` for commands and `diskyard share create --help` for share previews.
