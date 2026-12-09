# <img src="docs/logo.svg" width="34" height="34" alt="" align="top"> diskyard

A console for the file server you already run. diskyard manages SMB and NFS
shares and the people who use them, and tells you whether the disks, pools
and backups behind them are healthy, from a web page, a command line, or an
AI assistant. It is one static binary with the page inside it.

It does not want to be your operating system. It owns two generated files and
leaves everything else on the host alone, so it sits beside what is already
there on Debian, Ubuntu, Arch or a Proxmox host.

**Status: early, before 1.0.** It runs as root and writes Samba and NFS
configuration. Read [DESIGN.md](DESIGN.md) before trusting it with a server,
and keep it on loopback behind a reverse proxy.

This project is written with heavy AI assistance (design and review by one
model, implementation by another, directed and checked by a person). The
design is deliberately small so that a person can read all of it.

![The Shares page: four shares with who may reach each over SMB and NFS](docs/screenshots/shares.png)

| Editing a share | Storage |
| --- | --- |
| ![The share editor, with the exact lines that will be written shown beside the form](docs/screenshots/share-editor.png) | ![The Storage page: disks, their health and a ZFS pool](docs/screenshots/storage.png) |

| Backups | On a phone |
| --- | --- |
| ![The Backups page: one backup that is recent and one that is stale](docs/screenshots/backups.png) | <img src="docs/screenshots/phone.png" width="280" alt="The Shares page on a phone, with a bar of sections at the bottom"> |

The screenshots are of the demo (`diskyard demo`), so everything in them is sample data.

## Try it

The demo is a pretend server with sample shares, disks and backups. It runs no
system command, needs no password, and refuses to run as root:

    make build                               # needs only Docker
    ./diskyard demo --listen 127.0.0.1:8481  # then open http://127.0.0.1:8481

## What it does

- Shares: a folder, plus who may reach it over SMB (everyone, everyone
  read-only with chosen writers, or chosen people only) and over NFS (which
  machines or networks, read-only or not, how root is treated).
- Share users: names and passwords for SMB. They cannot log in to the server.
- Shows the exact lines it will write before you save, and tells you when the
  files on disk no longer match what it stored.
- Folders: browse the share roots, create a folder, set its group and mode.
- Per share: a recycle bin for files deleted over SMB, Windows permissions
  (the Security tab), a log of who made, renamed or deleted what, and single
  Samba settings from a checked list for the rare case the switches do not
  cover.
- Takes over shares the server already had: it reads your `smb.conf` and
  `/etc/exports`, shows what it found and what it cannot carry over, and tells
  you which lines to remove afterwards.
- Says who is connected to a share before you change or delete it, and can
  disconnect them so the change takes effect now.
- Starts Samba or the NFS server when a share needs one that is stopped.
- Storage: disks and their health (SMART), and ZFS, mdadm, SnapRAID and
  mergerfs pools, with what is wrong said in a sentence.
- Backups: whether your restic, Borg, Kopia or Proxmox Backup Server backups
  are recent, and which shares they cover.
- Backup jobs: runs restic backups on a schedule, with snapshots, folders
  fetched from other machines, a test restore and a heartbeat. The SSH
  connection to those machines can be tested from the page.
- Who is connected over SMB and NFS right now.
- A share on a ZFS dataset or Btrfs subvolume of its own, with a size limit,
  and snapshots on a schedule with retention, shown to Windows as Previous
  Versions and to NFS clients under the mount.
- Alerts by ntfy, Discord, Slack, Gotify, Pushover, Telegram, Apprise, any
  webhook or email.
- Monitoring: a health check and Prometheus metrics, and a heartbeat to
  Gatus, Uptime Kuma or Healthchecks.
- An audit log of who changed what, when, and how (browser, command line, MCP).

## What it will not do

- Edit your `smb.conf` or `/etc/exports`. It owns two generated files
  (`/etc/samba/diskyard.conf` and `/etc/exports.d/diskyard.exports`) and
  nothing else. `diskyard setup` adds one `include =` line to `smb.conf`, once.
- Run anything through a shell, or run any program outside a fixed list.
- Save a change Samba rejects: the file is checked with `testparm` first, and a
  failed NFS reload is rolled back.

## Supported systems

Debian (including Proxmox VE), Ubuntu and Arch, with Samba and, for NFS, the
kernel NFS server installed. The integration tests run against real Samba on
Debian trixie, Ubuntu 24.04 and Arch.

