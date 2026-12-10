# Folders from other servers

An admin mounts another server's SMB share or NFS export at a folder here, from the "Folders from other servers" section at the bottom of the Storage page. diskyard writes a systemd mount unit (and an automount unit for "Connect when first used"), starts it, and reads the mount table back; a failure removes everything it wrote and says why in a sentence. The SMB password goes into a root-only file under `secrets/` and is write-only on the page. A folder that is not connected is a problem on the Storage page, on the Alerts page and beside any share on it. In dev mode `FakeRemotes` pretends the mounts (`remote-mounts.json` on the fake host); the demo seeds two folders, one down, and refuses every change.

## Sub-features

- `remote-demo` the demo's two folders, one connected and one not, the notice at the top, and the refusal "This demo connects to no other server".
- `remote-empty` the empty section on a fresh host, with "No problems found" above it.
- `remote-wrong` an SMB password with "wrong" in it: the server's words and the hint "refused the user name or password"; `remote-wrong-left` checks no unit, password file or folder stayed.
- `remote-add` an SMB folder with a sub-folder, read-only: the toast, the card, its settings sentence.
- `remote-edit` "Set" for the password, then read-write and "Connect when first used" saved without retyping it; `remote-password-kept` checks the password file still holds it and no other file of the fake host does.
- `remote-nfs-denied` an NFS export with "denied" in it: "does not let this server mount".
- `remote-nfs` the warning under "Allow running programs stored there", then an NFS folder added.
- `remote-share` a share on the NFS folder: the SMB "every file travels twice" warning, and NFS refused with the exports(5) reason.
- `remote-look-*` the section and the add (SMB and NFS) and edit dialogs at 1360, 951, 669 and 390 wide, light and dark.
- `remote-down`, `remote-down-phone` the folder going away: "Not connected" on its card, "Shared as media, which cannot be reached", the notice at the top of Storage, the note beside the share on the Shares page, and the alert.
- `remote-connect` Connect brings it back and the notice goes.
- `remote-in-use` Remove refused while share media is on it.
- `remote-remove` both removed once the share is gone; `remote-removed-left` checks no unit, password file or made folder stayed.
- `remote-help` the "Folders from other servers" Help page.

## How to get to it (user POV)

- `Storage` in the sidebar (on a phone, the bottom bar's `Storage`); the address is `#/storage`. The section is below Disks. An admin sees `Add a folder` beside its heading, and `Connect` (when not connected), `Edit <folder>` and `Remove <folder>` on each card.
- The Shares page shows "On <folder> from <server>, which is not connected" under a share whose folder is on a folder that is down.

## Driving it with verify

Preconditions: a fresh `verify launch` (share roots `/mnt` and `/srv`), or `verify launch demo` for `remote-demo`.

- **Add SMB.** `signin goto=storage 'click=button|Add a folder' 'fill=Server|nas.example.com' 'fill=Share|Photos' 'fill=Folder inside it|2024' 'fill=User|alice' 'fill=Password|good-pass' 'fill=Folder here|/mnt/photos-nas' 'toggle=Read-only' 'click=button|Add folder' 'see=Connected //nas.example.com/Photos/2024 at /mnt/photos-nas'`.
- **Fail.** The same with `fill=Password|wrong-pass` gives `see=nas.example.com refused the user name or password`.
- **Edit.** `'click=button|Edit /mnt/photos-nas' 'see=Set' 'toggle=Read-only' 'toggle=Connect when first used' 'click=button|Save' 'see=Connects when used'`.
- **NFS.** `'click=button|Add a folder' 'toggle=NFS export' 'fill=Server|192.0.2.10' 'fill=Export|/export/media' 'fill=Folder here|/mnt/media-nfs' 'click=button|Add folder' 'see=Connected 192.0.2.10:/export/media at /mnt/media-nfs'`.
- **Down.** Delete the folder's entry under `mounts` in `$HOST/remote-mounts.json`, then `goto=storage 'click=button|Check again' 'see=/mnt/media-nfs is not connected to 192.0.2.10'`.
- **Remove.** `'click=button|Remove /mnt/media-nfs' 'click=button|Remove' 'see=Removed /mnt/media-nfs'`.

`all` runs every one of these, in this order, at the end of its demo part, then on a fresh instance.

## Gotchas

- What fails on the fake host is fixed (see `internal/system/remote_fake.go`): a server whose first label is `offline`, an SMB password containing `wrong`, an SMB share named `missing`, an NFS export containing `denied`.
- The section reads a cached view. After changing `remote-mounts.json` by hand, press `Check again` on the Storage page before looking at the Shares page; the server's own look comes only once a minute.
- The checkboxes and radio buttons have short accessible names (`Read-only`, `Connect when first used`, `Allow running programs stored there`, `Windows or Samba share`, `NFS export`); their explanations are not part of the name.
- The folder IDs in the API carry systemd's escaping (`mnt-photos\x2dnas`), so a request for one encodes it (`mnt-photos%5Cx2dnas`).
- On the bare dev host the Disks part of the Storage page says the disks could not be listed (lsblk is not faked there); that is expected and not part of this feature.
