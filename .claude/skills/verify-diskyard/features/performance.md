# Performance

The Performance page charts the history diskyard records every 10 seconds from `/proc` and `/sys`: disks read and written, network in and out, processor and memory, space used per pool, and SMB clients. A range switch (Hour, Day, Month, Year) sets one time axis for four charts; each chart has a readout for the moment pointed at or chosen with the keyboard, and a table of now, average and peak. Below the charts each disk and each interface has a sparkline and its own numbers. The rules are in `DESIGN.md`, "Performance history".

## Sub-features

- `perf-empty` a fresh dev host: the page says recording began less than 2 minutes ago, the charts say `Not enough history yet`, and the space chart says no pool reports its used space (the dev host's pools do not).
- `perf-seeded` a dev host seeded with 20 days (`HOST/fake/history-seed.json`, `{"days": 20}`): the hour is full, and the month says recording began 20 days ago and draws from there.
- `perf` the demo's two years: the disks and the shown interfaces (`vmbr0`, `tailscale0`) are listed, the bridge's port and the guests' `tap`/`veth` interfaces are not, SMB clients are in the network table; keyboard reading (Home, End, arrows) moves one cursor across every chart and keeps the readout and the slider's `aria-valuetext` the same; the year has the forecast sentence `At this rate, full in about`.
- `perf-look-<size>-<scheme>` the page, the lower charts, the per-disk and per-interface cards and the Day range at 1360, 951, 669 and 390 px wide, light and dark, each checked by `look`.

## How to get to it (user POV)

- Sidebar: `Performance`, after `Storage`. On a phone it is under `More`.
- Address: `#/performance`.
- Members (a person with only a share account) never see it; viewers do.

## Driving it with verify

The recipes are in `../all`, after `alerts-viewer`, as one block with its own launches.

- **Empty.** `verify launch`, then `verify browser --run perf-empty signin goto=performance 'see=diskyard started recording less than 2 minutes ago' 'see=Not enough history yet'`.
- **Seeded.** Make a seed directory with `fake/history-seed.json` containing `{"days": 20}` and launch with `DISKYARD_VERIFY_SEED=<dir> verify launch`; the server fills the past at start. Any whole number of days from 1 to 730 works.
- **Demo.** `verify launch demo`, then `'click=button|Open the demo' goto=performance`. The demo seeds two years, so every range is full and the space forecast shows.
- **A moment.** Focus a chart with `js=document.querySelector('.perf-plot svg').focus()`, then `press=Home`, `press=End`, `press=ArrowLeft`; the cursor is the `.perf-cursor` line, and the slider's `aria-valuenow` is the point's index.
- **Switching range.** The old range stays on screen (dimmed) until the new one arrives, so wait on the note under a chart (`"2 minutes"`, `"an hour"`, `"a day"`) rather than a `see=` that the old range also satisfies.

## Gotchas

- The page reads `GET /api/history` and polls it (every 10 s for the hour, slower for longer ranges), so a screenshot taken right after launch may show the newest point as a gap in the processor line: a rate needs two samples.
- `see=At this rate` also matches on the Hour range: the forecast is in the list under the space chart whatever the range.
- Times in the readout and on the axis are in the browser's time zone; year-range points are whole UTC days.
- The dev and demo history come from a synthetic model written to the fake host's `proc/` and `sys/` (`internal/history/synth.go`), so the numbers are smooth waves; real hosts are proven by the unit tests' sample files and the trial, not here.
