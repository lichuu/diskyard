# Troubleshooting

## Where to look

| What | Where |
| --- | --- |
| The console, API, jobs and alerts | `journalctl -u diskyard-web` |
| The agent: Samba, NFS, disks, pools | `journalctl -u diskyardd` |
| A job's run | **Last log** or **History** on the job's card; `diskyard job log RUN_ID` |
| A storage operation | **Storage → Recent storage tasks** |
| Who changed what | **System → History**; `diskyard audit` |
| A health check of the whole | `sudo -u _diskyard diskyard doctor` and `diskyard status` |
| The generated Samba and NFS files | **Shares → More → Show the generated Samba and NFS files**; `/etc/samba/diskyard.conf`, `/etc/exports.d/diskyard.exports` |
| Samba itself | `testparm -s`, `/var/log/samba` |

## A service does not start

- **`diskyardd`**: `journalctl -u diskyardd` names the problem with `agent.json`: a key it does not know, a path that is not absolute, a file not owned by root (`chown root:root /etc/diskyard/agent.json`) or writable by others (`chmod 644 /etc/diskyard/agent.json`). See [`agent.json`](configuration.md#agentjson).
- **`diskyard-web`**: `journalctl -u diskyard-web` names the key in `diskyard.env`: a listen address without a host, a certificate without a key, a certificate and key that do not match, a value that is not `true` or `false`. See [`diskyard.env`](configuration.md#diskyardenv).

## Signing in

| Problem | Cause |
| --- | --- |
| The sign-in page does nothing from another machine over `http://` | Sign-in cookies are HTTPS-only. Use HTTPS, an SSH tunnel, or see [Plain HTTP on a trusted network](https.md#plain-http-on-a-trusted-network). |
| "the setup code is wrong or has expired" | A code lasts an hour and works once. Print a new one with `sudo -u _diskyard diskyard setup-code`. |
| No admin can sign in | Set the password of `admin` with `diskyard passwd`; see [Accounts](accounts.md#accounts). |
| A single sign-on account is refused | **System → History** shows `auth.login` denied with the reason, such as "matches no single sign-on rule". See [Who may sign in](sso.md#who-may-sign-in). |
| Sign-in waits after failed attempts | Five failures within a minute make the address wait. |

## Common refusals

| Message | Meaning |
| --- | --- |
| "… is outside the folders shares and pools may use (/srv, /mnt). To allow it, add its parent folder to "shareRoots" in /etc/diskyard/agent.json and restart diskyardd" | The folder is outside `shareRoots`. Add a parent folder there, or use a folder inside. |
| "…; root can let backups read it with "backupRoots" there" | A backup source is outside the share roots. Add it to `backupRoots`. |
| "commands before and after a backup are turned off on this server" | Set `"allowBackupHooks": true` in `agent.json`. |
| "LVM snapshots for backups are turned off on this server" | Set `"allowLVMSnapshots": true` in `agent.json`. |
| "Nothing was backed up and the repository was not changed." | The [source check](jobs.md#the-source-check) found the source missing, unmounted or empty. Mount the disk, then run the job again. |
| Rustic: "No repository config file found", restic: "Is there a repository at the following location?" | The repository does not exist or the address is wrong. Diskyard never creates a repository: [create it](jobs.md#create-a-repository) yourself. |
| "a restic process outside this run has held the repository for …" | Something other than this job uses the repository. Wait until it is done. If no restic runs anywhere, run `restic unlock` on the repository. |
| "the check before this job's first prune with Rustic: …" | The repository did not pass its [check](jobs.md#rustic). The backup was made; nothing was removed. Repair the repository, then run the job again. |
| "restic is not installed, and Rustic cannot read this repository: …" | Follow the reason given, or install restic. |
| "rustic needs an SSH key stored with the SFTP repository" | Store a key under **Storage login and price** when you edit the job, and trust the server's host key; or use restic with root's own SSH setup. |
| "knownhosts: key is unknown" or "key mismatch" | The SFTP server's host key is not the one Diskyard trusts. Compare its fingerprint on the server before you trust the new one. With rclone before 1.63, trust the server's ECDSA key too. |
| "Waiting until it is free" in a job's log | Another operation uses the same pool or array. The job checks again every 30 seconds. |
| "Time Machine requires private access" and similar | The share's settings conflict; see [Shares](shares.md). |

## The Storage page looks out of date

The storage report is kept for 45 seconds, and an older one, up to 10 minutes, is shown while a new one is read. Reload after a minute. Changes made through Diskyard show at once; changes made by hand show with the next report. See [The storage report](storage.md#the-storage-report).

## A share is not reachable

1. `diskyard status` shows whether Samba and NFS run and whether Diskyard's Samba include is active. If it is not, run `sudo -u _diskyard diskyard setup`.
2. `testparm -s` shows the share as Samba reads it.
3. Clients connected before a change keep the old settings until they reconnect: `diskyard share disconnect NAME`.
4. The folder's own permissions still apply: check them under **Shares → Folders**.

## Alerts do not arrive

The destination's card under **System → Alerts** shows its last error and how many messages wait. **Send a test** tries it once. A destination only gets alerts at or above its level.
