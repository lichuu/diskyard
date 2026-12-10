# Folders from other servers

diskyard can mount a share or export of another machine at a folder on this
server. The folder then behaves like any other: you can share it again, back
it up, or just keep an eye on it from the Storage page.

It works with SMB (Windows, macOS, Samba and most NAS boxes) and NFS (Linux
servers and most NAS boxes). Anyone who may see the Storage page sees these
folders. Only an admin can add, change or remove one.

## What the server needs first

- **The helper unit** `diskyard-remote@.service`, which the packages install.
  diskyard itself runs in a sandbox and cannot write mount units, so this
  unit does it. Without it the section says the unit is missing and how to
  install it.
- **The mount tools.** For SMB, `cifs-utils`. For NFS, `nfs-common` on Debian,
  Ubuntu and Proxmox VE, or `nfs-utils` on Arch. When one is missing, the
  section names the package and gives the command to install it.

## Add an SMB folder

1. On the Storage page, under **Folders from other servers**, press **Add a
   folder**.
2. Choose **Windows or Samba share**.
3. Type the **Server**: its name, such as `nas.example.com`, or its address,
   such as `192.0.2.10`.
4. Type the **Share** name. To mount only part of it, type the **Folder
   inside it**, such as `2024/Holiday`.
5. Type the **User** and **Password** of an account on that server, and the
   **Domain** only if the server asks for one.
6. Under **Folder here**, press **Choose…** and pick a new or empty folder
   inside the share roots. A folder that does not exist yet is made for it.
7. Choose who the files belong to here, under **Files belong to** and
   **Group**. Every file on that share looks, on this server, as if this user
   and group own it. What may really be done is still decided by the other
   server, for the account you typed.
8. Press **Add folder**. diskyard connects it straight away and checks that
   it worked. If it did not, nothing is kept, and the page says what went
   wrong and what to try.

The password is kept in a file only root can read, beside diskyard's state.
It is never shown again: an edit shows "Set" with a **Replace** button, and
leaving it alone keeps it. If you change the server, type the password again;
a password is only sent to the server it was typed for.

## Add an NFS folder

1. On the Storage page, under **Folders from other servers**, press **Add a
   folder**.
2. Choose **NFS export**.
3. Type the **Server**: its name, or an IPv4 or IPv6 address.
4. Type the **Export**, the path the other server exports, such as
   `/export/media`.
5. Under **Folder here**, press **Choose…** and pick a new or empty folder
   inside the share roots.
6. Press **Add folder**. diskyard connects it and checks that it worked, as
   for SMB.

NFS has no password: the other server decides by this server's address. Let
this server in on the other server's export first.

## What the switches mean

- **Read-only**: nothing here can change the files there. Use it for a folder
  you only back up or read.
- **Connect when first used**: the folder is connected the first time someone
  opens it, not when this server starts. Use it for a server that is often
  off.
- **Allow running programs stored there**: off by default, so nothing on that
  server can be run as a program on this one. Turned on, anyone here who can
  reach the folder can run what is there, and whoever can write on the other
  server could put a program there. Leave it off unless something here needs
  it.
- **Version**: **Automatic** picks the newest version both servers offer.
  SMB1 is never used; choose a 3.x version only if a server needs it.

Files that come from the other server can never gain extra rights here
(no set-user-ID programs, no device files). That is always on.

## When the other server is off

- At start-up, this server does not wait for it. The folder stays empty and
  the section shows it as **Not connected**, with the reason in a sentence.
- A folder that is not connected is a problem on the Alerts page, and sends
  an alert if you have them set up. A share whose folder is on it is worse:
  nobody can reach that share, and the Shares page says so beside it.
- Connecting gives up after 20 seconds. If the server goes away while the
  folder is connected, opening files there fails after a minute or two
  rather than hanging for good. A read-write NFS folder is the exception: it
  waits for the server to come back, so that no write is lost.
- When the server is back, press **Connect**, or wait: a folder set to
  connect when first used connects the next time it is opened.

## Sharing a folder from another server

You can share it again over SMB. Every file then travels twice over the
network, from the other server to this one and on to the client, and the
share cannot be reached while the other server is off. The share editor says
so when you save.

diskyard does not share such a folder over NFS. Linux cannot export an SMB
mount over NFS at all, and exporting an NFS mount again needs settings
diskyard does not write, with clients' open files breaking whenever either
server restarts. Let NFS clients mount the other server directly instead.

## Remove one

1. Press **Remove** on the folder.
2. Confirm. diskyard disconnects it and removes its units and its password
   file. The files on the other server are not touched. If diskyard made the
   empty folder here, that goes too.

diskyard will not remove a folder while a share's folder or a backup's source
is on it. It names them, and anyone connected to those shares now, so you can
change that first. If a program here still has a file open in the folder, it
cannot be disconnected, and the page says so; close the program and try again.

## Mounts set outside diskyard

SMB and NFS mounts made in `/etc/fstab` or by hand are listed under **Set
outside diskyard**. diskyard shows them and never changes them. You cannot
add a folder where one of them, or a mount unit someone wrote, already is: the
page names the file in the way.

## From the command line

```
diskyard remote list
diskyard remote add /srv/photos --smb //nas.example.com/Photos --user alice --owner alice --group users
diskyard remote add /srv/media --nfs 192.0.2.10:/export/media --read-only
diskyard remote set /srv/photos --read-only
diskyard remote check
diskyard remote rm /srv/photos
```

`add` asks for the SMB password, or reads it from standard input; it is never
an argument. `set --password` asks for a new one. `check` looks at each folder
again and exits 1 if any is not connected.