The recycle bin uses a Samba module that Ubuntu 24.04 and Debian 12 keep in
a separate package: `apt install samba-vfs-modules`.

## Install

    make build                         # needs only Docker; or: go build ./cmd/diskyard
    install -m 0755 diskyard /usr/local/bin/
    diskyard passwd                   # sets the admin password, writes /etc/diskyard/config.json
    diskyard setup                    # adds the include line to smb.conf
    install -m 0644 packaging/diskyard.service packaging/diskyard-smart.service \
        packaging/diskyard-maintenance@.service packaging/diskyard-volume@.service \
        packaging/diskyard-snapshot@.service /etc/systemd/system/
    systemctl daemon-reload
    systemctl enable --now diskyard

Only `diskyard.service` is enabled. diskyard starts the others itself:
`diskyard-smart.service` reads the disks' SMART health, which the sandboxed
service cannot do (without it every disk's health shows as unknown and the
Storage page says the unit is missing), `diskyard-maintenance@.service`
runs pool scrubs, checks and syncs, `diskyard-volume@.service` makes ZFS
datasets and Btrfs subvolumes, sets their limits and takes or deletes a
snapshot by hand, and `diskyard-snapshot@.service` takes the scheduled
snapshots and prunes the old ones. Backup jobs have two more units; see
"Backup jobs" below.

