# Time Machine (beta)

A share can be a place where Macs back themselves up with Time Machine.
This is a beta: it has been tested against real Samba on Debian, Ubuntu and
Arch, but not yet with a real Mac. If you try it, please report how it goes,
good or bad.

## Make a share a Time Machine destination

1. Make a share user for each Mac, or one for the person who owns it, under
   Share users.
2. Open the share (or make a new one). Under SMB, choose "Only people you
   choose" and give that user read and write access.
3. Turn on "Let Macs back up here with Time Machine".
4. Optionally type the most Time Machine may use, in GB. Leave it empty for
   no limit.
5. Save the share, then restart Samba once, so it tells Macs about the new
   share: `sudo systemctl restart smbd` (on Arch, `smb`).

From a terminal, the same as step 3 and 4:

```sh
sudo diskyard share set backups --time-machine --time-machine-max-gb 500
```

`--time-machine=false` turns it off again. Turning it off never deletes the
backups that are already in the folder.

diskyard refuses a Time Machine share that:

- anyone can open without signing in ("Everyone reads and writes" or
  "Everyone reads, chosen people write"). Time Machine signs in as a person;
- has nobody with read and write access;
- also keeps deleted files in a recycle bin. Time Machine deletes old backups
  to make room, the recycle bin would keep all of them, and nothing empties
  it.

## Back up a Mac to it

1. On the Mac, open System Settings, then General, then Time Machine.
2. Choose Add Backup Disk (on older macOS, Select Disk in the Time Machine
   settings) and pick the share. It is listed under the server's name.
3. Sign in as the share user with read and write access.

The first backup copies the whole Mac and can take hours. Later ones copy
only what changed.

### When the share is not in the list

Macs find Time Machine shares through Bonjour, which Samba announces through
Avahi. When that is not working, the share's page says why and what to do.
From a terminal, the same check is:

```sh
diskyard share time-machine backups
```

A Mac can still use the share without the announcement:

1. In Finder, choose Go, then Connect to Server.
2. Type `smb://` and the server's address and the share's name, such as
   `smb://192.0.2.10/backups`, and sign in.
3. Open the Time Machine settings again: the share is now in the list.

## Making the server findable

Samba announces Time Machine shares itself; diskyard only checks that it
can. Three things are needed:

- Samba built with Avahi support. Debian's, Ubuntu's and Arch's are.
- The Avahi daemon, installed and running. It is not installed with Samba on
  Debian and Ubuntu, and is installed but not started on Arch.
- Samba restarted after that, and after a share becomes a Time Machine share
  or is renamed. Samba announces Time Machine shares only when it starts, so
  reloading is not enough.

On Debian and Ubuntu:

```sh
sudo apt install avahi-daemon
sudo systemctl enable --now avahi-daemon
sudo systemctl restart smbd
```

On Arch:

```sh
sudo pacman -S avahi
sudo systemctl enable --now avahi-daemon
sudo systemctl restart smb
```

A firewall on the server must let mDNS through (UDP port 5353). On Ubuntu the
Samba module Time Machine needs is in `samba-vfs-modules`, which is
recommended but not always installed; diskyard says so if it is missing.

diskyard never writes to `smb.conf`. Two lines in its `[global]` section stop
Time Machine from working, and diskyard names them if they are there:
`multicast dns register = no` and `fruit:aapl = no`. Remove them and restart
Samba.

## The size limit

Time Machine fills whatever space it is given, then deletes its oldest
backups to make room. The limit keeps it from filling the disk. It is an
estimate that Time Machine respects, not a hard stop.

Samba counts a GB as 1024 x 1024 x 1024 bytes, so 500 is about 537 GB as a
disk maker counts.

If the share's folder is a ZFS dataset or a Btrfs subvolume with a size limit
of its own (see [Datasets, limits and snapshots](snapshots.md)), both apply,
and the smaller one wins. Give one Mac one share: two Macs on one share
share one limit.

## Good to know

- A Mac that is already connected to another share on the same server may
  have agreed on the plain way of talking to it, without the Mac extensions
  Time Machine uses: Samba settles this on the first share a connection
  opens. If backups fail, eject every share from that server in Finder, then
  connect to the Time Machine share first.
- The folder must keep extended attributes, which ext4, XFS and Btrfs do. On
  ZFS, set `xattr=sa` on the dataset. diskyard warns when they are off.
- Snapshots of the folder are a good extra safety net: Time Machine's own
  history is inside one large file per Mac, which a broken disk or a bad
  update can damage as a whole.
