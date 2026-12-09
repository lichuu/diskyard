# Share users

Share users are the names and passwords people and devices use for SMB. They cannot log in to the server itself.

## Sub-features

- `user-add` adds a user who then appears in the list and in every share editor.
- `user-add-invalid` a bad name or short password is refused with a sentence under the form.
- `user-password` `Change password` sets a new one.
- `user-in-use` deleting a user that a share still lists is refused and names the shares.
- `user-delete` deleting an unused user removes it after a confirmation.

## How to get to it (user POV)

- The `Users` tab in the header.
- A share's editor lists every user under the access choice, as `Access for <name>`.

## Driving it with verify

Preconditions:

- Baseline.

- **Add.** Run `verify browser --run users signin 'click=button|Share users' 'fill=Name|scanner' 'fill=Password|scan-pass-1' 'click=button|Add user' 'see=Added user scanner' 'see=Not on any share yet' shot=added aria=added`. `steps.log` has `POST /api/users -> 204`; `verify state users` lists `scanner` in `accounts.json`.
- **Invalid.** Run `verify browser --run users-invalid signin 'click=button|Share users' 'fill=Name|Bad Name' 'fill=Password|long-enough-1' 'click=button|Add user' 'see=user name must be' shot=invalid`. `steps.log` has `POST /api/users -> 422` and the list is unchanged.
- **Change password.** Run `verify browser --run users-password signin 'click=button|Share users' 'click=button|Change password' 'fill=New password|another-pass-2' 'click=button|Change password' 'see=Changed the password for scanner'`. The second click is the dialog's button.
- **Refused while in use.** With the `scans` share from [Shares](./shares.md) listing `scanner`: `verify browser --run users-in-use signin 'click=button|Share users' 'see=Listed on scans' 'click=button|Delete' 'click=button|Delete user' 'see=still listed on these shares' shot=refused`. `steps.log` has `DELETE /api/users/scanner -> 409` and the user is still listed.
- **Delete.** With no share listing the user: `verify browser --run users-delete signin 'click=button|Share users' 'click=button|Delete' 'click=button|Delete user' 'see=Deleted user scanner' 'see=No users yet' shot=deleted`.

## Gotchas

- `click=button|Delete` and `click=button|Change password` act on the first user in the list (alphabetical). Keep one user, or order names so the target is first.
- The password field has a browser-side minimum of 8 characters; a shorter one never reaches the server, so there is no API call to see in `steps.log`.
- Passwords never appear in the server log or `steps.log`. Their absence is expected, and their presence would be a bug worth reporting.
- On the fake host users live in `accounts.json`. Real account creation (`useradd`, `smbpasswd`) is proven only by `./test/integration.sh`.
