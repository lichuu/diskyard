# Performance

The Performance page charts disk reads and writes, network traffic, processor
and memory use, and how full each pool is. It keeps up to two years of
history, without a database.

## Read the charts

Choose **Hour**, **Day**, **Month** or **Year** at the top. All charts cover
the same time range, so they line up.

The table under each chart gives three numbers per line:

- **Now**: the latest reading.
- **Average**: over the whole range.
- **Peak**: the highest reading in the range. On Day, Month and Year each
  point is an average (over 2 minutes, an hour or a day), but the peak is the
  highest 10-second reading, so a short burst still shows in the table.

To read one moment, point at a chart or tap it. With a keyboard, Tab to a
chart and use the arrow keys. Page Up and Page Down move further, Home and End
go to the start and the latest reading, and Escape lets go. The line above the
chart gives the numbers at that moment, and every chart follows it.

Lines differ by pattern as well as colour: solid, dashed, then dotted, as in
the key beside each table row.

A gap in a line means nothing was recorded, usually because diskyard or the
server wasn't running. Gaps aren't drawn as zero.

### The charts

- **Disks**: reads and writes per second, all disks together.
- **Network**: traffic in and out per second over the interfaces listed below.
  The table also shows how many computers are connected to SMB shares.
- **Processor and memory**: processor and memory use as a percentage. The
  table also shows the load average, roughly how many programs were waiting
  to run.
- **Space used**: how full each pool is, as a percentage. The chart shows the
  three fullest pools; the list under it names every pool.

### Each disk and each network interface

Below the charts, each disk and network interface has a small chart of its
own.

For a disk, it shows how **busy** the disk was: the share of time it spent
working. A disk near 100% while the others idle is the bottleneck, often a
failing disk or a pool that leans on one disk.

Interfaces share one scale, so you can see which one carries the traffic. The
loopback is left out, as is anything inside a bridge or bond, such as a
virtual machine's or container's network on Proxmox VE. That traffic is
counted on the bridge.

## When a pool will be full

With at least 14 days of history and steady growth, the list under the Space
used chart estimates when a pool will be full, such as "At this rate, full in
about 5 months." There's no estimate when the pool is shrinking, holding level
or changing too unevenly. One large copy can change it.

## When the page is empty

Recording starts when diskyard starts. A new install says how long ago that
was, and the charts fill in from there.

ZFS pools, Btrfs filesystems and mergerfs pools report used space. Linux RAID
and SnapRAID don't, so they have no line on the Space used chart. Neither does an
LVM volume group: its used space is the space given to its volumes, which is
usually all of it.

## Where the history is kept

Readings are taken every 10 seconds and kept in memory: every 10 seconds for
the last hour, every minute for the last day, every 15 minutes for the last 30
days and every day for the last two years. They're saved every 10 minutes, and
on shutdown, to `history.json.gz` beside the settings (normally
`/var/lib/diskyard`). Only root can read the file, and it stays under a few
megabytes.

If the file can't be read, for example after a disk problem, it's renamed to
`history.json.gz.unreadable`, the page says so, and a new history starts.

## From the command line and an assistant

`diskyard history` prints the same numbers as a table: now, average and peak
for each line. Add `--range day` (or `month`, `year`) for a longer range, and
`--json` for the full record. It reads the file the running server saves, so
it can be up to 10 minutes behind.

Assistants connected over MCP can read it with the `get_history` tool.

Anyone who can sign in can see this page. People with only a share account
can't.

[Back to the README](../README.md)
