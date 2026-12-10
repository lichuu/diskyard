# Folder permissions

Who may open a folder inside a share root: its owner, its group, everyone else and its access lists, read in words and changed from the Files page or a share's editor, for the folder alone or for everything inside it.

## Sub-features

- `perms-view` the Files page's folder list, and the dialog: owner, group, named entries and everyone else in words, the mode in small print, setgid as "new files take this folder's group", what new files inherit, the share's own settings in one sentence each.
- `perms-change` adding someone to the access list, previewed in words; "Make the same change to everything inside" with its count and the warning that it cannot be undone as a whole; the run's outcome; the change seen on a folder inside; the Activity line with the before and after.
- `perms-refused` a share root has no change, and root, a typed number, a folder outside the share roots, a path with `..` and a stale version are refused by the API (422, 409).
- `perms-share` the way in from a share's editor, under "File ownership and permissions".
- `perms-look-*` the folder list and the dialog at 1360, 951, 669 and 390 px, light and dark, with `look=` at each step.
- `perms-help` the "Folder permissions" help page.
- `perms-links-made` makes a folder `Linked-PID` in scans through the API, then on the demo's own disk a file in it with a second name outside it (a hard link), a file nobody may open, and a symbolic link.
- `perms-links-*` (1360, 951, 669 and 390 px, light and dark) the preview of a change to everything inside that folder: "1 file has another name somewhere else on this disk (hard links) and is left as it is.", "1 entry inside could not be looked at", the "Also change files with another name elsewhere" checkbox, and the lists of what is not changed, the hard links and what is left as it is, with `look=` at each.
- `perms-links-on` with the checkbox ticked the preview says they are "changed under every name, also where that is outside this folder".
- `perms-links-done`, `perms-links-done-phone` the run: "Done, except for what could not be changed", with "Not changed (1)" naming the locked file and "Hard links left as they are (1)"; reopening the dialog shows the last run.

## How to get to it (user POV)

- `Files` (under `More` on a phone), the `Folders` part at the bottom: press a folder's name to go in, `Permissions` on a row, or the `Permissions` button beside the current folder's path.
- In a share's editor, open "File ownership and permissions" and press `Folder permissions` (shown for a saved share whose folder is unchanged).
- `Help`, then `Folder permissions`.

## Driving it with verify

Preconditions: `verify launch demo`, so the sample folders have their permissions (documents: alice and group family, bob reads, with inherited entries; scans: scanner and group users, alice reads; documents/Taxes, documents/Letters and scans/Inbox inside). Every run starts with `'click=button|Open the demo'` instead of `signin`.

- **Read.** `verify browser --run perms-view 'click=button|Open the demo' 'click=button|Files' 'click=button|documents' 'click=button|Permissions of this folder' 'see=Owner alice' 'see=Share documents uses Windows permissions' shot=dialog aria=dialog`.
- **Change everything inside.** In the dialog: `'select=Add to the access list|scanner' 'click=button|Add' 'see=scanner will be able to read here.' 'toggle=Make the same change to everything inside' 'see=This cannot be undone as a whole' 'click=button|Change this and everything inside' 'see=Done: 2 of 2 files and folders looked at, 2 changed.'`. Then `Permissions of Taxes` shows a `Remove scanner` button, and `goto=activity` shows "changed the permissions of /mnt/documents" with the before and after.
- **Hard links, failures, skips.** After `perms-links-made`, the shell finds the demo's directory as `${TMPDIR:-/tmp}/diskyard-demo-*/mnt/scans/Linked-PID` (the name is the recipe's own, so another demo running beside it is never touched) and makes `2026/invoice.pdf` with a hard link to it beside the folder, `locked.txt` with mode 000, and `etc-link` pointing at `/etc`. In the dialog: `'select=Everyone else may|Nothing' 'toggle=Make the same change to everything inside' 'see=is left as it is.' 'see=Also change files with another name elsewhere'`, then `Change this and everything inside` and `'see=Not changed (1)'`.
- **Refusals.** From the page's own session, `fetch` the preview with `/mnt`, `owner: 'root'`, a grant to `1000`, `/etc` and `/mnt/documents/../../etc`: each 422. A PUT with a made-up `version` is 409.
- **All of it**: the block under "Folder permissions" in `all`.

## Gotchas

- The demo pretends: owners, groups, modes and lists are recorded in the fake host's `owners.json`, and a mode is also applied to the real directory with the owner's bits kept open. A demo reset puts the sample permissions back and empties documents and scans.
- A change to everything inside runs in the background on a server; in the demo it finishes before the first poll, so the Stop button is proved by the unit tests (`TestStopEverythingInside`), not here.
- Who the share allows but the folder does not let in is warned about only for plain private shares. The demo's documents share uses Windows permissions and scans forces a group, so their dialogs show the share notes and no such warning; the unit tests (`TestFolderPermissionsView`, `TestReachWarnings`) cover the warning.
- The demo runs as you, not root, so `locked.txt` (mode 000) really cannot be opened: that is the failure the run lists. A viewer never sees these names; that, and the MCP tool, are proved by `TestFolderPermsHideFileNamesFromViewers` and `TestGetFolderPermissionsNamesNoFiles`, since the demo signs everyone in as admin.
- Dev mode fakes the system: this proves the page, the API, the words and the walk over the fake host, not what a real kernel, ZFS or Samba does with the lists. That is `test/integration.sh` (getfacl and setfacl) and the trial.
