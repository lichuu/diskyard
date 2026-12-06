# Sign in

The console is protected by an admin password, by single sign-on through an OpenID Connect provider such as Pocket ID, or both. Nothing but the sign-in screen is reachable without one of them.

## Sub-features

- `signin-wrong` a wrong password is refused with a sentence, and the form stays.
- `signin-ok` the right password shows the Shares page.
- `signout` Sign out returns to the form.
- `signin-sso` `Sign in with <provider>` goes to the provider and comes back signed in.

## How to get to it (user POV)

- Open `http://127.0.0.1:8482/`. The form is the only thing shown.
- `Sign out` is at the right of the header on every page.

## Driving it with verify

Preconditions:

- Baseline. No earlier failed sign-ins in the last minute (see Gotchas).

- **Wrong password.** Run `verify browser --run signin 'fill=Admin password|not-the-password' 'click=button|Sign in' 'see=That password is not right.' shot=wrong`. The form is still shown; `steps.log` has `POST /api/login -> 401`.
- **Single sign-on.** Run `verify browser --run signin-sso 'click=link|Sign in with Dev sign-in' 'see=Shares' shot=in`. The server log (`.dev/verify/server.log`) gains `login via oidc sub="dev-admin": ok`.
- **Right password and sign out.** Run `verify browser --run signin signin 'see=Shares' shot=in 'click=button|Sign out' 'see=Admin password' shot=out`. `steps.log` has `POST /api/login -> 204` and `POST /api/logout -> 204`.

## Gotchas

- Five wrong passwords within a minute lock sign-in for everyone for one minute (`429`). Do not loop on the wrong-password step; if locked, wait a minute or relaunch.
- The provider here is a fake one built into dev mode that signs in `dev-admin` without asking. It proves diskyard's side of the flow (redirect, state, token checks, the session cookie surviving the return), not a real provider's behaviour or its allow-list configuration.
- Single sign-on only works when the page is opened as `http://127.0.0.1:8482/`, the address the fake provider redirects back to; `localhost` loses the sign-in cookie.
- The session lives in the server's memory. Relaunching signs everyone out.
- The `signin` step waits for the header's tabs, so it fails rather than hangs if the password is refused.
