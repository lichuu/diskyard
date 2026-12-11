# Btrfs, LVM and disk guidance

The Storage page shows Btrfs filesystems and LVM volume groups next to the ZFS, mdadm, SnapRAID and mergerfs pools, and offers the steps that replace a pool's member or add a disk. A person picks a new disk from the disks in no pool and gets numbered commands with a Copy button each. diskyard runs none of them: the dialog only reads `GET /api/storage/guide`.

## Sub-features

- `storage-stack` the Btrfs pool (tag "Btrfs raid1", its devices with their error counts, the last scrub) and the LVM pool (physical volume, "Logical volumes" with layout, mount point and thin pool fullness); a blank disk says "Not in a pool, empty".
- `guide-replace` "How to replace this disk" on a member whose disk SMART warns about: the dialog lists the disks that can be the new one (size, model, serial) and, folded, the ones that cannot with the reason; picking one shows the ZFS replace steps.
- `guide-add-btrfs-phone` "How to add a disk" on the Btrfs pool, on a phone in dark: `btrfs device add` with its warning before it, the optional balance, and "Choose another disk" going back to the list.
- `guide-add-snapraid` the SnapRAID add: a line to put in `/etc/snapraid.conf` (shown as "In /etc/snapraid.conf:"), then `snapraid sync`.
- `guide-fold` the replace dialog on an open folding phone.
- `help-storage` and `help-storage-phone` the Help page "Disks and pools".

## How to get to it (user POV)

- Sidebar `Storage` (on a phone, the bottom bar), then the pool's card.
- "How to replace this disk" sits under the members that need it; "How to add a disk" under the members of a pool that can grow. LVM pools have neither (the steps are not worked out), nor does a Btrfs filesystem that is not mounted.
- From a terminal: `diskyard storage replace POOL MEMBER [DISK]`, `diskyard storage add POOL [DISK...]`.

## Driving it with verify

Preconditions:

- The demo (`verify launch demo`). Its tank member on `sdc` has reallocated sectors, so it is offered for replacing, and `sdk` (8 TB, serial WD-DEMO0013) is the blank disk. Everything else is healthy.

- **The pools.** Run `verify browser --run storage-stack 'click=button|Open the demo' 'click=button|Storage' 'see=Btrfs raid1' 'see=all 2 devices are present' 'see=vg0' 'see=Logical volumes' 'see=isos' 'see=Not in a pool, empty' look=stack shot=stack`.
- **Replace.** Run `verify browser --run guide-replace 'click=button|Open the demo' goto=storage 'click=button|How to replace this disk' 'see=Choose the new disk.' 'see=Disks not offered' look=pick shot=pick toggle=sdk 'click=button|Show the steps' 'see=zpool replace tank' 'see=Run these yourself as root' look=steps shot=steps`. The steps screenshot shows the warning above `zpool replace` and the by-id path of the new disk.
- **Add, Btrfs, phone.** Run `verify browser --run guide-add-btrfs-phone --phone --dark 'click=button|Open the demo' goto=storage "js=document.querySelector('[aria-label=\"Pool srv\"] .guide-add button').click()" 'see=Add a disk to srv' toggle=sdk 'click=button|Show the steps' 'see=btrfs device add' look=btrfs shot=btrfs 'click=button|Choose another disk' 'see=Choose the new disk.'`.
- **Add, SnapRAID.** Run `verify browser --run guide-add-snapraid 'click=button|Open the demo' goto=storage "js=document.querySelector('[aria-label=\"Pool snapraid\"] .guide-add button').click()" toggle=sdk 'click=button|Show the steps' 'see=/etc/snapraid.conf' look=sr shot=sr`.
- **Help.** Run `verify browser --run help-storage 'click=button|Open the demo' 'click=button|Help' 'click=link|Disks and pools' 'see=How to replace this disk' 'see=Cases it does not write out' look=page shot=page`.

## Gotchas

- Every pool card has a "How to add a disk" button with the same name, so `click=button|How to add a disk` picks the first (tank). Reach another pool's through its card, `[aria-label="Pool NAME"] .guide-add button`, as above.
- The disk choices are labelled by the disk's name alone (`toggle=sdk`), not by the long line of size, model and serial beside them.
- The tank member's name is its by-id name; the dialog title is "Replace a disk in tank" and the member is named in the body, so a long name does not wrap the title on a phone.
- On a phone the Help tables stack and hide their header row: `see=` a cell's text, not a column heading.
- The demo's LVM is read directly (dev mode sees every device). On a packaged install the service's sandbox hides the disks and the groups come from the report of `diskyard-smart.service`; that path is driven in [storage-lvm-reader.md](./storage-lvm-reader.md).
- Nothing here changes anything, so there is no state to check: `steps.log` lists no API call but the sign-in `POST /api/login`.
