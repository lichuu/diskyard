# Installing diskyard

The commands are in the [README](../README.md#install). This page is the
rest: what each systemd unit is for, the reverse proxy, the sandbox, signing
in with single sign-on, and using the page as an app on a phone.

## What the units are for

Only `diskyard.service` is enabled. diskyard starts the others itself:
`diskyard-smart.service` reads the disks' SMART health, which the sandboxed
service cannot do (without it every disk's health shows as unknown and the
Storage page says the unit is missing), `diskyard-maintenance@.service`
runs pool scrubs, checks and syncs, `diskyard-volume@.service` makes ZFS
datasets and Btrfs subvolumes, sets their limits and takes or deletes a
snapshot by hand, and `diskyard-snapshot@.service` takes the scheduled
snapshots and prunes the old ones. Backups that diskyard runs have three
more units; see [Backups](backups.md#running-backups).

## Behind a reverse proxy

It listens on `127.0.0.1:8480`. Put a TLS reverse proxy in front and pass the
`Host` header through. So that sign-in lines in the journal name the
browser's address rather than the proxy's, list the proxy in the config,
`"trusted_proxies": ["127.0.0.1", "::1"]` (addresses or networks such as
`192.0.2.0/24`), and have it set `X-Forwarded-For` (Caddy, Traefik and
HAProxy's `option forwardfor` do; nginx needs `proxy_set_header
X-Forwarded-For $proxy_add_x_forwarded_for;`). The header is believed only
from those addresses; without the list it is ignored. Shares may only live under the `share_roots` in the
config (`/mnt` and `/srv` by default); see `packaging/config.example.json`.

## The sandbox

The systemd unit is sandboxed. It may write under `/mnt` and `/srv` so that
diskyard can create folders for shares; if your `share_roots` differ, change
`ReadWritePaths` in the unit to match. It cannot open the disks: SMART health
comes from `diskyard-smart.service`, a small unit with read-only access to
the disks, the two capabilities SMART needs and no network, which writes
`/var/lib/diskyard/smart.json` for the service. Both keep their state in
`/var/lib/diskyard`; if you move `state_file` elsewhere, give both units the
new directory. The units have not yet had much use on real hosts; if a tool
fails under one with a permission error, that is a bug worth reporting.

## Sign in with Pocket ID (or another OpenID Connect provider)

Create an OIDC client at your provider with the callback URL
`https://<where diskyard is served>/api/oidc/callback`, put the client secret
in a file only root can read, and add an `oidc` block to the config as in
`packaging/config.oidc.example.json`. You must say who may sign in, by group,
by email or by subject; diskyard will not start otherwise, because without
that anyone with an account at your provider would be an admin here. Once it
works, `"disable_password": true` leaves single sign-on as the only way in.

### People who may only look

With single sign-on, `viewer_groups`, `viewer_emails` or `viewer_subjects` in
the `oidc` block let people see everything and change nothing.

## The page as an app

Over HTTPS the page can be installed as an app from the browser: "Install
app" in the page's own menu, or Share then "Add to Home Screen" on an iPhone.
Installed, its icon shows how many alerts there are, a back swipe closes
dialogs, and holding the icon offers Shares, Storage, Backups and Alerts
directly. The layout follows the room it has, so a folding phone gets the
bottom bar when closed and the sidebar when open.

With a keyboard, Ctrl K (Cmd K on a Mac) opens "Go to": type a few letters
of a section or a share and press Enter.

### Notifications on your phone

The page can send alerts to your phone or computer as notifications, with
nothing to configure on the server and no other service to sign up for: turn
them on in the Alerts page, in each browser that should get them. It needs
the page over HTTPS. On an iPhone or iPad (iOS 16.4 or later) add the app to
the Home Screen first and turn them on from there; Safari itself cannot. The
server sends them through the browser maker's push service (Google, Mozilla,
Apple or Microsoft), so it needs outbound HTTPS to the internet. Optionally,
give those services a way to reach you if your server misbehaves:
`"push": {"contact": "mailto:you@example.com"}` in the config.


[Back to the README](../README.md)
