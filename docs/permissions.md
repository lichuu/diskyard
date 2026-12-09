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

diskyard picks people and groups from the accounts the server has. It
never gives a folder to root, and never sets the special set-user-ID or
"sticky" bits, though it shows them when a folder has them.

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
already there. For those, see the next part.

## Everything inside

**Make the same change to everything inside** changes the folder, then
each file and folder in it, the same way. Files keep "execute" only where
they had it; the inherited list and **New files take this folder's group**
apply to folders only.

Before it starts, the dialog says how many files and folders there are.
diskyard changes at most 20,000 from the page; for a bigger folder it says
so and points to the terminal, where `chown -R`, `chmod -R` and
`setfacl -R` can be watched as they go.

Know this before you press the button:

- **It cannot be undone as a whole.** diskyard writes what the folder had
  into the audit log, but not what every file and folder inside had. If
  files inside had different permissions, those are gone.
- It can be stopped part way. What was changed stays changed, and the
  dialog says how far it got.
- It never follows a link, never goes into another filesystem mounted
  inside, and leaves snapshots, devices and other special files alone.

A change to the folder alone is all or nothing: if any part of it fails,
the folder is put back as it was.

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
permissions or guest access, where it could not be sure.

## Who may change them

Anyone signed in except a member can see a folder's permissions. Only an
admin can change them. Every change goes in the audit log, with who made
it and the permissions before and after, in words.
