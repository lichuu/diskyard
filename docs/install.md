# Installing diskyard

The commands that install diskyard are in the
[README](../README.md#install). This page is what comes after:

- [putting it behind a reverse proxy](#behind-a-reverse-proxy), so other
  machines can reach it
- [signing in with single sign-on](#single-sign-on)
- [using the page as an app](#the-page-as-an-app), with notifications
- [keeping shares somewhere other than `/mnt` and `/srv`](#shares-outside-mnt-and-srv)
- what the [systemd units](#what-the-units-are-for) and the
  [sandbox](#the-sandbox) do

Settings go in `/etc/diskyard/config.json`. After a change, restart
diskyard:

```sh
sudo systemctl restart diskyard
```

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

2. **Let the service write there.** Add the folder to `ReadWritePaths` in
   `/etc/systemd/system/diskyard.service`, so that diskyard can create
   folders for shares.

3. **Reload and restart:**

   ```sh
   sudo systemctl daemon-reload
   sudo systemctl restart diskyard
   ```

`packaging/config.example.json` shows the settings of a plain install.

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

The units have not yet had much use on real hosts. If a tool fails under
one with a permission error, that is a bug worth reporting.


[Back to the README](../README.md)
