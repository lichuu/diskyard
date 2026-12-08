# diskyard design

diskyard manages SMB and NFS shares and share users on a Debian or Proxmox
host from a small web UI. It is storage-agnostic: a share is a directory, and
what filesystem is underneath is not its concern.

## Principles

1. **Generated files, never edited ones.** diskyard owns two files and writes
   them whole: a Samba include file and an `/etc/exports.d/*.exports` file. It
   never parses or rewrites a hand-written config. The only edit to a file it
   does not own is `diskyard setup` appending one `include =` line to
   `smb.conf`, on explicit request.
2. **Validation is the injection boundary.** Every value that reaches a
   generated file passes `model.Validate` first. No newline, control character,
   `%`, quote or backslash can reach Samba; exports paths are octal-escaped.
3. **No shell, fixed tools.** Commands run through `system.Runner` with an
   argument list, from a fixed allowlist of tools found in fixed directories.
   User input is only ever an argument, placed after `--` where the tool allows.
4. **Check before change, roll back on failure.** `testparm` checks the Samba
   file before anything on the host changes; a rejected exports file is put
   back. An error from Apply means the host is as it was.
5. **Say what is true.** A failed read is reported as a failure, never as an
   empty list. Drift between stored shares and files on disk is shown, not
   silently overwritten.
6. **Small enough to read.** Go standard library only: no third-party module,
   so the whole program is this repository plus the Go toolchain. No build
   step for the UI.

## Layout

| Package | Role |
|---|---|
| `internal/model` | Share types and validation |
| `internal/render` | State -> Samba include text, exports text (pure) |
| `internal/system` | Config, command runner, Apply, Status, share users, dev runner |
| `internal/store` | Load and atomically save the state file |
| `internal/app` | The operations: lock, check revision, validate, apply, save |
| `internal/web` | HTTP API, sessions, embedded UI (`internal/web/static`) |
| `cmd/diskyard` | CLI: serve, passwd, setup, render, apply, version |

## Supported systems

Linux with systemd: Debian (and Proxmox), Ubuntu, Arch (and Omarchy).

- The Samba service is `smbd` on Debian/Ubuntu and `smb` on Arch; status tries both.
- Arch ships no `smb.conf`. `setup` creates a minimal one there
  (`server role = standalone server`, `map to guest = Bad User`, the include
  line) and only appends the include line where a file already exists.
- Tools are found in `/usr/sbin`, `/usr/bin`, `/sbin`, `/bin`, never via `PATH`.
- Release binaries are built with `CGO_ENABLED=0`, so one static build runs on
  all three.

## Operations (`internal/app`)

One mutex serialises every change. Each mutation:

1. loads the state and compares the caller's revision; a mismatch is `ErrStale`;
2. builds the new state and runs `State.Validate`;
3. checks the host (`checkShare`): the share path on disk (`System.CheckPath`)
   and, for an SMB share, that every listed user is an existing share user,
   that a force user or group exists, and that the name does not clash with a
   section someone wrote by hand in the main `smb.conf`;
4. calls `System.Apply`; on error nothing is saved;
5. increments the revision and saves the state.

If the save in step 5 fails after a successful apply, the files are ahead of
the state; `Status` reports that as drift and "Re-apply" resolves it.

`Apply` returns an error only with the host left as it was, with one stated
exception: if putting the host back fails too, the error says exactly what was
left behind. Re-apply writes the files from the stored state and does not
change the revision. Preview runs steps 2 and 3 and writes nothing, so the
editor refuses beforehand exactly what a save would refuse.

Once a change has started on the host it runs to the end, rollback included,
even if the browser goes away; each command still has its own timeout.

Deleting a user that a share still lists is refused, naming the shares.

## HTTP API

JSON in and out. Bodies are limited to 64 KiB and unknown fields are rejected.
Errors are `{"error": "<sentence>", "code": "<code>", "detail"?: {...}}`;
`detail` is an optional machine-readable hint (round 6: `{"missingFolder":
"/mnt/new"}`, see "Round 6").

| Code | Status | Meaning |
|---|---|---|
| `invalid` | 422 | the input was refused; the sentence says why |
| `stale` | 409 | the revision is old; reload |
| `in_use` | 409 | the user is still listed on shares |
| `not_found` | 404 | |
| `unauthorized` | 401 | no valid session, or a bearer key that matches no key |
| `forbidden` | 403 | a cross-origin request to a changing route, or a viewer calling one (round 6) |
| `rate_limited` | 429 | too many failed logins, or too many keys that match nothing |
| `internal` | 500 | a host failure; the sentence is safe to show |

| Method and path | Body | Result |
|---|---|---|
| `GET /api/session` | | `{"authenticated", "setupNeeded", "version", "methods": {"password": bool, "oidc": bool, "oidcName": "..."}}` |
| `GET /api/oidc/login` | | 302 to the sign-in provider |
| `GET /api/oidc/callback` | | a small page that continues to the UI, or says why sign-in failed |
| `POST /api/login` | `{"password"}` | 204 and the session cookie |
| `POST /api/logout` | | 204 |
| `GET /api/state` | | see below |
| `POST /api/shares` | `{"revision", "share"}` | `{"revision", "warnings": []}` |
| `PUT /api/shares/{name}` | `{"revision", "share"}` | same; `share.name` may differ (rename) |
| `DELETE /api/shares/{name}?revision=N` | | same |
| `POST /api/apply` | `{"revision"}` | `{"revision", "warnings": []}` (re-writes the files) |
| `POST /api/preview` | `{"share", "original"}` | `{"samba": "...", "nfs": "..."}` the files as they would be |
| `POST /api/users` | `{"name", "password"}` | 204 |
| `PUT /api/users/{name}/password` | `{"password"}` | 204 |
| `DELETE /api/users/{name}` | | 204 |

`GET /api/state`:

```json
{
  "revision": 3,
  "shares": [],
  "users": [{"name": "alice", "uid": 1001, "managed": true}],
  "usersError": "",
  "status": {},
  "shareRoots": ["/mnt", "/srv"],
  "rendered": {
    "samba": {"path": "/etc/samba/diskyard.conf", "content": "..."},
    "nfs": {"path": "/etc/exports.d/diskyard.exports", "content": "..."}
  }
}
```

`users` is `null` and `usersError` is set when the users could not be read.
A Samba account whose name diskyard does not manage is listed with
`"unsupported": true` rather than hidden.

`status`:

```json
{
  "samba": {"installed": true, "active": "active", "unit": "smbd"},
  "nfs": {"installed": true, "active": "inactive", "unit": "nfs-server"},
  "includePresent": true,
  "includeError": "",
  "includeLine": "include = /etc/samba/diskyard.conf",
  "inSync": true,
  "drift": []
}
```

`active` is `active`, `inactive`, `failed` or `unknown`; `unit` is the systemd
unit that was found (`smbd` or `smb`), empty when none was. `includeError` is
set when the main `smb.conf` exists but could not be read; `includePresent`
then means nothing. A generated file that cannot be read counts as drift.

A request body over 64 KiB, with an unknown field, or with trailing data is
`invalid`.
`setupNeeded` is true when no admin password is configured.

## Security

- Two roles since round 6, admin and viewer (see "Round 6"). Sign-in is by password, by OpenID Connect, or both (below).
  Password hash: PBKDF2-SHA256, 600,000 iterations, 16-byte salt,
  stored as `pbkdf2-sha256$600000$<salt b64>$<hash b64>`, compared in constant time.
- Session: 32 random bytes in a cookie `diskyard_session`, `HttpOnly`,
  `SameSite=Strict`, `Path=/`, `Secure` per config; kept in memory, 12 h lifetime.
- Cross-origin requests are refused for every non-safe method
  (`http.CrossOriginProtection`).
- Failed logins are throttled: 5 failures in a minute locks login for a minute.
  The count is global, not per address, because behind a reverse proxy every
  request has the proxy's address. The cost is that anyone who can reach the
  login can lock it; keep the listener on loopback behind the proxy.
- The cross-origin check compares `Origin` with `Host`, so a reverse proxy
  must pass the original `Host` header through.
- Changing the admin password takes effect when diskyard restarts.
- Every `/api` route except session and login needs a session, or an API key (see "API keys and MCP over HTTP").
- Headers: a strict `Content-Security-Policy` (`default-src 'self'`,
  `frame-ancestors 'none'`), `nosniff`, `no-referrer`, `no-store` on `/api`.
- Every mutation logs one line to stderr: action, target, result. Never a password.
- The UI builds the page with DOM text nodes only; no value is ever set as HTML.

## Single sign-on (OpenID Connect)

Optional, configured in the `oidc` block of the config (see
`packaging/config.oidc.example.json`); written for Pocket ID and any provider
that follows the standard. Standard library only, like the rest.

- Authorization code flow with PKCE (S256). State, nonce and verifier are kept
  in memory for 10 minutes, used once, and tied to the browser by a
  `SameSite=Lax` cookie holding the state.
- The ID token is verified against the provider's published keys: RS256 or
  ES256 only, issuer equal to the configured one, audience containing the
  client id, expiry and issue time, and the nonce.
- Signing in at the provider is not enough. The account must match
  `allowed_subjects`, `allowed_emails` (only when the provider says the email
  is verified) or `allowed_groups`, and diskyard refuses to start with all
  three empty.
- The callback answers with a page, not a redirect: the session cookie is
  `SameSite=Strict`, which a redirect arriving from the provider's site would
  not carry. The page has no script.
- The client secret is read from a file that must not be readable by group or
  others. `disable_password` turns the password off once single sign-on works.
- At start, `serve` logs `no admin password is set; run "diskyard passwd
  --config <path>"` only when single sign-on cannot make anyone admin. When
  it can, with `disable_password` it says nothing about the password, and
  without it logs once `password sign-in is off because no admin password is
  set; sign in with single sign-on`.
- Every attempt is logged with the subject and the result; never a token.
- Dev mode can run a fake provider (`DISKYARD_DEV_OIDC=1` with `--dev`) so
  the flow can be driven in a browser. It cannot be enabled any other way.

## The UI

Svelte 5 and TypeScript, built by Vite from `ui/` into `internal/web/static`,
which the binary embeds. The build output is committed, so building the binary
never needs Node; `make ui` rebuilds it, and a change under `ui/` without a
rebuild is a mistake to catch in review. The npm packages are build tools only:
nothing from npm runs on the server, and the page loads nothing from anywhere
but diskyard itself.

The styles are one hand-written file (`ui/public/app.css`). Colours are pairs
(`light-dark()`); the theme follows the device unless the person picks light
or dark, which `theme.js` applies before the first paint. That file is a plain
blocking script because the content policy allows no inline script.

It can be installed as an app (`manifest.json`, `sw.js`). The service worker
stores only the page shell, asks the server first and uses its copy only when
the server does not answer, and never answers for `/api`: an installed app
that is offline opens and says the server cannot be reached. Installing needs
HTTPS, or `localhost`.

Behaviour is proven by driving the real UI against a fake host; the recipes
are in `.claude/skills/verify-diskyard/`.

## Roadmap

1. **Shares and share users** (this version).
2. **Storage status, read-only**: ZFS, mdadm, SnapRAID and mergerfs behind one
   pool model (health, capacity, members, last scrub or sync) plus SMART; each
   share shows the pool its folder is on. Backup status for restic, Borg and Proxmox Backup Server (done; Kopia later).
