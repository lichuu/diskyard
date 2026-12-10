# Folders from other servers

Mount an SMB share or NFS export from another machine at a folder on the
server. The folder then works like any other: share it again, back it up, or
watch it from the Storage page.

SMB covers Windows, macOS, Samba and most NAS boxes; NFS covers Linux servers
and most NAS boxes. Anyone who can see the Storage page sees these folders.
Only an admin can add, change or remove one.

## What the server needs first

- **The helper unit** `diskyard-remote@.service`, which the packages install.
  The service runs in a sandbox and can't write mount units, so this unit
  does it. Without it, the section says the unit is missing.
- **The mount tools.** For SMB, `cifs-utils`. For NFS, `nfs-common` on Debian,
  Ubuntu and Proxmox VE, or `nfs-utils` on Arch. If one is missing, the form
  names the package.

## Add an SMB folder

1. On the Storage page, under **Folders from other servers**, click **Add a
   folder**.
2. Choose **Windows or Samba share**.
3. Enter the **Server**, by name (`nas.example.com`) or address
   (`192.0.2.10`).
4. Enter the **Share**. To mount only part of it, enter a **Folder inside
   it**, such as `2024/Holiday`.
5. Enter the **User** and **Password** of an account on that server, and a
   **Domain** only if the server needs one.
6. Under **Folder here**, click **Choose…** and pick a new or empty folder
   inside the share roots. A new folder is created for it.
7. Under **Files belong to** and **Group**, choose who owns the files on this
   server. Every file appears to be owned by that user and group. The other
   server still decides what the account you entered can do.
8. Click **Add folder**. The folder is connected and checked right away. If
   that fails, nothing is kept and the error says what to try.

The password is stored in a file only root can read and is never shown again.
When editing, the field shows "Set" with a **Replace** button; leave it alone
to keep the password. If you change the server, enter the password again. A
password is only sent to the server it was entered for.

## Add an NFS folder

1. On the Storage page, under **Folders from other servers**, click **Add a
   folder**.
2. Choose **NFS export**.
3. Enter the **Server**: a name, or an IPv4 or IPv6 address.
4. Enter the **Export**, such as `/export/media`.
5. Under **Folder here**, click **Choose…** and pick a new or empty folder
   inside the share roots.
6. Click **Add folder**.

NFS has no password. The other server allows or denies by this server's
address, so add it to the export there first.

## Options

- **Read-only**: nothing here can change the files there. Good for a folder
  you only read or back up.
- **Connect when first used**: connects the first time someone opens the
  folder, not at start-up. Good for a server that is often off.
- **Allow running programs stored there**: off by default. When on, anyone
  here who can reach the folder can run programs from it, and anyone who can
  write on the other server could put one there. Leave it off unless you need
  it.
- **Version**: **Automatic** picks the newest version both servers support.
  SMB1 is never used. Choose a 3.x version only if a server needs it.

Files from the other server never get extra rights here: set-user-ID programs
and device files are always disabled.

## When the other server is off

- Start-up doesn't wait for it. The folder stays empty and shows as **Not
  connected**, with the reason.
- A folder that isn't connected is a problem on the Alerts page and sends an
  alert if you have them set up. A share on that folder can't be reached, and
  the Shares page says so.
- Connecting gives up after 20 seconds. If the server goes away while
  connected, opening files fails after a minute or two instead of hanging. A
  read-write NFS folder is the exception: it waits for the server to come
  back, so no write is lost.
- When the server is back, click **Connect**. A folder set to connect when
  first used connects the next time it's opened.

## Sharing a folder from another server

You can share it again over SMB. Every file then crosses the network twice,
and the share is unreachable while the other server is off. The share editor
warns you when you save.

These folders can't be shared over NFS. Linux can't export an SMB mount over
NFS, and re-exporting an NFS mount is unreliable. Have NFS clients mount the
other server directly.

## Remove one

1. Click **Remove** on the folder.
2. Confirm. The folder is disconnected and its units and password file are
   deleted. Files on the other server aren't touched. If diskyard created the
   empty folder here, it's removed too.

You can't remove a folder while a share's folder or a backup's source is on
it. The page names them, and anyone connected to those shares. If a program
still has a file open in the folder, it can't be disconnected; close the
program and try again.

## Mounts set outside diskyard

SMB and NFS mounts from `/etc/fstab` or made manually are listed under **Set
outside diskyard**. They're shown but never changed. You can't add a folder
where one of them, or a mount unit someone else wrote, already is; the page
names the file in the way.

## From the command line

```
diskyard remote list
diskyard remote add /srv/photos --smb //nas.example.com/Photos --user alice --owner alice --group users
diskyard remote add /srv/media --nfs 192.0.2.10:/export/media --read-only
diskyard remote set /srv/photos --read-only
diskyard remote check
diskyard remote rm /srv/photos
```

`add` prompts for the SMB password or reads it from standard input; it's
never an argument. `set --password` prompts for a new one. `check` checks each
folder again and exits 1 if any isn't connected.
