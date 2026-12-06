# Files and drift

diskyard writes two files and tells the truth about them: whether Samba is actually reading its file, and whether the files on disk still match the saved shares.

## Sub-features

- `files-view` the `Files` tab lists status checks and shows both files as they should be.
- `files-include` when the main Samba config lacks the include line, a notice gives the exact line.
- `files-drift` a file changed behind diskyard's back is reported, naming the file.
- `files-rewrite` `Write the files again` puts the saved shares back on disk.

## How to get to it (user POV)

- The `Files` tab in the header.
- The sync indicator at the right of the header on every page.
- Notices appear above the page content on every tab.

## Driving it with verify

Preconditions:

- Baseline, plus the `scans` share from [Shares](./shares.md).

- **View.** Run `verify browser --run files signin 'click=button|Files' 'see=Both files on the server match the saved shares' 'see=[scans]' shot=files aria=files`.
- **Include line missing.** In the same state: `verify browser --run files-include signin 'see=Samba is not reading these shares yet.' 'see=include = ' shot=include`. Then add the line by hand, as the notice says, with `printf 'include = %s/etc/samba/diskyard.conf\n' "$HOST" >> "$HOST/etc/samba/smb.conf"` and run `verify browser --run files-include signin 'gone=Samba is not reading these shares yet.' shot=included`.
- **Drift.** Change the generated file behind its back: `echo '# edited by hand' >> "$HOST/etc/samba/diskyard.conf"`. Run `verify browser --run files-drift signin 'see=The files on the server differ from the saved shares.' 'see=diskyard.conf' shot=drift`.
- **Write again.** Run `verify browser --run files-drift signin 'click=button|Write the files again' 'see=Wrote the files again' 'gone=The files on the server differ' shot=rewritten`. `verify state files-drift` shows the file without the hand-added line and the revision unchanged; `steps.log` has `POST /api/apply -> 200`.

## Gotchas

- Editing files under `$HOST` is the user's "someone edited it by hand" path and is the only time a recipe touches the fake host directly. Never edit `state.json`.
- The include notice only appears while at least one share uses SMB.
- Service status on the fake host always reads as running; whether real units are found is covered by the unit tests and the integration run, not here.
- Status is read when a page loads. After changing a file by hand, start a new `verify browser` run (which reloads) rather than expecting an open page to notice.