3. **Routine operations**: start a scrub, check or sync, with history.
4. **Disk surgery** (create, replace, add): the tool works out and shows the
   exact commands; a person runs them.

Also later: reverse-proxy sign-in, per-path filesystem permissions,
a connected-client view.

## Command line and MCP

### The change lock

Besides the in-process mutex, every change takes an exclusive advisory
`flock` on `<state_file>.lock` (`internal/store/lock.go`, `Store.Lock`), so
the web server, the command line and the MCP server can run at once against
one state file. It is in `internal/store` because the lock file is derived
from the state file's path, which the store owns; `internal/app` maps the
store's `ErrBusy` to its own error.

- Taken around the whole of every share change (`mutate`), `Reapply`, and
  `AddUser`, `SetPassword` and `DeleteUser`. Reads (`Read`, `Preview`,
  `State`, `Shares`, `Share`, `Users`, `Summary`) take no file lock; the store
  replaces the state file atomically. `Read` and `Preview` still take the
  in-process mutex, as before.
- Order: the file lock first, then the mutex, so a change waiting on another
  process does not hold the mutex that `Read` and `Preview` need.
- Non-blocking attempts every 50 ms until the caller's context is done or 10
  seconds have passed (`store.LockWait`); then the error code `busy`, HTTP
  409, "Another diskyard command is making changes. Try again in a moment."
  The wait honours the caller's context; once the lock is held, the change
  detaches from it as before.
- The lock file is created 0600 beside the state file and never deleted:
  deleting it while another process waits on the old inode would let two
  processes each hold "the" lock. Closing the descriptor releases it, so a
  process that dies leaves no stale lock.
- The web server keeps no copy of the state: every request loads the state
  file, so a change made by the command line shows on the next read, and a
  revision the UI loaded before it is refused as `stale`.

| Code | Status | Meaning |
|---|---|---|
| `busy` | 409 | another process held the change lock for 10 seconds |

### Commands

All of them use `internal/app` directly (no HTTP) and take `--config` and
`--dev DIR`. `--dev` is the fake host `serve --dev` uses (`system.DevHost`):
every file under DIR, `DevRunner` instead of real commands.

| Command | Does |
|---|---|
| `status [--json]` | services, include line, in sync or drifted, counts, share roots, revision |
| `share list [--json]` | every share, by name |
| `share show NAME [--json]` | one share |
| `share add NAME --path P [flags]` | add a share |
| `share set NAME [flags]` | change only the fields given |
| `share rm NAME` | remove a share |
| `user list [--json]` | the share users |
| `user add NAME`, `user passwd NAME` | password read as one line from stdin |
| `user rm NAME` | remove a share user |
| `mcp [--allow-changes]` | the MCP server, below |
| `help` | every command with one line each |

- NAME may come before, between or after the flags.
- Field flags of `share add` and `share set`: `--path`, `--comment`,
  `--rw USER` and `--ro USER` (repeatable; on `set`, any of them replaces the
  whole user map), `--public`, `--private` (`set` only), `--hidden`,
  `--force-user`, `--force-group`, `--create-mask`, `--directory-mask`,
  `--no-smb`, `--nfs CLIENT[,ro][,squash=all|root|none][,async]`
  (repeatable; on `set`, replaces the client list and turns NFS on),
  `--no-nfs` (`set` only; turns NFS off and empties the clients, keeps the
  fsid).
- A new share starts as the UI starts one: SMB on, browseable, `private`, no
  users, NFS off. So `--public` or at least one `--rw`/`--ro` is needed for
  an SMB share. `secure` access, `anonUid`, `anonGid` and `fsid` have no flag;
  they are set with `--from-json`.
- Bool flags take `=false`: `--hidden=false` shows a hidden share again,
  `--no-smb=false` turns SMB back on. On `set`, giving any SMB field flag also
  turns SMB on. Refused as usage errors: `--public` with `--private`,
  `--no-smb` with an SMB field flag, `--nfs` with `--no-nfs`, one user with
  both `--rw` and `--ro`, `set` with no field flag.
- `--from-json FILE` (`-` is stdin) takes the share object the HTTP API takes
  (64 KiB at most, unknown fields and trailing data refused) and cannot be
  combined with a field flag. On `add`, an empty name is filled with NAME and
  a different one is a usage error; on `set`, the object replaces the share
  whole and may rename it, as `PUT /api/shares/{name}` does.
- `--dry-run` calls `Preview` and prints the two files as `render` does;
  nothing changes.
- The command line reads the revision itself under the lock: `share add`,
  `set`, `rm` and `apply` use `CreateShareLatest`, `EditShare`,
  `UpdateShareLatest`, `DeleteShareLatest` and `ReapplyLatest`. `EditShare`
  applies the flags to the stored share inside the same lock, so a change
  made by another process in between is never overwritten. The methods that
  take a revision from a client refuse a negative one as stale, so the
  internal "latest" value cannot be sent over HTTP or MCP.
- Output: aligned plain text, one item per line, no colour. `--json` prints
  the API's shape: `share list` the `shares` array, `share show` one share,
  `user list` the `users` array. `status --json` has no API equivalent and
  prints `{"revision", "shareCount", "userCount", "usersError", "status",
  "shareRoots"}`, with `status` as in `GET /api/state` and `userCount` null
  when the users could not be read.
- A change prints one sentence on stdout; warnings go to stderr as
  `warning: ...`. Errors go to stderr as `diskyard: <message>`, the app
  layer's message unchanged. Exit status 0 success, 1 failure, 2 usage error.

### MCP server (`internal/mcp`)

`diskyard mcp` serves the Model Context Protocol on stdin and stdout.
`rpc.go` is the transport and knows nothing of diskyard; `server.go` and
`tools.go` answer the methods, so the tests drive it through in-memory pipes.

- JSON-RPC 2.0, one compact JSON object per line. Stdout carries protocol
  messages only; diagnostics and one log line per change go to stderr. A line
  over 1 MiB is answered with -32700 and skipped without being kept in
  memory. Malformed JSON: -32700. A batch, a non-object, a bad id or a
  missing `"jsonrpc": "2.0"`: -32600. Unknown method: -32601. Bad params or
  arguments: -32602. A message with no id is a notification and never gets a
  reply, whatever its method. Requests are handled one at a time, in order.
- Methods: `initialize` (answers the client's `protocolVersion` if it is
  2024-11-05, 2025-03-26 or 2025-06-18, else 2025-06-18; capabilities
  `{"tools":{}}`; serverInfo `diskyard` and the build version;
  `instructions`), `notifications/initialized` (no reply, like every
  notification), `ping`, `tools/list`, `tools/call`.
- Read-only tools, always present: `get_status` (as `status --json`),
  `list_shares` (`{"revision", "shares"}`), `get_share {name}`
  (`{"revision", "share"}`, from one read), `list_users` (`{"users"}`),
  `preview_share {share, original?}` (the two files with their paths).
- Changing tools, present only with `--allow-changes`: `create_share
  {revision, share}`, `update_share {revision, name, share}`, `delete_share
  {revision, name}`, `reapply {revision}`. Without the flag they are not
  listed, and calling one is a -32602 error saying the server was started
  read-only. `revision` is required, and a stale one is refused exactly as
  the web UI's is.
- **No tool takes or returns a password, and there is no tool to add, change
  or remove users.** Passwords must not pass through a model's context;
  people manage users with the command line or the web UI. The instructions
  say so, and tell the model never to ask for a password.
- Every tool has a description written for a model new to diskyard, a strict
  `inputSchema` (`additionalProperties: false` throughout; the share schema is
  written once, `shareSchema`, and inlined wherever a share is taken) and
  `annotations` (`readOnlyHint`, `destructiveHint`, `idempotentHint`,
  `openWorldHint` false). Arguments are decoded with unknown fields refused,
  then go through `internal/app` like every other change.
- A share passed to a tool must have `name`, `path`, `smb` and `nfs`: the
  share replaces the stored one whole, and a model sending only the fields it
  means to change would otherwise turn SMB or NFS off.
- Results: `content: [{type: "text", text: <compact JSON>}]` and
  `structuredContent` with the same value (always an object). A failed
  operation is a result with `isError: true` and text `<code>: <message>`
  from the app error, not a JSON-RPC error.

### The dev host (round 2)

(Paths: see "Host root" below. Since round 3 everything the dev host shows
or stores is as on a real host, `/mnt/media`, not `DIR/mnt/media`.)

- `system.DevHost(dir)` (moved from `cmd/diskyard`) is the one fake host for
  `serve --dev`, every other command's `--dev`, and `demo`.
- `DevRunner` with `File` set keeps no accounts between commands: it reads
  `DIR/accounts.json` on every command and writes it atomically after every
  change, so `user add --dev DIR` and a running `serve --dev DIR` agree. Two
  processes changing accounts at once are serialised by the change lock. A
  file damaged while running fails the command instead of reading as empty.
- `DIR/services.json`, when present, maps a systemd unit to what
  `systemctl is-active` prints, e.g. `{"smbd":"inactive","nfs-server":"failed"}`,
  over the defaults (`smbd` and `nfs-server` active). It is read on every use.
  A unit mapped to `""` or `"missing"` does not exist; a service none of whose
  units exist (Samba: `smbd`, `smb`; NFS: `nfs-server`) is not installed, so
  its tools (`testparm`, `smbcontrol`, `pdbedit`, `smbpasswd`; `exportfs`)
  are missing too. A damaged file makes the services read `unknown`.
- `DevRunner.Calls` keeps only the last 1000 commands. It records arguments
  only; passwords go on stdin and are never recorded.
- In dev mode `status` does not suggest `diskyard setup` (it has no `--dev`
  and would edit the real `smb.conf`); it says the stand-in `smb.conf` in DIR
  does not include the generated file.

### Corrections (round 2)

- The `stale` message is now "The shares were changed somewhere else since
  they were read. Load them again and retry.", for the web page, the CLI and
  MCP alike.
- `share set NAME --public` empties the user list. `--public` with `--rw` or
  `--ro` is a usage error on `add` and `set`.

## Demo mode

`diskyard demo [--listen 127.0.0.1:8480] [--reset 30m] [--secure-cookies]`
serves a pretend server with sample data that anyone may open. It is meant to
be hosted publicly behind a TLS proxy, so every request is treated as
hostile.

- **Host.** The dev fake host (`system.DevHost`) in a fresh private temporary
  directory (`os.MkdirTemp`, 0700), removed when the process exits normally
  (SIGINT or SIGTERM included). No system command ever runs. It refuses to
  start as root: a demo changes nothing on the host and serves strangers, so
  it has no reason to be root.
- **Sample data** (`internal/demo`, `Seed`, used at start and by every reset):
  folders `media`, `photos`, `documents`, `scans`, `backups` under
  `/mnt` (on disk `<dir>/mnt`, see "Host root" below), share roots `/mnt` and
  `/srv`; share users `alice`, `bob`, `scanner` (uids 1001-1003, shown
  as created by diskyard); shares `media` (public SMB, NFS read-only to
  192.0.2.0/24), `documents` (private; alice rw, bob ro), `scans` (private;
  scanner rw, alice ro; force group `users`), `backups` (NFS only, 192.0.2.10
  read-write, squash root). `photos` is left unshared. The stand-in `smb.conf`
  includes the generated file, `services.json` is removed so both services
  are active, and the generated files are written: the demo opens with no
  notices.
