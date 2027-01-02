# Backing up and restoring Diskyard

Diskyard's own state is small. Back it up as well as your data: without it, you set up shares, jobs and alerts again by hand.

| Path | Holds |
| --- | --- |
| `/var/lib/diskyard/diskyard.db` (with `-wal` and `-shm`) | shares, share user links, jobs and their history, accounts, API keys, alert destinations, settings, the audit log |
| `/var/lib/diskyard/master.key` | the key that decrypts the secrets in the database: repository passwords, cloud credentials, the single sign-on client secret, alert tokens |
| `/var/lib/diskyard/known_hosts` | the SSH host keys pinned for pull jobs |
| `/etc/diskyard` | `diskyard.env`, `agent.json`, and `rclone.conf` with the cloud storage remotes |
| `/var/lib/diskyardd` | the agent's record of storage operations |

The database is useless without `master.key`, and the key opens every stored secret: keep them together, and as private as the data they protect.

## With a backup job

Tick **Diskyard's settings** on a [restic backup job](jobs.md#restic-and-rustic). Each run then writes a consistent copy of the database and `master.key` to `/var/lib/diskyard/settings-backup` and backs that folder up. On a new server, restore that folder [with Rustic or restic itself](restore.md#without-diskyard): the repository password is in the lost database. Then stop Diskyard, delete `diskyard.db-wal` and `diskyard.db-shm` from `/var/lib/diskyard`, put its `diskyard.db` and `master.key` there, and go on as [below](#restore). To back up `/etc/diskyard` too, list it in a job that backs up fixed folders rather than a share. It is outside the share roots, so add it to `backupRoots` in [`agent.json`](configuration.md#agentjson) first.

## By hand

Stop the console for a consistent copy:

```bash
sudo systemctl stop diskyard-web
sudo tar -czf diskyard-backup.tgz /var/lib/diskyard/diskyard.db* /var/lib/diskyard/master.key /etc/diskyard
sudo systemctl start diskyard-web
```

Jobs whose time passes while the console is stopped run once when it starts again.

## Restore

On a new server, install the same version of Diskyard first (see [Install](install.md)), without running `passwd`. Then:

```bash
sudo systemctl stop diskyard-web diskyardd
sudo rm -f /var/lib/diskyard/diskyard.db-wal /var/lib/diskyard/diskyard.db-shm
sudo tar -xzf diskyard-backup.tgz -C /
sudo chown -R _diskyard:_diskyard /var/lib/diskyard
sudo chown -R root:root /etc/diskyard
sudo chmod 644 /etc/diskyard/agent.json
sudo systemctl start diskyardd diskyard-web
```

Accounts come back with their passwords. If password sign-in was off and the single sign-on provider is gone too, see [When the provider is down](sso.md#when-the-provider-is-down).

Share users and their Samba passwords are not in the backup: they are accounts of the old server. Add each one again under **Shares → Share users** with the same name, then write the shares:

```bash
sudo -u _diskyard diskyard share apply
```

`share apply` fails while a share names a user that does not exist. It writes the Samba and NFS files from the database. Pools, mounts and disks are not in the backup: they are on the disks themselves. Import ZFS pools, mount the filesystems, and check that the shares' folders are where they were.

## Settings backup file

**System → Settings → Settings backup → Download backup** downloads a JSON file with the settings, shares, jobs, alert destinations and limits, remote mounts, share user links and folder rules. The file excludes accounts, API keys, cloud storage remotes and job history. The console lists the credentials it leaves out, including private alert addresses and tokens.

**Restore from a backup file** replaces the shares, jobs, alert destinations, remote mounts and links with those in the file, and applies the shares. Restored folder rules start as drafts. The Samba and NFS file paths and the declarative mode of the running server are kept.

A restore keeps matching alert credentials already on the server. Destinations missing credentials stay off. Under **System → Alerts**, edit each affected destination, enter the missing details, select **Enable destination** and save.

Keep settings backups private. They describe your server, and older exports may contain private alert addresses or tokens. For a full recovery, keep the files listed above as well.
