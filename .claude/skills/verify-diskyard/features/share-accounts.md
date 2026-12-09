# Share accounts for people who sign in

Someone who signs in through the single sign-on provider can own one share user and set its password themselves. A `member` sees only that; an admin sees who owns which share user and can link or unlink them. The rules are in `DESIGN.md`, "Share accounts for people who sign in".

## Sub-features

- `account-member` a member's whole page is their share account; the first password makes the account, named after their user name at the provider.
- `account-admin` the Share users page says who each account belongs to and when they last signed in, shows the admin's own account, and unlinks.
- `account-never-adopts` a person whose name is already an account on the host is told so and is offered nothing.
- `account-link` an admin links a share user to an email; it waits for that person to sign in.
- `account-claimed` the next sign-in from that address takes the link; the page lists the shares the account opens and changes the password.
- `account-phone`, `account-narrow` the member page on a phone and at 320 px.

## How to get to it (user POV)

- A member signs in with the provider and lands on `Your share account`; there is nothing else to go to.
- An admin or viewer who signed in with the provider: `Share users`, section `Your own share account`.
- An admin: `Share users`, then `Link to a person` or `Unlink` on a row.

## Driving it with verify

Preconditions:

- A fresh instance (`verify cleanup`, `verify launch`): the member's account must be the only share user, so each button on the Share users page has one match.
- `verify persona member` makes the fake provider sign in subject `dev-member`, `dana@example.com`, user name `dana`; `verify persona admin` goes back to `dev-admin`. It applies to the next sign-in.

- **First password.** `verify persona member`, then `verify browser --run account-member 'click=link|Sign in with Dev sign-in' 'see=Your share account' 'see=Create my share account' 'gone=Share users' look=first shot=first 'fill=Share password|a good password' 'click=button|Create my share account' 'see=Created your share account, dana' 'see=You sign in to shares as' 'see=No share lists you yet' look=made shot=made`. `steps.log` has `PUT /api/me/share-account/password -> 204`; `.dev/verify/host/people.json` has one entry with `"by": "self"`.
- **Admin's view, unlink.** `verify persona admin`, then `verify browser --run account-admin 'click=link|Sign in with Dev sign-in' 'see=Shares' 'click=button|Share users' 'see=Belongs to dana@example.com' 'see=Your own share account' look=users shot=users 'click=button|Unlink' 'see=Unlink dana from dana@example.com?' 'click=button|Unlink' 'see=Unlinked dana' 'gone=Belongs to dana@example.com'`.
- **Never adopts.** `verify persona member`, then `verify browser --run account-never-adopts 'click=link|Sign in with Dev sign-in' 'see=You have no share account yet.' 'see=There is already an account named' 'gone=Create my share account' look=blocked shot=blocked`.
- **Link.** `verify persona admin`, then `verify browser --run account-link 'click=link|Sign in with Dev sign-in' 'see=Shares' 'click=button|Share users' 'click=button|Link to a person' 'see=Link dana to a person' look=dialog shot=dialog 'fill=Their email at Dev sign-in|Dana@example.com' 'click=button|Link' 'see=Waiting for Dana@example.com to sign in' look=linked shot=linked 'click=button|Shares' 'click=button|New share' 'fill=Name|films' 'fill=Folder|/mnt/media' 'select=Access for dana|Read and write' 'click=button|Save share' 'see=Saved share films'`.
- **Claimed at the next sign-in.** `verify persona member`, then `verify browser --run account-claimed 'click=link|Sign in with Dev sign-in' 'see=You sign in to shares as' 'see=films' 'see=Read and write' look=shares shot=shares 'fill=New password|another good password' 'click=button|Change my password' 'see=Changed your share password'`.
- **Small screens.** The same sign-in with `--phone` and `--narrow`, `'see=Shares you can open' look=page shot=page`.

Finish with `verify persona admin`, or the next recipe that signs in with the provider gets the member.

## Gotchas

- The link dialog's field is an email field, so the browser itself stops text with no `@`; the server's own refusal is covered by the Go tests, not here.
- The create field is labelled `Share password`, not `Password`: on the Share users page it sits below the `Password` of the add-user form.
- An address an admin links does nothing for a session that is already open. The person has to sign in again; that is the rule, not a bug.
- This is the fake host: no real account is made. Real `useradd` and `smbpasswd` are the trial's job.
