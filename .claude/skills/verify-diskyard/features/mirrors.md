# Cloud mirrors

A cloud mirror keeps a copy of one folder at a cloud provider with rclone, on a schedule; it is not a backup and the page says so. The "Cloud mirrors" section sits under the backups on the Backups page, with a card per mirror (Run now, Check what would change, Stop while running, Edit and Remove for one set on the page, History and log) and a "Cloud storage" list of remotes: B2 and S3 set on the page (keys typed once, never shown) and root's `rclone config` remotes. A new mirror is a copy; switching it to a mirror needs a check of what it would delete, read and ticked. Before every run a missing, linked, empty or unmounted folder is refused, and a mirror-mode run stops at its delete limit until an admin allows the deletions once. Viewers see the cards and no buttons, and every changing route answers them 403. On the fake host rclone is `fake/rclone-remotes.txt` plus one folder per remote under `fake/rclone/`; runs happen in the server process.

## Sub-features

- `mirror-config` three config-file mirrors, "Not run yet"; Run now and Stop on photos-offsite ("Run stopped"), then a full run: 12 new, and the old file at the far side is still there (copy never deletes).
- `mirror-guard` empty-offsite refused because `/mnt/empty` is empty; scans-mirror (limit 1) stops at the limit with "Allow 3 deletions and run", the confirmation, and the allowed run deleting the other 2.
- `mirror-check` "Check what would change" on scans-mirror: "Nothing would change".
- `mirror-add` share `documents`, B2 storage `b2` added with two keys, a page mirror `docs-offsite` to `b2:bucket/docs` (Mirror mode off for a new one), its run (2 new), the keys in no API answer or audit line, and `b2` refused removal while in use.
- `mirror-switch` Edit, Mirror, "Check what would change as a mirror", the list naming `old-draft.txt`, Save refused until the box is ticked, then saved and a run that deletes 1 file.
- `mirror-look-fold-wide`, `mirror-look-fold-open`, `mirror-look-phone` cards, storage, history, the mirror form and the storage form at 951, 669 and 390 px in dark (`look=` on each).
- `mirror-viewer` no Run now and no Cloud storage; 403 from the settings read, the log, run, check, stop, the remotes refresh and both removals; no file names in the checks.
- `mirror-no-rclone` with `fake/rclone-remotes.txt` moved away: the "rclone is not installed" notice with the install commands, and Run now off.
- `mirror-help` the Cloud mirrors help page.
- `mirror-demo` the demo's healthy `documents-offsite`, and a change refused.

## How to get to it (user POV)

- `Backups` in the sidebar (on a phone, `More` then `Backups`), section "Cloud mirrors" below the backups.
- Adding: `Add a backup` (or the empty page's choices), then `Mirror a folder to cloud storage`.
- Storage: open "Cloud storage" at the end of the section; `Add B2 or S3 storage`, `Edit NAME`, `Remove NAME`, `Look again`.
- Help: Help, "Cloud mirrors".

## Driving it with verify

Preconditions: the seed written by the block in `all` (remote `gdrive` in `fake/rclone-remotes.txt`, `mirrors.json` with photos-offsite, scans-mirror and empty-offsite, their folders, and old files under `fake/rclone/`), launched with `DISKYARD_VERIFY_SEED=<seed> DISKYARD_DEV_OIDC_VIEWER=1 verify launch`.

- **Run and stop.** `signin goto=backups 'click=button|Run now: photos-offsite' 'see=Running now' 'click=button|Stop: photos-offsite' 'see=Run stopped'`.
- **Delete guard.** `'click=button|Run now: scans-mirror' 'see=Allow 3 deletions and run' 'click=button|Allow 3 deletions and run' 'click=button|Allow and run' 'see=2 files deleted'`.
- **Storage.** `"js=document.querySelector('.mirror-storage summary').click()" 'click=button|Add B2 or S3 storage' 'fill=Name|b2' 'fill=Key ID|…' 'fill=Application key|…' 'click=button|Add storage'`.
- **Switch to mirror.** `'click=button|Edit docs-offsite' "js=document.querySelector('.mirror-form input[value=mirror]').click()" 'click=button|Check what would change as a mirror' 'see=I have read this'`, tick it with `js=`, then Save.

`all` runs every one of these in one block with its own seeded instance, and removes it.

## Gotchas

- Card buttons are named `Run now: NAME`, `Check what would change: NAME`, `Stop: NAME`, `History and log: NAME`; the visible text is shorter.
- The fake rclone copies at 400 ms a file on the dev server (700 ms in the demo), checks included, so a 12-file run outlasts one `see=`; the recipe waits on "Running now" and pauses before looking for the result.
- `see=old-draft.txt` can match the same name in a card's closed "Last check" details first; wait on the form's tick box text instead.
- A check of mirror mode stays good for a day; once one exists the edit form shows its list at once, with no "Check what would change as a mirror" button, so the switch recipe needs a fresh instance.
- The Mode radio buttons have long names; click them with `js=` on `input[value=mirror]`.
- A page mirror's folder must be a share's folder or inside one; config-file mirrors only need to be inside the share roots.
- This is dev mode: rclone is faked. Real rclone (copy, sync, `--max-delete`, `--dry-run`, an empty source) is `test/integration.sh`; the unit under systemd and a stop mid-run are `test/job-trial.sh`.
