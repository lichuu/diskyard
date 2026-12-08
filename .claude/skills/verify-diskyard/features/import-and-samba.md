# Import, Samba settings, connected people, Test SSH

All of these are proved against the demo (`verify launch demo`, first step
`click=button|Open the demo`), which has two hand-written shares, people
connected to `documents`, an audit log with sample lines and a backup job with
one fetched source. The maintained runs are in `all`: `import`,
`import-phone`, `share-samba`, `share-samba-phone`, `test-ssh`.

## Import

- Precondition: a fresh demo. `[projects]` is ready, `[photos-old]` is blocked.
- Drive: `click=button|Review and import`, `click=button|Import share`,
  `click=button|Done`.
- Proof: the dialog names the file and lines each share was found in; after
  the import the notice `Share projects is defined twice.` lists the lines to
  remove, and `steps.log` shows `POST /api/import -> 200`.
- The offer stops listing a share once it is imported; with only blocked
  shares left the button reads `See why`.
- The demo cannot remove hand-written lines, so `I have removed them` answers
  `The old definitions are still there`. Removing them for real is proved by
  the real-machine trial, not here.

## Samba settings on a share

- `Use Windows permissions` and `Keep a log of changes` are switches; the
  preview shows what each writes.
- `More Samba settings` is a closed `<details>`; open it with
  `js=document.querySelectorAll('dialog details').forEach(d=>d.open=true)`.
  `select=Add a setting|<name>` adds one, its field is labelled with the
  setting's name, and `Remove <name>` takes it away. A value the server
  refuses shows `Not ready to save`.
- `See recent changes` (shares with the log on) opens the audit lines.

## Connected people

- Editing a share that people are connected to shows
  `<names> are connected to this share.` with the switch
  `Disconnect people when saving`. Deleting names them in the confirmation.

## Test SSH

- Backups page, on a job with a fetched source: `click=button|Test SSH`, then
  `see=in under a second`. Do not `see=` the host: the same text sits in a
  closed list above.
