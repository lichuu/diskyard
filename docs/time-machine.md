# Time Machine (beta)

A share can be a Time Machine destination for Macs. This is a beta: it's
tested with Samba on Debian, Ubuntu and Arch, but not yet with a real Mac.

## Make a share a Time Machine destination

1. Under **Share users**, create a user for each Mac, or for the person who
   owns it.
2. Open the share, or create one. Under **SMB**, choose **Only people you
   choose** and give that user read and write access.
3. Turn on **Let Macs back up here with Time Machine**.
4. Optionally set a **Size limit** in GB. Leave it empty for no limit.
5. Save, then restart Samba so it announces the share:
   `sudo systemctl restart smbd` (`smb` on Arch).

Steps 3 and 4 from a terminal:

```sh
sudo diskyard share set backups --time-machine --time-machine-max-gb 500
```

`--time-machine=false` turns it off and keeps existing backups.

A Time Machine share can't:

- allow access without signing in (**Everyone reads and writes** or
  **Everyone reads, chosen people write**).
- have nobody with read and write access.
- use a recycle bin. It would keep every old backup Time Machine deletes.

## Back up a Mac to it

1. On the Mac, open System Settings > General > Time Machine.
2. Choose **Add Backup Disk** (**Select Disk** on older macOS) and pick the
   share. It's listed under the server's name.
3. Sign in as the share user with read and write access.

The first backup can take hours. Later ones copy only what changed.

### When the share isn't in the list

Macs find Time Machine shares through Bonjour, which Samba announces through
Avahi. If that isn't working, the share's page says why. From a terminal:

```sh
diskyard share time-machine backups
```

A Mac can still use the share without the announcement:

1. In Finder, choose Go > Connect to Server.
2. Enter `smb://`, the server's address and the share's name, such as
   `smb://192.0.2.10/backups`, and sign in.
3. Open the Time Machine settings again. The share is now in the list.

## Making the server findable

Samba announces Time Machine shares itself. It needs:

- Avahi support, which Debian, Ubuntu and Arch builds have.
- The Avahi daemon running. Debian and Ubuntu don't install it with Samba;
  Arch doesn't start it.
- A restart (not a reload) after that, and whenever a share becomes a Time
  Machine share or is renamed.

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

A firewall on the server must allow mDNS (UDP port 5353). On Ubuntu, the Samba
module Time Machine needs is in `samba-vfs-modules`, which is recommended but
not always installed. You get a warning if it's missing.

Two lines in the `[global]` section of `smb.conf` break Time Machine:
`multicast dns register = no` and `fruit:aapl = no`. You get a warning if
they're there. Remove them and restart Samba.

## The size limit

Time Machine fills the space it's given, then deletes its oldest backups.
The limit keeps it from filling the disk. It's a target Time Machine
respects, not a hard stop.

Samba counts a GB as 1024 x 1024 x 1024 bytes, so 500 is about 537 GB as disk
makers count.

If the share's folder is a ZFS dataset or Btrfs subvolume with its own size
limit (see [Datasets, limits and snapshots](snapshots.md)), the smaller limit
wins. Give each Mac its own share: two Macs on one share share one limit.

## Good to know

- If backups fail and the Mac has other shares from the same server open,
  eject them all in Finder, then connect to the Time Machine share first.
  Samba sets up the Mac extensions only on the first share a connection
  opens.
- The folder's filesystem must keep extended attributes. ext4, XFS and Btrfs
  do. On ZFS, set `xattr=sa` on the dataset. You get a warning when they're off.
- Snapshots of the folder are a good safety net. Each Mac's history is one
  large file that a failing disk or a bad update can damage.
