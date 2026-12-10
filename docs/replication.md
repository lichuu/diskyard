# Replication

Replication keeps a copy of a share's snapshots on another pool or another
server. Each run sends only what changed since the last one. The copy has the
same history of snapshots as the share, and it is only as good as the last
run.

It works with ZFS (`zfs send` and `zfs receive`) and Btrfs (`btrfs send` and
`btrfs receive`). The share's folder must be a ZFS dataset or a Btrfs
subvolume of its own, since replication sends snapshots and a plain folder has
none. To keep a copy of a plain folder somewhere else, add a
[backup](backups.md) instead.

Replication is not a backup tool of its own. If a file is deleted on the share
and the deletion reaches the copy, the copy still has the file in its older
snapshots, but only for as long as those snapshots are kept. A copy on another
server does protect against this server dying, its pool failing, or the share
being destroyed.

## Setting one up

On the Backups page, press **Add a backup**, then **Replicate a share's
snapshots to another server**. The form has three steps.

1. **What and where.** Choose the share. Then say where the copy goes:
   - **Another server, over SSH**: its name or address, the SSH port (empty
     is 22), and the account diskyard signs in as there (empty is
     `diskyard`). For a ZFS share, give the dataset the copy becomes, such as
     `tank/copies/media`; the first run makes it, but the dataset above it
     must exist. For a Btrfs share, give the subvolume the snapshots go in,
     such as `/mnt/copies/media`.
   - **Another pool or disk on this server**: just the dataset or
     subvolume. It cannot be the share's own dataset, or inside it.
2. **When.** By default a replication runs after each scheduled snapshot of
   the share, so the copy is at most one snapshot behind. Or give it a time
   of its own, such as 01:00 every day. A share with no snapshot schedule is
   replicated daily at 03:00 unless you give it a time; each run then takes
   a snapshot of its own to send. Here you can also limit the speed, and
   choose whether old snapshots are removed from the copy (see below).
3. **Set it up there.** The page shows the commands to run on the other
   server, with diskyard's public key already in them, and asks you to trust
   that server. Then **Test the connection** signs in as a run would and
   looks for the place the copy goes. Nothing is sent. Press **Replicate**
   to save; the first run sends everything, and later runs only what changed.

The same can be set in `/etc/diskyard/config.json`, under `replications`.
When both have one for the same share, the config file's is the one in use.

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

Leave out `schedule` to run after each scheduled snapshot, or give one, such
as `"schedule": { "at": "01:00" }`. Leave out `host` for a copy on this
server.

## Setting up the other server

diskyard has an SSH key of its own for replication. It is made the first
time the page shows the set-up steps, or with `sudo diskyard replicate key`.
The private half stays in diskyard's secrets folder, readable by root only.
diskyard never reads or changes root's own `~/.ssh`, and it keeps the host
keys it trusts in a file of its own.

The steps the page shows, for a ZFS copy on `backup.example.com` received by
an account called `diskyard`, are these, run there as root:

1. Make the account. It has a shell, since SSH runs each command through it,
   and no password that works:

   ```sh
   useradd --system --create-home --shell /bin/sh --password '*' diskyard
   ```

2. Let diskyard's key in, and nothing else. `restrict` turns off port
   forwarding, a terminal and the other extras of a login. The page fills in
   the real key.
3. Make the dataset the copy goes under, if it is not there:

   ```sh
   zfs create -p tank/copies
   ```

4. Let the account receive under it, and do nothing else:

   ```sh
   zfs allow -u diskyard create,mount,receive tank/copies
   ```

   `receive` lets it receive a stream, `create` make the copy's dataset,
   and `mount` is needed by `receive` itself (see `zfs-allow(8)` and
   `zfs-receive(8)`). With old snapshots removed from the copy, the set is
   `create,destroy,mount,receive`.

The other server's shell must be a POSIX one, such as `sh`, `bash` or `dash`:
diskyard quotes each word of its commands for it.

**Btrfs needs root there.** `btrfs receive` can only be run by root, so a
Btrfs copy on another server is received by root. The key is still limited
by `restrict`, but an account that can receive can change anything on that
server. Keep that server for copies.

### Trusting the server

Before the first run, diskyard asks the other server for its host key and
shows its fingerprint. Check it on that server:

```sh
ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub
```

If the two match, press **Trust this server**. From a terminal,
`sudo diskyard replicate trust backup.example.com` shows the keys, and
`--fingerprint SHA256:…` trusts one.

