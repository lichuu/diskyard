# Folder permissions

A share decides who may connect. The folder decides what they can do once
they are in. Someone the share allows still sees nothing in a folder that
does not let them in, so both have to agree.

On the page, open **Files**, find the folder under **Folders**, and press
**Permissions**. A share's editor has the same button under **File
ownership and permissions**. From a terminal:

```sh
sudo diskyard folder perms /mnt/tank/documents
```

## Owner, group and everyone else

Every folder has one owner and one group. It says what three kinds of
people may do:

- **The owner**, one account.
- **The group**: everyone who is a member of the folder's group.
- **Everyone else**: anyone who is neither.

Each of them gets one of three:

- **Read and write**: open the folder, see what is in it, and add, change,
  rename and delete files.
- **Read only**: open the folder and read what is in it.
- **Nothing**: not even see the names inside.

The page also shows the mode, the four digits a terminal uses for the same
thing (`2770`, say), in small print.

For a household or a small team the usual shape is: the folder's group is
the people who share it, the group may read and write, and everyone else
gets nothing. Turn on **New files take this folder's group**: then a file
anyone saves in it belongs to that group too, and the others can open it.
Without it, a file takes the group of whoever saved it, and the others may
be locked out of it.

From a terminal:

```sh
sudo diskyard folder perms /mnt/tank/documents --group family --group-can rw --others-can none --new-files-take-group yes
```

A folder is given to a share user or an ordinary account on the server
(not a system account), and to the group `users` or an ordinary group,
the same ones the page offers; a person named in an access
list can be any account on the server. diskyard never gives a folder to
root, and never sets the special set-user-ID or "sticky" bits, though it
shows them when a folder has them.

## Access lists

When the folder's owner and group are not enough, add an entry to its
**access list**: a named person or group with their own level. Use one
when:

- one more person needs in, and making them a member of the folder's group
  would let them into every other folder that group can open;
- two groups need different levels, for example family may write and
  guests may only read.

```sh
sudo diskyard folder perms /mnt/tank/documents --grant bob:r --grant @guests:r
sudo diskyard folder perms /mnt/tank/documents --revoke bob
```

An entry for an account or group that no longer exists shows as a number.
It can still be removed: by **Remove** on the page, or `--revoke 1234` in
a terminal. Nothing is ever given to a number.

An access list has a limit, the **mask**, which caps what the group and
every named entry can get. diskyard keeps the mask just wide enough for
what you set; when a list made somewhere else has a narrower one, the
dialog says which entries it cuts, and to what.

### What new files inherit

A folder can also say what new files and folders made inside it get: the
**inherited** list. Without one, a new file follows the settings of the
program that saves it, which over SMB is the share's "Permissions for new
files". With one, everyone on it keeps their access to what is added
later. On the page it is under **What new files and folders inside get**;
in a terminal, add `--default`:

```sh
sudo diskyard folder perms /mnt/tank/documents --default --grant bob:r
```

The inherited list applies to files made after it is set, not to files
already there. For those, see the next part. Removing someone from it on a
folder that has none changes nothing: no list is made, so new files keep
following the program that saves them. Removing the last person named on it
removes the whole list, for the same reason.

## Everything inside

**Make the same change to everything inside** changes the folder, then
each file and folder in it, the same way. Files keep "execute" only where
they had it; the inherited list and **New files take this folder's group**
apply to folders only.

Before it starts, the dialog says how many files and folders there are,
and how many it will leave as they are. diskyard looks at most 20,000
entries from the page, counting links and the other entries it leaves
alone; for a bigger folder it says so and points to the terminal, where
`chown -R`, `chmod -R` and `setfacl -R` can be watched as they go.

Know this before you press the button:

- **It cannot be undone as a whole.** diskyard writes what the folder had
  into the audit log, but not what every file and folder inside had. If
  files inside had different permissions, those are gone.
- It can be stopped part way. What was changed stays changed, and the
  dialog says how far it got.
- It never follows a link, never goes into another filesystem mounted
  inside, and leaves snapshots, devices and other special files alone. A
  folder named `.zfs` or `.snapshots` counts as a snapshot only when root
  owns it, as the snapshot tools make it; one a person made with that name
  is changed like any other.
- A file or folder it cannot open is passed over, counted and named, and
  the rest goes on. If a change to one file fails half way, that file is
  put back; if even that fails, the dialog says it was partly changed.

A change to the folder alone is all or nothing: if any part of it fails,
the folder is put back as it was.

### Hard links

A file can have more than one name: a hard link is a second name for the
same file, and it can sit anywhere on the same disk, also outside this
folder and outside every share. Changing who may open the file through one
name changes it under all of them.

So a change to everything inside leaves such files as they are, and says
how many and which. Someone who can write in a share could otherwise put a
second name for another person's file in it, and a change here would hand
that file over. When the preview finds some, the dialog offers **Also
change files with another name elsewhere**; in a terminal, add
`--hard-links`. Turn it on only when you know where the other names are.

The usual case is a media library: download programs often hard-link a
finished download into the library, so the same file is in both. Changing
the library with the option on changes the download too, which is what you
want there.

## When permissions cannot be changed here

- **ZFS without access lists.** A ZFS dataset keeps access lists only
  with `acltype=posixacl`. Owner, group and mode still work; for access
  lists, set the property on the dataset (with `xattr=sa`, which keeps them
  fast), for example:

  ```sh
  sudo zfs set acltype=posixacl xattr=sa tank/documents
  ```

  The dialog names the dataset.
- **A folder on NFS or SMB** mounted from another machine. Its permissions
  are kept by that machine; change them there.
- **A read-only filesystem**, and **snapshots**, which are read-only by
  design.
- **The share roots themselves** (such as `/mnt`): diskyard changes only
  the folders inside them.

## What the share's own settings mean

- A share that connects everyone **as one user** (Write files as user)
  means only what that account may do here counts, whoever signs in.
- **Windows permissions** keep a second, Windows-style access list beside
  these, which Windows shows and changes. Samba checks both, so a person
  needs both to let them in.
- An **NFS** export checks these permissions against the user and group
  numbers each client sends, not against names.

For a plain private share, the dialog warns when someone the share allows
cannot get into the folder, or cannot write in it when the share lets them
write: "bob is allowed into share documents, but this folder does not let
bob in". It says nothing for shares with a forced user or group, Windows
permissions or guest access, where it could not be sure. When it cannot
read what it needs (an account, a group's members), it says it could not
check, rather than show no warning.

## Who may change them

Anyone signed in except a member can see a folder's permissions. Only an
admin can change them. Every change goes in the audit log, with who made
it and the permissions before and after, in words. A change to everything
inside names the first few files it could not change or left as they
were; those names are for admins only. Everyone else, and the MCP tool,
sees how many, not which.
