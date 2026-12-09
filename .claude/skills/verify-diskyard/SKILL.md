---
name: verify-diskyard
description: Launch diskyard's web UI against a fake host and drive it in a real browser to prove a change works - sign-in, shares, share users, the generated Samba and NFS files. Use when asked to verify, test by hand, screenshot or demo diskyard, or after changing anything under internal/web/static, internal/web, internal/app or internal/system.
---

# Verify diskyard

diskyard is a web console that manages SMB and NFS shares on a Linux host. Its
surface is the web UI; its side effects are two generated files and a state
file. This skill starts a private instance in dev mode, where a fake host lives
in a directory and **no system command runs**, drives the UI in Chromium, and
keeps the evidence.

All commands below are run from the repository root through one helper:

    .claude/skills/verify-diskyard/verify <launch|doctor|browser|oauth|state|cleanup>

Everything it creates is under `.dev/verify/` (git-ignored). It needs `node`,
`npm`, a Chromium on `PATH` (or `DISKYARD_CHROMIUM=/path/to/chrome`), and
either `go` or `docker` to build.

Read `features/README.md` before driving, then the file for the feature you
are proving.

## Launch

    .claude/skills/verify-diskyard/verify launch

Builds the binary from the working tree with a unique version string, installs
`playwright-core` into `.dev/verify/pw` on first use, wipes the fake host, and
starts `diskyard serve --dev .dev/verify/host --listen 127.0.0.1:8482`. It
returns once the port answers and prints `ready: http://127.0.0.1:8482`.

- Admin password: `verify-password`. Single sign-on is also on, through a fake
  provider built into dev mode (button `Sign in with Dev sign-in`).
- The fake host starts with no shares, no users, the folders `mnt/media`,
  `mnt/photos`, `mnt/documents`, `mnt/scans` under `.dev/verify/host`, and a
  stand-in `smb.conf` that does not include the generated file.
- The UI is built from `ui/` into `internal/web/static` and embedded in the
  binary. After editing under `ui/`, run `npm run build` there (or `make ui`),
  then `cleanup` and `launch`; a running instance never picks up changes.
- Port 8482 is this skill's own (override with `DISKYARD_VERIFY_PORT`).
  `make dev` uses 8480 and a different directory, so a developer's own dev
  server is never touched. `launch` refuses to start a second instance.

## Doctor

    .claude/skills/verify-diskyard/verify doctor

Read-only. Exits 0 only if the process is the binary `launch` built, the port
answers with that build's version, the server log shows dev mode, and a browser
and Playwright are available. Run it first whenever a step fails oddly; if any
line says `FAIL`, run `cleanup` then `launch` rather than driving on.

## Drive

    .claude/skills/verify-diskyard/verify browser [--phone] [--dark] [--installed] --run <name> <step>...

One invocation is one fresh browser session (so it must start with `signin`);
the server keeps its state between invocations. Steps run in order and the run
stops at the first failure with a `failure.png`.

| Step | Does |
| --- | --- |
| `signin` | signs in with the dev password |
| `click=<role>\|<name>` | clicks by ARIA role and exact name: `click=button\|New share` |
| `row=<share name>` | opens that share from the list |
| `fill=<label>\|<value>` | fills the field with that exact label |
| `select=<label>\|<option>` | picks an option by its visible label |
| `toggle=<label>` | clicks a checkbox or radio button |
| `press=<key>` | presses a key, e.g. `press=Escape` |
| `manifest` | fails unless the page's web app manifest parses without errors |
| `offline` | waits for the service worker, cuts the network and reloads |
| `see=<text>` / `gone=<text>` | waits up to 5 s for text to be visible / not visible |
| `shot=<name>` | screenshot into the run's evidence directory |
| `aria=<name>` | ARIA snapshot of the open dialog, or the page |
| `goto=<section>` | opens a section by its address, e.g. `goto=backups` |
| `open=<path>` | loads a path on the instance as a browser would, following redirects: `open=/oauth/authorize?...` (what `verify oauth start` prints) |
| `look=<name>` | fails on a layout fault (`look.js`: sideways scroll, a broken word, a wrapped label, cut-off text, overlap, a control too small for a finger) or an accessibility fault (axe-core, WCAG 2.2 A and AA) |
| `sweep` | `look` at every section and the dialogs opened most |
| `true=<js>` | waits up to 5 s for the expression to be true in the page |
| `js=<js>` | prints what the expression gives; for finding out why a `look` failed |

While a dialog is open (the share editor, a confirmation), `click`, `fill`,
`select` and `toggle` act inside it. Screen sizes: the default is 1360 x 860;
`--phone` is 390 x 844. A folding phone (iPhone Duo's sizes in Safari 27.1):
`--fold-closed` is 382 x 580, the outer display, which gets the bottom bar;
`--fold-open` is 669 x 867, the inner display upright, and `--fold-wide` is
951 x 585, the inner display on its side; both get the sidebar. `back` goes
back one step, as the back button or a back swipe does.

Stable handles: tabs are buttons named `Shares`, `Users`, `Files`; each share
row opens with `row=<name>`; the editor's fields are
`Name`, `Comment`, `Folder`, `Share over SMB`, `Share over NFS`,
`Access for <user>`, `Client`. The feature files list the rest.

The stored state and the files on the fake host are read with:

    .claude/skills/verify-diskyard/verify state [run]

## Evidence

Each run writes to `.dev/verify/evidence/<run>/`: the screenshots and ARIA
snapshots the steps asked for, `steps.log` (every step, plus every non-GET API
call and its status), and `state.txt` when `verify state <run>` is called.

A proof of a change to shares or users has all of:

1. the action, driven through the UI (never by calling the API or editing
   `state.json`);
2. the resulting screen (`shot=` and `aria=` after the confirming toast);
3. the side effect, from `verify state <run>`: the share in `state.json` **and**
   the lines in `etc/samba/diskyard.conf` or `etc/exports.d/diskyard.exports`.

Dev mode replaces exactly one boundary: the system commands (testparm,
exportfs, smbpasswd, useradd and so on). So this skill proves the UI, the API,
validation, rendering and the file writes. It does **not** prove that real
Samba or NFS accepts the result; that is `./test/integration.sh`, which runs
the same code against real Samba on Debian, Ubuntu and Arch in containers. Say
which of the two you ran.

## Cleanup

    .claude/skills/verify-diskyard/verify cleanup

Stops the process recorded in `.dev/verify/pid` (only if it is the binary this
skill built), and removes the fake host. Evidence in `.dev/verify/evidence/` is
kept. Run it after every run, including failed ones.

## Helpers

- `all` - runs every recipe in `features/` against a fresh instance and prints
  pass or FAIL per recipe; the regression run after any UI or API change:
  `.claude/skills/verify-diskyard/all`
- `verify` - the commands above. `verify` with no argument prints its usage.
- `verify oauth start` / `verify oauth finish <address>` - an MCP client's
  side of OAuth (`oauth.js`): `start` registers a client and prints the
  `open=` step that sends the browser to the approval page; `finish` takes
  the address the browser ended on, trades the code for tokens, lists the
  MCP tools with the token, refreshes, checks a reused refresh token is
  refused and revoked. See `features/oauth.md`.
- `drive.js` - the browser steps; called by `verify browser`, not directly.