diskyard connects only to a server whose key it trusts. If the key ever
changes, runs fail and say so; diskyard never accepts a new key on its own.
That happens when the server is reinstalled, and also when something else
answers in its place. Check the key on the server itself before you trust
the new one on the page.

## What the page shows

Each replication has a card under **Copies on another server**: where the
copy is, when it runs, the last run and what it sent, and the newest
snapshot the copy has. While a run goes on, it shows which snapshot is being
sent and how much. **Run now** starts a run, **Stop** ends one (what was
received is kept, and the next run goes on from there), **Edit** and
**Remove** change or end the replication. Removing it leaves the copy where it
is. Someone who can only look sees the same cards without the buttons.

A share's snapshots also say, in one line, whether and where the share is
replicated.

You get an alert when a run fails, and when the copy is more than twice its
interval behind the share: two days for a daily replication, for example.

## How a run works

- diskyard sends its own snapshots, the ones taken on the share's schedule.
  The first run sends the oldest in full, then each newer one as the
  difference from the one before.
- A run finds the newest snapshot both sides have by its ZFS identity, not
  its name. On ZFS it keeps a bookmark of the last snapshot sent, so the next
  run can start from it even if the snapshot itself has been removed here.
  (Bookmarks, not holds: a held snapshot would keep the schedule from removing
  it.)
- The copy is received unmounted, and a send that stops part way, by Stop, a
  restart or a dropped connection, goes on from where it stopped next time.
- An encrypted ZFS share is sent as it is stored (`zfs send -w`). The other
  server never sees the data, and the copy cannot be opened without the
  share's key. Keep that key somewhere other than this server.
- With **Remove old snapshots from the copy**, the copy keeps as many hourly,
  daily, weekly and monthly snapshots as you say. Only snapshots diskyard
  sent are removed, and never the newest one both sides have.

## The copy has changed

diskyard never throws away anything on the copy to make a run fit. When the
copy has been written to, or has snapshots the share does not have, or
shares no snapshot with the share, the run fails, says which, and changes
nothing. There are two ways out:

- **Roll the copy back** to the last snapshot both sides have, on the other
  server. This throws away whatever was written there since:

  ```sh
  zfs rollback -r tank/copies/media@diskyard-hourly_2026-01-01_00.00.00Z
  ```

  The failed run names the snapshot. For Btrfs, delete the snapshots on the
  copy that the share does not have.
- **Give the replication a new target**, such as `tank/copies/media2`. The
  next run sends a new full copy there. Remove the old copy once the new one
  is there.

A copy that is mounted and has files changed in it counts as written to. To
read files on the copy, use its snapshots (below), not the copy's own folder.

## Getting files back

Files come back from the copy on the server that holds it. Each snapshot is
there, read-only:

- ZFS: mount the copy read-only and look in its snapshots, which ZFS shows
  in the hidden `.zfs/snapshot` folder:

  ```sh
  zfs set readonly=on tank/copies/media
  zfs mount tank/copies/media
  ls /tank/copies/media/.zfs/snapshot/
  ```

  An encrypted copy first needs its key: `zfs load-key tank/copies/media`.
- Btrfs: each snapshot is a read-only subvolume in the copy's folder, such as
  `/mnt/copies/media/diskyard-daily_2026-01-01_00.00.00Z`.

Copy what you need out of a snapshot, with `cp`, `rsync` or `scp`. If this
server is gone and the copy should become the share, set the share up on
that server instead; diskyard does not do that move for you.

## What it does not do

- Receive copies from other servers as a feature of its own, or replicate a
  whole pool. It replicates shares.
- Turn the copy into the share (fail over), or swap the two back.
- Compress, buffer or encrypt the stream beyond what SSH and `zfs send -w`
  already do.
- Work with plain folders, LVM or anything other than ZFS and Btrfs.

## From a terminal

```sh
sudo diskyard replicate list            # every replication, last run, how far behind
sudo diskyard replicate show media      # one, with its problems and last runs
sudo diskyard replicate run media       # start a run now
sudo diskyard replicate stop media      # stop the run going on
sudo diskyard replicate log media       # the end of the latest run's log
sudo diskyard replicate key             # diskyard's public SSH key
sudo diskyard replicate trust backup.example.com
```

Each run is the systemd unit `diskyard-replicate@SHARE.service`, so
`journalctl -u diskyard-replicate@media` shows it too.
