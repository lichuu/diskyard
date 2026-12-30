# Configuration files

Two files in `/etc/diskyard` configure a server. The package installs both, and upgrades keep your edits. Everything else is set in the console and kept in the database.

## `diskyard.env`

`/etc/diskyard/diskyard.env` holds the settings of `diskyard-web`, as `KEY=value` lines; `#` starts a comment. Apply a change with:

```bash
sudo systemctl restart diskyard-web
```

| Key | Default | Value |
| --- | --- | --- |
| `DISKYARD_LISTEN` | `127.0.0.1:8480` | `host:port` to listen on. The host is required: `0.0.0.0` or `[::]` for every interface. See [Listen addresses](https.md#listen-addresses). |
| `DISKYARD_TLS_CERT` | none | Certificate (PEM, full chain) for direct HTTPS. A clean absolute path. Set together with `DISKYARD_TLS_KEY`. |
| `DISKYARD_TLS_KEY` | none | Private key (PEM) for direct HTTPS. May be readable by root only. |
| `DISKYARD_SECURE_COOKIES` | `true` | `false` lets browsers sign in over plain HTTP. Always `true` when serving HTTPS directly. |
| `DISKYARD_TRUSTED_PROXIES` | none | Comma-separated addresses or networks (`127.0.0.1,::1`, `192.0.2.0/24`) of reverse proxies whose `X-Forwarded-For` header names the browser. |
| `DISKYARD_KNOWN_HOSTS` | `/var/lib/diskyard/known_hosts` | The file of SSH host keys pinned for pull jobs. It must stay under `/var/lib/diskyard`, where the service can write; SFTP cloud remotes use the default file, unless a remote names one of its own. |

An empty value counts as unset. A wrong value stops the service, and `journalctl -u diskyard-web` names the key and the file.

The unit runs `diskyard serve`, whose flags `--listen`, `--tls-cert`, `--tls-key`, `--secure-cookies` and `--trusted-proxies` override the file when added to `ExecStart` in a drop-in (`systemctl edit diskyard-web`).

## `agent.json`

`/etc/diskyard/agent.json` is the policy of the root agent `diskyardd`. It decides where root may create shares, pools and mounts, whatever the console asks. It must be owned by root and writable by root only (`chmod 644`); the agent refuses any other file.

The package installs:

```json
{
  "shareRoots": ["/srv", "/mnt"],
  "backupRoots": ["/var/lib/diskyard/settings-backup"],
  "sambaMain": "/etc/samba/smb.conf",
  "sambaInclude": "/etc/samba/diskyard.conf",
  "nfsExports": "/etc/exports.d/diskyard.exports"
}
```

| Key | Default without the key | Value |
| --- | --- | --- |
| `shareRoots` | `["/srv", "/mnt"]` | Folders that shares, new pools, mounts, restores, local backup repositories and local replicas may use, with everything inside them. A link inside them that leads elsewhere is refused. Absolute paths; `/` is refused. An empty list means the default. |
| `backupRoots` | none | Folders outside `shareRoots` that backup jobs may read, such as `/etc`. Nothing is ever written or restored there. Keep `/var/lib/diskyard/settings-backup` for the **Diskyard's settings** backup option. |
| `sambaMain` | `/etc/samba/smb.conf` | The Samba configuration that `diskyard setup` adds the include line to. |
| `sambaInclude` | `/etc/samba/diskyard.conf` | The file Diskyard writes its Samba shares to. |
| `nfsExports` | `/etc/exports.d/diskyard.exports` | The file Diskyard writes its NFS exports to. |
| `allowBackupHooks` | `false` | `true` lets admins give backup jobs [commands before and after](jobs.md#commands-before-and-after), run as root. |
| `allowLVMSnapshots` | `false` | `true` lets backup jobs snapshot any LVM volume, which reaches files outside `shareRoots`. |
| `declarativeUsers` | `false` | `true` when the machine's own configuration makes its accounts, as on NixOS with `users.mutableUsers = false`. Diskyard then creates and deletes no Unix accounts, only the Samba passwords of accounts that exist. |

The agent reads the file when it starts:

```bash
sudo systemctl restart diskyardd
```

`backupRoots`, `allowBackupHooks` and `allowLVMSnapshots` are read again each time a backup needs them, so changing them needs no restart.

A key the agent does not know, for example a misspelt one, stops it from starting; so does a path that is not absolute. `journalctl -u diskyardd` names the file and the problem. This matters when you [go back to an earlier version](upgrade.md#go-back-to-an-earlier-version).

### The console's share folders

**System → Settings** has **Folders that can be shared**. The list is kept in the database and used by some checks in `diskyard-web`, such as where a backup may be restored. The agent always enforces `agent.json`, whatever the console says. Keep the two lists the same.

## Declarative configuration

`diskyard serve --config FILE` reads a JSON file of settings, shares, jobs, alert destinations and remote mounts at start, makes the database match it, and locks the console's settings against changes (declarative mode). `--declarative` alone locks them without a file. Add the flags to `ExecStart` in a drop-in.
