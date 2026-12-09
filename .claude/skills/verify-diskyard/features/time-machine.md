# Time Machine (beta)

A share can be a Time Machine destination for Macs, with an optional size cap. It is a beta, and every place that turns it on says so. The editor shows the Samba lines it adds, refuses what cannot work (a recycle bin, access without a sign-in), and, for a saved Time Machine share, says whether this server is telling Macs about it. The rules are in `DESIGN.md`, "Time Machine (beta)".

## Sub-features

- `tm-refused` turning it on shows the beta sentence; with the recycle bin also on, or with `Everyone reads and writes`, the preview says `Not ready to save` and why.
- `tm-on` the switch adds `vfs objects = fruit streams_xattr` and the `fruit:` lines; a cap adds `fruit:time machine max size = 500G`; before saving the editor says Samba must be restarted; after saving, the row has a `Time Machine (beta)` tag.
- `tm-not-found` with no Avahi on the fake host, the editor says Macs will not find the share, why, and how to connect by hand (Finder, Connect to Server).
- `tm-announced` with a fake Avahi that lists the share, the editor says the server is announcing it.
- `tm-look-<size>-<scheme>` the editor and the list at 1360, 951, 669 and 390 px wide, light and dark.
- `tm-off` turning it off removes the lines and the tag.

## How to get to it (user POV)

- `Shares`, open a share (or `New share`), under SMB: `Let Macs back up here with Time Machine`. Its options appear under it once it is on.
- The tag `Time Machine (beta)` is next to the share's name in the list.

## Driving it with verify

Preconditions: the `scans` share and the share user `scanner` with read and write access, as the `users` and `shares` recipes leave them, with the recycle bin off. The recipes are in `../all`, after `share-extras-kept`.

- **Refusals.** `verify browser --run tm-refused signin 'row=scans' 'toggle=Let Macs back up here with Time Machine' 'see=has not been tried with a real Mac yet' 'toggle=Keep deleted files in a recycle bin' 'see=Time Machine and the recycle bin cannot both be on' 'toggle=Keep deleted files in a recycle bin' 'toggle=Everyone reads and writes' 'see=Time Machine needs each Mac to sign in' 'click=button|Cancel'`.
- **On, with a cap.** `verify browser --run tm-on signin 'row=scans' 'toggle=Let Macs back up here with Time Machine' 'see=fruit:time machine = yes' 'fill=Most Time Machine may use, in GB|500' 'see=fruit:time machine max size = 500G' 'see=restart Samba after saving' 'click=button|Save share' 'see=Saved share scans' 'see=Time Machine (beta)'`, then `verify state tm-on`: `state.json` has `"timeMachine": true` and `"timeMachineMaxGB": 500`, `etc/samba/diskyard.conf` has the `fruit:` lines.
- **Not announced.** `verify browser --run tm-not-found signin 'row=scans' 'see=Macs will not find scans on their own' 'see=Connect to Server'`.
- **Announced.** Write `HOST/fake/smbd-b.txt` containing `WITH_AVAHI_SUPPORT`, `HOST/fake/avahi-browse.txt` with one resolved `_adisk._tcp` line whose service name is `@HOST@` and whose TXT has `dk0=adVN=scans,adVF=0x82`, and `HOST/services.json` `{"avahi-daemon":"active"}`; then `verify browser --run tm-announced signin 'row=scans' 'see=This server is announcing scans' 'gone=Connect to Server'`. Remove the three files afterwards.
- **Sizes.** The status sits below the fold: `js=document.querySelector(".timemachine").scrollIntoView({block:"center"})` before `shot=`.

## Gotchas

- Choosing `Everyone reads and writes` clears the people on the share, so going back to `Only people you choose` leaves nobody with write access, and the preview then says Time Machine needs someone to back up as. `tm-refused` cancels rather than going back.
- The status is asked for only when the editor opens on a share already saved with Time Machine on. A share just turned on says to restart Samba instead, because Samba announces a Time Machine share only when it starts.
- The fake `avahi-browse` answers whatever the file says; `@HOST@` becomes the fake host's short name in capitals, as Samba's NetBIOS name would be.
- This is the fake host. Real Samba loading `fruit`, the size cap, and the Avahi announcement after a restart are proven by `test/timemachine_test.go` in `./test/integration.sh`. No test has used a real Mac.
