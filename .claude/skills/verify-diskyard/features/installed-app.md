# Installed app

diskyard can be installed from the browser as an app on a phone or desktop. Installed or not, it stores only the page itself: when the server cannot be reached it opens and says so, and never shows shares from a stored copy.

## Sub-features

- `app-manifest` the page declares a web app manifest that parses without errors.
- `app-offline` with the network gone, the page still opens and shows `diskyard could not be reached` with `Try again`.
- `app-no-stale-data` after signing in, going offline never shows the share list.

## How to get to it (user POV)

- In Chrome or Edge, `Install diskyard` in the address bar or menu; on iOS, Share then `Add to Home Screen`.
- Offline behaviour: open the app or the page while the server is down or the device is off the network.

## Driving it with verify

Preconditions:

- Baseline.

- **Manifest.** Run `verify browser --run app manifest`. `steps.log` has a `manifest http://127.0.0.1:8482/manifest.json` line.
- **Offline.** Run `verify browser --phone --run app signin 'see=Shares' offline 'see=diskyard could not be reached' 'gone=New share' shot=offline`. The screenshot shows the message and `Try again`, and nothing from the Shares page.

## Gotchas

- Browsers offer installation only over HTTPS or on `localhost`/`127.0.0.1`. Behind a plain-HTTP address on the LAN there is no install prompt, and that is the browser's rule, not a fault.
- The harness browser is a private session, where Chromium never offers installation; the `manifest` step proves the manifest, not the install prompt itself. Check the prompt by hand in a normal browser window when it matters.
- The service worker asks the server first, so a rebuilt binary is picked up on the next load. If an old page appears after a rebuild, it is not the worker: relaunch.
- `offline` must come after the first page load in the same run; the worker has to be installed before the network is cut.

## The notifications offer

Recipes `push-prompt` and `push-prompt-browser`. `--installed` makes the page
believe it was opened from the Home Screen (`navigator.standalone`). The
installed app shows `Get alerts on this device` once, above the page, with
`Turn on notifications` and `Not now`; either answer is remembered in the
browser and the offer does not come back. A plain browser tab never shows it.
The headless browser refuses notification permission, so turning them on for
real is only provable on a phone.

## The More sheet

Recipe `more-sheet`. On a phone the sections that do not fit the tab bar open
in a sheet that rises from the bottom edge: a handle (a button named `Close`;
pulling it down also closes), one row per section, then the theme switch and
`Sign out`. A tap outside closes it too. There is no title row.

