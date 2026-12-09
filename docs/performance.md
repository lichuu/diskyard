# Performance

The Performance page shows how hard the server has been working and how full
its pools are getting: how much the disks read and write, how much goes in
and out over the network, how busy the processor is, how much memory is in
use, and how much space each pool has used. It keeps up to two years of it,
without a database.

## Read the charts

Choose **Hour**, **Day**, **Month** or **Year** at the top. Every chart
covers the same stretch of time, so a moment on one lines up with the same
moment on the others.

Under each chart, the table gives three numbers for each line:

- **Now**: the latest reading.
- **Average**: the average over the whole range.
- **Peak**: the highest reading in the range. For the Day, Month and Year,
  each point on the line is an average (over 2 minutes, an hour or a day),
  but the peak is the highest 10-second reading, so a short burst still
  shows in the table even when the line smooths it out.

To read one moment, point at a chart, or tap it on a phone. With a keyboard,
press Tab to reach a chart and use the arrow keys; Page Up and Page Down
move further, Home goes to the start, End to the latest reading, and Escape
lets go. The line above the chart says the numbers at that moment, and every
chart shows the same moment.

The lines are told apart by their pattern as well as their colour: the first
is solid, the second dashed and the third dotted, as in the key beside each
row of the table.

A break in a line is a time when nothing was recorded, most often because
diskyard or the server was not running. It is left as a gap rather than
drawn as zero.

### The charts

- **Disks**: what every disk read and wrote together, per second.
- **Network**: what came in and went out, per second, over the interfaces
  listed further down. The table also gives the number of computers
  connected to SMB shares.
- **Processor and memory**: how busy the processor was, and how much memory
  was in use, both as a share of the whole. The table also gives the load
  average: roughly, how many programs were waiting to run.
- **Space used**: how full each pool is, as a share of its size. The chart
  draws the three fullest pools; the list under it names every pool.

### Each disk and each interface

Below the charts, each disk and each network interface has a small line of
its own.

For a disk, the line is how **busy** it was: the share of time it spent
working. A disk near 100% while the others idle is the one holding things
up, often a disk that is failing or a pool that leans on one disk.

The interfaces share one scale, so you can see at a glance which one carries
the traffic. diskyard leaves out the loopback, and anything inside a bridge
or a bond, such as a virtual machine's or a container's network on Proxmox
VE: that traffic is counted on the bridge itself.

## When a pool will be full

When diskyard has at least 14 days of a pool's history and the pool has been
filling steadily, the list under the Space used chart says when it will be
full at this rate, such as "At this rate, full in about 5 months."

It says nothing when the pool is shrinking, holding level, or changing too
unevenly to tell. A forecast is a guide, not a promise: one large copy
changes it.

## When the page is empty

diskyard begins recording when it starts. A new install says how long ago
that was, and the charts fill in from there: the hour within minutes, a full
year after a year.

ZFS pools and Btrfs filesystems report their used space. Linux RAID,
SnapRAID and mergerfs pools do not, so they have no line on the Space used
chart. An LVM volume group has no line either: what it calls used is the
space handed to its volumes, which is usually all of it.

## Where the history is kept

diskyard reads the numbers every 10 seconds and keeps them in memory: every
10 seconds for the last hour, every minute for the last day, every
15 minutes for the last 30 days and every day for the last two years. It
saves them every 10 minutes, and when it stops, to `history.json.gz` beside
its settings (normally `/var/lib/diskyard`). The file is readable only by
root and never grows past a few megabytes.

If the file cannot be read, for example after a disk problem, diskyard
renames it to `history.json.gz.unreadable`, says so on this page, and starts
a new history. Nothing is overwritten that could still be recovered.

## From the command line and an assistant

`diskyard history` prints the same numbers as a table: now, the average and
the peak for each line. Add `--range day` (or `month`, `year`) for a longer
stretch, and `--json` for the full record. It reads the file the running
server saves, so it can be up to 10 minutes behind.

An assistant connected over MCP can read it with the `get_history` tool.

Anyone who can sign in to look can see this page. A person who only has a
share account cannot.

[Back to the README](../README.md)
