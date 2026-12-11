# Replication to another server

An admin replicates a share whose folder is a ZFS dataset or Btrfs subvolume of its own: on the Backups page, `Add a backup` (or the empty page's choices) then `Replicate a share` opens a three-step form (what and where, when, set it up there). The last step shows diskyard's public key inside the exact commands to run on the far server, the host key's fingerprint to check, `Trust this server`, and `Test the connection`. Each replication is a card under the "Replication" heading (`#copies`) with its schedule, last run, how far the copy is behind and, while a run goes on, what is being sent; admins have `Run now` or `Stop`, `Edit`, `Remove` and `History and log`; viewers see the cards without buttons. A share's snapshot dialog has one line saying where it is replicated, with a link. On the fake host every command a run makes is played by `internal/repl/fake.go` from `replication.json`, through the real pipe and the real quoting, so these recipes drive the run's own code.

## Sub-features

- `repl-shares` makes shares media, photos, documents and scans on the seeded datasets.
- `repl-add` the section and the config file's `scans` card before anything is added; the form's three steps; the setup commands (`useradd`, `restrict ssh-ed25519 ...`, `zfs allow -u diskyard create,mount,receive tank/copies`); Test off until the server is trusted; trusting it; the test; saving.
- `repl-first` a first run (three snapshots: the two seeded and the one the run takes, since media has no snapshot schedule), an incremental run (one), the copy "Up to date", the history table and log, and the line on media's snapshots.
- `repl-stop-resume` a schedule of its own, a speed limit, pruning the copy (the allow set gains `destroy`), a run to a slow server with its progress, Stop, "Stopped while sending", and the next run "resumed".
- `repl-local` a copy on this server's other pool: no account, key or trust, `Check it`.
- `repl-diverged` the local copy written to (the `modified` flag set in `replication.json`): the run fails, says so, gives the two ways out and changes nothing.
- `repl-changed-key` backup.example.com answering with another host key: the run refuses to connect; Edit, `Set it up there` shows the warning with the old fingerprint; `Trust the new key` asks first; the next run works.
- `repl-unreachable` the config file's `scans`: no Edit or Remove, "In the config file, so it can’t be edited here.", and a run to an unreachable server failing with what to check.
- `repl-alerts` GET /api/health has `replication:documents:failed` and `replication:scans:failed`, and nothing for photos (stopped is not a problem).
- `repl-look-*` the list and the edit form's three steps at 951, 669, 390 and 320 px, light and dark.
- `repl-viewer` a viewer sees the cards, no buttons and no add choice, and gets 403 from every change route.
- `repl-remove` removing documents asks first, says the copy stays, and the card goes.
- `repl-help` the Help page Replication.
- `repl-demo` (in the demo block) the demo's healthy replication of media, Run now, the refusal to add one, and the line on media's snapshots.

## How to get to it (user POV)

- `Backups` in the sidebar (on a phone, `More` then `Backups`). With no backups yet, the page shows the three choices at once; otherwise `Add a backup` shows them. The cards are under the "Replication" heading.
- A share's editor, `See snapshots`: the line "Replicated to ..." under the snapshot count, or, for an admin, "Not replicated." with a link to the Backups page.
- Help: the page Replication, after Datasets, limits and snapshots.

## Driving it with verify

Preconditions: a seed directory with `volumes.json` (datasets `tank/media`, `tank/photos`, `tank/documents`, `tank/scans`), `replication.json` (far servers `backup.example.com` fast, `slow.example.com` at 128 KiB/s, `gone.example.com` unreachable, and this server's `tank2/copies`, each far parent dataset made) and `replications.json` (`scans` to `gone.example.com`), launched with `DISKYARD_VERIFY_SEED=<seed> DISKYARD_DEV_OIDC_VIEWER=1 verify launch`.

- **Add.** `signin goto=backups 'click=button|Replicate a share' 'select=Share|media (ZFS tank/media)' 'fill=Server|backup.example.com' 'fill=Dataset there|tank/copies/media' 'click=button|Next' 'click=button|Next' 'click=button|Trust this server' 'click=button|Test the connection' 'see=is there' 'click=button|Replicate'`.
- **Run, stop, look.** Buttons are named `Run now: replication of SHARE`, `Stop: replication of SHARE`, `Edit: replication of SHARE`, `Remove: replication of SHARE`; each card is a region named `Replication of SHARE`.
- **Break it.** Edit `$HOST/replication.json` while the instance runs (the recipes use `node -e`): `modified: true` on a far dataset, or another `hostKey` on a server. The fake reads the file on every command.
- **Alerts.** `true=` a fetch of `api/health` and a look for `replication:SHARE:failed`.

`all` runs every one of these in one block with its own seeded instance, and removes it.

## Gotchas

- A share with no snapshot schedule takes a snapshot at the start of each run, and the run removes the one it took before once the copy has a newer one. So media shows three snapshots after its first run, and still three after its second.
- A far server in `replication.json` without a `hostKey` gets one the first time it is asked for it; leave it out of a seed. One with `unreachable: true` never answers.
- A far server's parent dataset (`tank/copies`) must be in the seed: the test looks for it, and the receive needs it.
- The slow server sends the 24 MiB full stream at 128 KiB/s, so a run there takes minutes; the recipe stops it twice, and a recipe that left it running would block the next Run now.
- The section heading is just "Replication", which `see=` would also find in card names and toasts; the recipes check `#copies` with `true=` instead.
- `look=` on the add form runs before the share list has loaded unless a `see=` or `select=` comes first.
- This is dev mode: ssh, zfs and btrfs are faked. Real SSH (a trusted key, an unknown key refused, a changed key refused, hostile names surviving the far side's shell) is proved by `test/integration.sh`; real ZFS and Btrfs sends by the steps in `test/snapshot-trial.sh`, which only the real-machine trial runs.
