# Datasets, size limits and snapshots

Recipes: `snapshots`, `snapshots-phone`, `snapshot-switches`, `new-dataset`,
`new-dataset-phone` in `../all`. All run against the demo, whose `media` share
is a ZFS dataset with a limit, a schedule and snapshots, whose `archive` share
is a Btrfs subvolume with quotas off, and whose other shares are plain folders.

## What to look for

- **Shares list.** A share whose folder is a dataset or subvolume has a line
  such as `2.6 TB used of 4.4 TB, 41 snapshots`. A plain folder has none.
- **Editor, existing share.** Under Folder, a box says what the folder is on
  disk, how full it is, and its snapshots. `Change limit` / `Set a limit`
  appears only when `canSetLimit`; otherwise the server's reason is shown.
  The limit is saved on its own (`PUT shares/{name}/limit`), not with the
  share, and the box says so.
- **Snapshots dialog.** `See snapshots` opens it. `Take a snapshot now` makes
  one marked `Taken by hand`. Only snapshots diskyard made have Delete; one
  something else made shows its name instead. `Scheduled runs and log` is a
  closed `<details>`: open it with
  `js=document.querySelectorAll('dialog.joblog details').forEach(d=>d.open=true)`.
  Snapshot times move with the clock, so recipes click the first Delete by
  selector instead of by name.
- **Switches.** `Show snapshots as Previous Versions` (SMB) and `Let NFS
  clients browse snapshots` (NFS). On a plain folder they are disabled and
  carry the server's reason. On ZFS the NFS switch warns that clients can
  enter other filesystems mounted inside the folder.
- **New folder.** A folder that does not exist yet is made when the share is saved; there is no separate button. On a new share the folder follows the name until a folder is typed. When the server offers more than a plain folder, a radio group lists the kinds, with the one that can hold snapshots chosen, and a kind that can have a limit adds `Size limit in GB`.
  more than a plain folder, `Make it as` appears; a kind that can have a limit
  adds `Size limit in GB`.

## Not provable here

The demo's snapshots are invented. Real ZFS and Btrfs behaviour, Previous
Versions in Windows and snapshots over a real NFS mount are the real-machine
trial's job (`test/snapshot-trial.sh`).
