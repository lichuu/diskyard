# Shares

A share is a folder plus who may reach it over SMB, NFS or both. The editor shows, while typing, the exact lines that will be written to the Samba and NFS files, and refuses to save what the server would refuse.

## Sub-features

- `share-empty` with no shares the page says `No shares yet` and offers `New share`.
- `share-preview` the `What gets written` pane updates as the form changes and marks new lines.
- `share-invalid` an unusable value shows `Not ready to save: ...` with the server's reason.
- `share-create` saving adds a row and writes both files.
- `share-edit` selecting a row reopens the editor; saving rewrites the files.
- `share-delete` `Delete share` asks first, then removes the row and the lines.

## How to get to it (user POV)

- The `Shares` tab is the first page after sign-in.
- `New share` (top right, or in the empty state) opens the editor.
- Selecting a share's row opens the editor for it.

## Driving it with verify

Preconditions:

- Baseline, plus a share user named `scanner` (see [Share users](./users.md), step "Add").

- **Empty state.** Run `verify browser --run shares signin 'see=No shares yet' shot=empty`.
- **Preview and create.** Run `verify browser --run shares signin 'click=button|New share' 'fill=Name|scans' "fill=Folder|$HOST/mnt/scans" 'select=Access for scanner|Read and write' 'toggle=Share over NFS' 'fill=Client|192.168.1.0/24' 'see=write list = scanner' 'see=192.168.1.0/24(rw' shot=editor aria=editor 'click=button|Save share' 'see=Saved share scans' 'see=Only scanner' shot=saved aria=saved`. Then `verify state shares`: `state.json` has revision 1 and the share; `diskyard.conf` has `[scans]` with `valid users = scanner`; `diskyard.exports` has one line for the folder.
- **Invalid value.** Run `verify browser --run shares-invalid signin 'click=button|New share' 'fill=Name|scans2' 'fill=Folder|/etc' 'see=Not ready to save' shot=invalid`. The reason names the allowed share roots. Nothing is saved: `verify state` is unchanged.
- **Edit.** Open the row and make it open to everyone: `verify browser --run shares-edit signin 'row=scans' 'toggle=Everyone reads and writes' 'see=guest ok = yes' 'click=button|Save share' 'see=Saved share scans' 'see=Everyone' shot=edited`. `verify state shares-edit` shows revision 2 and `guest ok = yes`.
- **Delete.** Run `verify browser --run shares-delete signin 'row=scans' 'click=button|Delete share' 'click=button|Delete share' 'see=Deleted share scans' 'see=No shares yet' shot=deleted`. The second click is the confirmation dialog's button. `verify state shares-delete` shows no shares and both generated files reduced to their header line.

## Gotchas

- The folder must already exist, be a real path (no symbolic links) and lie inside a share root. On the fake host the only root is `$HOST/mnt`, and the root itself cannot be shared.
- The preview is debounced by a quarter of a second; use `see=` on a line of the expected output, never a fixed wait.
- Turning `Share over SMB` or `Share over NFS` on or off redraws the form. Fill fields after toggling, not before, when order matters.
- With the default access (`Only people you choose`) a share needs at least one user with access, so the `scanner` precondition is real: without it the verdict stays `Not ready to save`.
- After the first SMB share is saved the page shows `Samba is not reading these shares yet.` That is correct on the fake host (see [Files and drift](./files.md)), not a failure.
- Two people saving at once: the second gets "The shares changed since this page loaded". A run that reuses a stale page will see the same.
