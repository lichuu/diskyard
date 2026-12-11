# Folder permissions

A share decides who can connect. The folder's permissions decide what they can
do once they're in. Both have to allow it.

To open the dialog, go to **Files**, find the folder under **Folders**, and
click **Permissions**. A share's editor has the same button under **File
ownership and permissions**. From a terminal:

```sh
sudo diskyard folder perms /mnt/tank/documents
```

## Owner, group and everyone else

Every folder has one owner and one group. The dialog sets access for:

- **Owner access**: the folder's owner.
- **Group access**: members of the folder's group.
- **Everyone else**: anyone who is neither.

Each gets one of:

- **Read and write**: list, open, add, change, rename and delete files.
- **Read-only**: list and open files.
- **No access**: can't even see the names inside.

The dialog also shows the mode in octal (`2770`, for example).

For a household or small team, make the folder's group the people who share
it, give it **Read and write**, and give **Everyone else** **No access**. Turn
on **New files take this folder's group** so everyone in the group can open
new files. Without it, a file takes the saver's group.

From a terminal:

```sh
sudo diskyard folder perms /mnt/tank/documents --group family --group-can rw --others-can none --new-files-take-group yes
```

The owner can be a share user or an ordinary account (not a system account
or root). The group can be `users` or an ordinary group. An access list entry
can name any account. The set-user-ID and sticky bits are shown but never
set.

## Access lists

Add an entry to the **Access list (ACL)** to give another user or group its
own access. Use one when adding a person to the folder's group would let them
into too much, or when two groups need different access.

```sh
sudo diskyard folder perms /mnt/tank/documents --grant bob:r --grant @guests:r
sudo diskyard folder perms /mnt/tank/documents --revoke bob
```

An entry for a deleted account or group shows as a number. Remove it with
**Remove**, or `--revoke 1234`.

The ACL mask caps what the group and every named entry can get. It's kept just
wide enough for what you set. If a mask set elsewhere is narrower, the dialog
shows which entries it limits.

### Inherited access list

The **Inherited access list** sets what new files and folders inside get.
Without one, new files get what the saving program sets (over SMB, the
share's **Permissions for new files**). In a terminal, add `--default`:

```sh
sudo diskyard folder perms /mnt/tank/documents --default --grant bob:r
```

It only applies to files created after it's set. Removing the last person on
it removes the whole list.

## Everything inside

Turn on **Apply to everything inside**, then click **Change everything**. The
folder and everything in it get the same change. Files keep "execute" only
where they had it. The inherited list and **New files take this folder's
group** apply to folders only.

The dialog shows how many entries will change or be skipped first. It handles
up to 20,000 entries. For bigger folders, use `chown -R`, `chmod -R` and
`setfacl -R` in a terminal.

- **This can't be undone in one step.** The audit log keeps the folder's old
  permissions, but not those of everything inside.
- **Stop** ends it part way. What changed stays changed.
- It doesn't follow links or cross into other mounted filesystems, and skips
  snapshots, devices and special files. `.zfs` and `.snapshots` count as
  snapshots only when root owns them.
- Files it can't open are skipped and listed. If a change to one file fails
  half way, that file is put back, or marked as partly changed.

A change to the folder alone is all or nothing.

### Hard links

A hard link is another name for the same file, which can be anywhere on the
filesystem, even outside every share. Changing permissions through one name
changes them under all names.

A change to everything inside skips hard-linked files and lists them. To
include them, turn on **Include hard links** (`--hard-links` in a terminal).
Only do this when you know where the other names are, such as a media library
with hard-linked downloads.

## When permissions can't be changed here

- **ZFS without ACLs.** ZFS supports access lists only with
  `acltype=posixacl`. Owner, group and mode still work. To enable ACLs (with
  `xattr=sa` for speed):

  ```sh
  sudo zfs set acltype=posixacl xattr=sa tank/documents
  ```

  The dialog names the dataset.
- **A folder on NFS or SMB** mounted from another machine. Change its
  permissions on that machine.
- **A read-only filesystem**, and **snapshots**.
- **The share roots themselves** (such as `/mnt`). Only folders inside them
  can be changed.

## How share settings interact

- A share that connects everyone **as one user** (Write files as user) uses
  only that account's access here, whoever signs in.
- **Windows permissions** keep a second, Windows-style ACL alongside these.
  Samba checks both, so a user needs both to get in.
- An **NFS** export checks these permissions against the user and group IDs
  each client sends, not names.

For a plain private share, the dialog warns when someone the share allows
can't get in or can't write: "bob is allowed into share documents, but this
folder does not let bob in". There's no such check for shares with a forced
user or group, Windows permissions or guest access.

## Who can change them

Anyone signed in except members can see permissions. Only admins can change
them. Every change goes in the audit log, with before and after. Only admins
see the names of skipped files. Others, and the MCP tool, see a count.
