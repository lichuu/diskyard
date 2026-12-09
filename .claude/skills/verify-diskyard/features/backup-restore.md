# Getting files back from a restic backup

An admin opens "Get files back" on a restic backup's card, picks a snapshot, walks its folders one level at a time and restores a file or a folder. What is restored goes into a private staging folder first and is then put in place without replacing anything: where the name is taken it lands beside it as "name (from backup YYYY-MM-DD HH-MM).ext". It goes back where it came from when that folder is in a share, or into a folder of a share the admin chooses. One restore per backup runs at a time, outside the web server (the `diskyard-backup-restore@` unit on a real install, a goroutine on the fake host); it can be stopped, and a stopped or failed restore leaves nothing behind. Borg, Kopia and Proxmox Backup Server cards say diskyard does not do this and link to the by-hand commands in Help. Viewers see no button, and every route answers them 403.

## Sub-features

- `backup-files` makes share `media` at `/mnt/media`, then: the Borg card's line, the snapshot list (time, host, paths, tags), browsing to `/mnt/media`, a name with a newline shown as `new?line.txt`, restoring `Notes.txt` (which exists) beside the live one, and no staging folder left in the share.
- `backup-files-wide`, `backup-files-fold`, `backup-files-phone` the list and a folder at 951, 669 and 390 px, in dark on the wide and phone runs.
- `backup-restore-choose` "Choose a folder", a new folder made in the folder picker, a folder restored into it, "Back to where it came from", and `/srv/documents`, which is in no share: the Restore buttons are off until a folder is chosen.
- `backup-restore-stop` restoring a 41-item folder on a phone, the progress, Stop and its confirmation, "Nothing was put in place.", and neither the folder nor a staging folder in the share afterwards.
- `backup-restore-refused` the API refuses with 422 a whole backup (`/`), `..`, a relative path, a destination outside the share roots or at a share root's parent, a path in no share, a snapshot id that looks like a flag, and a Borg backup.
- `backup-restore-viewer` a viewer sees the backups, no "Get files back", and 403 from the three GET and two POST routes.

## How to get to it (user POV)

- `Backups` in the sidebar (on a phone, `More` then `Backups`), then `Get files back` on a restic backup's card. The dialog is "Get files back from NAME"; `Open` on a snapshot shows its top folder, and the crumbs go back up or to "All snapshots".
- `Restore` on a row asks first and says where it will go; the restore under way shows at the top of the dialog with `Stop`.
- Help: the Backups page, section "Getting files back".

## Driving it with verify

Preconditions: a seed directory with `backups.json` (`offsite`, restic, and `local`, Borg), `fake/restic-offsite.json` (a copy of `internal/backup/testdata/restic_snapshots.json`), the backup's pretend tree under `fake/restic-offsite.files/` (absolute paths below it: `mnt/media/...`, `srv/documents/...`) and a live `mnt/media/Notes.txt`, launched with `DISKYARD_VERIFY_SEED=<seed> DISKYARD_DEV_OIDC_VIEWER=1 verify launch`.

- **Open and browse.** `signin goto=backups 'click=button|Get files back from offsite' 'see=How getting files back works' "js=document.querySelector('dialog.joblog .bsnaps .act .btn').click()" 'see=Read-only.' 'click=button|mnt' 'click=button|media' 'see=Restores go to /mnt/media, where they came from.'`.
- **Restore beside.** `'click=button|Restore Notes.txt' 'see=Nothing that is there now is changed.' 'click=button|Restore' 'see=as Notes (from backup'`.
- **Choose a folder.** `'click=button|Choose a folder' 'fill=New folder here|restored' 'click=button|Create and use' 'see=Restores go to /mnt/media/restored.'`.
- **Stop.** `'click=button|Restore Photos 2019' 'click=button|Restore' 'see=of 41 items' 'click=button|Stop' 'click=button|Stop the restore' 'see=Nothing was put in place.'`.
- **No leftovers.** `true=` a fetch of `api/folders?path=/mnt/media` with no entry starting `.diskyard-restore`.

`all` runs every one of these in one block with its own seeded instance, and removes it.

## Gotchas

- The fake restic restores at a pace of one item per 500 ms on the dev and demo servers, so a 41-item folder is slow enough to stop; a test that needs it fast sets the pace itself.
- `Open` buttons share one accessible name shape ("Open the snapshot from ..."), so the recipe clicks the first one with `js=` after `see=How getting files back works` has proved the list loaded.
- `see=nas.example.com` matches text hidden in the card's closed details first; wait on a snapshot's short id (`7d2c9e4f`) instead.
- After `click=` on a folder, wait on a name inside it (`see=report.odt`) before a `true=` check: `true=` runs once and does not wait.
- `/mnt/media/Films` does not exist on the fake host, so restoring inside it has no default folder; choose one at the `/mnt/media` level.
- Only one restore per backup runs; a recipe that leaves one running makes the next "Restore" answer "already running". Each restore in the block finishes or is stopped before the next run starts.
- This is dev mode: restic is faked. The real restore, the unit and the journal are proved by `test/backup_restore_integration_test.go` and `test/job-trial.sh`, not here.
