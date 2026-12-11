# diskyard verification map

The maintained recipes for proving diskyard's user-facing behaviour. Read this
first, then the matching feature file.

## Baseline preconditions

- `verify launch` has run in this session and `verify doctor` exits 0.
- The instance is at `http://127.0.0.1:8482`, password `verify-password`.
- The fake host is fresh: no shares, no users. `HOST` below means the absolute
  path of `.dev/verify/host` (`HOST=$PWD/.dev/verify/host` from the repo root).
- Never drive an instance this skill did not start, and never a real install.

## Driving conventions

- `verify` is short for `.claude/skills/verify-diskyard/verify`.
- Every `verify browser` run is a new browser session and starts with `signin`.
- Handles are ARIA roles and exact accessible names.
- Server state carries over between runs. A recipe that needs a user or a
  share says so; create it through the UI as the users and shares recipes do.
- To return to the baseline, run `verify cleanup` and `verify launch`.

## Proof and skip reporting

- Capture the action and the result: a `shot=` and `aria=` after the
  confirming text, not only a final screenshot.
- For anything that changes shares or users, add `verify state <run>` and check
  both `state.json` and the generated file.
- `steps.log` lists the API calls; a mutation proof shows its call with a 2xx.
- This is dev mode: system commands are faked. Do not report real Samba or NFS
  behaviour as verified from here.
- If a step cannot be reached, report the step and what was on screen
  (`failure.png`); do not substitute an API call.

## Feature entry contract

Each feature file has an H1, one paragraph, then exactly these H2s in order:
`Sub-features`, `How to get to it (user POV)`, `Driving it with verify`,
`Gotchas`.

## Features

- [Sign in](./sign-in.md) - wrong password, right password, sign out.
- [Shares](./shares.md) - create, the live "What gets written" preview, edit access, delete.
- [Share users](./users.md) - add, change password, delete, refusal while a share lists the user.
- [Files and drift](./files.md) - the Files page, the missing include line notice, hand-edited files and "Rewrite files".
- [Folder permissions](./folder-permissions.md) - who may open a folder, in words; changing it for the folder or everything inside; refusals; the way in from a share; the help page.
- [Installed app](./installed-app.md) - the web app manifest, and opening while the server cannot be reached.
- [Import, Samba settings, connected people, Test SSH](./import-and-samba.md) - taking over hand-written shares, extra Samba settings, the change log, cutting people off on save.
- [Datasets, size limits and snapshots](./snapshots.md) - what a share's folder is on disk, limits, taking and deleting snapshots, showing them to SMB and NFS clients.
- [Where alerts go](./alerts-setup.md) - destinations and the heartbeat set on the Alerts page: add, edit keeping the secret, test, delete, read-only from the config file, viewers, the demo.
- [Time Machine (beta)](./time-machine.md) - the switch, its cap and refusals, the tag on the row, whether Macs are told about the share.
- [Btrfs, LVM and disk guidance](./storage-guide.md) - Btrfs and LVM pools on the Storage page, the replace and add-a-disk steps, the "Disks and pools" help page.
- [LVM through the helper unit](./storage-lvm-reader.md) - a host whose physical volume the service can't see: the volume group read by diskyard-smart.service, and the note when its report is stale, missing or damaged.
- [Folders from other servers](./remote-folders.md) - SMB shares and NFS exports of other machines mounted here from the Storage page: add, a wrong password, edit keeping the password, a share on one, down and connected again, removal refused and done, the demo.
- [Backups and snapshot schedules](./backups-setup.md) - backups diskyard runs or watches, and share snapshot schedules, set on the page: add, test, edit keeping the password, refusals, the config file winning by name, viewers, the demo.
- [Performance](./performance.md) - the history charts: empty, seeded, the demo's two years, reading a moment with the keyboard, every size in both schemes.
- [Replication to another server](./replication.md) - a share's snapshots sent to another server or pool: set up with the far side's commands and its host key, first and incremental runs, stop and resume, a changed copy, a changed host key, an unreachable server, viewers, the demo.
- [Getting files back from a backup](./backup-restore.md) - a restic backup's snapshots and folders, restoring beside what is there or into a chosen folder, stopping, refusals, viewers.
- [Cloud mirrors](./mirrors.md) - a folder kept at cloud storage with rclone: config and page mirrors, B2/S3 storage with keys never shown, run, stop, check, the switch to mirror mode, the empty-folder and delete-limit guards, rclone missing, viewers, the demo.
- [Help](./help.md) - the docs/ pages inside the app: the list, a page, links between pages and from an empty section.
- [Share accounts](./share-accounts.md) - a person who signs in owns one share user: first password, the admin's view, link, unlink, claim at sign-in.
- [OAuth for MCP clients](./oauth.md) - a client registers, the person approves it in the browser (also after single sign-on), the client's token on /mcp, refresh and reuse.