- **Session.** `GET /api/session` returns `{"authenticated", "setupNeeded":
  false, "version", "methods": {"password": false, "oidc": false, "oidcName":
  ""}, "demo": true, "demoResetMinutes": N}`. N is the reset interval in
  minutes, rounded up (so `--reset 5s` shows 1), and 0 only for `--reset 0`.
  Outside demo mode the two demo fields are absent and nothing else changes.
- **Sign-in.** `POST /api/login` never reads the body and always signs in. The
  cross-origin check still applies (it wraps every route), and live sessions
  are capped at 500, dropping the oldest. The login throttle does not apply.
  There are no OIDC routes; `/api/oidc/*` answers like any unknown path.
- **Reset.** Every `--reset` interval (default 30 minutes, 0 for never),
  `demo.Reset` calls `App.Restore`, which takes the same locks as any change,
  reads the stored revision and has `Seed` write everything back saved at
  that revision plus one. The revision never goes back, so a page open across
  a reset gets `stale` and reloads instead of overwriting. Sessions survive.
  A failed reset is logged and tried again at the next interval.
- **Limits.** `App.Limits` (set only by the demo) caps shares at 12 and share
  users at 12, enforced in one function in `internal/app` (`checkLimits`) and
  returned as `invalid` with a plain sentence. Renaming or changing a share
  is not adding one.
- **Passwords.** Visitors will type real ones. The login body is never read.
  The add-user and change-password bodies go to the fake host, which records
  only uid, comment and a Samba flag for each account, none of it derived from
  the password, and logs only the action and the user name. A test greps the
  whole demo directory and the log for the passwords after add-user and
  change-password, and again after a reset.
- **Logging.** The demo logs the existing one line per change (action, name,
  result), `demo login: ok` without an address, and resets. Never a request
  body. Body size limits are unchanged.
- **Cookies.** `--secure-cookies` is off by default for a loopback demo and
  must be set when the demo is served over HTTPS, or the session cookie
  would also be sent over plain HTTP.

### Host root

The system layer has one notion of where the host's files are: `System.Root`.

- On a real host it is empty and nothing changes; every helper below is the
  os call it wraps. The existing tests, which all run with an empty root,
  pass unchanged.
- In dev and demo mode it is the fake host's directory. Everything a person
  sees, types or finds stored is the path as on a real host: share paths
  (`/mnt/media`), share roots (`/mnt`, `/srv`), the generated files
  (`/etc/samba/diskyard.conf`, `/etc/exports.d/diskyard.exports`), the
  include line, the generated files' contents, messages, CLI output, MCP
  results and `state.json`. The fake host's config is `system.DevHostConfig`.
- The root is joined on in one place, `internal/system/hostfs.go`
  (`HostPath` and the `readFile`, `stat`, `lstat`, `evalSymlinks`,
  `mkdirAll`, `writeFile`, `chmod`, `remove`, `rename`, `writeAtomic`
  wrappers), at the moment a file or directory is opened, stat'ed, written,
  renamed or removed. Errors from those calls have the root removed
  (`Scrub`), and so do the app layer's messages that quote a store, lock or
  audit-log error. Tools are given paths as seen on the host; the fake runner
  reads no files, so it needs no prefix.
- What is guaranteed: lexically, every path opened is the root or below it
  (the path is made absolute and cleaned before the join, so `..` cannot
  climb out; share paths with `..` are refused by validation before that).
  `CheckPath` refuses a share path with any symbolic link below the root, and
  says so separately when the link leads outside the fake host; the root
  itself is resolved when the fake host is made. Writes replace files by
  rename, which never follows a link. Not guaranteed: reading `smb.conf` or a
  generated file follows a link someone placed inside the fake host, whose
  directory belongs to the developer or to the demo process alone.
- The dev layout on disk is unchanged: `DIR/mnt/...`, `DIR/srv`,
  `DIR/etc/samba/smb.conf`, `DIR/etc/samba/diskyard.conf`,
  `DIR/etc/exports.d/diskyard.exports`, `DIR/state.json`,
  `DIR/accounts.json`, `DIR/services.json`, and now `DIR/audit.log`. A
  `state.json` from before round 3 holds prefixed paths, which now fail the
  path check; a stand-in `smb.conf` with a prefixed include line no longer
  counts as including the generated file (the line must read
  `include = /etc/samba/diskyard.conf`).
- In dev mode the stderr note `dev mode in DIR` still names the directory, on
  purpose: it is the developer's own terminal.

## Audit log

A root-level tool must be able to say who changed what, and when.

- **File.** `audit.log` beside the state file (`/var/lib/diskyard/audit.log`
  on a real host, `DIR/audit.log` in dev, the temporary directory in demo),
  mode 0600, append-only JSON lines. Each line is one `write()` on a file
  opened with `O_APPEND`. When a write would take it past 5 MiB, the file is
  renamed to `audit.log.1` (replacing any older one) and started again.
  Rotation is done under the change lock, so two processes never rotate at
  once; "Audit log flood (round 5)" says how writers without it rotate. `packaging/` is unchanged: the state directory is
  already writable by the unit.
- **Line.** `{"time", "actor", "via", "action", "target", "outcome",
  "revision"?}`. `time` is RFC 3339 UTC. `via` is `web`, `cli`, `mcp` or
  `demo-reset`. `action` is `share.create`, `share.update`, `share.delete`,
  `apply`, `user.add`, `user.password`, `user.delete`, `login`,
  `login.failed`, `logout`, and `reset` for a demo reset. `target` is the
  share or user name as the client sent it (cut to 200 bytes), empty for
  sign-in events, `apply` and `reset`. `outcome` is `ok` or the app error
  code (`invalid`, `stale`, `busy`, ...). `revision` is present when the
  change saved a new one: share changes and resets. Never a password, a
  request body or a share's settings.
- **Actor.** Web password sign-in: `admin`. Web single sign-on: `sub:<subject>`
  plus ` <email>` when the token had one, e.g. `sub:abc123 <a@example.com>`;
  the session remembers who it belongs to. Demo visitors: `visitor`. Demo
  resets: `demo`, via `demo-reset`. CLI: the account name of the invoking uid
  and, when the uid is 0 and `SUDO_USER` is set, `root (sudo: alice)`;
  `SUDO_USER` is ignored for other uids, since anyone can set it. MCP: the
  same as the CLI, via `mcp`. A caller that sets no actor (only tests calling
  the app directly) is logged as `unknown`.
- **One place.** The edge (web session middleware and login handlers, the
  CLI, the MCP server) puts the actor in the context (`app.WithActor`).
  Every change in `internal/app` runs through `App.change`, which takes the
  locks, runs the change and writes the line with `App.record`, the only
  writer, for every outcome, refusals included. A change refused as `busy`
  never held the lock; its line is appended without rotation. Sign-in events
  go through `App.RecordSession`, which uses the same writer without the
  change lock, since they change nothing on the host.
- **When the log cannot be written,** the change still stands: undoing a
  change the host already has would be worse than a gap in the log. The
  failure is printed on stderr as a warning and, for share changes, apply
  and resets, added to the result's `warnings`. User operations return no
  result, so for them the warning is on stderr only.
- **Forgery.** Names from clients are stored as JSON strings, so a name
  holding a newline is escaped and cannot start a line of its own.
- **Reading.** `diskyard log [-n 50] [--json]` prints the newest entries,
  oldest first, as aligned text (a value with control characters is shown
  quoted); `--json` prints what the API returns. `GET /api/audit?limit=200`
  (session required, 1-500) returns `{"entries": [...]}`, newest first.
  Entries come from `audit.log`, then `audit.log.1` when more are needed. A
  line that does not parse (one cut short by a crash) is skipped rather than
  hiding the rest. No log yet is an empty list.

| Method and path | Body | Result |
|---|---|---|
| `GET /api/audit?limit=N` | | `{"entries": [...]}` newest first |

### MCP and host failures (round 3)

An `internal` error from the app layer is not passed to the model: the
result text is `internal: Something went wrong on the host; details are in
diskyard's log.` and the real message goes to stderr, as the web API does.
Every other code keeps its message unchanged.

## Storage status

`internal/storage` answers one question for the UI: what are the disks and
pools, and is anything wrong? It is read-only. The app, the API, the command
line and MCP use it as "Storage and backups in the app" describes.

`storage.Probe(ctx, runner, fs) Report` never returns an error. Each backend
reports its own failure in `sources`, so a failed read never looks like
"nothing there". `storage.OSFS` reads the real files (at most 1 MiB each);
`storage.MapFS` is the fake for tests and dev mode.

### What it runs and reads

Every command and argument list is fixed in code. The only value taken from
tool output that reaches a command line is a disk's path from lsblk, and only
when it matches `^/dev/[a-zA-Z0-9/_-]+$`. No command gets input on stdin.

| Command | When |
|---|---|
| `lsblk --json --bytes --nodeps -o NAME,PATH,SIZE,MODEL,SERIAL,ROTA,TYPE,TRAN` | always |
| `zpool list -H -p -o name,size,alloc,free,health` | zpool installed and the ZFS module loaded |
| `zpool status -p` | as above, after `zpool list` succeeded |
| `smartctl --json=c --nocheck=standby --info --health --attributes PATH` | once per disk, one at a time, last |

| File | Used for |
|---|---|
| `/proc/mdstat` | mdadm arrays (mdadm itself is never run) |
| `/proc/mounts` | mergerfs mounts; where a ZFS pool or md array is mounted |
| `/etc/snapraid.conf` | SnapRAID data and parity disks |
| `/sys/module/zfs/version` | only whether the ZFS module is loaded |

- `zpool` is not run unless the ZFS module is already loaded: libzfs loads it
  with modprobe otherwise, and loading a kernel module is a change.
- `--nocheck=standby` makes smartctl leave a sleeping disk alone. It then
  exits with bit 1 set and says "Device is in STANDBY mode"; that is reported
  as `asleep`, never as a failure, and the disk is not woken.
- SnapRAID is never run: `snapraid status` takes the array's lock and reads
  every content file. Its state is `unknown` and its summary says diskyard
  only reads the configuration for now.
- `zpool status` is parsed as text; its JSON form needs OpenZFS 2.3.
- The tools are `lsblk`, `smartctl` and `zpool` in the runner's allowlist.

### Report

```json
{
  "disks": [{"name": "sda", "path": "/dev/sda", "sizeBytes": 4000787030016,
    "model": "...", "serial": "...", "rotational": true, "transport": "sata",
    "health": {"status": "ok", "temperatureC": 34, "powerOnHours": 31234,
      "reallocatedSectors": 0, "pendingSectors": 0, "percentageUsed": null,
      "mediaErrors": null, "error": ""}}],
  "pools": [{"name": "tank", "kind": "zfs", "state": "healthy",
    "summary": "Healthy: all 2 devices are online; the last scrub, on 2025-11-09, found no errors.",
    "sizeBytes": 1, "usedBytes": 1, "freeBytes": 1, "mountpoint": "/tank",
    "members": [{"name": "...", "path": "", "role": "data", "state": "healthy",
      "readErrors": 0, "writeErrors": 0, "checksumErrors": 0}],
    "lastCheck": {"kind": "scrub", "finishedAt": "2025-11-09T03:36:46Z",
      "errors": 0, "inProgress": false, "percentDone": null}}],
  "problems": [],
  "sources": [{"name": "lsblk", "available": true, "error": ""}]
}
```

