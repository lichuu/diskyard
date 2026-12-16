# Upgrading and going back

## Before you upgrade

1. Read the release notes of every version between yours and the new one.
2. Wait until no storage operation runs (**Storage**, **Running now**) and no long job is in the middle of its work.
3. Take a copy of Diskyard's state, as in [Backing up Diskyard](backup-diskyard.md#by-hand). It is the only way back to the old database.

`diskyard --version` prints the installed version.

## Upgrade

```bash
sudo apt install ./diskyard_<version>_amd64.deb
sudo systemctl restart diskyardd diskyard-web
```

The package does not restart the services itself: the old version keeps running until you restart them.

- `diskyard.env` and `agent.json` are configuration files of the package: an upgrade keeps your edits. If the new version changed a file you edited too, `apt` asks which to keep.
- The database is brought up to date when `diskyard-web` starts. It is never changed back.
- Stopping `diskyard-web` asks running tools (rsync, restic, rclone, `zfs send`) to stop and records their runs as interrupted. Jobs whose time passed while it was down run once when it is back.
- Storage operations run in `diskyardd`. Restart it only when none runs.

## Go back to an earlier version

1. **Undo new keys in `agent.json`.** An older `diskyardd` refuses to start when the file has a key it does not know, with `parse agent policy /etc/diskyard/agent.json … unknown field` in `journalctl -u diskyardd`. Remove the keys that the newer version added, or that you added for it.
2. Install the older package:

   ```bash
   sudo apt install --allow-downgrades ./diskyard_<older-version>_amd64.deb
   sudo systemctl restart diskyardd diskyard-web
   ```

3. Nothing checks that the earlier version can work with the newer database. If it misbehaves, stop both services and restore the copy you took before the upgrade. Everything changed since then (shares, jobs, job history, accounts) goes back to that copy.
