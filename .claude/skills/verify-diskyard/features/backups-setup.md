# Backups and snapshot schedules, set on the page

An admin adds, edits, tests and deletes backups on the Backups page. A backup is one diskyard runs (restic, on a schedule, with retention, a scheduled test and a heartbeat) or one something else runs and diskyard only watches (restic, Borg, Kopia, Proxmox Backup Server). An admin also turns a share's snapshot schedule on, changes it and turns it off, in the share editor and in "See snapshots". What is set there is kept in `settings.json` (sections `backups` and `snapshots`) and `secrets/`, never in the config file; passwords are write-only. A backup or schedule in the config file wins by name and is shown read-only. A viewer sees everything and can press Check now; the demo refuses every change.

## Sub-features

- `backups-add` the empty state's "Who runs it?" chooser, the four steps of a job, Test reading the repository with the typed password, and the added card with its schedule.
- `backups-edit` an edit keeps the password ("Set", Replace), changes the days, and Check now.
- `backups-watch` a watched Borg backup: the fields change with the kind (Proxmox Backup Server asks for a fingerprint), Test says why it could not read, add, delete.
- `backups-refused` an rclone repository is refused in words, and the typed password is not on the page.
- `backups-phone`, `backups-fold`, `backups-wide`, `backups-narrow` the page and the dialog at other sizes, light and dark.
- `backups-viewer` a viewer sees the backup and Check now, and no Add, Edit or Delete.
- `backups-no-leak` no typed password is found in any file of the fake host outside `secrets/`.
- `backups-config` a backup in the config file and a page entry of the same name: the page entry is "not in use" and can be deleted; the config one has Check now only.
- `backups-demo` the demo refuses with "This demo runs nothing and keeps no passwords".
- `snapshot-schedule` a new share on a ZFS dataset: turn the schedule on, a preset's sentence, Something else, save, the next run.
- `snapshot-schedule-dialog` the same schedule in "See snapshots", and turning it off.
- `snapshot-schedule-phone` the editor on a phone in dark mode.
- `snapshot-schedule-viewer` a viewer sees the sentence and no buttons.

## How to get to it (user POV)

- `Backups` in the sidebar (on a phone, `More` then `Backups`); the address is `#/backups`. With no backups an admin sees the chooser; otherwise `Add a backup` in the header opens it.
- A share's row opens the share editor; the snapshot schedule is under the snapshots line at the top. `See snapshots` there, then "Schedule and past runs", shows it again.

## Driving it with verify

Preconditions: a seed directory with `volumes.json` (datasets `tank` at `/mnt` and `tank/media` at `/mnt/media`) and `fake/restic-offsite.json` (a copy of `internal/backup/testdata/restic_snapshots.json`), launched with `DISKYARD_VERIFY_SEED=<seed> DISKYARD_DEV_OIDC_VIEWER=1 verify launch`. The fake restic answers for a page repository named `offsite` from that file; `fake/restic-<name>.json` is the pattern.

- **Add a job.** `signin goto=backups 'see=Who runs it?' 'click=button|diskyard runs it' 'fill=Name|offsite' 'fill=Repository|/srv/backup/offsite' 'fill=Repository password|secret-pw-1' 'click=button|Test' 'see=It could be read.' 'click=button|Next' 'fill=Folder 1|/mnt/media' 'click=button|Next' 'click=button|Next' 'click=button|Add backup' 'see=Added offsite' 'see=02:00 every day'`.
- **Edit.** `'click=button|Edit offsite' 'click=button|When' 'select=Back up: which days|Some days of the week' 'toggle=Sat' 'click=button|Save' 'see=02:00 at weekends'`.
- **Watched.** `'click=button|Add a backup' 'click=button|Something else runs it, diskyard watches' 'select=Kind|Borg' ...`; Test says "borg is not installed" in dev mode, which is the proof that the Test reads.
- **Refused.** A repository `rclone:remote:path` gives "set in the config file, since they can start other programs".
- **Schedule.** Create share `media` at `/mnt/media`, then in its editor `'click=button|Take snapshots on a schedule' 'click=radio|Something else' 'fill=Hourly: how many to keep|12' 'click=button|Save schedule' 'see=The next one is taken'`.
- **Config wins.** A second seed with `backups.json` = `[{"name":"nas","kind":"restic","repository":"/srv/backup/nas"}]`, `settings.json` with a page `nas`, and `fake/restic-nas.json`; `'see=nas, set on this page, is not in use' 'click=button|Delete nas set on this page' 'click=button|Delete' 'see=Deleted nas'`.
- **Demo.** `verify launch demo`, then add a watched backup and see "This demo runs nothing and keeps no passwords".

`all` runs every one of these and makes and removes both seeds.

## Gotchas

- A fake tool counts as installed only if some `fake/<tool>*.json` exists, so a page repository without its fake file reads "restic is not installed", not an empty list.
- The dev host's `backups.json` stands in for the config file's `backups` list, and `settings.json` sits at the fake host's root.
- A job's first run waits for its next scheduled time; nothing runs on save. Check now only reads the repository.
- The schedule's "See snapshots" history is inside a closed `<details>`; the recipe opens it with `js=` after `see=Getting a file back` so the dialog has loaded.
- A share on the fake host's root dataset or on plain ext4 cannot be scheduled; the editor then shows the reason instead of the buttons.
- `fill=` needs the exact accessible name: the keep counts are "Hourly: how many to keep", the day select is "Back up: which days".
