# Datasets, size limits and snapshots

Recipes: `snapshots`, `snapshots-phone`, `snapshot-switches`, `new-dataset`,
`new-dataset-phone`, and for restoring `snapshot-browse` (with `-wide`,
`-fold`, `-phone`, `-narrow`), `snapshot-restore`, `snapshot-restore-beside`,
`snapshot-refused` and `snapshot-viewer` in `../all`. All but the last run
against the demo, whose `media` share is a ZFS dataset with a limit, a
schedule and snapshots, whose `archive` share is a Btrfs subvolume with quotas
off, and whose other shares are plain folders. `snapshot-viewer` runs on the
plain dev instance, because the demo makes no API keys.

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

- **Browsing a snapshot.** Each snapshot row has Browse (admins only) beside
  Delete; recipes click the first one by selector. Browsing replaces the list
  with breadcrumbs (`All snapshots`, the share, its folders) and `As it was
  ... Read-only.` The demo's media snapshots hold `Films/` (`Holiday
  2025.mkv`, and `Wedding.mkv`, deleted since), `Music/` and `Notes.txt`
  (changed since); archive's hold `Garden shed/`, `Kitchen 2024/` and
  `report.docx` (changed since). A folder name is a button that opens it.
- **Restoring.** Each row has `Restore NAME` (its accessible name). The
  confirm says `NAME from <day> <time> will be put back in FOLDER. Nothing
  that is there now is changed.` and its button is `Restore`. The result comes
  as a message and stays above the list as `Last restore, ...`: `Put
  Wedding.mkv back in Films.` for a free name, `... as Notes (from YYYY-MM-DD
  HH-MM).txt, beside the one there now.` when the name is taken. The demo
  allows 20 restores per share until its reset. While one runs, its row says
  `Restoring…` and the other Restore buttons are off.
- **Refused.** A path with `..`, an absolute path, an empty one (the whole
  share) and the snapshot folder itself get 422 from
  `POST shares/{name}/snapshots/{snapshot}/restore`; a viewer gets 403 from it
  and from both GETs.

## Not provable here

The demo's snapshots are invented, and its restore is a copy in Go, not cp.
Real ZFS and Btrfs behaviour, cp keeping owner, times and Windows ACLs, a
link swapped in on a real filesystem, Previous Versions in Windows and
snapshots over a real NFS mount are the real-machine trial's job
(`test/snapshot-trial.sh`); `go test ./internal/system` runs the real cp
against a temporary folder.