- `disks` is null when lsblk could not be run or read, an empty list when it
  found no disk. Only type `disk` is listed, without `loop`, `ram`, `zram`,
  `zd` (ZFS volumes) and `nbd` devices. Old lsblk prints every value as a
  string; both forms are read.
- `health` is null when smartctl is not installed (the `smartctl` source says
  so, once) or was not reached before the deadline. `status` is `ok`,
  `failing`, `unknown` or `asleep`; `error` says why it is `unknown`.
  smartctl's exit status is decoded as the bit mask it is: bits 3 and 4, or
  `smart_status.passed: false`, mean failing; bits 2, 5, 6 and 7 alone do
  not. `reallocatedSectors` is ATA attribute 5 or the SCSI grown defect list,
  `pendingSectors` attribute 197; `percentageUsed` and `mediaErrors` are NVMe
  only. Every number is null when absent.
- `pools`: ZFS pools, then md arrays, then SnapRAID, then mergerfs mounts.
  `state` is `healthy`, `degraded`, `failed` or `unknown`; `summary` is one
  sentence a person can act on. Sizes are null where the tool gives none (md
  gives only the size; SnapRAID and mergerfs none).
- `members[].role` is `data`, `parity`, `spare`, `cache`, `log` or `branch`
  (ZFS special and dedup devices are `data`); `state` is `healthy`,
  `degraded`, `rebuilding`, `failed`, `missing`, `offline`, `spare` (an idle
  hot spare) or `unknown`. Error counts are ZFS only, null elsewhere. `path`
  is set for md members and SnapRAID disks.
- `lastCheck.kind` is `scrub` (ZFS), `rebuild` (ZFS resilver, md recovery),
  `sync` (md resync or reshape) or `check` (md check or repair). ZFS forgets
  the last scrub while a resilver is shown, and md keeps no history, so
  `lastCheck` is null for an idle md array. A ZFS scrub with `finishedAt`
  null and `inProgress` false never ran, or was canceled.
- md: an inactive array is `failed`; a degraded array that lost more members
  than its level survives (raid1: all but one, raid4/5: one, raid6: two,
  raid10: counted as one) is `failed`. During a recovery, a member whose slot
  number is at or past the member count is shown as `rebuilding`; mdstat does
  not say this directly.
- mergerfs: branches are the mount's source field split at colons, as
  written. mergerfs may show globs there, and by default it drops the
  branches' common prefix (`disk1:disk2` for `/mnt/disk1:/mnt/disk2`), so a
  branch is not always a path. State is `unknown`.
- `problems`: a failing disk; pending or reallocated sectors; NVMe media
  errors or endurance at 100 % or more; a degraded, failed or inactive pool;
  read, write or checksum errors on a ZFS device; permanent ZFS data errors;
  a last scrub that found errors, was canceled, never ran or is more than 35
  days old; an md array that still lists a failed member.
- `sources`: always six, in order `lsblk`, `smartctl`, `zfs`, `mdadm`,
  `snapraid`, `mergerfs`. `available` means the tool is installed or the file
  is present (for mergerfs: at least one `fuse.mergerfs` mount).

### Limits

At most 1 MiB is kept from any command or file, and at most 256 disks, pools,
and members per pool; a source's `error` says when anything was cut. SMART
reads run one at a time on the caller's context, after everything else: when
the deadline passes, what was read is kept, the rest of the disks have null
health, and the `smartctl` source says how many were not read. Every parser
skips lines it does not know and maps unknown states to `unknown`; tests feed
each one every truncation of every fixture, shuffled lines, random bytes and
Go fuzz targets.

## Backup status

`internal/backup` answers, for the UI and later for alerts, "when was each
backup last taken, is it stale, and which shares does it cover?" diskyard
reports on backups other tools make. It never schedules or runs one, and never
writes to, locks, prunes, checks or mounts a repository.

**Config.** A `backups` list in the main config, at most 16 entries:

```json
"backups": [
  {"name": "offsite", "kind": "restic", "repository": "b2:bucket-name:host",
   "env_file": "/etc/diskyard/backup-offsite.env", "max_age_hours": 36},
  {"name": "local", "kind": "borg", "repository": "/mnt/backup/borg",
   "env_file": "/etc/diskyard/backup-local.env"},
  {"name": "pbs", "kind": "pbs", "repository": "backup@pbs!diskyard@pbs.example.com:store",
   "env_file": "/etc/diskyard/backup-pbs.env", "namespace": "site/nas"}
]
```

- `name`: the share name rule, unique ignoring case. `kind`: `restic`, `borg`
  or `pbs`. `repository`: non-empty, at most 1024 bytes, no control
  characters, no leading or trailing space, and never starting with `-`.
  `max_age_hours`: 1-8760, default 36. `namespace`: pbs only, up to seven
  `/`-separated levels of letters, digits, `.`, `_`, `-`.
- `env_file` (optional, clean absolute path): `NAME=VALUE` lines holding what
  the tool needs (`RESTIC_PASSWORD_FILE`, `B2_ACCOUNT_ID`, `AWS_*`,
  `BORG_PASSPHRASE`, `PBS_PASSWORD`, `PBS_FINGERPRINT`, ...). Blank lines and
  `#` comments are skipped; values are taken literally, with no quoting or
  expansion. It is read at each check and must be a regular file owned by
  root, not readable by group or others, at most 64 KiB and 64 variables.
  Names match `^[A-Z][A-Z0-9_]*$`; `PATH`, `HOME`, `IFS`, `ENV`, `BASH_ENV`,
  `LC_ALL` and every `LD_*` are refused. A value with a control character
  (such as a Windows line ending) or a repeated name is refused. Errors name
  the file, line and variable, never a value. Values are secrets: they never
  reach a log, an error or the report, and any that appear in a tool's
  output are replaced with `[redacted]`.

**Commands.** The complete set, fixed in `commandFor`:

| Kind | Command |
|---|---|
| restic | `restic --repo <repository> --no-lock --json snapshots` |
| borg | `borg list --json --bypass-lock --lock-wait 1 --last 50 -- <repository>` |
| pbs | `proxmox-backup-client snapshot list --output-format json --repository <repository> [--ns <namespace>]` |

`--no-lock` matters: a plain `restic snapshots` writes a lock file into the
repository, and fails on append-only or no-delete keys. restic also gets
`RESTIC_CACHE_DIR` set to a directory under diskyard's state directory (the
prober's `CacheDir`), after the env file so it wins.

**Tool homes.** The service runs with `ProtectHome=yes` and
`ProtectSystem=strict`, so root's home is neither readable nor writable, and
the tools get no `HOME` (the env file may not set one).

- borg keeps its config, cache, security records and key files under the
  home directory, and failed with `Read-only file system: '/root/.config'`.
  It gets `BORG_BASE_DIR=<dir of state_file>/borg` (the prober's `BorgDir`,
  made 0700 when the first borg backup is set up), after the env file so it
  wins. So diskyard's borg has its own security records, apart from those of
  the borg that makes the backups.
