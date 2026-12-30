# Command line

`diskyard` is the command line of the console. `diskyard --help` lists the commands, and `diskyard COMMAND --help` their flags.

## Where it runs

On the server, run it as `_diskyard`:

```bash
sudo -u _diskyard diskyard share list
```

It then opens the database in `/var/lib/diskyard` and talks to the agent on `/run/diskyard/agent.sock` itself, with admin rights. Flags change where it looks: `--db`, `--master-key`, `--agent-socket`.

From another machine, most commands can use the API instead. Give the address and an [API key](accounts.md#api-keys):

```bash
export DISKYARD_URL=https://nas.example.com
export DISKYARD_TOKEN=dky_…
diskyard share list
```

`--url` and `--token` do the same per command. The key's scopes limit what works. With either set, the command goes to the API, also on the server; the default address is `http://127.0.0.1:8480`.

`--json` prints machine-readable JSON where a command offers it.

## Commands

| Command | Does |
| --- | --- |
| `setup` | Adds the include line for Diskyard's Samba file to `smb.conf`. |
| `passwd` | Sets the password of the account `admin`, read from standard input; creates it if needed. |
| `setup-code` | Prints a one-time code to create the first admin in the console, valid for an hour. |
| `status` | Samba, NFS and share state as JSON. |
| `doctor` | Checks the agent, Samba, NFS and the database, and on the server itself which backup programs are installed. |
| `share` | `list`, `show`, `create`, `edit`, `delete`, `clients`, `disconnect`, `apply`, `import`. `create` and `edit` take `--dry-run`. `import` lists the hand-written Samba and NFS shares it can take over, and imports those you name. See [Shares](shares.md). |
| `user` | Share users: `list`, `add`, `passwd`, `rm`, `link`, `unlink`. Passwords come from `--password` or standard input. |
| `folder` | `list`, `add`, `set`, `perms`: folders in the share roots and their owner, group, mode and ACLs. `perms --dry-run` shows a change without making it. |
| `storage` | Without a subcommand: disks, SMART health and pools. `adopt`, `release`, `balance`, `preview` and `folder` (folder rules: `list`, `save`, `activate`, `pause`, `resume`, `move`, `drain`, `detach`, `delete`, `schedule`, `schedules`, `unschedule`, `run-schedule`, `history`, `log`). See [Storage](storage.md) and [Folder placement](folders.md). |
| `snapshot` | `list`, `create`, `delete`, `ls`, `restore`, `history`, `log`, `unschedule` for share snapshots. |
| `job` | `list`, `trigger`, `cancel`, `runs`, `log`, `schedule`, `pause`, `resume`, `rename`, `program` (`rustic` or `restic`, for a job on a restic repository). See [Jobs](jobs.md). |
| `backup` | `list`, `run`, `snapshots`, `ls`, `restore` for Rustic and restic backup jobs. See [Restoring files](restore.md). `size` shows how big the repositories are and about what they cost, `measure` measures one now, `price` sets what its storage costs (`--per-tb`, `--free-gb`, `--none`). See [Size and cost](jobs.md#size-and-cost). |
| `import unraid` | See [Importing from Unraid](unraid.md). |
| `key` | API keys: `list`, `add`, `rm`. |
| `alert` | `list` (`--all` with resolved ones), `test`. |
| `audit` | The newest audit log entries (`--limit`, default 100). |
| `client` | `list`: connected SMB and NFS clients. |
| `mcp` | MCP on standard input and output. See [MCP](accounts.md#mcp). |
| `openapi` | Prints the API's OpenAPI 3.1 schema. |
| `serve` | Runs the console; used by `diskyard-web.service`. See [Configuration](configuration.md#diskyardenv). |
| `dev` | Runs the console against a simulated server, for trying it out. |

Commands that change storage (`storage adopt`, `release`, `balance`, `folder activate`, …) show the plan and ask for its confirmation phrase, or take it with `--confirm`.

## Examples

```bash
# A share for everyone to read, that alice and bob may write to
sudo -u _diskyard diskyard share create media --path /srv/media --access secure --users alice:rw,bob:rw

# Export it read-only over NFS to one network
sudo -u _diskyard diskyard share edit media --nfs 192.0.2.0/24,ro

# Run a job now and wait for it (the ID is in `job list`)
sudo -u _diskyard diskyard job list
sudo -u _diskyard diskyard job trigger 3f9a1c2b4d5e6f70

# Show what giving a group read and write on a folder would change
sudo -u _diskyard diskyard folder perms /srv/media --grant @family:rw --dry-run
```
