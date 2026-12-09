# Where alerts go, set on the page

An admin adds, edits, tests and deletes alert destinations (ntfy, Discord, Slack, Gotify, Pushover, Telegram, Apprise, a JSON webhook, email), sets how often a problem is repeated, and sets up the heartbeat, all on the Alerts page. What is set there is kept in `settings.json` and `secrets/` beside the state file, never in the config file; secrets are write-only. If the config file has an `alerts` block, the page shows it read-only. A viewer sees names and kinds only, and the demo refuses every change.

## Sub-features

- `alerts-add` the empty state, the Add dialog with fields for the kind, and the saved row.
- `alerts-edit` an edit shows a set secret as "Set" with Replace, and saving without retyping keeps it.
- `alerts-test` Send a test reaches the destination with the kept secret (`alerts-reached` checks the listener's log).
- `alerts-refused` a refused test says why in words (HTTP 403), without the URL's path.
- `alerts-delete` Delete asks first, then removes the row and its secret file.
- `alerts-remind` "Repeat a problem every" saves.
- `alerts-heartbeat` set up, report now, turn off.
- `alerts-phone`, `alerts-narrow`, `alerts-fold` the page and the dialogs (email, Gatus) at other sizes.
- `alerts-no-leak` no typed secret is found in any file of the fake host outside `secrets/` (audit log, settings, state).
- `alerts-config` destinations from the config file: shown, Send a test only, no Add, Edit or Delete.
- `alerts-viewer` a viewer sees names and kinds and no controls.
- `alerts-demo` the demo refuses a destination and a heartbeat with "This demo sends nothing anywhere".

## How to get to it (user POV)

- `Alerts` in the sidebar (on a phone, `More` then `Alerts`), section "Where alerts go", then the "Heartbeat" section below it.
- The address is `#/alerts`.

## Driving it with verify

Preconditions:

- A fresh dev instance (`verify launch`) for everything except the last three.
- A pretend destination on loopback: `node .claude/skills/verify-diskyard/hook.js .dev/verify-hook.log > .dev/verify-hook.port &`, then `H=http://127.0.0.1:$(cat .dev/verify-hook.port)`. Paths starting `/ok` answer 204, anything else 403; each request is one JSON line in the log.

- **Add.** `verify browser --run alerts-add signin goto=alerts 'see=Alerts are not being sent anywhere' 'click=button|Add a destination' 'fill=Name|phone' "fill=Topic URL|$H/ok/topic-secret" 'click=button|Save' 'see=Saved phone' shot=saved`. Then `HOST/settings.json` is 0600 and names a file in `HOST/secrets/` (0700) that holds the URL.
- **Edit keeps the secret.** `verify browser --run alerts-edit signin goto=alerts 'click=button|Edit phone' 'see=Set' 'fill=Name|mobile' 'click=button|Save' 'see=Saved mobile'`, then `'click=button|Send a test to mobile' 'see=The test was sent. Check that it arrived.'`; the listener's log has `/ok/topic-secret`.
- **A refused test.** Add a `Webhook (JSON)` with `$H/no/json-secret`, then `'click=button|Send a test to refused' 'see=HTTP 403' 'gone=json-secret'`.
- **Delete.** `'click=button|Delete refused' 'see=Delete refused?' 'click=button|Delete' 'see=Deleted refused'`.
- **Heartbeat.** `'click=button|Set up a heartbeat' "fill=Push URL|$H/ok/push-secret" 'click=button|Save' 'see=Saved the heartbeat' 'click=button|Report now' 'see=The test was sent'`.
- **From the config file.** `verify cleanup`, then make a seed directory with `alert.url` (0600, one line, e.g. `http://127.0.0.1:9/config-topic`) and `config-alerts.json` = `{"webhooks":[{"name":"ops","url_file":"<abs path of .dev/verify/host>/alert.url","format":"ntfy"}]}`. Launch with `DISKYARD_VERIFY_SEED=<seed> DISKYARD_DEV_OIDC_VIEWER=1 verify launch`. `signin goto=alerts 'see=ops' 'see=Set in the config file' 'gone=Add a destination'`.
- **Viewer.** On that instance, `'click=link|Sign in with Dev sign-in' 'see=Looking only' 'click=button|Alerts' 'see=ops' 'gone=Add a destination' 'gone=Send a test'`.
- **Demo.** `verify launch demo`, then `'click=button|Open the demo' 'click=button|Alerts' 'click=button|Add a destination' 'fill=Name|phone' 'fill=Topic URL|https://ntfy.example.com/demo' 'click=button|Save' 'see=This demo sends nothing anywhere'`.

`all` runs every one of these, starts and stops the listener, and makes and removes the seed.

## Gotchas

- `fill=` needs the exact accessible name. A hint inside a `<label>` becomes part of the name, so the secret fields keep their hint outside the label (`aria-describedby`).
- The dev host's config-alerts.json is the dev stand-in for the config file's `alerts` block; it is validated like the config, so its `url_file` must exist and be 0600 when the instance starts. The seed is copied after the host is wiped, which is why its path points into `.dev/verify/host`.
- `DISKYARD_DEV_OIDC_VIEWER=1` makes Dev sign-in sign in as `dev-viewer`, a viewer. Without it, Dev sign-in is an admin.
- Only a loopback, private or link-local IP may be called over plain http, so the listener is addressed as `127.0.0.1`, never `localhost`.
- A destination's test runs at once; the heartbeat after a save reports in a minute, so `Report now` is how a run proves it.
- A save takes effect at the next alert check without a restart; there is nothing to reload.
