# Installing diskyard

- [Requirements](#requirements)
- [Install](#install)
- [Sign in for the first time](#sign-in-for-the-first-time)
- [Reverse proxy](#reverse-proxy) or [HTTPS without a proxy](#https-without-a-proxy)
- [Single sign-on](#single-sign-on)
- [The page as an app](#the-page-as-an-app)
- [Shares outside /mnt and /srv](#shares-outside-mnt-and-srv)
- [Units](#units) and [the sandbox](#the-sandbox)
- [Upgrade](#upgrade) and [uninstall](#uninstall)

Settings live in `/etc/diskyard/config.json`. Restart after changing it:

```sh
sudo systemctl restart diskyard
```

## Requirements

- Debian 12 or later, Ubuntu 24.04 or later, Proxmox VE, Arch, or another
  Linux with systemd.
- `amd64` (`x86_64`) or `arm64` (`aarch64`).
- Samba. The `.deb` installs it, and recommends the NFS server and the
  SMART tools.
- On Arch, install `nfs-utils` for NFS and `smartmontools` for disk health
  if you want them.
- Replication to another server needs the SSH client: `openssh` on Arch,
  `openssh-client` on Debian and Ubuntu.

To build from source instead, see the [README](../README.md#install).

## Install

1. **Download your package and `SHA256SUMS`** from the release page into
   one folder.

2. **Verify the download:**

   ```sh
   sha256sum --check --ignore-missing SHA256SUMS
   ```

   It must say `OK` for your file. If it doesn't, don't install it.

3. **Install the package.** Debian, Ubuntu or Proxmox VE:

   ```sh
   sudo apt install ./diskyard_1.2.3_amd64.deb
   ```

   Arch:

   ```sh
   sudo pacman -U diskyard-1.2.3-1-x86_64.pkg.tar.zst
   ```

   Tarball (full steps in `INSTALL` inside it):

   ```sh
   tar xzf diskyard_1.2.3_linux_amd64.tar.gz
   cd diskyard_1.2.3_linux_amd64
   sudo install -m 0755 diskyard /usr/local/bin/diskyard
   sudo install -m 0644 systemd/* /etc/systemd/system/
   sudo systemctl daemon-reload
   ```

4. **Set the admin password.** This writes `/etc/diskyard/config.json`.

   ```sh
   sudo diskyard passwd
   ```

5. **Connect Samba.** This adds one `include` line to `smb.conf`.

   ```sh
   sudo diskyard setup
   ```

6. **Start the service** now and at boot:

   ```sh
   sudo systemctl enable --now diskyard
   ```

The package doesn't start anything or write a config.

Packages put the program in `/usr/bin`, the units in
`/usr/lib/systemd/system` and the example configs in
`/usr/share/doc/diskyard`. The tarball and source builds use
`/usr/local/bin` and `/etc/systemd/system`.

## Sign in for the first time

diskyard listens on `127.0.0.1:8480`, so only the server itself can reach
it. To use it from another machine, set up a
[reverse proxy](#reverse-proxy) or [HTTPS](#https-without-a-proxy), then
open the address and sign in with the admin password.

## Reverse proxy

1. **Point the proxy at `127.0.0.1:8480`** and pass the `Host` header
   through. With Caddy:

   ```
   nas.example.com {
       reverse_proxy 127.0.0.1:8480
   }
   ```

2. **List the proxy in the config.** Addresses or networks such as
   `192.0.2.0/24`:

   ```json
   "trusted_proxies": ["127.0.0.1", "::1"]
   ```

3. **Have the proxy set `X-Forwarded-For`.** Caddy and Traefik do this by
   default. HAProxy needs `option forwardfor`. nginx needs:

   ```
   proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
   ```

With steps 2 and 3, sign-ins in the journal show the browser's address
instead of the proxy's. The header is only trusted from addresses in
`trusted_proxies`.

## HTTPS without a proxy

diskyard can serve HTTPS with a certificate you get from certbot, acme.sh
or anywhere else. Renewals are picked up within seconds, without a restart.

This example uses certbot for `example.com`.

1. **Get the certificate.** Nothing else may be listening on port 80.

   ```sh
   sudo apt install certbot
   sudo certbot certonly --standalone -d example.com
   ```

   certbot stores it in `/etc/letsencrypt/live/example.com/`, renews it,
   and keeps the key readable by root only, as diskyard requires.

2. **Add it to the config:**

   ```json
   "listen": "0.0.0.0:443",
   "tls_cert": "/etc/letsencrypt/live/example.com/fullchain.pem",
   "tls_key": "/etc/letsencrypt/live/example.com/privkey.pem",
   "public_url": "https://example.com"
   ```

3. **Restart:**

   ```sh
   sudo systemctl restart diskyard
   ```

   The journal says `listening on https://0.0.0.0:443`. Open
   `https://example.com` and sign in.

| Setting | What it does |
| --- | --- |
| `tls_cert` | The certificate with its chain (`fullchain.pem` from certbot). |
| `tls_key` | The private key. Must not be readable by group or others (`chmod 600`). |
| `listen` | Address and port to listen on. `0.0.0.0:443` is every address on the HTTPS port. |
| `public_url` | The address people use. Needed for single sign-on and OAuth apps. |

Set both `tls_cert` and `tls_key`, or neither. With only one, diskyard
won't start and says which is missing.

With HTTPS on, the sign-in cookie is HTTPS-only whatever `secure_cookies`
says. Browsers are also told to use HTTPS for this name for a year, so
don't switch the same name back to plain HTTP.

If a renewal leaves a broken pair, such as a key that doesn't match the
certificate, it's logged once and the previous certificate stays in use
until the files are fixed.

With acme.sh, copy the certificate out of root's home folder, which the
service can't read. `--install-cert` does this on every renewal:

```sh
sudo mkdir -p /etc/diskyard/tls
sudo acme.sh --install-cert -d example.com \
  --fullchain-file /etc/diskyard/tls/fullchain.pem \
  --key-file /etc/diskyard/tls/privkey.pem
sudo chmod 600 /etc/diskyard/tls/privkey.pem
```

After five wrong passwords in a minute, sign-in locks for a minute for
everyone, so anyone who can reach the page can lock you out. Keep the port
on your own network, or turn the password off once
[single sign-on](#single-sign-on) works.

## Single sign-on

Sign in with Pocket ID or any other OpenID Connect provider.

1. **Create an OIDC client at your provider.** The callback URL is
   `https://<your diskyard address>/api/oidc/callback`.

2. **Save the client secret in a file only root can read:**

   ```sh
   sudo touch /etc/diskyard/oidc-client-secret
   sudo chmod 600 /etc/diskyard/oidc-client-secret
   ```

3. **Add an `oidc` block to the config:**

   ```json
   "oidc": {
     "name": "Pocket ID",
     "issuer": "https://id.example.com",
     "client_id": "00000000-0000-0000-0000-000000000000",
     "client_secret_file": "/etc/diskyard/oidc-client-secret",
     "redirect_url": "https://nas.example.com/api/oidc/callback",
     "allowed_groups": ["diskyard-admins"]
   }
   ```

4. **Restart** and sign in.

You must set `allowed_groups`, `allowed_emails` or `allowed_subjects`.
Without one, diskyard won't start, because everyone at your provider would
be an admin.

Once it works, add `"disable_password": true` to the `oidc` block to make
single sign-on the only way in.

### Read-only access

`viewer_groups`, `viewer_emails` or `viewer_subjects` in the `oidc` block
give people read-only access.

### Share accounts people manage themselves

With single sign-on, people can create their own share user and set its
password themselves. List who may do this, and nothing else, in the `oidc`
block:

```json
"member_groups": ["family"]
```

`member_emails` and `member_subjects` work the same way. Members see one
page: their share user's name, a password box, and the shares they can
open. Admins and read-only users get the same box at the bottom of Share
users.

The first time someone sets a password:

- **If their name is free**, a share user is created with their provider
  user name in lower case.
- **If the name is taken**, or the provider sends no usable name, nothing
  is created and the page tells them to ask you. An existing account is
  never handed over because the names match.

To give someone an existing share user, choose **Link to a person** on it
in Share users and enter their email at the provider. Or from a terminal:

```sh
sudo diskyard user link dana dana@example.com
sudo diskyard user unlink dana
```

The link takes effect the next time they sign in, and only if the provider
says the email is verified.

Good to know:

- A new share user isn't on any share yet. Add them like any other share
  user.
- Share users shows who each one belongs to and when they last signed in.
- Nothing expires. Removing someone from the group at the provider stops
  them signing in to diskyard, but their share password works until you
  delete the share user.
- The page shows the address to type, such as `\\nas\media`, using the
  server's host name. If your network knows it by another name, set
  `"share_host": "nas.example.com"` in the config.

## The page as an app

Over HTTPS you can install the page as an app:

- Choose **Install app** in the sidebar, or under More on a phone.
- On an iPhone, choose Share in Safari, then **Add to Home Screen**.

The installed app shows the alert count on its icon, closes dialogs on a
back swipe, and offers Shares, Storage, Backups and Alerts when you hold the
icon. The layout follows the screen size, so a folding phone gets the
bottom bar when folded and the sidebar when open.

Press Ctrl K (Cmd K on a Mac) to open **Go to**. Type part of a section or
share name and press Enter.

### Notifications on your phone

Get alerts as notifications on your phone or computer. Nothing to set up
on the server.

1. Open the page over HTTPS.
2. On an iPhone or iPad (iOS 16.4 or later), add the app to the Home Screen
   and open it from there. Safari itself cannot get notifications.
3. Choose **Turn on notifications** on the Alerts page, in each browser that
   should get them.

Notifications go through the browser maker's push service (Google,
Mozilla, Apple or Microsoft), so the server needs outbound HTTPS.

Optionally, give those services a contact address:

```json
"push": { "contact": "mailto:you@example.com" }
```

## Shares outside /mnt and /srv

Share folders must be under one of the `share_roots`, which default to
`/mnt` and `/srv`. To add another:

1. **Add it to the config:**

   ```json
   "share_roots": ["/mnt", "/srv", "/data"]
   ```

2. **Let the service write there** with a drop-in, which upgrades leave
   alone:

   ```sh
   sudo systemctl edit diskyard
   ```

   ```
   [Service]
   ReadWritePaths=/data
   ```

3. **Restart:**

   ```sh
   sudo systemctl restart diskyard
   ```

`config.example.json` (in `/usr/share/doc/diskyard`, or `packaging/` in the
source) shows the settings of a default install.

## Units

Only enable `diskyard.service`. It starts the others when needed.

| Unit | What it does |
| --- | --- |
| `diskyard.service` | The page and the API. |
| `diskyard-smart.service` | Reads SMART health and LVM, which the sandboxed service can't. Without it, disk health shows as unknown, LVM isn't shown, and Storage says the unit is missing. |
| `diskyard-maintenance@.service` | Runs pool scrubs, checks and syncs. |
| `diskyard-volume@.service` | Creates ZFS datasets and Btrfs subvolumes, sets their limits, and takes or deletes manual snapshots. |
| `diskyard-snapshot@.service` | Takes scheduled snapshots and prunes old ones. |
| `diskyard-replicate@.service` | Sends a share's snapshots to another pool or server. See [Replication](replication.md). Without it, Run now on a replication says the unit is missing. |
| `diskyard-restore@.service` | Restores a file or folder from a snapshot. Without it, Restore says the unit is missing; `diskyard snapshot restore` still works. |
| `diskyard-backup-restore@.service` | Restores a file or folder from a restic backup into a share. Without it, Restore files says the unit is missing; `diskyard backup restore` still works. |
| `diskyard-remote@.service` | Adds, changes and removes [folders from other servers](remote-folders.md) by writing and starting their mount units. Without it, Storage says the unit is missing; `diskyard remote` still works. |
| `diskyard-mirror@.service` | Runs cloud mirrors with rclone and lists root's rclone remotes (instance `_remotes`). Without it, Run now on a mirror says the unit is missing; `diskyard mirror run` still works. Needs rclone 1.60 or later (`apt install rclone` or `pacman -S rclone`). See [Cloud mirrors](mirrors.md). |

Scheduled backups have three more units. See
[Backups](backups.md#running-backups).

## The sandbox

systemd sandboxes `diskyard.service`:

- **It can only write where shares live**: `/mnt`, `/srv`, or the
  `share_roots` you added.
- **It can't open the disks.** `diskyard-smart.service` reads SMART health
  and LVM with read-only access to the disks and the devices LVM sits on
  (partitions, mdadm arrays, LUKS), the two capabilities they need, and no
  network. It writes `/var/lib/diskyard/smart.json` and
  `/var/lib/diskyard/lvm.json` for the service. LVM on a loop or network
  block device isn't read; Storage names the device.
- **Both units keep state in `/var/lib/diskyard`.** If you move
  `state_file`, give both units the new directory.
- **It can read certificates anywhere except home folders**, such as
  `/etc/letsencrypt` or `/etc/ssl`, and can listen on port 443.

If a tool fails under a unit with a permission error, report it as a bug.

## Upgrade

Install the new package the same way as the first time, then restart:

```sh
sudo apt install ./diskyard_1.2.3_amd64.deb     # or: sudo pacman -U diskyard-1.2.3-1-x86_64.pkg.tar.zst
sudo systemctl restart diskyard
```

The service keeps running the old version until it restarts. Your config,
state and drop-ins stay as they are.

## Uninstall

Removing the package stops the service and removes the program and units.
Shares keep working, because Samba and the NFS server still read the
generated files.

```sh
sudo apt remove diskyard     # Debian, Ubuntu, Proxmox VE
sudo pacman -R diskyard      # Arch
```

Removal, and `apt purge`, leave these in place so a reinstall picks up
where you left off:

| What | Where |
| --- | --- |
| Config and secret files | `/etc/diskyard` |
| Shares, audit log, connected apps, backup and snapshot state | `/var/lib/diskyard` |
| Generated Samba and NFS files | `/etc/samba/diskyard.conf`, `/etc/exports.d/diskyard.exports` |
| The `include` line from `setup` | `/etc/samba/smb.conf` |

To remove everything, delete them manually in this order: the `include`
line in `smb.conf`, the generated files, then reload Samba and the exports
(`sudo exportfs -ra`), and finally the two folders.


[Back to the README](../README.md)