- **borg's two questions.** With its own security records, borg meets every
  repository for the first time, and before reading one it does not vouch
  for it asks on stdin: an unencrypted repository it has not seen ("previously
  unknown unencrypted repository"), and a repository seen before at another
  address ("relocated"). The probe sets
  `BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=no` and
  `BORG_RELOCATED_REPO_ACCESS_IS_OK=no` before the env file's variables, so
  it never waits for an answer (stdin is empty and there is no terminal
  anyway; these make the answer deliberate), and an env file that sets
  either to `yes` is the person's answer for that one backup. diskyard does
  not say yes for everyone: an unencrypted repository put in place of an
  encrypted one under a new id would then report backups that were never
  made, which the encrypted repository's key would otherwise refuse. A check
  is read-only either way, but a status that lies is the thing it exists to
  prevent. The failure says what to do: for an unencrypted repository, add
  `BORG_UNKNOWN_UNENCRYPTED_REPO_ACCESS_IS_OK=yes` to the env file if it is
  meant to be unencrypted, else check the repository; for a relocated one,
  add `BORG_RELOCATED_REPO_ACCESS_IS_OK=yes` until a check passes (borg then
  records the new address), then remove it.
- **Key files.** A repository with its key in a key file (not `repokey`)
  cannot use the copy in root's `~/.config/borg/keys`. The failure ("No key
  file for repository") says to export the key (`borg key export`), keep it
  outside any home directory, readable only by root, and set `BORG_KEY_FILE`
  in the env file.
- proxmox-backup-client writes nothing under the home directory for a
  listing that the service needs: its login-ticket cache goes to
  `XDG_RUNTIME_DIR`, which is unset, and it skips storing the ticket when
  that fails (to be confirmed on a real server). diskyard gives it no
  directory, so no login ticket is kept on disk. What it loses is the
  fingerprints accepted at an earlier root prompt
  (`~/.config/proxmox-backup/fingerprints`): with no terminal it refuses an
  untrusted certificate, and the failure says to set `PBS_FINGERPRINT` in the
  env file (the server's dashboard shows it under Show Fingerprint).
- These sentences follow the tool's own message: `<tool> exited with status
  <n>: <first stderr lines>. <what to do>` (`adviceFor`). The tools run through
`system.EnvRunner` (`ExecRunner.RunEnv`): same allowlist and fixed directories
as `Run`, env appended to the fixed `LC_ALL=C` and `PATH` (which it may not
override, nor set any `LD_*`), empty stdin, a session of its own so there is
no terminal to prompt on and a timeout kills helpers such as ssh too, a
3-minute timeout per backup (RunEnv caps any timeout at 5 minutes), and stdout
capped at 32 MiB, beyond which the check fails.

**Parsing.** Each listing is decoded as a stream, one snapshot at a time,
keeping only the newest and a count. Anything not of the expected shape,
truncated, or followed by more data is a failure, never an empty list. A
non-zero exit reports the first three lines of stderr (restic's JSON error
lines are unwrapped to their message).

**Report.** `Report{backups: [...], checking}`; per backup `name`, `kind`,
`repository` (as configured), `state`, `summary` (one sentence),
`lastSnapshot` (`id`, `time`, `host`, `paths`, `sizeBytes` or null),
`snapshotCount`, `maxAgeHours`, `coverageKnown`, `checkedAt`, `error`.

| State | Meaning |
|---|---|
| `ok` | Newest snapshot within `max_age_hours` ("Last backup 5 hours ago; expected within 36 hours.") |
| `stale` | Newest snapshot older than that |
| `failed` | The env file, the tool or its output failed; `error` says how |
| `never` | The repository was read and holds no snapshots |
| `unknown` | Not checked yet, or the tool is not installed |

What each tool tells: restic gives hostname, paths and (0.17 and later) the
bytes processed. borg's listing gives only archive id and time (borg 1.x
prints local time without an offset, read in the host's zone), and the count
is among the newest 50. Proxmox Backup Server gives type, id, time and size;
`id` is `type/backup-id/time` and `host` the backup id. "Newest" is across
the whole repository or namespace, whatever host or group made it.

`Covering(path)` names the backups whose newest snapshot holds `path` or a
directory above it, compared by whole path components after cleaning both.
Only restic lists paths; borg and Proxmox Backup Server archive names are not
host paths, so their `coverageKnown` is false and they are never named rather
than guessed. `Problems()` gives one sentence per stale, failed or never
backup with a stable key `backup:<name>:<state>`. A backup not checked yet is
not a problem; one whose tool is missing is (`backup:<name>:unchecked`, see
"Corrections to the two packages").

**Checker.** Owns the validated list. `Run(ctx)` checks every backup one at a
time on start and then every 30 minutes, replacing each entry as it finishes;
`Recheck()` starts one at once, refused within a minute of the last check
starting; `Current()` returns a copy of the latest results at once (every
backup `unknown`, "Not checked yet." before the first run). Stopping the
context mid-check keeps the previous result for that backup.

## Storage and backups in the app (round 4)

`internal/app` owns both reports, so the web server, the command line and the
MCP server say the same thing.

**Config.** `backups` is a list in the main config, validated at load like the
rest (unknown keys refused). `packaging/config.example.json` stays minimal;
`packaging/config.backups.example.json` shows all three kinds. The type is
`system.BackupConfig` (and `backup.Config` is an alias of it): `backup`
imports `system` for its runner, so the config type and `ValidateBackups`
live in `internal/system/backups.go`; the env file handling stays in
`backup`. Two optional filters, so one stale machine is not hidden by
another sharing a repository:

- `host` (restic only): a host name (letters, digits, dashes, dots; each
  label starts with a letter or digit, so never `-`; at most 253 bytes),
  passed as `--host <host>` after `snapshots`.
- `backup_id` (pbs only): `type/id`, type `vm`, `ct` or `host`, id as PBS
  writes it. Not passed to the tool: the parsed list is filtered, so only
  that group's snapshots are counted and the newest is that group's. Every
  entry is still read, so a malformed listing still fails.

restic's cache is `<dir of state_file>/cache/restic` and borg's home
`<dir of state_file>/borg` (on the fake host under its directory), each made
with mode 0700 when the first backup of that kind is set up.

**`App.Storage(ctx, refresh)`** returns the last report and `checkedAt`
(UTC). A report younger than 60 seconds is reused; `refresh` probes again
once it is 10 seconds old. Concurrent callers share one probe, which runs on
its own 45-second deadline (not the caller's context, so a caller that gives
up does not cut it short for the others; that caller gets its context
error). Files are read through the host root (`System.ReadLimited`), so on
the fake host `DIR/proc/mdstat` stands in for `/proc/mdstat`; messages have
the root removed.

**`App.Backups(ctx)`** returns `{backups, checking, problems, shares}`:
the Checker's report, `Problems()`, and per share `{name, path, backups,
coverageKnown}`. `coverageKnown` is true when some backup names the share, or
when every backup's coverage is known (then the share is known not to be
covered); with no backups configured every share is known uncovered.
`App.RunBackups(ctx)` starts the background Checker; only `serve` and `demo`
call it. Without it (the CLI, `diskyard mcp`), `Backups` checks every backup
itself through `Checker.CheckOnce`, which is skipped within a minute of the
last check, so repeated MCP calls reuse it. `App.RecheckBackups()` asks the
running Checker for a recheck and does nothing without one.

**Summary.** `storageProblems` (from `Storage`, so a CLI `status` probes the
disks), `storageError`, `backupsConfigured`, and `backupProblems`: null when
this process has not checked the backups (a one-shot command never does), 0
when none are configured.

### HTTP API additions

All need a session.

| Method | Path | Does |
|---|---|---|
| GET | `/api/storage[?refresh=1]` | `StorageView`: the storage report plus `checkedAt`. `refresh` other than `1`/`0` is `invalid`. |
| GET | `/api/backups` | `BackupsView` as above; never waits on a repository while serving. |
| POST | `/api/backups/check` | Asks for a recheck; 204. Not in the audit log: it changes nothing. |

`GET /api/session` gains `"features": {"storage": true, "backups": <any
backup configured>, "audit": true}`, in demo mode too.

### Command line

- `diskyard storage [--json]`: a disks table (path, size, model, serial,
  transport, health, temperature, power-on hours), a pools table (name, kind,
  state, size, used, mountpoint, summary), then "Notes:" (each source error,
  and why a disk's health is unknown), then the problems, or "No problems
  found.", and the time it was read.
- `diskyard backups [--json]`: checks every backup now, then prints a table
  (name, kind, state, last snapshot, count, summary), a shares table ("backed
  up by" names, "none", or "not known; no folder list from <backups>"), then
  the problems. With none configured it says so.
- Both exit 0 when the report was read, whatever it says; `--json` prints
  what the HTTP API returns. Both take `--config` and `--dev DIR`.
- `diskyard status` gains a row: `problems  storage: 1; backups: not checked
  by this command; run "diskyard backups"` (or `none`, a count, or `none
  configured`).

### MCP tools

`get_storage` (optional `refresh` boolean) and `get_backups` (no arguments),
read-only and always present, whether or not changes are allowed. Their
descriptions say what every state means, that nothing is changed or woken,
and how long a call can take. `get_status` mentions the two problem counts.
No result carries an env file's content or a variable's value: the backup
prober already replaced values in errors and summaries; it now also replaces
them in the newest snapshot's id, host and paths. A test runs all three tools
on a fake host whose tools echo the secrets.

### Dev mode files

`DevRunner` answers the status tools from `DIR/fake/`; a tool whose files are
absent is not installed.

| File | Answers |
|---|---|
| `lsblk.json` | `lsblk` |
| `smartctl-<disk>.json` | `smartctl` for `/dev/<disk>`; `smartctl` counts as installed with any such file. A disk without one fails as a missing device (exit 2). |
| `zpool-list.txt`, `zpool-status.txt` | `zpool list`, `zpool status`; installed with the first. ZFS also needs `DIR/sys/module/zfs/version`. |
| `restic-<name>.json`, `borg-<name>.json`, `pbs-<name>.json` | the backup `<name>`, found from the repository on the command line (two backups on one repository share the first one's file). Installed with any file of that tool. |

Any of them may start with a line `# exit N` (the exit status; the rest is
stdout), and `<file>.stderr` is the tool's stderr. Storage also reads
`DIR/proc/mdstat`, `DIR/proc/mounts`, `DIR/etc/snapraid.conf` and
`DIR/sys/module/zfs/version`. Backups come from `DIR/backups.json` (the
`backups` block on its own, validated the same way; a damaged one stops
startup); an `env_file` there is read under `DIR`. The environment passed
to `RunEnv` is checked like `ExecRunner`'s and never recorded.

### Demo seed

Written as those files by `demo.writeHealth`, at start (before the host is
made, as `backups.json` is read then), at every reset, and every hour
(`demo.RunRefresh`), with every time relative to the moment of writing, so
the demo never ages into a stale backup or an overdue scrub on its own,
`--reset 0` included:

- disks sda, sdb, sdc (8 TB SATA), sdd (4 TB SATA, asleep), nvme0n1 (1 TB);
  sdc has 8 reallocated sectors;
- pool `tank`, raidz1 over sda, sdb and sdc, mounted on `/mnt`, scrubbed 7
  days before, no errors;
- `offsite`: restic, 7 daily snapshots, the newest 3 hours before, holding
  `/mnt/documents` and `/mnt/media`, `max_age_hours` 36;
- `local`: borg, 14 nightly archives, the newest 4 days before,
  `max_age_hours` 48.

So the storage page shows exactly one problem (sdc's sectors) and the
backups page exactly one (`backup:local:stale`); media and documents are
covered by offsite, scans and backups are "not known".

### Corrections to the two packages

- storage: smartctl exit bit 0 with a message ("/dev/sdi: Unknown USB bridge
  [...]") is "smartctl could not read this disk: <message>"; the "7.0 or
  later" hint is kept only when the output is not JSON at all. A USB disk
  whose health is unknown is not counted in the `smartctl` source's error,
  and was never a problem.
- backup: a backup whose tool is not installed stays `unknown` and is in
  `Problems()`: "Backup X cannot be checked: restic is not installed on
  this server.", key `backup:<name>:unchecked`. A backup not checked yet is
  still not a problem. borg is unchanged (no `--format`, coverage unknown).

The "Storage status" section's "not yet wired into the app" and the "Backup
status" section's "unknown is not a problem" are superseded by this section.

## Connected clients

`clients.Probe(ctx, runner, fs)` (`internal/clients`) answers "who is
connected to my shares right now?". It only reads; nothing in it closes a
connection or changes the host. It never returns an error: each source
reports its own failure, because a failed read must never look like "nobody
is connected".

- **SMB.** One fixed command, `smbstatus --json` (Samba 4.17 and later;
  `smbstatus` is in the tool allowlist for this alone). Without section flags
  it prints `sessions`, `tcons` and `open_files`. The output is read as a
  stream, one entry at a time, and refused whole over 8 MiB, when cut off or
  when it is not one JSON object; at most 1024 sessions are kept, with a note
  when more were skipped. Per session: user ("" while still signing in, the
  guest account such as `nobody` for guests), client address from Samba's
  `ipv4:`/`ipv6:` socket string with the port removed and IPv4-in-IPv6
  unmapped, client name only when the client gave a real name (SMB1), dialect,
  encrypted and signed (Samba's degree `full`, or `partial` with every listed
  share `full`), shares (IPC$ left out, one entry per name, earliest
  connection time as RFC 3339) and open files (distinct files open by the
  session's smbd process for the session's uid; two sessions of one user on
  one connection both show the same count). Every string is cut to 256 bytes
  and control characters or invalid UTF-8 become U+FFFD.
- **SMB failures**, as plain sentences in the source's `error`: smbstatus not
  found; "Samba on this server is too old to list connections (needs 4.17)"
  when it refuses `--json` (there is no fallback to the text form);
  "Samba is not running, so no SMB clients are connected." when it exits
  non-zero or prints nothing, followed by what smbstatus said, because the
  same exit covers a database it could not open.
- **NFS.** Version 4 clients only, from `/proc/fs/nfsd/clients/<id>/info`
  (kernel 5.3 and later): address (port removed), name (the kernel's quoting
  and `\xNN` or `\"` escapes undone), minor version (null when absent) and
  state (`confirmed`, `unconfirmed`, `courtesy`, `expirable`, or "" on
  kernels that do not print one). At most 1024 clients and 64 KiB per info
  file. No `/proc/fs/nfsd` means the NFS server is not loaded; no
  `clients` directory means it is not running or the kernel is too old.
  A client whose directory vanished while being read is skipped; one whose
  info cannot be read leaves the source available with an error saying the
  list may be incomplete. The per-client `states` file is not read: its size
  grows with every open, lock and delegation the client holds, and it names
  files. Two fixed notes say only NFSv4 clients are shown (NFSv3 has no
  reliable client list; rmtab is not trustworthy) and that open files are
  counted for SMB only.
- **Report** (JSON): `smb` [{`user`, `address`, `clientName`, `protocol`,
  `encrypted`, `signed`, `shares` [{`name`, `since`}], `openFiles`}], `nfs`
  [{`address`, `name`, `minorVersion`, `state`}], `sources` [{`name` ("smb"
  or "nfs"), `available`, `error`}], `notes` [string]. Lists are `[]`, never
  null. SMB is sorted by user then address, NFS by address (addresses
  numerically, IPv4 first). `available` false means the list is empty
  because nothing is known; `available` true with an `error` means a partial
  list.
- **Sandbox.** Read from the unit text, it already allows both (not yet
  confirmed by the real-machine trial): `/run/samba`, `/var/lib/samba` and
  `/var/cache/samba` are writable for smbcontrol, and `/proc/fs/nfsd` is
  readable because `ProtectKernelTunables` is off for exportfs.

## Alerts (`internal/alert`)

Tells the owner when something needs attention (a failing disk, a degraded
pool, a stale backup, a stopped file service) without opening the web page.
Other packages report problems; this package decides what is new and
delivers it. "Alerts in the app (round 5)" describes who calls it.

```json
"alerts": {
  "webhooks": [{"name": "phone", "url_file": "/etc/diskyard/alert-webhook.url", "format": "ntfy"}],
  "email": {"host": "smtp.example.com", "port": 587, "from": "nas@example.com", "to": ["me@example.com"],
            "username": "nas@example.com", "password_file": "/etc/diskyard/smtp.pass", "tls": "starttls"},
  "remind_hours": 24
}
```

- **Input.** `Problem{Key, Text}`: a stable key such as
  `disk:WD-ABC123:failing` or `pool:tank:degraded`, and one plain sentence.
  Text is cleaned everywhere it is used: valid UTF-8, every control or line
  separator character becomes a space, at most 500 characters, the key when
  empty. The key `diskyard:too-many-problems` is reserved.
- **Engine.** `Evaluate(prev, now, at, opt)` is pure. A problem is raised
  once present for `Confirm` consecutive evaluations (default 2) and resolved
  once absent for as many, so one failed read pages nobody; one never raised
  is forgotten when absent, with no event. A raised problem still present is
  announced again (`reminder`) every `remind_hours` (absent: 24; 0: never).
  Events come raised, reminder, resolved, each by key.
- **Cap.** At most 500 keys are tracked. New keys beyond that (taken in key
  order) are not, and the one problem "Too many problems to track" is raised
  instead, damped and resolved like any other; a raised problem keeps its
  slot until it resolves.
- **State.** JSON, `Load(path)` and `Save(path, st)`: written atomically, 0600.
  A missing file is a fresh start; a damaged one (bad JSON, `null`, trailing
  data, unknown fields, wrong version, over the caps) is an error that says
  to move it aside, never an empty state.
- **Outbox.** `Notifier.Flush(ctx, &st, events)` queues the events in
  `st.Outbox` for every destination, then sends each destination, in one
  batch, everything queued that it has not had. What a destination accepts
  comes off its list; an event leaves once every destination has it, so one
  broken destination neither loses events nor makes the working ones repeat
  them. Events owed only to destinations no longer configured are dropped.
  At most 200 queued events: the oldest are folded into one note at the front
  ("N older alerts could not be delivered and were dropped."). The error
  joins one sentence per failing destination; the caller saves the state
  either way.
- **Wording.** Subject `diskyard on <host>: 1 new problem, 1 problem still
  there, 2 problems resolved` (only the parts that apply); the body lists
  the sentences under `New:`, `Still there:`, `Resolved:` and `Note:`.
- **Webhooks.** The URL is a secret, read at each send from `url_file` under
  the same rule as the OIDC client secret (regular file, at most 4 KiB, not
  readable by group or others). It must be https; plain http only to a
  loopback, private (RFC 1918, fc00::/7) or link-local address written as an
  IP. A host name over http, `localhost` included, is refused. Errors show
  the URL only as scheme and host, and the package writes no logs.
  - `ntfy`: one POST per batch, the body as text (over 4000 bytes it is cut
    at a line with "…more in diskyard."), headers `Title` (RFC 2047 when not
    ASCII), `Priority: high` when anything is new, `Tags` `warning`
    (new or still there), `white_check_mark` (only resolved) or
    `information_source`.
  - `discord`: `{"content": ..., "allowed_mentions": {"parse": []}}`, so a
    sentence cannot ping anyone; split at line boundaries into messages of at
    most 2000 characters (UTF-16 length, as Discord counts).
  - `slack`: `{"text": ...}` with `&`, `<`, `>` escaped as Slack asks, at
    most 35,000 characters.
  - `json`: one POST per event of
    `{"event", "key", "text", "host", "time"}`; `event` is `raised`,
    `reminder`, `resolved`, `note` or `test`; `time` is RFC 3339 UTC. The
    events of a batch go in order and stop at the first failure.
- **Email.** `net/smtp`, one message per batch. `tls`: `starttls` (default;
  if the server does not offer STARTTLS nothing is sent, credentials
  included), `tls` (implicit, port 465) or `none` (only to `localhost`,
  127.0.0.1 or ::1, and never with a username). Port defaults to 587, 465 or
  25. AUTH PLAIN only, only over TLS; `username` and `password_file` go
  together. `from` and `to` are bare addresses. The message has `Date`,
  `Message-ID`, `From`, `To`, `Subject` (RFC 2047 Q-encoded when not ASCII),
  `MIME-Version`, `Content-Type: text/plain; charset=utf-8`, a
  quoted-printable body and `Auto-Submitted: auto-generated`. Header
  injection: problem text is stripped of line breaks before it is used, and
  any header value that still holds a control character is refused, so
  nothing is sent.
- **Every send.** 15 seconds per attempt; redirects are never followed (a
  3xx is a failure); TLS 1.2 or later with the system roots; three attempts,
  2 then 5 seconds apart, on network errors, HTTP 5xx and 429, and SMTP 4xx
  replies only. A certificate that does not verify is not retried. A failed
  QUIT after the message was accepted counts as sent.
- **Checks.** `Config.Validate` checks the shape (names, paths, formats, TLS
  mode, addresses, `remind_hours` 0 to 8784) and reads no secret file; a
  missing or loose secret file shows when sending. `Test(ctx, cfg)` sends one
  message labelled as a test to every destination and returns one result per
  destination (`webhook:<name>` or `email`), or one `config` result when the
  config does not validate: for a future "Send a test alert" button and CLI
  command.

## Round 5: audit flood, quick status, clients and alerts in the app

### Audit log flood

Anyone who can reach the sign-in form can make lines, so their number and
the file's size must be bounded.

- **Rotation without the lock.** Every writer may rotate. One holding the
  change lock rotates as before. Any other (sign-in events, refused
  changes, `alerts.test`) takes the change lock non-blocking
  (`store.TryLock`): if it gets it, it checks the size again (another
  process may have just rotated) and rotates; if the lock is busy it skips
  rotating and appends. Ceiling: when the file is over 4 times the rotation
  size (20 MiB), a writer that cannot have the lock rotates anyway rather
  than keep appending. So the log and its `.1` stay under about 25 MiB
  together whatever the rate.
- **Throttled sign-ins.** The first attempt refused once the throttle engages
  is one `login.failed` line with outcome `rate_limited`. Later refusals are
  counted, not logged: at most once a minute while they continue, and at the
  next attempt the throttle lets through, one summary line `login.failed`,
  target `<n> attempts`, outcome `rate_limited`. A count still pending when
  attempts stop is written with the next attempt. Wrong passwords below the
  throttle stay one line each, and a new lockout starts a new first line.
  Failed single sign-on callbacks are bounded the way refused requests are
  (see "Refusals that are not sign-in failures" under Roles): a provider
  account on no list, or a token that does not verify, is not a password
  guess, so nothing is locked, but the lines are limited. The two outcomes
  (`unauthorized`, `forbidden`) are counted apart, and their summary line
  (`login.failed`, target `<n> attempts`) has an empty actor, since it may
  cover many accounts.
- **Demo.** Visitor sign-ins and sign-outs are not logged: anyone may make
  them. Changes and resets still are.

### Status no longer probes

`App.Summary`, `diskyard status` and MCP `get_status` never run the storage
probe or look at backups: they are meant to be quick. The storage and backup
counts are gone from them; the status text ends with
`For disks and pools run "diskyard storage"; for backups, "diskyard backups".`
and the `get_status` description sends callers to `get_storage`,
`get_backups`, `get_clients` and `get_alerts`.

### Storage alert keys

`storage.Report` gains `alerts` [{`key`, `text`}] beside `problems`, which is
unchanged (the same sentences, in the same order). Keys hold no counts or
dates, so they stay the same while the condition does:

- disks, by serial (name when there is none): `disk:<id>:failing`,
  `:pending`, `:reallocated`, `:media-errors`, `:worn`;
- pools: `pool:<kind>:<name>:<condition>`: md `inactive`, `failed`,
  `degraded`, `failed-member`; zfs `degraded`, `failed`, `device-errors`,
  `data-errors`, `scrub-never`, `scrub-canceled`, `scrub-errors`,
  `scrub-overdue`;
- `storage:too-many-pools`.

### Connected clients in the app

- `App.Clients(ctx)` probes at most once every 10 seconds; concurrent callers
  share one probe, which runs on its own 15-second deadline (the same shared
  cache as storage). `/proc/fs/nfsd` is read through the host root, at most
  the package's limit per file. Source errors and notes are scrubbed of the
  host root. The view adds `checkedAt`.
- Surfaces: `GET /api/clients` (session) returns the report plus
  `checkedAt`; `diskyard clients [--json]` prints an SMB and an NFS table (or
  the source's sentence), notes and the read time; MCP `get_clients`,
  read-only, always present; `features.clients: true`.
- Dev: `smbstatus --json` is answered from `DIR/fake/smbstatus.json` (with
  the usual optional `# exit N` line and `.stderr` file); without it
  smbstatus is not installed. NFS clients are `DIR/proc/fs/nfsd/clients/<id>/info`.
- Demo (written at start and every reset, not by the hourly refresh, so the
  sessions age until the next reset): alice from 192.0.2.21, SMB3_11,
  encrypted, documents and media, three files open, connected two hours
  ago; bob from 192.0.2.34, SMB3_11, signed, documents; the scanner from
  192.0.2.40, NT1 (SMB1, which gives its name `SCANNER`), signed, scans; and
  one NFS 4.2 client, 192.0.2.52 "Linux NFSv4.2 media-player". A client
  name for alice's laptop is not shown: SMB2 and later clients do not give
  one to smbstatus.

### Alerts in the app

- **Config.** The `alerts` block of "Alerts" sits in the main config and is
  validated at load (`Config.Validate` calls `alert.Config.Validate`).
  `packaging/config.alerts.example.json` shows it. Import cycle: `alert` no
  longer imports `system`; the atomic write moved to the leaf package
  `internal/fileutil` (`system.WriteAtomic` calls it) and the loopback check
  is copied into `alert`, so `system.Config` can hold `*alert.Config`. (For
  backups the type moved into `system` instead; here the package was small
  enough to make a leaf.)
- **Loop.** `App.RunAlerts(ctx)`, started by `serve` only (not demo, the CLI
  or `mcp`) and only with an alerts block: one check 60 seconds after start,
  then every 5 minutes. A check gathers problems from:
  storage `alerts`; backup `Problems()` once every configured backup has been
  checked; file services (`service:samba:stopped`, `service:nfs:stopped`:
  installed, used by at least one share, not active); generated files out of
  sync (`files:drift`); the Samba include line missing while SMB shares exist
  (`samba:include-missing`). Then `alert.Evaluate`, `Notifier.Flush`, and the
  state saved to `alerts.json` beside the state file (0600) every cycle.
- **A failed read resolves nothing.** Each source owns key prefixes (storage:
  `disk:`, `pool:`, `storage:`; backups: `backup:`; services: `service:`;
  files: `files:`, `samba:`). A source that could not be read (the storage
  probe or a backend that is present but failed, backups not all checked
  yet, systemd unable to say whether a service runs, the state or the include
  unreadable) gives no problems; its keys in the saved state are carried
  forward with their text, and the log says
  `alerts: storage could not be read (...); its earlier problems are kept as they were`.
  Since it works from the saved state, it holds across restarts.
- The loop never changes the host and writes nothing to the audit log. Its
  log lines are the carried-forward sources, counts of raised, reminder and
  resolved events, and delivery errors.
- **API.** `GET /api/alerts` (session): `{configured, destinations: [{name,
  kind, to?}], current: [{key, text, since, announced}], pending, lastError,
  lastCheck}`. `kind` is the webhook format or `email`; `to` is the email
  recipients. Never a URL or a password. `current` and `pending` come from
  `alerts.json`; `lastError` and `lastCheck` are known only in the process
  running the loop (`""` and null elsewhere). Without an alerts block,
  `configured` is false and `current` is what the sources report now, with
  `since` null. `POST /api/alerts/test` (session) sends the test message and
  returns `{"results": [{destination, ok, error?}]}`; it is in the audit log
  as `alerts.test` (target: the failed destinations; outcome `ok`, `failed`,
  or `invalid` without an alerts block, which is a 422). It does not take the
  change lock: it changes nothing on the host and may take a minute.
- **Command line.** `diskyard alerts [--json]` shows the same as the GET;
  `diskyard alerts test [--json]` loads the config and sends from the CLI
  process, printing one line per destination and exiting 1 when any failed.
- **MCP.** `get_alerts`, read-only. Nothing sends, tests or silences alerts
  over MCP.
- **Demo.** Never configured and never sends: the demo config has no alerts
  block, the loop is not started, `alerts test` is refused, and a test
  asserts that the demo process builds no Notifier (`app.NotifiersMade`), so
  it can make no outbound request. `GET /api/alerts` lists the demo's
  problems as they stand: `disk:WD-DEMO0003:reallocated` and, once the
  backups have been checked, `backup:local:stale`.
- **Sandbox.** `packaging/diskyard.service` allows `AF_INET` and `AF_INET6`
  and sets no `IPAddressDeny`/`IPAddressAllow`, so outbound HTTPS and SMTP are
  allowed. `ProtectHome=yes` hides `/root` and `/home`: `url_file` and
  `password_file` must live elsewhere, such as `/etc/diskyard`. `alerts.json`
  is in the state directory, which is writable.

## Round 6: folders, a read-only role and two share extras

### API additions

| Method and path | Body | Result | Viewer |
|---|---|---|---|
| `GET /api/session` | | adds `"role": "admin"`, `"viewer"`, or `""` when not signed in; `features.folders: true` | yes |
| `GET /api/folders?path=P` | | `{"path", "roots", "isRoot", "entries": [{"name", "link"}], "truncated", "owner": {"owner", "group", "mode"} or null}` | yes |
| `POST /api/folders` | `{"path", "group"?, "mode"?}` | 204 | no |
| `PUT /api/folders` | `{"path", "group"?, "mode"?}` | 204 | no |

Errors may carry `detail`. The only one so far: a share (create, update or
preview) whose folder does not exist is `invalid`, "Share "x": the folder
/mnt/new does not exist; create it first.", with `"detail": {"missingFolder":
"/mnt/new"}`, which the UI can offer to create with `POST /api/folders`.
Other errors have no `detail` key.

### Folders

A share's folder had to exist already, with the right owner. Now diskyard can
list, create and set the permissions of folders, and nothing more: it never
creates parents, never recurses, never deletes.

- **Listing.** `GET /api/folders` without `path` lists the share roots
  (`roots`, and the same as `entries` with full paths). With `path` (a share
  root or a folder inside one): its sub-directories by name, sorted, at most
  500 (`truncated: true` beyond, or when over 100,000 entries had to be read);
  symbolic links are listed with `link: true`, never followed; files and
  names that could not be a share path (control characters, `%`, quotes,
  double spaces...) are left out. For a path that is not a share root,
  `owner` gives owner and group (names where getent resolves them, else the
  number) and the mode as four octal digits.
- **Creating.** `{path, group, mode}`: one new directory. Its parent must be
  a share root or inside one and must exist. Owner root; `group` must be a
  valid name and exist on the host (getent), default `users`; `mode` is one
  of exactly `0755`, `0775`, `2775`, `0750`, `0770`, `2770`, `1777`, default
  `2775`. Refused when the path exists (saying whether as a folder, a file or
  a link). Done as mkdirat (0700) in the parent's descriptor, then fchown,
  then fchmod on the new directory's descriptor; if a later step fails the
  directory is removed again (rmdir through `/proc/self/fd/<parent>/<name>`)
  and the error says so, or says it was left behind. Audit `folder.create`,
  target the path.
- **Permissions.** `{path, group, mode}` on one existing folder strictly
  inside a share root (a root itself is refused): fchown (group only, owner
  unchanged) and fchmod on the descriptor, never recursive. Audit
  `folder.permissions`.
- **No links, no races.** Every folder path is opened from `/` one component
  at a time with `openat(O_NOFOLLOW|O_DIRECTORY)`, so a symbolic link at any
  position (or a component that is not a directory) is refused when it is
  met, and the change is made on the descriptor that was checked: swapping a
  component for a link afterwards changes nothing (tested by swapping the
  folder for a link during the change). Share roots are compared after
  resolving them, as for share paths; a root that is itself a link therefore
  cannot be used.
- Both changes go through `App.change` (lock, audit). CLI: `diskyard folder
  list [PATH] [--json]`, `folder add PATH [--group G] [--mode M]`, `folder set
  PATH [--group G] [--mode M]`. MCP: `list_folders` always, `create_folder`
  only with `--allow-changes`; no MCP tool changes permissions.
- **Fake host.** A non-root process cannot give a directory another group,
  so `system.System.Owners` is the seam: nil is the real host (fchown); the
  fake host's `FakeOwners` records the intended owner and group in
  `DIR/owners.json`, which the listing reports back; the mode is applied for
  real. Demo: visitors may create at most 24 folders (`Limits.Folders`,
  counted from `owners.json`); every reset removes them, puts the sample
  folders back to 0755 and forgets the recorded groups.

### Roles

- `admin` and `viewer`. The admin password always gives admin. Single
  sign-on: `allowed_subjects`, `allowed_emails`, `allowed_groups` give admin;
  `viewer_subjects`, `viewer_emails`, `viewer_groups` give viewer; someone on
  both is admin. Demo visitors are admin of the pretend server.
- Config: at least one of the six lists is needed. With only viewer lists,
  `disable_password` is refused at load, and `serve` refuses to start without
  an admin password, saying why. (Not at load: `diskyard passwd` must still be
  able to load the config to set the password.)
- The session keeps its role from sign-in; a change of the lists takes
  effect at the next sign-in.
- **One place, default deny.** `requireSession` in `internal/web` checks every
  route that needs a session: a viewer may use GET (and HEAD) and exactly
  `POST /api/preview`, `POST /api/logout`, `POST /api/backups/check`. Anything
  else, routes added later included, is 403 `forbidden`, "This account can
  look but not change anything.", logged in the audit log as action
  `request`, target `<METHOD> <path>`, outcome `forbidden`, within the bound
  below. A test lists the
  registered routes and fails on a non-GET route that is neither allowed to
  viewers nor in its admin-only list.
- **Refusals that are not sign-in failures** (a viewer session or key
  asking for a change, a key route refused, a failed single sign-on
  callback) are not throttled: the request is already refused. Their audit
  lines are bounded so a misbehaving script or a hostile client cannot grow
  the log without limit: in each minute (`refusalWindow`, starting at the
  first refusal) the first 5 (`refusalsLogged`) are one line each, later
  ones are only counted, and the first refusal of a later window writes the
  count first as one summary line (`request`, target `<n> requests`,
  outcome `forbidden`, the caller as actor), then its own line. So at most 6
  lines a minute while they continue; a count still pending when they stop
  is written with that caller's next refusal. Requests are counted per
  caller (actor and via), so one noisy script does not hide another
  caller's refusal. stderr keeps one line per refusal (journald limits its
  own rate). Successful changes, and refused changes by an admin, are
  always one line each.
- **No secrets by GET.** No GET route returns a credential: the config's
  password hash, OIDC client secret, webhook URLs, SMTP password and backup
  env files are never in a response. Backup repositories are shown with any
  URL password replaced by `***` (`rest:https://user:***@host/`), in the
  backups page, MCP `get_backups` and alert text alike.

### Share extras (SMB)

Two fields on a share's `smb`, both off by default: `timeMachine` (with
`timeMachineMaxGB`, 0 for no limit, else 1 to 1048576) and `recycleBin`.
A state saved before them loads with both off and renders byte for byte as
before (tested against the output of the round-5 binary).

- **Time Machine** needs access `private` (a signed-in user), and a size
  limit needs Time Machine on. Rendered: `vfs objects = catia fruit
  streams_xattr`, `fruit:time machine = yes`, and `fruit:time machine max size
  = <N>G` when set.
- **Recycle bin**: `vfs objects` includes `recycle`, with
  `recycle:repository = .recycle/%U`, `recycle:keeptree = yes`,
  `recycle:versions = yes`, `recycle:touch = yes`, `recycle:directory_mode =
  0770`. Nothing empties it: it grows until someone deletes from it on the
  host.
- **Not both.** A share with `timeMachine` and `recycleBin` both on is
  refused by validation (so by the web API, the CLI and MCP alike): Time
  Machine deletes old band files of its sparse bundle all the time, the
  recycle bin would keep each one, and nothing empties it, so the disk fills.
  The sentence is "Time Machine and the recycle bin cannot both be on: Time
  Machine deletes old backups to make room, the recycle bin would keep every
  deleted piece, and nothing empties it, so the disk fills up. Turn one of
  them off." A state saved earlier with both on still loads, but every change
  is then refused with that sentence, prefixed with the share's name, until
  one of them is turned off on that share. (`VFSModules` still stacks
  `catia fruit streams_xattr recycle` in that order if given both, which
  nothing valid now does.)
- **What must agree across shares (vfs_fruit).** `fruit:aapl`,
  `fruit:nfs_aces`, `fruit:copyfile`, `fruit:model`, `fruit:posix_rename` and
  `fruit:zero_file_id` are global-only options; diskyard writes none of them,
  so Samba's defaults stand (`fruit:aapl = yes`), and only per-share options
  (`fruit:time machine`, `fruit:time machine max size`) go in the share. So a
  host with one Time Machine share and ordinary shares is a valid config, and
  ordinary shares are unchanged. The caveat vfs_fruit documents: macOS
  negotiates the AAPL extensions on the first tree connect of a connection,
  and only a share with fruit loaded answers it; a Mac whose first connection
  is to an ordinary share does not get AAPL on that connection, which Time
  Machine relies on. Loading fruit on every share would avoid that but
  change every ordinary share; diskyard does not do it.
- **Modules.** testparm accepts `vfs objects` naming a module that is not
  installed, and smbd then refuses the share when a client connects. So
  before a share with an extra is saved or previewed, `<module>.so` is looked
  for in `/usr/lib/*/samba/vfs` (Debian, Ubuntu multiarch), `/usr/lib/samba/vfs`
  (Arch) and `/usr/lib64/samba/vfs`; a missing one is refused, naming the
  modules, the directories checked (or that no Samba module directory was
  found) and advice that fits the host, from the ID and ID_LIKE words of
  `/etc/os-release` (read through the host-file layer, so tests and dev
  mode use the fake root). Debian family (`debian` or `ubuntu`): install
  samba-vfs-modules, or reinstall samba on releases where the modules moved
  into it. Arch (`arch`): "These modules normally come with Samba itself;
  reinstall the samba package (pacman -S samba)." Anything else, or no
  os-release: "These modules normally come with Samba itself; reinstall
  Samba, or check that its package includes them." Only the Debian advice
  names apt. On the fake host they count as present.
- CLI: `--time-machine`, `--time-machine-max-gb N`, `--recycle-bin` (each takes
  `=false`; turning Time Machine off drops its limit unless one is given).
  MCP schema: `timeMachine`, `timeMachineMaxGB`, `recycleBin`.
- `test/integration_test.go` checks that real Samba on each distribution
  accepts shares with each extra (Time Machine with and without a size
  limit) beside ordinary ones, and that `testparm -s` shows the Time Machine
  shares with their fruit options and one `vfs objects` line.

## API keys and MCP over HTTP

The HTTP API needed a browser session and `diskyard mcp` needed stdio, so an
assistant needed root SSH. Named API keys open the HTTP API to scripts, and
`POST /mcp` serves the MCP tools over HTTP, without either.

### Keys (`internal/app/keys.go`)

- **Form.** `dy_` and 32 bytes from `crypto/rand` in lower-case base32
  without padding (`a-z`, `2-7`: no `0`/`O` or `1`/`l` to mistake, nothing a
  URL or a shell treats specially), 55 characters. The prefix makes a key
  pasted where it should not be easy to recognise and search for.
- **Shown once.** The key is printed at creation and never again. Only its
  SHA-256 is stored. A fast hash is right here: the key has 256 random bits,
  so there is nothing for a slow hash to protect, and every request hashes
  it.
- **Stored** in `keys.json` beside the state file (`/var/lib/diskyard`, in
  the unit's private state directory), mode 0600, replaced atomically, and
  changed only under the change lock, through `App.change`, so creating and
  revoking keys are audited like every other change. `{"keys": [{"id",
  "name", "role", "prefix", "hash", "createdAt", "lastUsedAt"}]}`. A missing
  file is no keys; a damaged one (bad JSON, unknown field, trailing data,
  `null`, an entry that does not check out) is an `internal` error, never an
  empty list, and nothing is saved over it.
- **Fields.** `id`: 8 random base32 characters, used in the URL to revoke.
  `name`: the share name rule (`model.ValidName`), unique without regard to
  case. `role`: `viewer` (the default) or `admin`. `prefix`: the first 10
  characters (`dy_` and 7 more, 35 of the 256 bits), so a person can tell
  keys apart in a list. `createdAt`, `lastUsedAt` (null until used): RFC 3339
  UTC, to the second. At most 32 keys (`app.MaxKeys`); the 33rd is `invalid`.
- **Lookup** reads `keys.json` on every request, so a key revoked with the
  command line is refused by the running server at once. The presented text
  is hashed first and compared with every stored hash in constant time, so
  timing says nothing about a near guess.
- **Last use** is written at most once a minute per key, so reads do not
  write per request: skipped when the stored time is under a minute old, and
  each process tries at most once a minute per key, so a write that keeps
  failing is not retried on every request. It takes the change lock without
  waiting (`Store.TryLock`); when a change holds it, the update waits for a
  later request. A failure is a warning in the log and never fails the
  request.

### HTTP API

| Method and path | Body | Result | Who |
|---|---|---|---|
| `GET /api/keys` | | `{"keys": [{"id", "name", "role", "prefix", "createdAt", "lastUsedAt"}]}` by name; `lastUsedAt` null when never used | admin session |
| `POST /api/keys` | `{"name", "role"}` (`role` empty means viewer) | 201 `{"key": "dy_...", "entry": {...as listed}}` | admin session |
| `DELETE /api/keys/{id}` | | 204; 404 `not_found` for no such key | admin session |
| `GET /api/session` | | adds `features.keys` (false in demo mode); a request with a key is `authenticated` with the key's role | anyone |

- **Bearer keys.** Every `/api` route that needs a session also takes
  `Authorization: Bearer <key>`, and the key's role applies exactly as a
  session's does (`requireSession`, the one place). A viewer key is refused
  with "This key can look but not change anything." Only the `Bearer` scheme
  (any case) counts; another scheme, such as a reverse proxy's `Basic`
  sign-in, is not a key and leaves the cookie in charge.
- **No fallback.** A request with a bearer header that matches no key
  (`Bearer` with nothing after it included) is 401 with `WWW-Authenticate:
  Bearer`, and the cookie is never looked at. So a stale key in a script
  fails loudly instead of acting as whoever's browser it runs in.
- **No cross-origin check for keys.** `http.CrossOriginProtection` exists
  for the cookie, which the browser attaches by itself. A bearer header is
  sent only by a client holding the key, and a page on another site cannot
  add one without a CORS preflight, which diskyard never answers. So
  requests to `/api` and `/mcp` with a bearer header skip the check; because
  of the rule above, a bad key cannot let a cookie through the gap. Requests
  without one are checked exactly as before.
- **Key routes need an admin session.** `GET`, `POST /api/keys` and `DELETE
  /api/keys/{id}` (`keyRoutes`) are 403 to any key, whatever its role and
  whatever cookie is beside it ("API keys cannot be managed with an API key;
  sign in to the web UI as an admin."), and to a viewer session ("Only an
  admin can see and manage API keys."). So a leaked admin key cannot mint a
  key that outlives its revocation. The refusals are audited as `request`
  `forbidden`, like a viewer's. `GET /api/keys` is the one GET a viewer may
  not call: the list says which automation exists.
- **`POST /api/logout`** with a key answers 204 and does nothing: there is no
  session to end.
- **Keys that match nothing** are limited like wrong passwords, with their
  own count (`keyThrottle`, beside `loginThrottle`; the throttle is one type
  now, `throttle`, used by both): 5 in a minute and, for a minute, keys that
  match nothing are 429 with `Retry-After`. The audit log follows the round 5
  rule: one `key.failed` line (actor `unknown key`, outcome `unauthorized`)
  per refusal below the throttle, one `rate_limited` line when it engages,
  then a summary (`<n> attempts`) at most once a minute and when it lets go.
  Unlike the password lockout, a key that is valid still works during it:
  guessing a 256-bit key is hopeless, so the limit is there to bound the log,
  and a stranger sending junk must not stop the keys that work. Separate
  counts mean a script with a revoked key cannot lock the admin out of the
  password, or the reverse.
- **Demo.** `features.keys` is false, the three key routes are 403 ("API
  keys are not available in this demo."), every bearer header is 401 without
  a lookup, and `/mcp` is 404.

### MCP over HTTP (`POST /mcp`)

- The plain request-and-response form of the Streamable HTTP transport: one
  JSON-RPC message in the body (1 MiB at most, as a stdio line), one
  `application/json` reply. No event stream, no session id: every request
  stands alone, as each line does on stdio. `GET` (and any other method) is
  405 with `Allow: POST`.
- **Status codes.** A notification or a response is 202 with no body. A reply
  to a request is 200, a JSON-RPC error included. A body that is not JSON or
  not one request object (an error with a null id) is 400 with the JSON-RPC
  error; a body over 1 MiB is 413 with it. An `MCP-Protocol-Version` header,
  when sent, must be one of the versions `initialize` offers (2024-11-05,
  2025-03-26, 2025-06-18), else 400; the tools behave the same in all three.
- **Transport factored, not copied.** `mcp.HandleMessage` answers one whole
  message with the same code that answers a stdio line (`handleLine`), so the
  rules for ids, notifications and errors are one set. `internal/web` builds
  an `mcp.Server` per request with the same tools.
- **Auth.** A bearer key only; a session cookie is not accepted, since `/mcp`
  is for programs. No key is 401 with `WWW-Authenticate: Bearer` and says how
  to make one. A key that matches nothing goes through the same throttle and
  audit lines as on `/api`, with via `mcp`.
- **Origin.** If an `Origin` header is present its host must equal the
  request's `Host`, else 403, before the key is looked at: a page on another
  site whose name has been pointed at the server (DNS rebinding) sends its
  own origin. Clients that are not browsers send none.
- **What a key may do.** Read-only tools for any valid key. The changing
  tools are listed and callable only when the key is admin AND the config
  has `"mcp_allow_changes": true` (`system.Config.MCPAllowChanges`, default
  false, in `packaging/config.example.json`; a boolean, so loading checks
  only its type). Otherwise they are absent from `tools/list` and a call is
  -32602 saying why: the key is a viewer key, or the flag is off and how to
  turn it on (`mcp.Server.ReadOnlyNote`, which replaces the stdio wording
  about `--allow-changes` in the refusal and the instructions). Two keys to
  turn are deliberate: an admin key made for the API does not by that alone
  let a model change shares.
- **Never keys or passwords.** As on stdio, no tool reads, creates, changes
  or revokes a key, a password or a user; internal errors are hidden from the
  model the same way.
- Off in demo mode.

### Audit

- Changes made with a key have actor `key:<name>` and via `api` (HTTP API)
  or `mcp` (`POST /mcp`); `via` now has `web`, `api`, `cli`, `mcp`,
  `demo-reset`.
- `key.create` and `key.revoke`, target `<name> (<role>)` (neither can hold
  a space or a parenthesis), for every outcome; a revoke of an id that does
  not exist has the id as target. Never the key, its hash or its prefix.
- `key.failed` for keys that match nothing, as above.

### Command line

| Command | Does |
|---|---|
| `key list [--json]` | the keys: name, role, prefix, created, last used; `--json` prints the `keys` array of `GET /api/keys` |
| `key add NAME [--role viewer\|admin]` | creates a key; stdout is the key alone, and one line on stderr says it will not be shown again |
| `key rm NAME` | revokes the key called NAME (case-insensitive) |

All take `--config` and `--dev DIR`, are audited with the invoking user as
actor via `cli`, and need no running server. They are the way to make the
first key; after that an admin can also use the web routes.
