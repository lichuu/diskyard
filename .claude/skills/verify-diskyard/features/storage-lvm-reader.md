# LVM through the helper unit

The packaged web service can't open the disks, so `diskyard-smart.service` reads LVM for it (the same fixed `vgs`, `pvs` and `lvs`) and writes `lvm.json` in the state directory. When the service can't see a physical volume's device node, the Storage page builds the volume groups from that report; when there is no report it can use, the `lvm` line under the pools says why instead of showing no groups as if there were none.

## Sub-features

- `lvm-reader` the volume group `media` and its logical volume `films` (mounted on `/srv/films`, which the service works out from its own mount table) read from the report, with no `lvm:` line.
- `lvm-reader-phone` the same on a phone in dark.
- `lvm-reader-stale` a report 20 minutes old: no group, and "LVM isn't shown: diskyard-smart.service hasn't reported since ... Check "journalctl -u diskyard-smart.service"."
- `lvm-reader-missing` no report: "... hasn't reported since it was started at ...".
- `lvm-reader-damaged` a report that doesn't parse: the `lvm` line says "couldn't read the LVM report of diskyard-smart.service: ...".

## How to get to it (user POV)

- Sidebar `Storage` (on a phone, the bottom bar). The group is a pool card; the `lvm:` line sits under the disks with the other sources' notes.
- From a terminal, `sudo diskyard storage` reads LVM directly; `systemctl start diskyard-smart.service` writes a new report.

## Driving it with verify

Preconditions, all written into a seed directory and launched with `DISKYARD_VERIFY_SEED` so the first storage read sees them (the `all` script does this):

- `fake/lsblk.json`: disk `sdx` with partition `sdx1`, `fstype` `LVM2_member`.
- `fake/vgs.json`, `fake/pvs.json`, `fake/lvs.json`: empty reports, so LVM counts as installed but a direct read would show no group.
- `fake/hidden-devices.txt`: `/dev/sdx1`, which the fake host then treats as missing from its `/dev`, as the packaged service's private `/dev` does.
- `services.json`: `{"diskyard-smart.service":"inactive"}`, so starting the reader succeeds.
- `proc/mounts`: `/dev/mapper/media-films` on `/srv/films`.
- `lvm.json` (mode 0600, at the root of the fake host, beside `state.json`): one group `media` on `/dev/sdx1` with a linear volume `films`, `readAt` now.

Then:

- **Read through the report.** `verify browser --run lvm-reader signin goto=storage 'see=media' 'see=Logical volumes' 'see=films' 'see=/srv/films' 'see=Its physical volume is present, with 1 logical volume.' 'gone=lvm:' look=lvm shot=lvm aria=lvm`.
- **Stale.** Rewrite `lvm.json` with `readAt` 20 minutes ago, wait 11 seconds, then `verify browser --run lvm-reader-stale signin goto=storage 'click=button|Refresh' "see=LVM isn't shown: diskyard-smart.service hasn't reported since" 'see=journalctl -u diskyard-smart.service' 'gone=films' look=stale shot=stale`.
- **Missing.** Delete `lvm.json`, wait 11 seconds, Refresh: `"see=hasn't reported since it was started at"`.
- **Damaged.** Write `{"version":1,` to `lvm.json` (mode 0600), wait 11 seconds, Refresh: `"see=couldn't read the LVM report of diskyard-smart.service"`.

## Gotchas

- Refresh re-reads only when the last read is at least 10 seconds old, hence the waits.
- The fake host waits one second for a new report and has no two-minute grace after starting the reader (no reader ever writes one there), so the stale and missing notes show at once. A real install says "Waiting for the first LVM report from diskyard-smart.service." for up to two minutes after it first starts the reader.
- The page drops the "Healthy: " lead of a pool's summary; match the rest.
- The service's own notes are ASCII (`isn't`), unlike the page's own text (`isn’t`).
- Nothing here changes anything: `steps.log` lists no API call but `POST /api/login`.
