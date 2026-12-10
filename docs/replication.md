# Replication

Replication sends a share's snapshots to another pool or server. Each run
sends only what changed. It works with ZFS and Btrfs, and the share's folder
must be its own dataset or subvolume. For a plain folder, use a
[backup](backups.md).

A deleted file stays on the copy only as long as the snapshots that hold it.

## Set up a replication

On the Backups page, click **Add a backup**, then **Replicate a share**. The
form has three steps.

1. **What and where.** Choose the share and a **Destination**:
   - **Another server, over SSH**: server, SSH port (default 22) and user
     (default `diskyard`). For ZFS, the dataset to create, such as
     `tank/copies/media`; its parent must exist. For Btrfs, the subvolume to
     receive into, such as `/mnt/copies/media`.
   - **Another pool or disk on this server**: the dataset or subvolume. It
     can't be the share's own dataset or inside it.
2. **When.** By default a run follows each scheduled snapshot, so the copy is
   at most one snapshot behind. Or set a time, such as 01:00 every day. A
   share with no snapshot schedule replicates daily at 03:00 unless you set a
   time, and each run takes its own snapshot. This step also has **Speed
   limit** and **Remove old snapshots from the copy**.
3. **Set it up there.** Run the commands shown on the other server, then
   trust it (see below). **Test the connection** checks the destination
   without sending anything. Click **Replicate** to save. The first run sends
   everything.

Replications can also go in `/etc/diskyard/config.json`, under
`replications`. The config file wins over the page for the same share.

```json
"replications": [
  {
    "share": "media",
    "target": { "host": "backup.example.com", "user": "diskyard", "dataset": "tank/copies/media" },
    "limit_kib": 20480,
    "keep": { "hourly": 24, "daily": 14, "weekly": 8, "monthly": 12 }
  }
]
```

Omit `schedule` to run after each scheduled snapshot, or set one, such as
`"schedule": { "at": "01:00" }`. Omit `host` for a copy on the same server.

## Setting up the other server

Replication uses a dedicated SSH key, created when the page first shows the
setup steps, or with `sudo diskyard replicate key`. The private key is
readable by root only. Root's own `~/.ssh` isn't used.

For a ZFS copy received by a `diskyard` account, run these as root on the
other server:

1. Create the account. It needs a shell, because SSH runs each command
   through it, but no usable password:

   ```sh
   useradd --system --create-home --shell /bin/sh --password '*' diskyard
   ```

2. Add the key to the account's `authorized_keys` with `restrict`, which turns
   off port forwarding, a terminal and other login features. The page fills in
   the real key.
3. Create the parent dataset, if it doesn't exist:

   ```sh
   zfs create -p tank/copies
   ```

4. Let the account receive under it, and nothing else:

   ```sh
   zfs allow -u diskyard create,mount,receive tank/copies
   ```

   `receive` also needs `mount` (see `zfs-allow(8)`). If old snapshots are
   removed from the copy, the set is `create,destroy,mount,receive`.

The other server's shell must be POSIX, such as `sh`, `bash` or `dash`.

**Btrfs needs root there.** Only root can run `btrfs receive`. The key is
still limited by `restrict`, but it can change anything on that server. Use
the server only for copies.

### Trusting the server

The page shows the other server's host key fingerprint. Check it on that
server:

```sh
ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub
```

If they match, click **Trust this server**. From a terminal,
`sudo diskyard replicate trust backup.example.com` shows the keys, and
`--fingerprint SHA256:…` trusts one.

If the key changes, runs fail until you trust the new one. Check it on the
server itself first: a changed key can mean a reinstall, or another machine
answering in its place.

## The Replication section

Each replication has a card under **Replication** on the Backups page, with
its destination, schedule, last run and the newest snapshot on the copy.

- **Run now** starts a run.
- **Stop** ends a run. The next run resumes where it stopped.
- **Edit** changes the replication.
- **Remove** stops replicating. The copy stays where it is.

You get an alert when a run fails, or when the copy falls more than twice its
interval behind (two days for a daily replication).

## How a run works

- Runs send the share's scheduled snapshots. The first run sends the oldest
  in full, then each newer one as an increment.
- On ZFS, a bookmark of the last snapshot sent lets the next run start from
  it even after the snapshot is removed here.
- The copy is received unmounted. An interrupted send resumes where it
  stopped.
- An encrypted ZFS share is sent raw (`zfs send -w`). The other server never
  sees the data, and the copy can't be opened without the share's key. Keep
  that key somewhere other than this server.
- With **Remove old snapshots from the copy**, the copy keeps as many hourly,
  daily, weekly and monthly snapshots as you set. Only snapshots that
  replication sent are removed, and never the newest one both sides have.

## The copy has changed

If the copy was written to, has snapshots the share doesn't have, or has no
snapshot in common with it, the run fails and changes nothing. To fix it:

- **Roll the copy back** to the last snapshot both sides have, on the other
  server. This discards anything written there since:

  ```sh
  zfs rollback -r tank/copies/media@diskyard-hourly_2026-01-01_00.00.00Z
  ```

  The failed run names the snapshot. For Btrfs, delete the snapshots on the
  copy that the share doesn't have.
- **Use a new destination**, such as `tank/copies/media2`. The next run sends
  a full copy there. Delete the old copy once the new one is complete.

Changing files in a mounted copy counts as writing to it. Read files from
the copy's snapshots instead.

## Restoring files

Restore from the copy on the server that holds it. Every snapshot is there,
read-only.

- ZFS: mount the copy read-only and look in `.zfs/snapshot`:

  ```sh
  zfs set readonly=on tank/copies/media
  zfs mount tank/copies/media
  ls /tank/copies/media/.zfs/snapshot/
  ```

  An encrypted copy needs its key first: `zfs load-key tank/copies/media`.
- Btrfs: each snapshot is a read-only subvolume in the copy's folder, such as
  `/mnt/copies/media/diskyard-daily_2026-01-01_00.00.00Z`.

Copy what you need with `cp`, `rsync` or `scp`. To make the copy the share,
set up the share on that server yourself.

## Not supported

- Replicating a whole pool, or receiving from other servers.
- Failing over to the copy, or back.
- Compressing, buffering or encrypting beyond SSH and `zfs send -w`.
- Plain folders, LVM, or anything other than ZFS and Btrfs.

## From a terminal

```sh
sudo diskyard replicate list            # every replication, last run, how far behind
sudo diskyard replicate show media      # one, with its problems and last runs
sudo diskyard replicate run media       # start a run now
sudo diskyard replicate stop media      # stop the current run
sudo diskyard replicate log media       # the end of the latest run's log
sudo diskyard replicate key             # the public SSH key
sudo diskyard replicate trust backup.example.com
```

Each run is the systemd unit `diskyard-replicate@SHARE.service`, so
`journalctl -u diskyard-replicate@media` shows it too.
