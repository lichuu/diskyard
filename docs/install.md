# Installing diskyard

This page covers:

- [installing from a package](#install-from-a-package): a `.deb` for
  Debian, Ubuntu and Proxmox VE, a package for Arch, or a tarball
- [putting it behind a reverse proxy](#behind-a-reverse-proxy), or
  [serving HTTPS without one](#https-without-a-reverse-proxy), so other
  machines can reach it
- [signing in with single sign-on](#single-sign-on)
- [using the page as an app](#the-page-as-an-app), with notifications
- [keeping shares somewhere other than `/mnt` and `/srv`](#shares-outside-mnt-and-srv)
- what the [systemd units](#what-the-units-are-for) and the
  [sandbox](#the-sandbox) do
- [removing diskyard](#removing-diskyard)

Settings go in `/etc/diskyard/config.json`. After a change, restart
diskyard:

```sh
sudo systemctl restart diskyard
```

## Install from a package

Each release has a package for Debian 12 or later, Ubuntu 24.04 or later
and Proxmox VE (`.deb`), one for Arch (`.pkg.tar.zst`), and a tarball for
any other Linux with systemd. Each comes for `amd64` (`x86_64`) and `arm64`
(`aarch64`). Building from source is in the
[README](../README.md#install).

1. **Download the file for your system and `SHA256SUMS`** from the
   release page, into one folder.

2. **Check the download.** In that folder:

   ```sh
   sha256sum --check --ignore-missing SHA256SUMS
   ```

   It must say `OK` for your file. Anything else means the file is
   damaged or not the one released: do not install it.

3. **Install it.** On Debian, Ubuntu or Proxmox VE (this also installs
   Samba, and the NFS server and SMART tools unless you turn
   recommendations off):

   ```sh
   sudo apt install ./diskyard_1.2.3_amd64.deb
   ```

   On Arch:

   ```sh
   sudo pacman -U diskyard-1.2.3-1-x86_64.pkg.tar.zst
   ```

   From the tarball, see `INSTALL` inside it. In short:

   ```sh
   tar xzf diskyard_1.2.3_linux_amd64.tar.gz
   cd diskyard_1.2.3_linux_amd64
   sudo install -m 0755 diskyard /usr/local/bin/diskyard
   sudo install -m 0644 systemd/* /etc/systemd/system/
   sudo systemctl daemon-reload
   ```

4. **Set the admin password.** This writes `/etc/diskyard/config.json`:

   ```sh
   sudo diskyard passwd
   ```

5. **Let Samba read diskyard's shares.** This adds one `include` line to
   `smb.conf`:

   ```sh
   sudo diskyard setup
   ```

6. **Start it, now and at every boot:**

   ```sh
   sudo systemctl enable --now diskyard
   ```

The package starts nothing and writes no config by itself, so steps 4 to 6
are always yours to do. It listens on `127.0.0.1:8480`: reach it from
other machines [through a reverse proxy](#behind-a-reverse-proxy) or
[with its own certificate](#https-without-a-reverse-proxy).

The packages put the program in `/usr/bin` and the units in
`/usr/lib/systemd/system`, with the example configs in
`/usr/share/doc/diskyard`. The tarball and a build from source use
`/usr/local/bin` and `/etc/systemd/system`.

On Arch, NFS needs `nfs-utils` and disk health needs `smartmontools`.
Install them if you want either. Replication to another server needs the
SSH client: `openssh` on Arch, `openssh-client` on Debian and Ubuntu.

## Behind a reverse proxy

diskyard listens on `127.0.0.1:8480`, so only this machine can reach it. To
use it from anywhere else, put a reverse proxy with TLS in front.

1. **Point the proxy at `127.0.0.1:8480`** and have it pass the `Host`
   header through. With Caddy that is all of this:

   ```
   nas.example.com {
       reverse_proxy 127.0.0.1:8480
   }
   ```

2. **Tell diskyard which proxy to believe**, in the config. These are
   addresses, or networks such as `192.0.2.0/24`:

   ```json
   "trusted_proxies": ["127.0.0.1", "::1"]
   ```

3. **Have the proxy set `X-Forwarded-For`.** Caddy and Traefik do it by
   themselves. HAProxy needs `option forwardfor`. nginx needs:

   ```
   proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
   ```

Steps 2 and 3 make the sign-in lines in the journal name the browser's
address and not the proxy's. diskyard believes the header only from the
addresses you listed. Without the list it ignores it.

## HTTPS without a reverse proxy

diskyard can serve HTTPS itself, with a certificate you get from Let's
Encrypt or anywhere else. It does not get certificates by itself; certbot
or acme.sh does that, and diskyard picks up each renewal within a few
seconds, without a restart.

This example uses certbot for `example.com`, a name that points at this
machine.

1. **Get the certificate.** With nothing else listening on port 80:

   ```sh
   sudo apt install certbot
   sudo certbot certonly --standalone -d example.com
   ```

   certbot keeps it in `/etc/letsencrypt/live/example.com/` and renews it
   by itself. Its key file is readable by root alone, as diskyard
   requires.

2. **Add the certificate to the config:**

   ```json
   "listen": "0.0.0.0:443",
   "tls_cert": "/etc/letsencrypt/live/example.com/fullchain.pem",
   "tls_key": "/etc/letsencrypt/live/example.com/privkey.pem",
   "public_url": "https://example.com"
   ```

3. **Restart diskyard:**

   ```sh
   sudo systemctl restart diskyard
   ```

   The journal says `listening on https://0.0.0.0:443`. Open
   `https://example.com` and sign in.

| Setting | What it does |
| --- | --- |
| `tls_cert` | The certificate file, with its chain (`fullchain.pem` from certbot). |
| `tls_key` | The private key file. It must not be readable by group or others: `chmod 600` it. |
| `listen` | Where to answer. `0.0.0.0:443` is every address on the usual HTTPS port. |
| `public_url` | The address people use. Single sign-on and apps connecting over OAuth need it. |

Set both `tls_cert` and `tls_key`, or neither. With only one, diskyard
does not start and says which one is missing.

With HTTPS on, the sign-in cookie only travels over HTTPS, whatever
`secure_cookies` says. Browsers are also told to use HTTPS for this name
for a year, so do not go back to plain HTTP on the same name.

A renewal that leaves a broken pair behind, such as a key that does not
match the certificate, is logged once. diskyard keeps serving the
certificate it had until the files are right again.

With acme.sh, copy the certificate out of root's home folder, which the
service cannot see. `--install-cert` does that on every renewal:

```sh
sudo mkdir -p /etc/diskyard/tls
sudo acme.sh --install-cert -d example.com \
  --fullchain-file /etc/diskyard/tls/fullchain.pem \
  --key-file /etc/diskyard/tls/privkey.pem
sudo chmod 600 /etc/diskyard/tls/privkey.pem
```

Anyone who can reach the page can try passwords. After five wrong ones in
a minute, sign-in is locked for a minute for everyone, so a stranger can
keep you out. Keep the port open to your own network only, or turn the
password off once [single sign-on](#single-sign-on) works.

## Single sign-on

diskyard can take sign-ins from Pocket ID or any other OpenID Connect
provider.

1. **Create an OIDC client at your provider.** Its callback URL is
   `https://<where diskyard is served>/api/oidc/callback`.

2. **Put the client secret in a file only root can read.**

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

4. **Restart diskyard** and sign in.

You must say who may sign in, with `allowed_groups`, `allowed_emails` or
`allowed_subjects`. diskyard will not start without one of them, because
then anyone with an account at your provider would be an admin here.

Once it works, `"disable_password": true` in the `oidc` block leaves single
sign-on as the only way in.

### People who may only look

`viewer_groups`, `viewer_emails` or `viewer_subjects` in the `oidc` block
let people see everything and change nothing.

### Share accounts people manage themselves

A Windows PC, a Mac or a phone opens a share with a user name and a
password. Single sign-on cannot replace that password, but it can say whose
it is: someone who signs in to diskyard through your provider gets one share
user of their own and sets its password themselves. You never choose a
password for them or hand one over.

To let people in for that and nothing else, list them in the `oidc` block:

```json
"member_groups": ["family"]
```

`member_emails` and `member_subjects` work the same way. A member sees one
page: their share user's name, a box for a new password, and the shares they
can open. They see nothing else of the server. Admins and people who may
only look get the same box at the foot of Share users.

What happens the first time someone sets a password:

- **Their name is free on the server.** diskyard makes a share user named
  after their user name at the provider, in lower case.
- **The name is taken**, or the provider sends none diskyard can use.
  Nothing is made, and the page tells them to ask you. diskyard never hands
  an existing account to someone because the names match.

To give someone a share user that already exists, open Share users, choose
"Link to a person" on it and enter their email at the provider. From a
terminal:

```sh
sudo diskyard user link dana dana@example.com
sudo diskyard user unlink dana
```

The link is taken the next time that person signs in, and only if the
provider says the email is verified.

Good to know:

- A new share user is on no share yet. Add them to a share as you would any
  share user.
- Share users lists who each one belongs to and when they last signed in.
  Nothing expires by itself: taking someone out of the group at the provider
  stops them signing in to diskyard, but their share password keeps working
  until you delete the share user.
- The page shows people the address to type, such as `\\nas\media`. It
  uses the server's host name. If your network knows the server by another
  name, set `"share_host": "nas.example.com"` in the config.

## The page as an app

Over HTTPS, the page can be installed as an app:

- Choose "Install app" in the page's own menu: the sidebar, or More on a
  phone.
- On an iPhone, choose Share in Safari, then "Add to Home Screen".

Installed, its icon shows how many alerts there are, a back swipe closes
dialogs, and holding the icon offers Shares, Storage, Backups and Alerts
directly. The layout follows the room it has, so a folding phone gets the
bottom bar when closed and the sidebar when open.

With a keyboard, Ctrl K (Cmd K on a Mac) opens "Go to". Type a few letters
of a section or a share and press Enter.

### Notifications on your phone

The page can send alerts to your phone or computer as notifications. There
is nothing to configure on the server and no other service to sign up for.

1. Open the page over HTTPS.
2. On an iPhone or iPad (iOS 16.4 or later), add the app to the Home Screen
   first and open it from there. Safari itself cannot get notifications.
3. Turn notifications on in the Alerts page. Do this in each browser that
   should get them.

The server sends them through the browser maker's push service (Google,
Mozilla, Apple or Microsoft), so it needs outbound HTTPS to the internet.

Optionally, give those services a way to reach you if your server
misbehaves:

```json
"push": { "contact": "mailto:you@example.com" }
```

## Shares outside /mnt and /srv

A share's folder must be under one of the `share_roots` in the config,
which are `/mnt` and `/srv` unless you change them. To use another place:

1. **List it in the config:**

   ```json
   "share_roots": ["/mnt", "/srv", "/data"]
   ```

2. **Let the service write there**, so that diskyard can create folders
   for shares. Add a drop-in, which an upgrade of the package leaves
   alone:

   ```sh
   sudo systemctl edit diskyard
   ```

   and in the editor:

   ```
   [Service]
   ReadWritePaths=/data
   ```

3. **Restart:**

   ```sh
   sudo systemctl restart diskyard
   ```

`config.example.json` (in `/usr/share/doc/diskyard` from a package, or
`packaging/` in the source) shows the settings of a plain install.

## What the units are for

You enable only `diskyard.service`. It starts the others itself when there
is work for them.

| Unit | What it does |
| --- | --- |
| `diskyard.service` | The page and the API. |
| `diskyard-smart.service` | Reads the disks' SMART health, which the sandboxed service cannot do. Without it every disk's health shows as unknown and the Storage page says the unit is missing. |
| `diskyard-maintenance@.service` | Runs pool scrubs, checks and syncs. |
| `diskyard-volume@.service` | Makes ZFS datasets and Btrfs subvolumes, sets their limits, and takes or deletes a snapshot by hand. |
| `diskyard-snapshot@.service` | Takes the scheduled snapshots and prunes the old ones. |
| `diskyard-replicate@.service` | Sends a share's snapshots to another pool or another server. See [Replication](replication.md). Without it, Run now on a replication says the unit is missing. |
| `diskyard-restore@.service` | Copies a file or folder back from a snapshot. Without it, Restore on the page says the unit is missing; `diskyard snapshot restore` still works. |
| `diskyard-backup-restore@.service` | Gets a file or folder back from a restic backup into a share. Without it, Get files back on the page says the unit is missing; `diskyard backup restore` still works. |
| `diskyard-remote@.service` | Adds, changes and removes [folders from other servers](remote-folders.md): writes their mount units and starts or stops them. Without it, the Storage page says the unit is missing; `diskyard remote` still works. |
| `diskyard-mirror@.service` | Runs and checks the cloud mirrors with rclone, and lists root's rclone remotes for the page (instance `_remotes`). Without it, Run now on a mirror says the unit is missing; `diskyard mirror run` still works. Cloud mirrors need rclone 1.60 or later: `apt install rclone` or `pacman -S rclone`. See [Cloud mirrors](mirrors.md). |

Backups that diskyard runs have three more units. See
[Backups](backups.md#running-backups).

## The sandbox

`diskyard.service` is sandboxed by systemd:

- **It can write only where shares live**: under `/mnt` and `/srv`, or what
  you set above.
- **It cannot open the disks.** SMART health comes from
  `diskyard-smart.service`, a small unit with read-only access to the
  disks, the two capabilities SMART needs and no network. It writes
  `/var/lib/diskyard/smart.json` for the service to read.
- **Both units keep their state in `/var/lib/diskyard`.** If you move
  `state_file` elsewhere, give both units the new directory.

- **It can read a certificate anywhere but home folders**, such as
  `/etc/letsencrypt` or `/etc/ssl`, and may listen on port 443.

The units have not yet had much use on real hosts. If a tool fails under
one with a permission error, that is a bug worth reporting.

## Removing diskyard

Removing the package stops the service and removes the program and the
units. Your shares keep working: Samba and the NFS server still read the
files diskyard generated.

```sh
sudo apt remove diskyard     # Debian, Ubuntu, Proxmox VE
sudo pacman -R diskyard      # Arch
```

Removal leaves these alone, and so does `apt purge`, so a reinstall finds
everything as it was:

| What | Where |
| --- | --- |
| The config and its secret files | `/etc/diskyard` |
| The shares, the audit log, connected apps, backup and snapshot state | `/var/lib/diskyard` |
| The generated Samba and NFS files | `/etc/samba/diskyard.conf`, `/etc/exports.d/diskyard.exports` |
| The `include` line `setup` added | `/etc/samba/smb.conf` |

To remove all trace, delete them by hand: first the `include` line in
`smb.conf`, then the generated files, then reload Samba and the exports
(`sudo exportfs -ra`), and last the two folders.


[Back to the README](../README.md)
