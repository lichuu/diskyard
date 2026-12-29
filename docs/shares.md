# Shares

A share is a folder offered over SMB, NFS or both. Diskyard writes the Samba shares to `/etc/samba/diskyard.conf`, which `smb.conf` includes, and the NFS exports to `/etc/exports.d/diskyard.exports`, then reloads Samba and NFS. Hand-written shares elsewhere in `smb.conf` and `/etc/exports` are left alone.

A share's folder must be inside one of the `shareRoots` of [`agent.json`](configuration.md#agentjson), by default `/srv` and `/mnt`. Anything else is refused with an error that names the file.

Manage shares under **Shares**, or with `diskyard share`. `diskyard share create NAME --dry-run` prints the Samba and NFS text a share would produce without applying it.

## SMB access

| Access | Who connects | Samba |
| --- | --- | --- |
| Everyone, read and write | anyone, without a password | `guest ok = yes`, `read only = no` |
| Everyone, read only | anyone, without a password | `guest ok = yes`, `read only = yes` |
| Everyone reads, named people write | anyone reads; the listed share users write | `guest ok = yes`, `write list = …` |
| Only named people | the listed share users, each with **Read** or **Read and write** | `guest ok = no`, `valid users = …`, `write list = …` |

On the command line these are `--access public`, `readonly`, `secure` and `private`, with `--users alice:rw,bob:ro`.

Whatever SMB allows, the folder's own owner, group, mode and ACLs still apply. Set them under **Shares → Folders** or with `diskyard folder perms`.

## Share users

Share users are the names and passwords SMB clients connect with. **Shares → Share users** or `diskyard user add NAME` creates a Linux account without a home folder or login shell, and its Samba password. A share user that a share still lists cannot be deleted.

A share user can be linked to an email. Someone who signs in with [single sign-on](sso.md#members-and-share-passwords) under that email can then set that user's SMB password.

## NFS

An NFS export lists its clients: a host name, an address or a network such as `192.0.2.0/24`. Per client:

- **Read only**, or read and write;
- squash: `root` (root is mapped to the anonymous user), `all` (everyone is) or `none`;
- the anonymous user and group IDs;
- **Async**: the server answers before data is on disk. Faster; a crash loses what the client thought was written.

A folder can be exported by one share only. A share on a mergerfs pool needs an `fsid`, because mergerfs has no stable device ID; two exports never share one.

## Recycle bin

With **Keep deleted files in a recycle bin**, a file deleted over SMB is moved to `.recycle/<user>` inside the share instead. With **Empty after** *N* days, Diskyard keeps a job that deletes older files every night at 03:17. You may pause that job or move its time on the Protection page. 0 days keeps files until you delete them.

The recycle bin catches deletes over SMB only, not over NFS or on the server.

## Previous versions

**Previous versions** shows the share's snapshots in Windows Explorer under Properties → Previous Versions. The share's folder must be a ZFS dataset or a Btrfs subvolume, and the snapshots must be named `<label>_<YYYYMMDD-HHMMSS>` in UTC, as Diskyard's snapshot jobs name them. See [Jobs](jobs.md#snapshots).

## Time Machine

**Macs can back up here**, under **Apple Time Machine**, lets Macs back up to the share. It needs **Only named people** access with at least one user who may write, and cannot be combined with the recycle bin or Previous versions. **Size limit** caps the space Time Machine may use, in GB.

## Other settings

Under **Advanced** in the share's editor:

| Setting | Does |
| --- | --- |
| Browseable | Lists the share when clients browse the server. |
| Windows ACLs | Keeps permissions set from Windows Explorer (`acl_xattr`, `map acl inherit`). |
| Previous versions | See above. |
| Audit log | Logs new folders, renames and deletes to syslog (facility `LOCAL7`) with Samba's `full_audit` module. |
| Description | The share's comment, shown to clients. |
| Size limit | A quota in GB. The folder must be on ZFS or Btrfs; Diskyard makes it a dataset or subvolume of its own when it is not one yet. Empty or 0 means none. |
| No backup needed | The share is never reported as not backed up. Also in the share's menu and under [**Protection → Jobs**](jobs.md#which-shares-are-backed-up). |

Masks and modes for new files and folders, a forced user and group and extra Samba options are set with `diskyard share create` or `share edit` (`--create-mask`, `--force-user`, `--option NAME=VALUE`, …). Refused users, allowed and refused hosts (addresses and networks, not names) and blocked file names are set through the API, or `--from-json` with the whole share as JSON. A share imported with such settings keeps them; the editor lists them under **Kept as they are**.

## Clients and changes

The Overview lists the connected clients; `diskyard share clients NAME` shows who has one share open. A change that takes access from someone disconnects the share's SMB clients; those who still have access reconnect on their own. Other changes apply to new connections: clients already connected keep the old settings until they reconnect. To apply such a change at once, disconnect them with `diskyard share disconnect NAME` or `--disconnect` on `share edit`.

## Hand-written shares

**Shares → More → Import existing shares** lists the shares in `smb.conf` and `/etc/exports` that Diskyard does not manage yet. An imported share is never more open than the original. A share whose original limits access in a way Diskyard cannot keep (`hosts allow`, `invalid users`, groups) is imported only when you acknowledge what is dropped. For shares from an Unraid flash drive, see [Importing from Unraid](unraid.md).

If the Samba or NFS files were changed by hand, `diskyard share apply` writes them again from the database.
