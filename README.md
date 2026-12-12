# Diskyard

Manage Linux file shares, disks, snapshots and backups from a web console, the command line or an MCP client.

**Already running V1?** [Preview the upgrade](#upgrade-from-v1) before replacing the installed package. V1 and V2 write to the same Samba and NFS files.

## Try it locally

From the repository root, with Docker, Make, Node.js and npm installed, run

```bash
make ui build
./bin/diskyard dev --listen 127.0.0.1:8480
```

Open [the console](http://127.0.0.1:8480) with password `dev-password`. The demo uses a simulated host. Keep it on localhost.

## Install on a new Debian or Ubuntu server

These commands build the default amd64 package. It creates the `_diskyard` account and installs two systemd units. Run the setup commands on the server.

```bash
make package
sudo apt install ./dist/diskyard_2.0.0-dev_amd64.deb
sudo systemctl enable --now diskyardd
sudo -u _diskyard /usr/local/bin/diskyard setup
systemd-ask-password 'New Diskyard admin password' | sudo -u _diskyard /usr/local/bin/diskyard passwd
sudo systemctl enable --now diskyard-web
sudo -u _diskyard /usr/local/bin/diskyard status
```

To choose the first password in the browser, skip the `passwd` command and run `sudo -u _diskyard diskyard setup-code` after starting the web service. Enter the code in the console within one hour.

`setup` adds an include to Samba's configuration. Check that the password command succeeds before starting the web service. The console listens on the server's loopback address. For remote access, run `ssh -L 8480:127.0.0.1:8480 user@server` on your workstation and open [localhost](http://127.0.0.1:8480).

The privileged agent accepts requests over a local Unix socket and uses the network for remote operations. Its default share roots are `/srv` and `/mnt`. For custom paths, set `shareRoots`, `sambaMain`, `sambaInclude` or `nfsExports` in root-owned `/etc/diskyard/agent.json` before starting the agent. Match those paths to the server's configuration.

Removing or purging the Debian package stops and disables the services but retains `/var/lib/diskyard` (state, keys and migration rollback archives) and `/etc/diskyard` configuration. Delete those directories manually if you want to wipe a host.

## Upgrade from V1

1. Keep a copy of the V1 installer, service files and configuration. Back up the server's data separately. Build V2 with `make package`, then preview from the build directory on the V1 server.

   ```bash
   sudo ./bin/diskyard migrate --dry-run
   ```

   Compare the report against your shares, access rules, schedules and credentials. Resolve blockers and review skipped settings before continuing. For nonstandard locations, pass the same `--from` and `--config` options to both migration commands. Match any custom paths in the agent policy above.

2. Wait for running jobs to finish. Stop V1 and any separately scheduled V1 tasks. Keep the web console offline during migration.

   ```bash
   sudo systemctl disable --now diskyard.service
   sudo apt install ./dist/diskyard_2.0.0-dev_amd64.deb
   sudo systemctl enable --now diskyardd
   sudo /usr/local/bin/diskyard migrate --apply
   ```

   **Save the rollback directory printed by the command.** It contains sensitive files. This step can change live shares immediately. Check the host sync result separately from the database migration result. Stop here if the host failed to apply the configuration.

3. Set a new admin password because the V1 password hash cannot be reused. Check the Samba include and host state before opening the console.

   ```bash
   systemd-ask-password 'New Diskyard admin password' | sudo -u _diskyard /usr/local/bin/diskyard passwd
   sudo -u _diskyard /usr/local/bin/diskyard status
   sudo systemctl enable --now diskyard-web
   ```

4. Check that `includeActive` and `inSync` are true for a Samba installation. Test read and write access from a client, re-enter the credentials listed in the report, replace V1 API keys and verify job schedules. Restore a sample file before relying on a backup. V1 snapshot names use a different timestamp format and won't appear in Windows Previous Versions under V2.

**Jobs marked for review cannot run, even manually.** V2 skips mirrors with no matching share path. Check exclusions before copying files and retention before pruning snapshots. If the proposed behavior is safe, submit the reviewed job settings through `PUT /api/v1/jobs/{id}` with `migrationReview` removed from the spec. Otherwise leave the job disabled.

### Roll back

Stop V2 and use its binary to restore the saved files **before** reinstalling V1. Replace the example path with the exact directory printed during migration.

```bash
sudo systemctl disable --now diskyard-web diskyardd
sudo /usr/local/bin/diskyard migrate --rollback /path/to/v1-backup-directory
```

Check the restored files and reload results. Reinstall the saved V1 package or binary and units, then re-enable `diskyard.service` and any tasks you stopped. Rollback restores configuration, not changes to user files or disks.

## Recovery and testing

The configuration export includes shares, schedules, routes, mounts and account links. It excludes stored secrets and file contents. Keep the export private, store credentials separately and maintain independent backups of your data.

Run `make check` for the Go, UI and disposable Debian integration checks. The API reference is at `/api/docs` on a running server. Use `diskyard --help` for commands and `diskyard share create --help` for share previews.
