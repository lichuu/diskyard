# Importing from Unraid

Diskyard reads an Unraid flash drive's config folder (`ident.cfg`, `passwd`, `smbpasswd` and `shares/*.cfg`) and turns its shares into Diskyard shares, without retyping them.

## Before you start

1. Mount the Unraid data disks with **Mount read-only**, then **Mount read-write** when you are sure (see [Disks that already hold files](storage.md#disks-that-already-hold-files)). Mounting read-write writes to the disks: if you go back to Unraid, run a full parity check there.
2. If you want one folder over all data disks as on Unraid, create a [mergerfs pool](snapraid.md#create-a-pool) of them at `/mnt/user`. Add SnapRAID for parity.
3. Copy the flash drive's `config` folder to the server, or mount the flash drive.

## Import

In the console: **Shares → More → Import existing shares → Unraid**, then enter the config folder. Or from the command line:

```bash
sudo -u _diskyard diskyard import unraid --from /boot/config
sudo -u _diskyard diskyard import unraid --from /boot/config --apply --passwords-from /boot/config/smbpasswd
```

The first command only shows every share with its folder, SMB access, NFS clients, and anything that cannot be carried over. `--apply` imports.

- Shares land under `--root` (default `/mnt/user`). A share that lived only on the fast pool keeps its pool folder.
- An imported share is never more open than on Unraid. A share whose limits Diskyard cannot keep is refused until acknowledged with `--accept-dropped NAME`.
- `--only NAME` imports only the shares named.
- Share users are created first. They keep their passwords from the `smbpasswd`-format file of `--passwords-from` when it has them; the rest are listed, to set with `diskyard user passwd NAME`.

## Ownership of new files

Unraid writes share files as user 99 and group 100 (`users`), readable and writable by everyone, and containers often expect that. With `--keep-ownership` (**Keep Unraid ownership** in the console), new files over SMB get the same owner, group and modes (0666, folders 0777), whoever connects. Who may connect, read or write does not change, and files already there are left as they are.

Debian has no account with ID 99, so the import creates `unraid-nobody` (no password, no login, not a share user) only when confirmed with `--create-owner`. An existing account with ID 99 is used instead. Unraid's public and read-only NFS exports map every client to 99:100 either way, as they did on Unraid.

## What is not imported

The import reads shares and share users. Unraid's array, parity, cache settings, Docker containers and virtual machines are not carried over.