It listens on `127.0.0.1:8480`. Put a TLS reverse proxy in front and pass the
`Host` header through. So that sign-in lines in the journal name the
browser's address rather than the proxy's, list the proxy in the config,
`"trusted_proxies": ["127.0.0.1", "::1"]` (addresses or networks such as
`192.0.2.0/24`), and have it set `X-Forwarded-For` (Caddy, Traefik and
HAProxy's `option forwardfor` do; nginx needs `proxy_set_header
X-Forwarded-For $proxy_add_x_forwarded_for;`). The header is believed only
from those addresses; without the list it is ignored. Shares may only live under the `share_roots` in the
config (`/mnt` and `/srv` by default); see `packaging/config.example.json`.

Over HTTPS the page can be installed as an app from the browser: "Install
app" in the page's own menu, or Share then "Add to Home Screen" on an iPhone.
Installed, its icon shows how many alerts there are, a back swipe closes
dialogs, and holding the icon offers Shares, Storage, Backups and Alerts
directly. The layout follows the room it has, so a folding phone gets the
bottom bar when closed and the sidebar when open.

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

With a keyboard, Ctrl K (Cmd K on a Mac) opens "Go to": type a few letters
of a section or a share and press Enter.

### Sign in with Pocket ID (or another OpenID Connect provider)

Create an OIDC client at your provider with the callback URL
`https://<where diskyard is served>/api/oidc/callback`, put the client secret
in a file only root can read, and add an `oidc` block to the config as in
`packaging/config.oidc.example.json`. You must say who may sign in, by group,
by email or by subject; diskyard will not start otherwise, because without
that anyone with an account at your provider would be an admin here. Once it
works, `"disable_password": true` leaves single sign-on as the only way in.

The systemd unit is sandboxed. It may write under `/mnt` and `/srv` so that
diskyard can create folders for shares; if your `share_roots` differ, change
`ReadWritePaths` in the unit to match. It cannot open the disks: SMART health
comes from `diskyard-smart.service`, a small unit with read-only access to
the disks, the two capabilities SMART needs and no network, which writes
`/var/lib/diskyard/smart.json` for the service. Both keep their state in
`/var/lib/diskyard`; if you move `state_file` elsewhere, give both units the
new directory. The units have not yet had much use on real hosts; if a tool
fails under one with a permission error, that is a bug worth reporting.

## Command line

Everything the page does, the command line does, against the same lock and the
same audit log. `diskyard help` lists the commands; the common ones:

    diskyard status
    diskyard share add scans --path /srv/scans --rw scanner --ro reader
    diskyard share set scans --recycle-bin
    diskyard share add media --path /srv/media --public --dry-run   # show, change nothing
    echo 'a long password' | diskyard user add scanner
    diskyard folder add /srv/scans --group users --mode 2775
    diskyard storage; diskyard backups; diskyard clients; diskyard log

Most commands take `--json`.

## For AI assistants (MCP)

`diskyard mcp` serves the Model Context Protocol on stdin and stdout. It is
read-only unless started with `--allow-changes`, which adds creating, changing
and deleting shares and creating folders. No tool reads or sets a password, in
either mode. Over SSH, for a client that takes a command:

    ssh root@server diskyard mcp

## API keys and MCP over HTTP

An API key lets a script or an assistant use the HTTP API, and MCP over
HTTP, without a browser sign-in or root SSH. Make one on the host; it is
printed once and only its hash is kept:

    diskyard key add backup-script                 # viewer: reads only
    diskyard key add assistant --role admin
    diskyard key list
    diskyard key rm backup-script                  # refused from now on

Send it as a bearer token:

    curl -H "Authorization: Bearer dy_..." https://diskyard.example.com/api/state

For an MCP client, point it at `https://diskyard.example.com/mcp` with the
header `Authorization: Bearer dy_...`. Any key gets the read-only tools. The
tools that change shares need an admin key and `"mcp_allow_changes": true`
in `/etc/diskyard/config.json` (then restart diskyard). Keys cannot create or
revoke keys; that takes the command line or an admin signed in to the web UI.

## MCP clients that sign in (OAuth)

An MCP client that supports OAuth needs no key. Point it at
`https://diskyard.example.com/mcp` and nothing else: it registers itself and
opens a browser, you sign in to diskyard as usual (password or single
sign-on) and approve it as a viewer or an admin, and it gets its own token,
which it renews by itself. A viewer can connect apps too, as a viewer only.

diskyard has to know the address clients use, so set it in
`/etc/diskyard/config.json` and restart:

    "public_url": "https://diskyard.example.com"

With single sign-on configured, the address in `oidc.redirect_url` is used
when `public_url` is not set. Without either, OAuth is off and only keys
work. If diskyard is served below a path (`https://example.com/diskyard`),
use that as `public_url`, and have the proxy pass
`/.well-known/oauth-protected-resource/diskyard/...` and
`/.well-known/oauth-authorization-server/diskyard` to diskyard as well,
since clients look for those at the host's root.

An app's token works like a key with the role you gave it: changing shares
over MCP still needs an admin approval and `"mcp_allow_changes": true`. A
token for `/mcp` does not open the HTTP API, and no token can manage keys or
approve other apps. See and disconnect connected apps in the web UI, or:

    diskyard oauth list
    diskyard oauth revoke ID                      # its tokens stop now

An approval lasts at most a year: after 365 days the app must be approved
again, however often it was used. Changing the admin password with
`diskyard passwd` disconnects the apps approved by signing in with the
password. For single sign-on users diskyard cannot see changes at the
provider: removing someone from the admin or viewer group does not
disconnect the apps they approved, which keep working until their year is
up or someone disconnects them (`diskyard oauth list` shows who approved
each; `diskyard oauth revoke ID`).

## Backup status

Add a `backups` list to `/etc/diskyard/config.json` and restart diskyard.
Passwords and keys go in a file only root can read (`chmod 600`), as
`NAME=VALUE` lines, never in the config itself.

    "backups": [
      { "name": "offsite", "kind": "restic", "repository": "s3:s3.example.com/bucket",
        "env_file": "/etc/diskyard/offsite.env", "max_age_hours": 48 },
      { "name": "local", "kind": "borg", "repository": "/srv/borg" },
      { "name": "pbs", "kind": "pbs", "repository": "backup@pbs@pbs.example.com:store",
        "env_file": "/etc/diskyard/pbs.env", "backup_id": "host/nas" },
      { "name": "kopia", "kind": "kopia", "repository": "/etc/diskyard/kopia.config",
        "env_file": "/etc/diskyard/kopia.env" }
    ]

The env file holds what the tool itself reads: `RESTIC_PASSWORD` and the
storage keys for restic, `BORG_PASSPHRASE` for Borg, `KOPIA_PASSWORD` for Kopia,
`PBS_PASSWORD` and `PBS_FINGERPRINT` for Proxmox Backup Server. A backup is stale when its newest
snapshot is older than `max_age_hours` (36 by default).

The service checks backups from inside its sandbox, where root's home directory
is out of reach, so two things differ from running the tool by hand:

- An unencrypted Borg repository is refused until its env file has
  `BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes`. Encrypted ones need nothing.
- A Borg repository reached over SSH needs a key and a known-hosts file kept
  outside root's home, named in the env file:
  `BORG_RSH=ssh -i /etc/diskyard/borg_key -o UserKnownHostsFile=/etc/diskyard/known_hosts -o BatchMode=yes`
- A restic repository reached over SFTP takes its key from ssh's own config,
  so name the key and known-hosts file for that host in
  `/etc/ssh/ssh_config.d/`, again outside root's home.
- A Borg repository that uses a key file needs `BORG_KEY_FILE` pointing at an
  exported copy of the key (`borg key export`).
- A Borg repository that has moved is refused until the env file has
  `BORG_RELOCATED_REPO_ACCESS_IS_OK=yes` for one check; then remove the line.
- Kopia is read through a connection file of diskyard's own, so `repository`
  is that file's path, not the repository's address. Make it once:
  `kopia repository connect ... --config-file /etc/diskyard/kopia.config --readonly --no-persist-credentials`
- Proxmox Backup Server needs `PBS_FINGERPRINT` in the env file; a fingerprint
  accepted earlier at a prompt is not seen.

## Backup jobs

diskyard can run a restic backup itself. Add a `job` to a restic entry in the
`backups` list and restart diskyard:

    { "name": "offsite", "kind": "restic", "repository": "s3:s3.example.com/bucket",
      "env_file": "/etc/diskyard/offsite.env",
      "job": {
        "schedule": { "at": "02:30" },
        "tags": ["nightly"],
        "sources": [
          { "path": "/srv/documents", "require_content": true },
          { "lvm_snapshot": "vg0/vm-101-disk-0" },
          { "pull": "backup@192.0.2.20:/var/backups/db-*.sql.gz", "pick": "latest" }
        ],
        "excludes": ["*.tmp"],
        "retention": { "keep_daily": 7, "keep_weekly": 4, "keep_monthly": 6, "prune_on": "sun" },
        "verify": { "schedule": { "at": "12:00", "day_of_month": 1 },
                    "read_data_subset": "5%", "restore_sample": true },
        "heartbeat": { "kind": "gatus", "url_env": "GATUS_URL", "token_env": "GATUS_TOKEN",
                       "endpoint": "backups_offsite" }
      } }

What a source can be:

- `path`: a folder on this machine. With `require_content`, the run stops
  before backing anything up if the folder is empty or does not answer, so an
  unmounted disk is never recorded as "everything was deleted".
- `lvm_snapshot`: a thin volume. diskyard snapshots it, mounts the snapshot
  read-only, backs that up and removes it, also after a failed or stopped run.
- `pull`: a folder on another machine, copied here over SSH with rsync first.
  `"pick": "latest"` takes the newest match of a pattern.

`diskyard backup plan NAME` prints every step and the exact commands without
running anything. `diskyard backup run NAME` and `diskyard backup verify NAME`
run one by hand; the Backups page has the same two buttons, the history and
the log.

A job runs in its own systemd unit, not inside the web service, so a long
upload carries on when diskyard restarts. Install the units once (the
third runs the Backups page's SSH test, as root, so it uses root's keys):

    sudo cp packaging/diskyard-backup@.service packaging/diskyard-backup-verify@.service packaging/diskyard-backup-ssh@.service /etc/systemd/system/
    sudo systemctl daemon-reload

Things to know:

- A missed run is caught up once when diskyard starts again.
- The heartbeat address and token are named by variable in the env file, never
  written in the config. The env file may use `export NAME=value` lines, and
  values in single or double quotes as a shell reads them; a double-quoted
  value a shell would expand (`$VAR`, `$(...)`, backticks) is refused, so put
  such a value in single quotes. A value without quotes is taken literally.
- restic's exit code 3 (some files could not be read) is shown as a warning
  and reported as a failure; the snapshot is kept.
- The verify step checks the repository and restores one random file as a
  test, then removes it.
- To take over an existing repository without breaking its history, keep the
  same `host`, `tags` and paths: `mount` on a snapshot source and `into` on a
  pull source set where they appear.
- Only restic jobs for now, and LVM snapshots need thin volumes.

## Datasets, limits and snapshots

A new folder can be made as a ZFS dataset (inside a dataset's own folder) or
a Btrfs subvolume, from the page, `diskyard folder add PATH --as dataset
--limit 500G`, or MCP. A dataset's limit is its `refquota`: it caps the
share's own files, and snapshots do not count against it. A subvolume can
have a limit only when Btrfs quotas are already on; diskyard never turns
them on. An existing folder is never converted, and deleting a share never
deletes its dataset or subvolume.

Snapshots are scheduled per share in the config and run by
`diskyard-snapshot@.service`:

    "snapshots": [
      { "share": "media", "keep": { "hourly": 24, "daily": 7, "weekly": 4, "monthly": 6 },
        "at": "00:00", "weekday": "sun", "day_of_month": 1 }
    ]

diskyard names its snapshots `diskyard-<period>_<UTC time>` and only ever
deletes its own; snapshots taken by hand (`diskyard snapshot take SHARE`)
are kept until deleted by hand, and other tools' snapshots are shown but
never touched. On Btrfs the snapshots are read-only subvolumes in
`.snapshots` inside the share's folder. Turn on Previous Versions
(`--previous-versions`) to see them in Windows, and "let NFS clients browse
snapshots" (`--nfs-snapshots`) to reach them under an NFS mount in
`.zfs/snapshot` (the export gets `crossmnt`); on Btrfs, NFS clients see
`.snapshots` either way. Snapshots are read-only to every client.

## Alerts

Add an `alerts` block and restart. A webhook address usually carries a token,
so it lives in a root-only file too.

    "alerts": {
      "webhooks": [
        { "name": "phone", "format": "ntfy", "url_file": "/etc/diskyard/ntfy.url" }
      ],
      "email": { "host": "smtp.example.com", "from": "nas@example.com",
                 "to": ["you@example.com"], "username": "nas@example.com",
                 "password_file": "/etc/diskyard/smtp.pass" },
      "remind_hours": 24
    }

`format` is `ntfy`, `discord`, `slack`, `gotify`, `pushover`, `telegram`,
`apprise` or `json`; `packaging/config.alerts.example.json` shows the fields
each one takes. diskyard tells you once when
a problem starts, again every `remind_hours` while it lasts, and once when it
clears. `diskyard alerts test` sends a test message to every destination.
Browsers with notifications turned on (see "Notifications on your phone")
get the same alerts, with or without an `alerts` block.

## Monitoring

diskyard answers two questions for the monitoring you already run. Both need
a key; make one that can read nothing else:

    diskyard key add monitoring --role monitor

- `GET /api/health` says `ok`, `degraded` or `failed`, with the problems in
  words. Add `?strict=1` and it answers 503 unless everything is ok, which is
  all a plain HTTP check needs.
- `GET /metrics` is for Prometheus: health, backups, jobs, pools, disks,
  shares and connected clients, all named `diskyard_...`.

Prometheus:

    scrape_configs:
      - job_name: diskyard
        scheme: https
        authorization: { credentials: dy_your_monitor_key }
        static_configs: [{ targets: ["nas.example.com"] }]

Gatus, asking diskyard:

    endpoints:
      - name: diskyard
        url: https://nas.example.com/api/health?strict=1
        headers: { Authorization: Bearer dy_your_monitor_key }
        conditions: ["[STATUS] == 200"]

Uptime Kuma: an "HTTP(s)" monitor on the same address, with the header
`Authorization: Bearer dy_your_monitor_key`.

diskyard can also report in by itself, so that a diskyard that has stopped
shows up as a missed check. Add a `heartbeat` block and restart:

    "heartbeat": { "kind": "gatus", "url_file": "/etc/diskyard/heartbeat.url",
                   "token_file": "/etc/diskyard/heartbeat.token",
                   "endpoint": "core_diskyard", "interval_minutes": 5 }

`kind` is `gatus` (an external endpoint), `uptime-kuma` (a Push monitor) or
`healthchecks` (Healthchecks.io or your own). The address goes in a file only
root can read. It reports a failure when something is failed; set
`"fail_on_degraded": true` to count warnings too. Plain `http` is accepted
only to a private IP address written as the address itself; use `https` for a
host name.

## People who may only look

With single sign-on, `viewer_groups`, `viewer_emails` or `viewer_subjects` in
the `oidc` block let people see everything and change nothing.

## Develop

    make dev      # http://127.0.0.1:8480 against a fake host in .dev/run; password "dev-password"
    make ui       # rebuild the web UI (Svelte, in ui/) into internal/web/static
    make test     # unit tests
    make vet lint
    make integration   # real Samba on three distributions, in containers

Dev mode runs no system command and touches nothing outside `.dev/`. For UI
work, `npm run dev` in `ui/` serves it with hot reload against `make dev`.

## Roadmap

Not built yet, roughly in this order:

1. Packages (`.deb` and Arch) and tagged releases with built binaries.
2. HTTPS without a reverse proxy, from a certificate file.
3. Routine operations: start a scrub or a check from the page, with history.
4. Btrfs and LVM in the storage view.
5. Restore a share from a snapshot (roll back, or copy a folder back).

diskyard reports on backups; it does not schedule or run them, and that will
not change. The reasoning behind each decision is in [DESIGN.md](DESIGN.md).

## Licence

Apache-2.0. See `LICENSE`.
