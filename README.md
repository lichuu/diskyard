# diskyard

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
- Per share: a recycle bin for files deleted over SMB.
- Storage: disks and their health (SMART), and ZFS, mdadm, SnapRAID and
  mergerfs pools, with what is wrong said in a sentence.
- Backups: whether your restic, Borg or Proxmox Backup Server backups are
  recent, and which shares they cover. It reports; it does not run them.
- Who is connected over SMB and NFS right now.
- Alerts by ntfy, Discord, Slack, any webhook or email.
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
    install -m 0644 packaging/diskyard.service /etc/systemd/system/
    systemctl enable --now diskyard

It listens on `127.0.0.1:8480`. Put a TLS reverse proxy in front and pass the
`Host` header through. Shares may only live under the `share_roots` in the
config (`/mnt` and `/srv` by default); see `packaging/config.example.json`.

Over HTTPS the page can be installed as an app from the browser.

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
`ReadWritePaths` in the unit to match. It has not yet had much use on real hosts;
if a tool fails under it with a permission error, that is a bug worth reporting.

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

## Backup status

Add a `backups` list to `/etc/diskyard/config.json` and restart diskyard.
Passwords and keys go in a file only root can read (`chmod 600`), as
`NAME=VALUE` lines, never in the config itself.

    "backups": [
      { "name": "offsite", "kind": "restic", "repository": "s3:s3.example.com/bucket",
        "env_file": "/etc/diskyard/offsite.env", "max_age_hours": 48 },
      { "name": "local", "kind": "borg", "repository": "/srv/borg" },
      { "name": "pbs", "kind": "pbs", "repository": "backup@pbs@pbs.example.com:store",
        "env_file": "/etc/diskyard/pbs.env", "backup_id": "host/nas" }
    ]

The env file holds what the tool itself reads: `RESTIC_PASSWORD` and the
storage keys for restic, `BORG_PASSPHRASE` for Borg, `PBS_PASSWORD` and
`PBS_FINGERPRINT` for Proxmox Backup Server. A backup is stale when its newest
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
- Proxmox Backup Server needs `PBS_FINGERPRINT` in the env file; a fingerprint
  accepted earlier at a prompt is not seen.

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

`format` is `ntfy`, `discord`, `slack` or `json`. diskyard tells you once when
a problem starts, again every `remind_hours` while it lasts, and once when it
clears. `diskyard alerts test` sends a test message to every destination.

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

diskyard reports on backups; it does not schedule or run them, and that will
not change. The reasoning behind each decision is in [DESIGN.md](DESIGN.md).

## Licence

Apache-2.0. See `LICENSE`.
