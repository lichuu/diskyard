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
| `internal/job` | Backup jobs: run and verify restic backups, schedule, state files, heartbeats |
| `internal/snap` | Snapshot schedules: when each period is due, retention, the scheduled run and its state files (round 8) |
| `internal/heartbeat` | Push a heartbeat to Gatus, Healthchecks.io or Uptime Kuma (backup jobs and diskyard itself) |
| `internal/fileutil` | Atomic writes and reading root-only secret files |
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
left behind.

`exportfs -ra` exits 1 once it has logged anything as an error, yet loads
every entry it could read (nfs-utils 2.6.4 on Ubuntu 24.04, 2.8.3 on
Debian 13, 3.2 on Arch). One
such message is not a refusal: `duplicated export entries` (or `incompatible
duplicated export entries` when the options differ), the same client and
folder in two lines, where the line read first applies and the later one is
ignored. That is what an import leaves until the person removes the
hand-written line, and what a line someone adds later for a folder diskyard
exports looks like. A duplicate of a folder diskyard exports is shown by
`status.duplicates` and health (`files:duplicate:nfs:<share>`), not on every
save; one between hand-written lines only is a save warning, since nothing
else reports it. exportfs's warnings (`No host name given`, `No options
for`, `Failed to resolve`, Ubuntu's note on a line without `subtree_check`
or `no_subtree_check`) are ignored.

Every other message is sorted by whose it is (`readExportfs`,
`applyExports`), from what the messages of nfs-utils 2.6.4, 2.8.3 and 3.2.1
name (all three word them alike):

- **diskyard's**: one naming diskyard's own file (`/etc/exports.d/
  diskyard.exports:2: unknown keyword "bogus"`, `FILE: N: bad anonuid`,
  `FILE:N: syntax error`), or a folder diskyard's new file exports (`Failed
  to stat /srv/x: ...`, `/srv/x is not a directory. Remote access will
  fail`). The change is refused and rolled back, even when the problem was
  there before (a share whose folder vanished blocks saves until it is back
  or the share is removed): that is diskyard's own file failing.
- **a person's**: one naming another file (`/etc/exports:3: ...`), or a
  folder that only a hand-written line exports. diskyard changed nothing
  there, so it cannot be the change's doing; exportfs has loaded every
  other entry, the change stands, and it is a save warning.
- **neither** (`Invalid prefix `33' for 192.0.2.0/33`, `unknown flavor
  bogus`, a silent non-zero exit, anything not recognised): exportfs's
  verdict on the old file decides. The old file is put back and loaded; if
  exportfs says each such message there too, it was there before the
  change: the new file is written and loaded again, and the change stands
  if that reload says nothing new (nothing of diskyard's, nothing of
  neither that the old file did not give), with a warning. Otherwise the
  change brought it and stays rolled back. This costs two more reloads, so
  only in that case; on the way the exports go old, new, old, new.

The rollback's own reload is a failure ("couldn't reload it") only when it
says something of diskyard's or of neither that the change's reload did not
say, since that is in the refusal already.

What is and is not guaranteed: a broken line in a file a person wrote never
blocks a save, and a problem in diskyard's own file or with a folder it
exports always does, as far as exportfs names the file or folder, which the
recognised messages do. A message that names neither is told apart only by
comparing the two verdicts, so a problem with diskyard's file that exportfs
words without naming it and that was there before the change too (none is
known: diskyard validates what it writes) is a warning, not a refusal; and
two reloads that differ by chance (a person editing `/etc/exports` at that
moment) can refuse a change. diskyard never edits the files a person wrote.

Those problems stay visible after the save, as `status.exportsProblems`
`[{"file", "line", "problem", "message"}]` (file "" and line 0 for one that
names no file; `message` is the sentence with what to do), a
`diskyard status` row `exports`, and the degraded health problem
`files:exports:<file>:<line>` (`files:exports:<message>` without a file).
Two sources: every hand-written export whose folder does not exist, is not a
folder or is not an absolute path, found at each read as exportfs would
(nothing to go stale); and what the last reload diskyard ran said of other
kinds, kept in `exportfs.json` beside the state file (0600) with a digest of
the hand-written exports files, and dropped from status as soon as those
files change (status does not run exportfs: it changes what is exported).
A record of a message that names no file stays until the next save or
`diskyard apply` re-reads it. Nothing is reported without an NFS server.

Re-apply writes the files from the stored state and does not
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
| `forbidden` | 403 | a cross-origin request to a changing route, a viewer calling one (round 6), or a monitor key calling anything but `/api/health` and `/metrics` |
| `rate_limited` | 429 | too many failed logins, or too many keys that match nothing |
| `running` | 409 | a backup job, pool operation or snapshot run (round 8: or a change to the share's snapshots or limit) holds the lock |
| `start_failed` | 503 | systemd would not start a backup job's unit, `diskyard-volume@.service` (round 8) or `diskyard-remote@.service` (not installed, or refused); the sentence names the unit and what to do |
| `too_many_streams` | 503 | 32 live-update streams are open already (`GET /api/events`, see "Live updates"); `Retry-After: 30` |
| `internal` | 500 | a host failure; the sentence is safe to show |

| Method and path | Body | Result |
|---|---|---|
| `GET /api/session` | | `{"authenticated", "setupNeeded", "version", "methods": {"password": bool, "oidc": bool, "oidcName": "..."}}` |
| `GET /api/oidc/login[?authorize=ID]` | | 302 to the sign-in provider; with `authorize`, the callback page continues to that OAuth request's approval page ("OAuth for MCP clients") |
| `GET /api/oidc/callback` | | a small page that continues to the UI, or says why sign-in failed |
| `POST /api/login` | `{"password"}` | 204 and the session cookie |
| `POST /api/logout` | | 204 |
| `GET /api/state` | | see below |
| `POST /api/shares` | `{"revision", "share"}` | `{"revision", "warnings": []}` |
| `PUT /api/shares/{name}` | `{"revision", "share", "disconnect"?}` | same; `share.name` may differ (rename); with `disconnect: true` also `"disconnect": {...}` (round 7) |
| `DELETE /api/shares/{name}?revision=N[&disconnect=1]` | | same |
| `POST /api/apply` | `{"revision"}` | `{"revision", "warnings": []}` (re-writes the files) |
| `POST /api/preview` | `{"share", "original"}` | `{"samba": "...", "nfs": "...", "warnings": []}` the files as they would be, and what a save would warn about (round 7) |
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
  "samba": {"installed": true, "active": "active", "unit": "smbd", "enabled": "enabled", "canStart": false},
  "nfs": {"installed": true, "active": "inactive", "unit": "nfs-server", "enabled": "disabled", "canStart": true},
  "includePresent": true,
  "includeError": "",
  "includeLine": "include = /etc/samba/diskyard.conf",
  "inSync": true,
  "drift": [],
  "duplicates": []
}
```

`enabled`, `canStart` and `duplicates` are round 7 ("Starting a stopped
service", "Import").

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
- **Client address.** The address in sign-in, sign-out and API-key log
  lines ("login from ADDRESS: ok") is the connection's peer, unless the
  peer is in the config's `trusted_proxies` (addresses such as `127.0.0.1`
  or networks such as `192.0.2.0/24`; IPv4-mapped IPv6 counts as IPv4;
  default empty, which changes nothing). Then `X-Forwarded-For` is read
  from its right-most entry leftwards and the first address that is not a
  trusted proxy is the client; when all are trusted, the left-most; an
  entry that is not an address stops the walk at the last good one; a
  trusted peer that sent no header is the client itself. Headers from any
  other peer are ignored, since anyone can send them.
  `X-Forwarded-For` rather than `Forwarded` (RFC 7239): it is what Caddy,
  Traefik and HAProxy (`option forwardfor`) set unasked and nginx with the
  usual `proxy_add_x_forwarded_for`, while hardly any proxy sets
  `Forwarded` by default; reading both would let a client add one the proxy
  does not overwrite. Right-most-untrusted, because each proxy appends the
  address it was reached from, so only the entries right of the client's
  were written by proxies the config trusts; anything left of it is
  whatever the client sent. The address is used only there and in the OAuth
  endpoints' per-address rate limits (authorization requests, registration,
  metadata fetches; see "OAuth for MCP clients"): audit lines, sessions and
  push subscriptions hold no address, and the sign-in and key throttles are
  global (below).
- Changing the admin password takes effect when diskyard restarts.
  `diskyard passwd` also disconnects every OAuth app approved by signing in
  with the password (actor `admin`), each audited as `oauth.revoke` via
  `cli` (see "OAuth for MCP clients", "Grants"); sessions live in memory
  only, so the restart the new password needs ends them all.
- Every `/api` route except session and login, and `/metrics`, needs a session, or an API key (see "API keys and MCP over HTTP") or an app's OAuth token (see "OAuth for MCP clients"). Nothing is anonymous. The OAuth discovery documents, registration, authorization and token endpoints are open by design, with their own limits.
- Headers: a strict `Content-Security-Policy` (`default-src 'self'`,
  `frame-ancestors 'none'`), `nosniff`, `no-referrer`, `no-store` on `/api` and `/metrics`.
- Every mutation logs one line to stderr: action, target, result. Never a password.
- The UI builds the page with DOM text nodes only; no value is ever set as HTML.
- The web service cannot open a disk. SMART health and LVM come from
  `diskyard-smart.service` through two files it parses strictly, used only
  for disks and physical volumes it lists itself ("Disk health through a
  helper unit"; "Btrfs, LVM and disk replacement", "Sandbox").
- Live updates and Web Push have their own notes: "Live updates" (the stream
  ends with its session) and "Web Push" (push endpoints are capability URLs,
  never logged or returned; an allowlist of push service hosts; the VAPID
  key private to root).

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

## Share accounts for people who sign in

SMB clients cannot present a single sign-on token: a share is opened with a
user name and a password that Samba holds. So single sign-on does not replace
the share password. It decides who owns a share account: a person who signs
in through the provider can have one share user that is theirs, and sets its
password themselves. An admin never has to choose or hand over a password.

Nothing here applies without an `oidc` block. NFS has no users and is not
affected.

### Who

- A **person** is a single sign-on session: the provider's issuer and
  subject, with the email and the `preferred_username` claim as they were at
  the last sign-in. The admin password, API keys and OAuth app tokens are not
  people and can never use the routes under `/api/me/`.
- Role `member`, below `viewer`: `member_subjects`, `member_emails`,
  `member_groups` in the `oidc` block, matched exactly like the other lists.
  Someone on several lists gets the highest role. A member can do four
  things and nothing else: read their session, sign out, read their own
  share account, set its password. `requireSession` enforces it in the one
  place: for a member every route is 403 `forbidden`, "This account can only
  manage its own share password.", except `POST /api/logout`,
  `GET /api/me/share-account` and `PUT /api/me/share-account/password` (and
  the session read, which needs no role). A member never sees the shares,
  users, disks or files of the server through any other route. The route
  test covers it: a member is refused on every registered route that is not
  one of those.
- Admins and viewers who signed in through the provider are people too and
  may use the two `/api/me/` routes; for a viewer the `PUT` is on the short
  list of changes a viewer may make, because it changes only their own
  account.

### The link

`people.json` beside the state file (mode 0600, written atomically, like
`keys.json`) holds one entry per link:

    { "user": "dana", "email": "dana@example.com", "issuer": "https://id.example.com",
      "subject": "…", "by": "self" | "admin", "linkedAt": "…", "lastSeen": "…" }

- A share user has at most one person and a person at most one share user.
- **Made by the person.** The first time a person with no link sets a
  password, diskyard creates the share user and the link in one change. The
  name is the `preferred_username` claim in lower case. It is refused, with
  the reason shown to the person, when the claim is missing or is not a name
  diskyard manages (`model.UserNameRe`), or when any account of that name
  already exists on the host (a system account of any uid, or a share user).
  diskyard never attaches a person to an account that already exists because
  the names happen to match: that is the admin's decision.
- **Made by an admin.** `PUT /api/users/{name}/person` with `{"email": …}`
  links an existing share user to an email; `DELETE` removes the link and
  leaves the share user as it is. Such a link has no subject yet. At the
  next sign-in of a person whose email the provider says is verified and
  equals it (case-insensitive), and who has no link of their own, the link
  takes that person's issuer and subject, and from then on only they match
  it. Refused: a user diskyard does not manage, a user that is already
  linked, an email another link already holds, something that is not an
  email address.
- A link whose issuer is not the configured one, or whose share user no
  longer exists, is ignored and removed at the next write.
- Deleting a share user removes its link.
- Every single sign-on sign-in of a linked person updates `lastSeen`, and
  `email` unless another link already holds the new address. Failing to
  write the file never fails the sign-in; it is logged.
- There is no expiry. A share password that stopped working because its
  owner had not opened diskyard lately would break a mapped drive for the
  very people this is for. The share user list shows each person's last
  sign-in instead, and removing someone is the admin's act.

### Routes

- `GET /api/me/share-account` (a person):

      { "user": "dana", "suggested": "", "blocked": "",
        "host": "nas", "shares": [ { "name": "media", "comment": "Films", "access": "write" } ] }

  `user` is the linked share user, or empty. Without one, `suggested` is the
  name a new account would get and `blocked` is the sentence saying why none
  can be made (then `suggested` may be empty). `shares` are the SMB shares
  that user could open, by the share's own rules: a public share is `write`,
  a secure one is `read` unless the user is listed to write, a private one
  only when the user is listed, with the level listed. It is empty without a
  user. `host` is what to type before the share's name: `share_host` from
  the config when set, else the machine's host name.
- `PUT /api/me/share-account/password` with `{"password": …}`: sets the
  linked user's password, or makes the account as above. 204. The password
  rules are the share users' own (`system.ValidatePassword`).
- Both answer 404 `not_found`, "Only someone signed in with <provider name>
  has their own share account.", to a caller that is not a person.
- Wherever share users are listed (`GET /api/state`, `diskyard user list`,
  the MCP `list_users` tool) each gains `"person": { "email": …,
  "signedIn": true|false, "lastSeen": … }` when linked; `signedIn` is false
  for an admin's link no one has taken yet.
- The session read gains `"person": true` for a person, and the role may be
  `member`.

### Audit, command line, MCP

- A person's own changes are `user.add` and `user.password` with the person
  as actor, like an admin's. Linking is `user.link` and `user.unlink`; the
  target is the share user with the address, `dana (dana@example.com)`.
- `diskyard user link NAME EMAIL`, `diskyard user unlink NAME`; `user list`
  shows the person and the last sign-in.
- No MCP tool: no tool sets a password, and who owns an account is not an
  assistant's decision.

### Dev mode

The fake provider signs in `dev-admin` unless the file `oidc-persona` beside
the dev state file holds `member`, read at every sign-in: then it signs in
subject `dev-member`, email `dana@example.com` (verified), username `dana`.
The dev config lists `dev-member` in `member_subjects`. `dev-admin` has the
username `dev-admin`.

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

Motion is small and answers something the person did: a dialog rises as it
opens and one section fades into the next (View Transitions, where the
browser has them). `prefers-reduced-motion` turns both off.

The formatters and summaries in `ui/src/lib` have unit tests (`ui/test`, run
by `make ui` with `node --test`; no test framework). How every screen looks
at every size is checked by the `look` sweeps of the browser recipes.

It can be installed as an app (`manifest.json`, `sw.js`). The service worker
stores only the page shell, asks the server first and uses its copy only when
the server does not answer, and never answers for `/api`: an installed app
that is offline opens and says the server cannot be reached. Installing needs
HTTPS, or `localhost`.

Help is the `docs/` folder, inside the page. `ui/help.ts` turns each
`docs/*.md` into HTML when the UI is built (the `marked` package, at build
time only), so the page carries the documentation of exactly its own version
and needs nothing from the internet. `#/help` lists the pages, `#/help/<file>`
is one, and `#/help/<file>/<heading>` a heading on it; a heading's address is
the anchor GitHub gives it, so one link works in both places. The build fails
on a link between pages that lands nowhere, on raw HTML in a page, and on a
link it cannot place. A link to a file outside `docs/` (the README) becomes
plain words, because that file does not come with the page. The docs are
written to be read there: steps for a task, a table for settings, one idea to
a paragraph.

Behaviour is proven by driving the real UI against a fake host; the recipes
are in `.claude/skills/verify-diskyard/`.

## Roadmap

1. **Shares and share users** (this version).
2. **Storage status, read-only**: ZFS, mdadm, SnapRAID and mergerfs behind one
   pool model (health, capacity, members, last scrub or sync) plus SMART; each
   share shows the pool its folder is on. Backup status for restic, Borg, Proxmox Backup Server and Kopia (done).
3. **Routine operations**: start a scrub, check or sync, on demand and on a
   schedule, with history (done; see "Routine operations").
4. **Disk surgery** (replace, add): the tool works out and shows the exact
   commands; a person runs them (done; see "Btrfs, LVM and disk
   replacement"). Creating a pool is left out.
5. **Restore from a snapshot**: copy a file or folder back (done; see
   "Restoring from a snapshot"). Rolling a whole share back is left out on
   purpose.

6. **Folder permissions**: owner, group, mode and access lists of a folder
   (done; see "Folder permissions"), and the connected-client view (done;
   see "Connected clients").
7. **Folders from other servers**: SMB and NFS mounts as systemd units
   (done; see "Folders from other servers").
8. **Copies elsewhere**: getting files back from a restic backup, cloud
   mirrors with rclone, and replication of snapshots to another server
   (done; see "Restoring from a backup", "Cloud mirrors" and "Replication
   to another server").

Also later: reverse-proxy sign-in. (LVM in the packaged service is done; see
"Btrfs, LVM and disk replacement", "Sandbox".)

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
  409, "Another change is in progress. Try again in a moment."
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
  missing `"jsonrpc": "2.0"`: -32600. Unknown method: -32601. Bad params,
  an unknown tool, or `arguments` that is not an object: -32602. Arguments a
  tool refuses (a missing or unknown field, a wrong type) are a tool result
  with `isError: true` and the text `invalid: <why>`, so the model can read
  and correct them: the specification has always listed invalid input under
  tool execution errors, and 2025-11-25 says so outright. A message with no id is a notification and never gets a
  reply, whatever its method. Requests are handled one at a time, in order.
- Methods: `initialize` (answers the client's `protocolVersion` if it is
  2024-11-05, 2025-03-26, 2025-06-18 or 2025-11-25, else 2025-11-25; capabilities
  `{"tools":{}}`; serverInfo `diskyard` and the build version;
  `instructions`), `notifications/initialized` (no reply, like every
  notification), `ping`, `tools/list`, `tools/call`.
- **Protocol revisions.** 2025-11-25 needs nothing new of a server that
  offers only tools: its changes are optional features (icons, tasks,
  elicitation, sampling with tools, an `Implementation.description`) or
  rules diskyard already met (the `tools` capability, tool names of 1-128
  characters from `A-Za-z0-9_.-`, input schemas read as JSON Schema
  2020-12, 403 for a foreign `Origin`, logs on stderr), plus input errors
  as tool results (above); a test checks the names and schemas.
  **2026-07-28 is not offered.** It removes `initialize` and `ping` and
  makes every request stateless, which needs: `server/discover` (supported
  versions, capabilities, identity); the version and client capabilities
  read from each request's `_meta`, and -32022 `UnsupportedProtocolVersion`
  with the supported list when they do not fit; `resultType: "complete"` on
  every result; `ttlMs` and `cacheScope` on `tools/list` and discovery
  results; `serverInfo` in each result's `_meta`; and over HTTP the
  `Mcp-Method` and `Mcp-Name` headers checked against the body (-32020 on a
  mismatch). That is a second lifecycle beside the first, and the headers
  are the HTTP transport's, outside this package. Clients are not cut off:
  one that speaks both eras probes with `server/discover` on stdio (here
  -32601, not a modern error) or sends a modern request over HTTP (here 400
  with -32600 for its `MCP-Protocol-Version`), and either way falls back to
  `initialize`. A client that speaks only 2026-07-28 cannot use diskyard.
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

- The `stale` message is now "The shares changed since you loaded them.
  Reload and try again.", for the web page, the CLI and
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

## Packages and releases

Installing should not need a Go toolchain or copying units by hand.
`make package VERSION=x.y.z` (`packaging/release/build.sh`) builds every
release file into `dist/` with Docker alone, like the rest of the Makefile.

- **Files.** For amd64 and arm64: `diskyard_<version>_linux_<arch>.tar.gz`
  (the binary, `systemd/` with the units, `examples/` with the example
  configs, `README.md`, `LICENSE`, `INSTALL`); `diskyard_<version>_<arch>.deb`
  for Debian 12+, Ubuntu 24.04+ and Proxmox VE;
  `diskyard-<version>-1-<x86_64|aarch64>.pkg.tar.zst` for Arch; and
  `SHA256SUMS` over all of them. The binary is the same static build in
  each (`CGO_ENABLED=0`, `-trimpath`, `-s -w`, `-X main.version=<version>`),
  so `diskyard version` prints the release number. `VERSION` must be
  `x.y.z` or `x.y.z-pre`; `dev` and anything else is refused, because a
  release must say which one it is. A pre-release becomes `x.y.z~pre` in
  the `.deb` and `x.y.zpre` in the Arch package, which both sort before
  `x.y.z`.
- **Built from the tarball.** The `.deb` (`dpkg-deb` in `debian:12`, as
  the invoking user, files owned by root) and the Arch package (`makepkg`
  in `archlinux` with `packaging/arch/PKGBUILD`, checksums filled in from
  the tarball) are both made from the tarball's contents, so the three
  cannot drift apart. Every file is dated by the last commit
  (`SOURCE_DATE_EPOCH`), so the tarballs of one commit are the same bytes.
- **Where things go.** `/usr/bin/diskyard`, the units in
  `/usr/lib/systemd/system`, the example configs, README and INSTALL in
  `/usr/share/doc/diskyard` (and on Arch the licence in
  `/usr/share/licenses/diskyard`). `.deb`: `Depends: samba`;
  `Recommends: nfs-kernel-server, smartmontools, samba-vfs-modules`. Arch:
  `depends=(samba)`, the NFS server and smartmontools as optional, since
  Arch's samba already holds the VFS modules.
- **One unit file, two paths.** The units in `packaging/` run
  `/usr/local/bin/diskyard`, where a build from source and the tarball put
  it, and stay that way: the README's install, the trial scripts and the
  tarball's `INSTALL` all depend on it. The packages rewrite `ExecStart`
  to `/usr/bin/diskyard` as they are built (`sed` in `assemble.sh` and in
  the PKGBUILD). Nothing in the program assumes either path: the web
  service starts its helpers by unit name through `systemctl`, never by
  the binary's path.
- **The package starts nothing.** It does not enable or start the service
  and does not write `/etc/diskyard/config.json`: the admin password,
  `setup`'s line in `smb.conf` and `systemctl enable --now diskyard` are
  each a person's decision, as in the from-source install. The `.deb`
  maintainer scripts only run `systemctl daemon-reload` (when systemd is
  running) and, on removal, stop `diskyard.service` before its program
  goes. The Arch install script does the same stop; pacman reloads systemd
  itself.
- **Removal leaves the data, purge too.** `/etc/diskyard` (the config and
  secret files), `/var/lib/diskyard` (shares, audit log, OAuth grants, job
  state) and the generated Samba and NFS files are not the package's
  files and are left alone by `apt remove`, `apt purge` and `pacman -R`.
  Purge could delete `/var/lib/diskyard`, but the generated files in
  `/etc/samba` and `/etc/exports.d` would then describe shares nobody
  remembers, and a reinstall would show drift for every one; and the
  audit log is the record of who did what, which an uninstall should not
  destroy. Keeping both means the shares keep working after removal and
  a reinstall finds everything as it was. `docs/install.md` ("Removing
  diskyard") says how to delete them by hand.
- **Proof.** `make package-test` (`test/packages.sh`) installs the amd64
  package in fresh `debian:12`, `ubuntu:24.04` and `archlinux`
  containers, after their dependencies, and checks: `SHA256SUMS`; the
  arm64 package's architecture; `/usr/bin/diskyard`; `diskyard version`;
  each unit in `/usr/lib/systemd/system` with the rewritten `ExecStart`
  and a directory `systemd-analyze unit-paths` names; the service not
  enabled; no config written; `systemd-analyze verify` printing nothing
  (it exits 0 on lines it ignores, so any output fails); `diskyard passwd`
  writing the config; then removal, after which the file list of the
  whole system differs from before the install by `/etc/diskyard` and
  `/var/lib/diskyard` only. It is not part of `make check`: it downloads
  distribution packages. The arm64 binaries are built and packaged but run
  nowhere in the test.
- **Releases.** `.github/workflows/release.yml`, on a `v*` tag: `make vet
  test lint`, `make package VERSION=<tag without v>`, `make package-test`,
  then `gh release create` with every file and `SHA256SUMS`, using only
  the workflow's own `GITHUB_TOKEN` (`contents: write` on that job alone).
  A tag with a `-` makes a pre-release. `.github/workflows/ci.yml`, on pull
  requests and pushes to `main`: `make vet test lint`, `make ui`, and a
  failure if `internal/web/static` then differs from what is committed.
  The browser recipes and the Samba containers stay in `make check` on a
  developer's machine.

## Serving HTTPS itself

A reverse proxy is one more program to install and keep running for what
is often one page on a home network. With `tls_cert` and `tls_key` in the
config, `serve` answers HTTPS on `listen` itself. diskyard does not get
certificates: certbot, acme.sh or anything else does, and diskyard reads
the files they write. An ACME client would be a large piece of security
code to own, and the tools that exist already handle the challenges,
DNS providers and renewal timers.

- **Config.** Both or neither. One alone is refused at load with a
  sentence naming the missing one and what to do. Each must be a clean
  absolute path. The key must be a regular file not readable by group or
  others, the same rule and wording as the single sign-on client secret;
  certbot's `privkey.pem` already is.
- **Start.** `serve` loads the pair before it listens; a missing, open or
  mismatched pair stops it with the reason. The log line says
  `listening on https://...`.
- **Renewal without a restart** (`internal/system/tls.go`, `CertFiles`).
  The pair is handed out by `tls.Config.GetCertificate`. On a handshake,
  at most every 5 seconds, both files are looked at with `stat`; when
  either differs in inode, size or modification time, the pair is loaded
  again. The inode catches the rename certbot and acme.sh do, and the
  moved symbolic link in `/etc/letsencrypt/live`, even within the same
  second. A new pair that does not load (half written, key and
  certificate not matching yet, a key made readable by others, a file
  gone) keeps the old pair serving and is logged once; the next change to
  either file tries again. No timer and no inotify: nothing happens while
  nobody connects, and a renewal is seen by the first connection after
  it.
- **TLS 1.2 at least**, Go's default cipher suites and curves; HTTP/2 as
  the standard server offers it.
- **Cookies and HSTS.** With TLS on, the session and single sign-on
  cookies are `Secure` whatever `secure_cookies` says, and every answer
  carries `Strict-Transport-Security: max-age=31536000`, without
  `includeSubDomains` because other names under the domain are not
  diskyard's to decide. Without TLS nothing changes: `secure_cookies`
  decides as before (on behind a TLS proxy, off only for plain HTTP on
  loopback), no HSTS header is sent (the proxy may send one), and
  `trusted_proxies` and `X-Forwarded-For` work as in "Security"; TLS and
  a proxy can also be combined.
- **URLs.** Nothing is built from the request's scheme or `Host`: the
  OAuth issuer, resources and `resource_metadata` come from `public_url`
  (or `oidc.redirect_url`), which must be `https` unless it is loopback.
  So a proxied install and a TLS one give the same documents; set
  `public_url` to the `https://` address either way.
- **The unit.** `diskyard.service` gains `CAP_NET_BIND_SERVICE` in its
  bounding set so `listen` may be port 443. Reading the files needed no
  change: `ProtectSystem=strict` leaves `/etc/letsencrypt` and `/etc/ssl`
  readable, and only home folders are hidden (`ProtectHome`), which is why
  the docs have acme.sh copy its files out of `/root/.acme.sh`.
- **Exposure.** Serving on the network directly removes the proxy's
  loopback-only listener from the threat model in "Security": the global
  sign-in throttle lets anyone who reaches the page lock the password out
  for a minute at a time. The docs say to keep the port to the local
  network, or to turn the password off once single sign-on works.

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
  "revision"?, "detail"?}` (`detail`, at most 2000 characters, says a change in words; "Folder permissions"). `time` is RFC 3339 UTC. `via` is `web`, `cli`, `mcp` or
  `demo-reset` (later: `api` for API keys, `oauth` for the OAuth token
  endpoint). `action` is `share.create`, `share.update`, `share.delete`,
  `apply`, `user.add`, `user.password`, `user.delete`, `login`,
  `login.failed`, `logout`, and `reset` for a demo reset (later rounds add
  more; round 7: `share.import`, `share.disconnect`, `service.start`,
  `backup.test-ssh`). `target` is the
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

`storage.Probe(ctx, runner, fs) Report` (and `ProbeWith`, which adds which
disks are read elsewhere) never returns an error. Each backend
reports its own failure in `sources`, so a failed read never looks like
"nothing there". `storage.OSFS` reads the real files (at most 1 MiB each);
`storage.MapFS` is the fake for tests and dev mode.

### What it runs and reads

Every command and argument list is fixed in code. The values taken from tool
output that reach a command line are a device path from lsblk or LVM's own
report, only when it matches `^/dev/[a-zA-Z0-9/_-]+$`, and a Btrfs mount point
from `/proc/mounts`, only when it passes `storage.SafeMountpoint` (see "Btrfs,
LVM and disk replacement"). No command gets input on stdin.

| Command | When |
|---|---|
| `lsblk --json --bytes -o NAME,PATH,SIZE,MODEL,SERIAL,ROTA,TYPE,TRAN,FSTYPE,UUID,MOUNTPOINT,MAJ:MIN,PTTYPE` | always; the device tree (partitions, md arrays, LVM volumes under the disks). The health reader runs the same |
| `zpool list -H -p -o name,size,alloc,free,health` | zpool installed and the ZFS module loaded |
| `zpool status -p` | as above, after `zpool list` succeeded |
| `btrfs --format json device stats MOUNTPOINT` | btrfs installed; once per mounted Btrfs filesystem, and only when the kernel could not be asked which device has which id |
| `smartctl --json=c --nocheck=standby --info --health --attributes PATH` | once per disk, one at a time, after the pools above; for a disk whose device node the process cannot see, in `diskyard-smart.service` instead (see "Disk health through a helper unit") |
| `vgs`, `pvs`, `lvs` with `--reportformat json --units b --nosuffix --nolocking --nohints --config log/report_command_log=0 --devices PV,... -o COLUMNS` | last; vgs, pvs and lvs installed, lsblk lists an `LVM2_member`, none of its disks asleep; when a PV's node is not visible, in `diskyard-smart.service` instead (see "Btrfs, LVM and disk replacement", "Sandbox") |

| File | Used for |
|---|---|
| `/proc/mdstat` | mdadm arrays (mdadm itself is never run) |
| `/proc/mounts` | mergerfs mounts; where a ZFS pool, md array, Btrfs filesystem or logical volume is mounted |
| the kernel, by system call (`storage.Kernel`) | Btrfs device names (the DEV_INFO ioctl on the mount point), a mergerfs pool's branches (the `user.mergerfs.branches` attribute of `MOUNT/.mergerfs`) and size (statfs), and whether a SnapRAID disk is mounted (stat). None needs a capability or a device node. Not asked on the fake host |
| `/etc/snapraid.conf` | SnapRAID data and parity disks |
| `/sys/module/zfs/version` | only whether the ZFS module is loaded |
| `/sys/fs/btrfs/<fsid>/` | mounted Btrfs filesystems: label, devices, missing devices, error counters, profiles, sizes |
| `/var/lib/btrfs/scrub.status.<fsid>` | the last Btrfs scrub, as btrfs-progs records it |
| `/run/udev/data/b<major>:<minor>` | a disk's `/dev/disk/by-id` names (`S:` lines) |

- `zpool` is not run unless the ZFS module is already loaded: libzfs loads it
  with modprobe otherwise, and loading a kernel module is a change.
- `--nocheck=standby` makes smartctl leave a sleeping disk alone. It then
  exits with bit 1 set and says "Device is in STANDBY mode"; that is reported
  as `asleep`, never as a failure, and the disk is not woken.
- `snapraid status` is never run in the status path: it takes the array's
  lock and reads every content file. The state and summary come from the
  runs diskyard made itself (see "Routine operations"); without one the
  state is `unknown`.
- `zpool status` is parsed as text; its JSON form needs OpenZFS 2.3.
- The tools are `lsblk`, `smartctl`, `zpool`, `btrfs`, `vgs`, `pvs` and `lvs`
  in the runner's allowlist.

### Report

```json
{
  "disks": [{"name": "sda", "path": "/dev/sda", "sizeBytes": 4000787030016,
    "model": "...", "serial": "...", "rotational": true, "transport": "sata",
    "health": {"status": "ok", "temperatureC": 34, "powerOnHours": 31234,
      "reallocatedSectors": 0, "pendingSectors": 0, "percentageUsed": null,
      "mediaErrors": null, "error": ""}}],
  "pools": [{"name": "tank", "kind": "zfs", "state": "healthy",
    "summary": "Healthy: all 2 devices are online and the scrub on 2025-11-09 found no errors.",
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
  `failing`, `unknown`, `asleep` or `unsupported`; `error` says why it is
  `unknown` and is empty otherwise; `note` (omitted when empty) says why it
  is `unsupported` when that is a USB adapter (below).
  smartctl's exit status is decoded as the bit mask it is: bits 3 and 4, or
  `smart_status.passed: false`, mean failing; bits 2, 5, 6 and 7 alone do
  not. `reallocatedSectors` is ATA attribute 5 or the SCSI grown defect list,
  `pendingSectors` attribute 197; `percentageUsed` and `mediaErrors` are NVMe
  only. Every number is null when absent.
- `unsupported` means smartctl read the device and it has no SMART (a
  virtual disk, a card reader): a definite answer, not a failed read, so
  nothing is wrong and nothing more is known. It is the health
  `{"status": "unsupported", "temperatureC": null, "powerOnHours": null,
  "reallocatedSectors": null, "pendingSectors": null, "percentageUsed": null,
  "mediaErrors": null, "error": ""}`: every number null (QEMU's disk reports
  a temperature of 0) and no reason. It raises no problem, is not counted in
  the `smartctl` source's error (so it never makes `storage:unreadable`) and
  has no `diskyard_disk_healthy` metric. Two signals give it, and only when
  the exit status has neither bit 1 (open failed) nor a failing bit:
  - the JSON says `smart_support.available: false` (smartctl's "SMART
    support is: Unavailable - device lacks SMART capability"), with no
    `smart_status`, on any disk but a USB one. Bit 2 (a command failed) may
    be set with it: a disk without SMART answers no SMART command.
    `available: true` with `enabled: false` is SMART switched off, which
    stays `unknown`, "smartctl gave no health verdict: SMART Disabled.
    [...]";
  - bit 0 with "Unable to detect device type" for a disk named `vd*`,
    `xvd*` or `mmcblk*` (virtio, Xen and SD/MMC block devices, which have no
    ATA, SCSI or NVMe pass-through for smartctl to use). The same message
    for any other disk stays `unknown`, as does every other bit-0 message.

  - exit status exactly 1 (bit 0 alone) with JSON whose messages say
    `Unknown USB bridge [0x3346:0x1009 (0x510)]` (an adapter missing from
    smartctl's drive database) or `Unsupported USB bridge [...]` (one listed
    there as without SMART pass-through), on any disk: smartctl has no way
    to the drive behind it, which is a fact about the adapter, not a failed
    read. `note` says so: "The USB adapter doesn't pass SMART through
    (Unknown USB bridge [...]). Connect the disk directly or through a
    SAT-capable adapter to see its health."
    smartctl 7.4 prints that message alone in `messages`, with
    `exit_status` 1, as it does for "Unable to detect device type".
    `USB bridge [...] type is ambiguous` stays `unknown`: smartctl could
    reach the disk if told which way.

  Otherwise a USB disk is never `unsupported`: the bridge may hide a SMART
  disk, so "no SMART" behind it is `unknown` with the reason, and is not
  counted in the source's error. Open failed, permission denied, bad
  arguments, unreadable output, and a USB adapter message with any other
  bit set stay `unknown`. For `unsupported` the UI shows `note`, or "No
  SMART support." when there is none.
- `pools`: ZFS pools, then md arrays, then SnapRAID, then mergerfs mounts,
  then Btrfs filesystems, then LVM volume groups.
  `state` is `healthy`, `degraded`, `failed` or `unknown`; `summary` is one
  sentence a person can act on. Sizes are null where the tool gives none (md
  gives only the size; SnapRAID none; mergerfs's are statfs of its mount).
- `members[].role` is `data`, `parity`, `spare`, `cache`, `log` or `branch`
  (ZFS special and dedup devices are `data`); `state` is `healthy`,
  `degraded`, `rebuilding`, `failed`, `missing`, `offline`, `spare` (an idle
  hot spare) or `unknown`. Error counts are ZFS and Btrfs only, null
  elsewhere. `path` is set for md members, SnapRAID disks and Btrfs and LVM
  devices.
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
- mergerfs: branches are the directories in the `user.mergerfs.branches`
  attribute of the mount's `.mergerfs` control file (`/mnt/disk1=RW:...`,
  the mode dropped); `name` and `path` are both the directory, and the
  member's disk is the one mounted there. Where the attribute cannot be read
  or is not a list of absolute paths, they are the mount's source field
  split at colons, as written, with no `path`: mergerfs may show globs or
  an `fsname` there, and by default it drops the branches' common prefix
  (`1:2` for `/mnt/disk1:/mnt/disk2`). Size, used and free are statfs of
  the mount. State is `unknown`.
- SnapRAID: a data disk's directory, or a parity file's directory, that is
  on the root filesystem or is not there is a disk that is not mounted (the
  walk the sync guard makes, see "Pool maintenance"). The member is
  `missing`, the array `degraded` with the summary "Not mounted: data disk
  d1 (/mnt/disk1)." and the problem `pool:snapraid:snapraid:unmounted`:
  "SnapRAID data disk d1 (/mnt/disk1) isn't mounted. Mount it before the
  next sync." The run records do not change that state (see "Storage status
  changes").
- A SnapRAID or mergerfs member's disk is the device mounted at the longest
  mount point holding its directory, never the root filesystem's device: a
  directory with nothing mounted on it is on no disk of the array, also
  where the sandbox shows the share roots as mounts of their own.
- `problems`: the disk health reader not installed, not starting, not
  reporting or with an unreadable report (see "Disk health through a helper
  unit"; listed first); a failing disk; pending or reallocated sectors; NVMe media
  errors or endurance at 100 % or more; a degraded, failed or inactive pool;
  read, write or checksum errors on a ZFS device; permanent ZFS data errors;
  a last scrub that found errors, was canceled, never ran or is more than 35
  days old; an md array that still lists a failed member; the Btrfs and LVM
  problems that "Btrfs, LVM and disk replacement" lists.
- `sources`: always eight, in order `lsblk`, `smartctl`, `zfs`, `mdadm`,
  `snapraid`, `mergerfs`, `btrfs`, `lvm`. `available` means the tool is
  installed or the file is present (for mergerfs: at least one
  `fuse.mergerfs` mount). `note` (omitted when empty) says why a backend that
  is present was deliberately not read this time; it is not an error.

### Limits

At most 1 MiB is kept from any command or file, and at most 256 disks, pools,
and members per pool; a source's `error` says when anything was cut. SMART
reads run one at a time on the caller's context, after everything else: when
the deadline passes, what was read is kept, the rest of the disks have null
health, and the `smartctl` source says how many were not read. Every parser
skips lines it does not know and maps unknown states to `unknown`; tests feed
each one every truncation of every fixture, shuffled lines, random bytes and
Go fuzz targets.

## Disk health through a helper unit

The packaged web service cannot read SMART: `PrivateDevices=yes` gives it a
`/dev` without disks, and SATA, SAS and USB disks need `CAP_SYS_RAWIO` for
ATA and SCSI pass-through, NVMe `CAP_SYS_ADMIN` for its admin commands;
the service has neither. Before this, every disk's health on a real install
was `unknown`, "smartctl could not open the disk: Smartctl open device:
/dev/sda failed: No such device", the `smartctl` source said "could not read
the health of N of N disks", so `GET /api/health` carried
`storage:unreadable` for good, and no disk problem (failing, pending,
reallocated, media errors, worn) could ever be raised. The trial VMs never
showed it because they had no smartctl.

The web service is not given the disks. A second unit reads them:

- `packaging/diskyard-smart.service`, `Type=oneshot`, runs `diskyard storage
  health --config /etc/diskyard/config.json` (root only; refuses `--dev`).
  It runs lsblk and smartctl exactly as the storage probe does (the same
  argument lists, `--nocheck=standby`, the device path check, the 1 MiB and
  256-disk limits, one disk at a time on a 45-second deadline) and replaces
  `<state dir>/smart.json` atomically, mode 0600. In the same run, on the
  same deadline, it reads LVM and writes `<state dir>/lvm.json` just before
  `smart.json` (see "Btrfs, LVM and disk replacement", "Sandbox"). It prints
  each disk it could not read, why LVM was not read, and a summary for the
  journal, and exits non-zero only when a report cannot be written or lsblk
  failed (the reports are still written). Nothing needs enabling.
- Its sandbox: `CapabilityBoundingSet=CAP_SYS_RAWIO CAP_SYS_ADMIN`,
  `NoNewPrivileges`, `DevicePolicy=closed` with `DeviceAllow=` `block-sd r`
  (SATA, SAS, USB, and their partitions), `block-blkext r` (NVMe namespaces
  and partitions), `block-virtblk r` (virtio disks, so a VM gets smartctl's
  own answer), and for LVM `block-md r`, `block-device-mapper r` and
  `/dev/mapper/control rw` (the "Sandbox" section says why); `ProtectSystem=strict`
  with only `StateDirectory=diskyard` writable; `PrivateNetwork`,
  `IPAddressDeny=any`, `RestrictAddressFamilies=AF_UNIX`; `ProtectHome`,
  `PrivateTmp`, `PrivateIPC`, the kernel, clock, hostname and `/proc`
  protections; `SystemCallFilter=@system-service ~@privileged @mount`
  (ioctl stays allowed). Read-only access is enough: with the capability the
  kernel accepts SG_IO pass-through and NVMe admin commands on a descriptor
  opened read-only, and smartctl opens every device `O_RDONLY|O_NONBLOCK`.
  Not `PrivateDevices`, which would hide the disks and drop `CAP_SYS_RAWIO`.

The report (`storage.HealthFile`):

```json
{"version": 1, "readAt": "RFC3339 (when the read finished)",
 "lsblkError": "", "smartctlInstalled": true, "smartctlError": "",
 "disks": [{"name": "sda", "path": "/dev/sda", "serial": "...",
            "health": Health|null}] | null}
```

`health` is the storage report's own object. `smartctlError` holds only
"isn't installed" or "timed out"; each disk's failure is in its health.

**Which disks it is used for.** At every storage read, per disk: when the
process can see the disk's device node (a terminal, a container, an
unsandboxed unit, the fake host always) smartctl runs there as before; when
the node is absent from its `/dev` (`stat` says it does not exist), the disk
goes to the reader. Only storage reads start the reader: the monitor's
5-minute read, a page's read of a report older than 60 seconds, "Refresh"
(`refresh=1`), and the read after a maintenance run ends. The health
answer, `/metrics`, the heartbeat and the alert look read the report held in
memory, as "Reading without probing" says.

**Timing.** A read that needs the reader runs `systemctl start --no-block
diskyard-smart.service` (the shared start code, so a missing unit gets the
same "not installed" sentence as the other units) and polls `smart.json`
every 250 ms, for at most 40 seconds and never past a second before its own
deadline, until it holds a report finished at or after the start. If none
lands in time, the read goes on with the last report, and a watch (one at a
time, every 2 seconds for 5 minutes) reads the storage again, without
starting the reader, once the new report lands; a changed report publishes a
`storage` event as any read does. While a watch runs, a storage read still
starts the reader but does not wait, so a slow or broken reader holds up at
most one read (a page, "Refresh") per 5 minutes.

**Reading the report** (it is input to a root daemon): `O_NOFOLLOW`, a
regular file owned by the daemon's user that group and others cannot write,
at most 1 MiB; one JSON object with no unknown field and nothing after it;
`version` 1; `readAt` set and not more than 5 minutes ahead; at most 256
disks, each path matching the command-line path pattern, no path twice,
names and serials 1-255 bytes (serial may be empty) and notes and errors at
most 2000 bytes, all without control characters; `status` one of the five;
no health when `smartctlInstalled` is false. A disk's health is taken only
when the report lists the same path, name and serial that this process's
own lsblk listed, so the report can neither add a disk nor give a swapped
disk the old one's health.

**What a disk shows** (each sentence is the disk's `health.error`; the
reader's problems are in `problems` and `alerts`, once):

| Case | Disk | Problem key |
|---|---|---|
| Report fresh (younger than 15 minutes, three storage intervals) | its health from the report (`unsupported` for a disk without SMART, which is no fault) | - |
| Disk not in the report, or a different serial | `unknown`, "Not read: the last disk health report doesn't list this disk." | - |
| The reader's lsblk failed | `unknown`, "Not read: the disk health reader couldn't list the disks: ..." | - |
| Unit not installed | `unknown`, "Not read: couldn't start diskyard-smart.service." | `storage:smart-reader:not-installed` |
| systemd refused otherwise | as above | `storage:smart-reader:start-failed` |
| No report, or an older one, within 2 minutes of this process first starting the reader | health null; the `smartctl` source says "waiting for the first report from diskyard-smart.service" | - |
| No report, or an older one, after that | `unknown`, "Not read: diskyard-smart.service hasn't reported since 2026-12-08 14:03." | `storage:smart-reader:stale` |
| The report could not be read | `unknown`, "Not read: couldn't read the disk health report." | `storage:smart-reader:bad-report` |

The problem sentences start "Can't read disk health, so disk alerts can't
fire." and then say why:

- not installed: "The unit diskyard-smart.service is
  not installed. Copy packaging/diskyard-smart.service to
  /etc/systemd/system/ and run "systemctl daemon-reload"." (For a unit that
  is not a template the shared sentence now leaves out "so ... can't
  start", which would repeat the name.)
- start failed: systemd's refusal, then the check sentence;
- stale: "diskyard-smart.service hasn't reported since <local time>."
  (or "since it was started at <time>" when there never was a report), then the check sentence;
- bad report: "Couldn't read the report of diskyard-smart.service:
  <why>.", then the check sentence.

The check sentence is `Check "systemctl status
diskyard-smart.service" and "journalctl -u diskyard-smart.service".` All
four are degraded in the health answer. An unread disk still counts in the
`smartctl` source's error as before, so the storage source is "could not be
read" while the reader is broken, and the alerts keep the disks' earlier
problems instead of resolving them. A disk that is asleep is reported asleep
by the reader, as by a direct read; its last health is not kept.

## Btrfs, LVM and disk replacement

The storage report also covers Btrfs filesystems and LVM volume groups, read
only, and diskyard writes out the steps that replace a pool's member with a
new disk or add a disk to a pool. **It never runs those steps**: no route,
tool, button or CLI command does. A person reads them and runs them.

### The device tree

The probe's lsblk now lists the whole tree (the command in "What it runs
and reads"), so a member on a partition, an md array or an LVM volume can be
traced to its disk. Each `disks[]` entry gains:

- `byId`: the disk's `/dev/disk/by-id` name, from udev's database
  (`/run/udev/data/b<major>:<minor>`, the `S:` lines; links that do not match
  `^/dev/disk/by-id/[A-Za-z0-9][A-Za-z0-9._:+-]{0,200}$` are ignored). Of
  several, the one a person can read off the label comes first: `ata-` and
  `nvme-` by model, then `scsi-`, `usb-`, then `wwn-`, never a `-part` link.
  `""` when udev gives none.
- `partTable`: `gpt`, `dos`, or `""` (none, or lsblk does not say).
- `pools`: `[{"kind", "name"}]`, the pools the disk or something on it is in.
- `holds`: for a disk in no pool, what lsblk shows on it ("partition sdl1
  (mounted at /backup)", "a btrfs signature, mounted at /srv", up to four
  names then "and N more"); `""` when nothing, which is what makes it a
  candidate for guidance.

Each member gains `disk` (the whole disk it is on, `""` for a missing device
or one on several disks); a ZFS member gains `group` (its top-level vdev,
`mirror-0`, `raidz2-1`; omitted for a single-disk vdev). A pool gains
`layout`: a ZFS pool's data vdevs (`mirror`, `raidz1`-`raidz3`, `draid`,
`disk`, `mixed`) or an md array's level. An md array whose mdstat line has
fewer members than its count, and is not rebuilding, lists each empty slot
as a member `{"name": "missing", "state": "missing"}`.

### Btrfs

A mounted filesystem is read from the kernel's record,
`/sys/fs/btrfs/<fsid>/`: `label`, `devinfo/<devid>/{missing,replace_target,
error_stats}`, `devices/` (the kernel names of the present devices) and
`allocation/{data,metadata,system}/` (the profile from the `raid*`, `single`
or `dup` directory, sizes from `total_bytes` and `disk_used`). The last scrub
is `/var/lib/btrfs/scrub.status.<fsid>`, which btrfs-progs writes every 5
seconds while a scrub runs and once at its end: per device `t_start`,
`t_resumed`, `duration`, `finished`, `canceled` and the read, csum, verify
and super error counts, summed as `btrfs scrub status` sums them. A record
neither finished nor canceled is running when it moved in the last 2
minutes, otherwise interrupted (its process ended). No file means never
scrubbed. None
of that needs a capability or a device node. Which device has which devid
is the one thing sysfs does not say. diskyard asks the kernel, with the
DEV_INFO ioctl on the mount point, once per device id; the kernel asks for
no capability (`fs/btrfs/ioctl.c`, `btrfs_ioctl_dev_info`). Only where
that fails does one command run per mounted filesystem, `btrfs --format
json device stats MOUNTPOINT`. That works for root in a terminal; in the
packaged service's sandbox btrfs-progs 6.14 fails it with "Operation not
permitted" (the array trial), which is why the ioctl comes first.
`btrfs filesystem show` and `usage` are not run: inside
the sandbox `show` calls every device missing (it opens the nodes) and
`usage` needs CAP_SYS_ADMIN.

- The mount point is the shortest one in `/proc/mounts` whose source is one
  of the filesystem's devices. It goes on the command line only when
  `storage.SafeMountpoint` holds: `^/[A-Za-z0-9._/+:-]{0,1000}$` with no `.`
  or `..` component. Otherwise, or when the command fails, a device is named
  `devid N` and the source says why.
- `name` is the label when it matches `^[A-Za-z0-9][A-Za-z0-9_.+-]{0,63}$`,
  otherwise the fsid; `uuid` is the fsid. `profile` is `raid1`, or "data
  single, metadata dup" when they differ. `sizeBytes` is the devices' total,
  `usedBytes` the sum of `disk_used`.
- Members: one per devid, `role` `data`, `devid`, `state` `healthy`,
  `missing` or `rebuilding` (the target of a running `btrfs replace`), and
  `writeErrors`, `readErrors`, `flushErrors`, `checksumErrors` (Btrfs's
  corruption count) and `generationErrors`.
- State: a missing device with a profile that keeps two copies (raid1,
  raid1c3, raid1c4, raid10, raid5, raid6 for data and metadata) is
  `degraded`; with one that does not, `failed`. Otherwise `healthy`, and a
  multi-device filesystem with a one-copy profile says so in its summary.
- Problems (key `pool:btrfs:<name>:<suffix>`): `degraded`, `failed`,
  `device-errors` (any counter above 0; the sentence names `btrfs device
  stats -z MOUNTPOINT` to clear them after a scrub), `scrub-never`,
  `scrub-canceled`, `scrub-errors`, `scrub-overdue` (more than 35 days, as
  ZFS). No scrub problem while a device is missing or a scrub runs.
- A filesystem lsblk sees but that is not mounted has no record in `/sys`:
  it is listed once per fsid, state `unknown`, "Not mounted: mount it to see
  its devices, errors and scrubs.", its devices as
  members. Nothing is guessed about it.
- Without the `btrfs` tool the kind is absent (source not available), as
  ZFS without zpool.

### LVM

vgs, pvs and lvs, each with fixed columns:

- vgs: `vg_name,vg_uuid,vg_size,vg_free,vg_attr,pv_count,lv_count,vg_missing_pv_count`
- pvs: `pv_name,pv_uuid,vg_name,pv_size,pv_free,pv_attr`
- lvs: `vg_name,lv_name,lv_path,lv_dm_path,lv_size,lv_attr,segtype,pool_lv,lv_health_status,sync_percent,data_percent,metadata_percent`

Unlike the other backends these read the disks (the LVM label and
metadata), so:

- they run only when lsblk lists a device with the `LVM2_member` signature
  (udev's record), and `--devices` limits them to those devices (paths
  matching the device pattern), so no other disk is opened;
- they run last, after SMART, and not at all when a physical volume is on a
  disk SMART found `asleep`. The `lvm` source's `note` says so ("LVM
  isn't read while sdj is asleep.").
  The pools are then absent for that read;
- they do not run in a process that cannot see a PV's device node (the
  packaged service's private `/dev`): `diskyard-smart.service` runs them
  instead, and the volume groups come from its report ("Sandbox" below).

Locking: `--readonly` is not used, because it also turns off every question
to the kernel, so activity, RAID health and thin figures would read unknown.
`--nolocking` takes no lock and writes nothing under a read-only `/run`; a
report taken while lvconvert writes metadata may show the old or new layout,
and the next read corrects it. `--nohints` keeps off `/run/lvm/hints`;
`log/report_command_log=0` keeps 2.03.26 and later from moving messages
into the JSON. vgs exits 5 for a partial group and still reports it; output
that does not parse is the error, with the exit status.

- A volume group is a pool, kind `lvm`: `uuid`, `sizeBytes`, `freeBytes`,
  `usedBytes`; members are its PVs (`missing`, named "missing (uuid)", when
  `pv_attr`'s third character is `m` or the name is `[unknown]`).
- `volumes[]`: `name`, `sizeBytes`, `layout` (LVM's segment type: linear,
  striped, raid1, mirror, thin-pool, thin, ...), `active`, `health`
  (`lv_health_status`), `state` (`healthy`, `degraded`, `failed`, `inactive`,
  `unknown`), `mountpoint` (from `/proc/mounts`, by its dm or `/dev/vg/lv`
  path), `pool` (a thin volume's pool), `syncPercent`, `dataPercent`,
  `metadataPercent`. A thin volume's `F` in `lv_attr` is failed. An `X`
  where `lv_attr` says whether the volume is active (lvm2 could not ask
  the kernel, as under a `diskyard-smart.service` older than the binary)
  is `unknown`, not `inactive`.
- State: missing PVs and a volume that cannot be read in full is `failed`;
  missing PVs alone, or a RAID volume that needs a refresh or repair or has
  mismatches, `degraded`. A RAID volume below 100 % in sync is healthy and
  the summary says to let it finish.
- Thin pools: metadata at 80 % or more and data at 90 % or more raise
  `<lv>:thin-metadata-full` and `<lv>:thin-data-full` (keys
  `pool:lvm:<vg>:<lv>:thin-...`); from 95 % the sentence says critically
  full, at 100 % full. dmeventd's own thin plugin warns from 80 % and
  unmounts at 95 % when it cannot extend; metadata is raised at its 80 %
  because full metadata can damage the pool, data at 90 % because thin pools
  are often kept well filled on purpose (a Proxmox host's VM disks). Both
  are degraded, not failed.
- Problems: `failed`, `degraded` (both failed in the health answer, as for
  the other kinds), and the two thin keys.

### Sandbox

Btrfs works in the packaged web service as it stands: sysfs and
`/var/lib/btrfs` are readable under `ProtectSystem=strict`, and the stats
ioctls go to the mounted directory, not to a device. LVM does not: vgs must
open the PVs, which `PrivateDevices=yes` hides. The web service is not given
them. LVM is read in `diskyard-smart.service`, the unit that already reads
SMART ("Disk health through a helper unit"): the same unit and command, so
an install updates one unit file and enables nothing.

**The reader.** `diskyard storage health` runs lsblk with the tree's
arguments, SMART, then the LVM read with the same decision and the same
fixed `vgs`/`pvs`/`lvs` argument lists as a direct read (`--devices` limited
to what lsblk marks `LVM2_member`; nothing while a PV's disk is asleep, by
its own SMART read). Before the reports it opens each PV `O_RDONLY` and
closes it; a PV its sandbox refuses (a loop or network block device) is not
read, and the error names it ("diskyard-smart.service can't open /dev/loop0:
operation not permitted") instead of vgs calling the PV missing and raising
a false degraded group. It writes `<state dir>/lvm.json` (mode 0600,
atomically), then `smart.json`, so a new disk health report means the LVM
report of the same run is already there.

The report (`storage.LVMFile`) holds lvm2's rows, not pools, so the web
service builds the pools, volumes, mount points, member disks and problems
with its own lsblk tree and `/proc/mounts`, exactly as a direct read:

```json
{"version": 1, "readAt": "RFC3339 (when the read finished)",
 "devices": ["/dev/sdj1"], "note": "", "error": "",
 "vgs": [{"vg_name": "vg0", ...}] | null, "pvs": [...] | null, "lvs": [...] | null}
```

Each row maps the fixed columns to lvm2's text. `vgs` is null when the
groups were not read; `note` (a PV's disk asleep) or `error` (lsblk failed,
a PV could not be opened, vgs failed) then says why, as the source's note or
error.

**Reading it** (input to a root daemon, as `smart.json`): `O_NOFOLLOW`, a
regular file owned by the daemon's user that group and others cannot write,
at most 4 MiB (three outputs of at most 1 MiB); one JSON object with no
unknown field and nothing after it; `version` 1; `readAt` set and not more
than 5 minutes ahead; at most 256 devices matching the device pattern, none
twice; note and error at most 2000 bytes; at most 4096 rows per report,
only that report's columns, every value at most 2000 bytes of UTF-8 without
control characters; `vg_name` and `lv_name` as lvm2 allows them
(`^[A-Za-z0-9+_.][A-Za-z0-9+_.-]{0,126}$`); `vgs` null only with a note or
error, and then no rows. The rows are used only when `devices` is exactly
the PV list this process's own lsblk gives; otherwise the note says "The
physical volumes changed since the last LVM report. They show after the
next one."

**When it is used.** At every storage read, when any PV's device node is
absent from this process's `/dev` (the test as for disks); a process that
sees them all (a terminal, `sudo diskyard storage`, a container, the fake
host) reads LVM itself as before. The start, the wait and the freshness are
SMART's: one `systemctl start --no-block` per storage read, shared with the
disk health path (whichever needs it first starts it); a bounded wait for a
report finished at or after that start, skipped while a late watch runs; a
late watch (one at a time, whichever path started it) that reads the
storage again when the report lands; fresh while younger than 15 minutes.
No report to use leaves the `lvm` source available with no pools and says
why, never an empty list as if there were no groups:

| Case | `lvm` source |
|---|---|
| Report fresh, same devices | the groups; the reader's own note or error |
| Unit could not be started | note "LVM isn't shown: couldn't start diskyard-smart.service. Check "journalctl -u diskyard-smart.service"." |
| No report, or an older one, within 2 minutes of this process first starting the reader for LVM | note "Waiting for the first LVM report from diskyard-smart.service." |
| No report, or an older one, after that | note "LVM isn't shown: diskyard-smart.service hasn't reported since 2026-12-08 14:03. Check ..." (or "since it was started at", or "hasn't reported") |
| The report could not be read | error "couldn't read the LVM report of diskyard-smart.service: <why>" |

These are notes, not problems of their own: the reader's own problems
(not installed, stale) are raised once by the disk health path, which runs
whenever the PVs' disks are hidden too, as in the packaged service. A bad
report is an error, so the storage source is "could not be read" and the
alerts keep the groups' earlier problems.

**The reader's sandbox for LVM**, on top of SMART's (the unit's comments say
the same, line by line):

- `DeviceAllow=block-md r` (a PV on an mdadm array) and
  `block-device-mapper r` (a PV on LUKS, multipath or another logical
  volume); partitions are already in `block-sd`, `block-blkext` and
  `block-virtblk`, which name the disk's major. Read-only: a report opens
  each PV `O_RDONLY` (lvm2 opens read-write only to write metadata). A
  class grants every device of that class, so the reader can also read
  (never write) other md arrays and logical volumes; it opens only the PVs.
- `DeviceAllow=/dev/mapper/control rw`: activity, RAID health and thin
  figures are device-mapper ioctls on the control node, which lvm2 opens
  read-write and the kernel allows only with `CAP_SYS_ADMIN`, which the unit
  already has for NVMe. This is the one widening that reaches beyond
  reading: the same node and capability would let a program load, suspend
  or remove a device-mapper table or message a thin pool. The reports send
  only the version, list, info and status queries, and the reader runs no
  LVM command but vgs, pvs and lvs, with fixed argument lists. A
  host without device-mapper has no node; systemd notes it and starts the
  unit.
- `/etc/lvm` is readable under `ProtectSystem=strict`; `--nolocking` and
  `--nohints` keep lvm2 off `/run/lock/lvm` and `/run/lvm`, which stay
  read-only. No capability, address family or system call is added.

On the fake host, `fake/hidden-devices.txt` lists device paths to treat as
missing from `/dev`, so dev mode shows these states; there the wait for a
report is 1 second and there is no 2-minute grace, as no reader writes one.

### Shares

A share's volume (`GET /api/shares` and the share views) gains `pool`,
`{"kind", "name"}` or null: the pool its folder is on, from the last storage
report held in memory (no new read; null before the first read). A ZFS
dataset names its pool. Otherwise the pool is the one with the longest
mount point at or above the folder: an md array, Btrfs filesystem or
mergerfs mount, a logical volume (naming its volume group), or a SnapRAID
data disk's path. The share page says "A plain folder in ZFS pool tank,
...".

### Disk guidance (`internal/storage/guide.go`)

`storage.BuildGuide(report, GuideRequest{Action, Kind, Pool, Member,
Disks})` is pure: it reads only the report it is given and runs nothing.
`storage.Candidates` lists every disk with `offered` and, when not, the
reason. A disk is offered when it is in no pool, `holds` is empty, SMART
does not call it failing, its size is known and at least the size it
replaces (the old member's disk, else the smallest disk of the pool's other
data members), and its path matches the device pattern.

Every path, name and mount point in a command comes from the report and
passes a strict pattern (the device and by-id patterns, `SafeMountpoint`,
ZFS vdev and group names, SnapRAID names): nothing a shell would expand, so
nothing is quoted by hand, and anything else is refused. A new disk is
named by its `/dev/disk/by-id` path where the kind keeps names (ZFS, Btrfs),
by `/dev/sdX` for mdadm and partitioning tools.

A refused request (no such pool, member or disk, a disk not offered, the
wrong number of disks) is a `GuideError`, `invalid` in the API. A case with
no worked-out sequence is a guide with `supported: false`, a summary saying
why and `docs`; it is never guessed. Each step has `text`, and may have
`command` (one line for a root shell), `file` and `line` (a line to put in a
file), `warning` (shown before the command: what it erases or what cannot be
undone) and `optional`. Every guide names the documentation it follows in
`docs`; each generator cites it in its comment.

| Case | Commands (new disk `sdx`, by-id `X`) | Source |
|---|---|---|
| ZFS replace a failed or missing member | `zpool replace tank OLD X`, `zpool status tank` | zpool-replace(8) |
| ZFS replace a member that still works | optional `zpool offline tank OLD` (only with no free port), then as above | zpool-offline(8) |
| ZFS add to a pool of mirrors (two disks) | `zpool add -n tank mirror X Y`, `zpool add tank mirror X Y`, `zpool list -v tank` | zpool-add(8), zpool-remove(8) |
| ZFS single-disk pool | `zpool attach solo OLD X`, `zpool status solo` | zpool-attach(8) |
| ZFS one raidz vdev | `zpool get feature@raidz_expansion vault`, `zpool attach vault raidz1-0 X`, `zpool status vault`; warns it cannot be undone | zpool-attach(8), zpoolprops(7) |
| mdadm replace a failed member on a partition | `mdadm --manage /dev/md0 --remove /dev/sdh1`, `sgdisk --replicate=/dev/sdx /dev/sdg`, `sgdisk -G /dev/sdx`, `mdadm --manage /dev/md0 --add /dev/sdx1`, `cat /proc/mdstat` | mdadm(8), Linux RAID wiki |
| mdadm, the disk also carries members of other arrays | after the above, for each other array on the same disks: `mdadm --manage /dev/md9 --add /dev/sdx2`, and when its member on the old disk still works `mdadm --manage /dev/md9 --replace /dev/sdh2 --with /dev/sdx2` and, once finished, `--remove /dev/sdh2`. One sequence covers every array, because the new disk is no longer blank, so no longer offered, once it is partitioned. An array there with no second copy gets a sentence and no command | mdadm(8) |
| mdadm, an empty slot | `mdadm --manage /dev/mdN --remove detached`, then the copy and add | mdadm(8) |
| mdadm, an MBR table | `sfdisk -d /dev/OLD \| sfdisk /dev/sdx` in place of sgdisk | sfdisk(8) |
| mdadm hot replace of a working member | `--add /dev/sdx`, `--replace /dev/sdj --with /dev/sdx`, `cat /proc/mdstat`, `--remove /dev/sdj` | mdadm(8) |
| mdadm grow raid5/6 | `--add`, `mdadm --grow /dev/md1 --raid-devices=4`, `cat /proc/mdstat`, optional `resize2fs /dev/md1` or `xfs_growfs MOUNT` | mdadm(8) grow mode |
| mdadm grow raid1 | `--add`, `--grow --raid-devices=N+1` (another full copy, no space) | mdadm(8) |
| Btrfs replace a missing device | optional `mount -o degraded /dev/PRESENT /srv`, `btrfs replace start 2 X /srv`, `btrfs replace status /srv`, `btrfs balance start -dconvert=raid1,soft -mconvert=raid1,soft /srv`, optional `btrfs filesystem resize 2:max /srv` | btrfs-replace(8), Volume management, btrfs-balance(8) |
| Btrfs replace a working device | `btrfs replace start -r /dev/sdl X /srv` (`-r` only with a second copy), status, optional resize | btrfs-replace(8) |
| Btrfs add | `btrfs device add X /srv`, optional `btrfs balance start --full-balance /srv` (or `-dconvert=raid1 -mconvert=raid1` when it was single), `btrfs filesystem show /srv` | btrfs-device(8), btrfs-balance(8) |
| SnapRAID recover a data disk | stop scheduled runs; format and mount at the old path; line `data d2 /mnt/disk2/` unchanged; `snapraid -d d2 -l fix.log fix`, optional `snapraid -d d2 -a check`, `snapraid sync` (warns the fix cannot run again after it) | SnapRAID manual, Recovering |
| SnapRAID recover parity | as above with `-d parity` (or `2-parity` ...), no check | SnapRAID manual |
| SnapRAID add a data disk | format and mount; line `data d3 /mnt/d3/` in `/etc/snapraid.conf`; `snapraid sync`; warns when the disk is larger than a parity disk | SnapRAID manual, FAQ |
| mergerfs add a branch | format and mount; the new branch list for the line that mounts the pool; remount | mergerfs docs, branches |

Not worked out, `supported: false`, said before a disk is picked where the
disk changes nothing:

- LVM, replace and add: "There are no steps for LVM. The wrong command on a
  volume group with a missing disk loses data." Docs: lvmraid(7) DEVICE FAILURE,
  vgextend(8), pvmove(8), vgreduce(8).
- mergerfs replace: it keeps no copy; with a SnapRAID array present the
  summary sends the person to SnapRAID's steps for that disk.
- A ZFS cache or log device; a ZFS single-disk vdev or an mdadm raid0 or
  linear array that lost a member (nothing to rebuild from); a Btrfs
  one-copy profile with a missing device; an md array that is rebuilding;
  growing an md array with a failed member, or other than raid1/5/6; adding
  to a ZFS pool striped over several single disks, with several raidz vdevs,
  or mixed; adding to Btrfs with a missing device; mergerfs branches written
  with globs or options.

`storage.ReplaceNeeded` says which members the Storage page offers to
replace: failed, missing, offline or degraded, with any error count above
0, or on a disk
that is failing or has reallocated or pending sectors or media errors.

### API, CLI, MCP

- `GET /api/storage`: each pool gains `guidance: {"replace": [member names],
  "add": bool}`. `add` is true for zfs, mdadm, snapraid and mergerfs, and
  for a mounted Btrfs filesystem.
- `GET /api/storage/guide?action=replace|add&pool=P[&kind=K][&member=M][&disk=D...]`
  (any role, viewer keys too; it only reads). Without `disk` it returns
  `{"candidates": [...], "guide": null}`, or the unsupported guide at once
  where no disk would change it; with `disk` (repeated for a ZFS mirror)
  `{"candidates", "guide"}`. Unknown parameters are `invalid`. It reads the
  storage report as the Storage page does (cached up to 60 seconds).
- `diskyard storage replace POOL MEMBER [DISK]` and `diskyard storage add
  POOL [DISK...]` (`--json` as the API): without a disk, a candidates table;
  with one, numbered steps, warnings before commands, `In FILE:` lines,
  "Read more: ..." and "diskyard runs none of this; run each command
  yourself, as root, in order." `POOL` may be `KIND:NAME`.
- MCP `get_disk_guidance` (read-only): `action`, `pool`, optional `kind`,
  `member`, `disks` (at most 8). Its description tells the caller that
  diskyard never runs the steps and neither may it.
- The Storage page: "How to replace this disk" on each member in
  `guidance.replace` (once for an md array's empty slots), "How to add a
  disk" on a pool with `guidance.add`; a dialog to pick the disk (two
  checkboxes for a ZFS mirror), then the steps with a Copy button per
  command. "Disks not offered" lists the others with the reason.

### Btrfs scrub as maintenance: not added

A Btrfs scrub would fit "Routine operations" in spirit, but not cleanly: a
maintenance task is named by the pool, and the command needs the mount point
resolved at run time, which would have to be checked again as the runner
starts; progress is only in the scrub status file, with bytes but no
percent; and it touches `PoolBtrfs`, name validation, `CheckMaintCommand`,
the fake host, the UI and the docs. Until it is designed on its own the
Storage page shows the last scrub, its age and errors, and `scrub-never` and
`scrub-overdue` name the command, `btrfs scrub start MOUNTPOINT`, in the
help page.

### Demo

The demo host adds a Btrfs raid1 filesystem `srv` on `sdh` and `sdi`
(mounted at `/srv`, scrubbed 9 days before, the `archive` share's folder on
it), an LVM group `vg0` on `sdj1` with a thin pool (41 % data, 12 %
metadata), `isos` mounted at `/srv/isos` and a thin volume, and a blank 8 TB
disk `sdk` in no pool, so every guide can be shown. All pools stay healthy.

## Backup status

`internal/backup` answers, for the UI and later for alerts, "when was each
backup last taken, is it stale, and which shares does it cover?" diskyard
reports on backups other tools make. The status check never schedules or runs
one, and never writes to, locks, prunes, checks or mounts a repository. A
restic entry may also have a `job`, which diskyard then runs itself, in a
separate process and package; see "Backup jobs".

**Config.** A `backups` list in the main config, at most 16 entries:

```json
"backups": [
  {"name": "offsite", "kind": "restic", "repository": "b2:bucket-name:host",
   "env_file": "/etc/diskyard/backup-offsite.env", "max_age_hours": 36},
  {"name": "local", "kind": "borg", "repository": "/mnt/backup/borg",
   "env_file": "/etc/diskyard/backup-local.env"},
  {"name": "pbs", "kind": "pbs", "repository": "backup@pbs!diskyard@pbs.example.com:store",
   "env_file": "/etc/diskyard/backup-pbs.env", "namespace": "site/nas"},
  {"name": "kopia", "kind": "kopia", "repository": "/etc/diskyard/kopia.kopia.config",
   "env_file": "/etc/diskyard/backup-kopia.env", "host": "nas.example.com"}
]
```

- `name`: the share name rule, unique ignoring case. `kind`: `restic`, `borg`,
  `pbs` or `kopia`. `repository`: non-empty, at most 1024 bytes, no control
  characters, no leading or trailing space, and never starting with `-`; for
  `kopia`, also a clean absolute path (the Kopia config file, see "Kopia").
  `max_age_hours`: 1-8760, default 36. `namespace`: pbs only, up to seven
  `/`-separated levels of letters, digits, `.`, `_`, `-`.
- `env_file` (optional, clean absolute path): `NAME=VALUE` lines holding what
  the tool needs (`RESTIC_PASSWORD_FILE`, `B2_ACCOUNT_ID`, `AWS_*`,
  `BORG_PASSPHRASE`, `PBS_PASSWORD`, `PBS_FINGERPRINT`, `KOPIA_PASSWORD`,
  ...). Blank lines and
  `#` comments are skipped, and `export NAME=VALUE` is NAME=VALUE. A value
  is read as a shell would read it in the simple cases a file written to be
  sourced has: wholly in single quotes, literally; wholly in double quotes,
  literally but for `\"`, `\\`, `\$` and `` \` `` (the character without
  its backslash; any other backslash stays, as in a shell); after the
  closing quote only blanks, or blanks and a `#` comment. A value that does
  not start with a quote is taken literally to the end of the line, exactly
  as before (spaces, `#`, `$`, backticks, backslashes and quotes included),
  so a file written only for diskyard, such as `RESTIC_PASSWORD=pa$$w0rd`,
  keeps working even where a shell would read it otherwise. A quoted value
  that needs a shell to evaluate is refused: a quote not closed, `$VAR`,
  `${...}`, `$(...)` or a backtick inside double quotes, text after the
  closing quote. The error names the file, line and variable and says to
  use single quotes or no quotes, never the value. Every reader of an env file (the status check, backup jobs, the
  plan, the heartbeat's variables) goes through this one parser
  (`backup.ReadEnvFile`). It is read at each check and must be a regular file owned by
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
| kopia | `kopia --config-file <repository> snapshot list --all --json` |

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
- kopia: see "Kopia" below.
- These sentences follow the tool's own message: `<tool> exited with status
  <n>: <first stderr lines>. <what to do>` (`adviceFor`). The tools run through
`system.EnvRunner` (`ExecRunner.RunEnv`): same allowlist and fixed directories
as `Run`, env appended to the fixed `LC_ALL=C` and `PATH` (which it may not
override, nor set any `LD_*`), empty stdin, a session of its own so there is
no terminal to prompt on and a timeout kills helpers such as ssh too, a
3-minute timeout per backup (RunEnv caps any timeout at 5 minutes), and stdout
capped at 32 MiB, beyond which the check fails.

**A check stopped at the timeout** says what the tool last printed: `<tool>
did not finish within 3m0s. Last output: <the last two stderr
lines>` (restic's JSON lines unwrapped, terminal control sequences removed,
at most 400 bytes, env file values redacted, then scrubbed like every tool
message). restic does not fail fast on wrong credentials: against S3 it
retries the refused request with growing delays (seen with restic 0.18.1
and a wrong secret key: `Stat(<config/>) returned error, retrying after
1m20.252245767s: Stat: The request signature we calculated does not match
the signature you provided. Check your key and signing method.`, still
retrying after 100 seconds), so when restic's stderr has `returned error,
retrying after` the message adds to check the credentials and address in the env
file. restic cannot be told to give up sooner: 0.16 to 0.18 have no flag or
feature for it (`--retry-lock` is for repository locks, and
`--stuck-request-timeout`, 0.17 and later, only retries a request that hangs;
`backend-error-redesign` is already on by default in 0.17 and 0.18), so the
timeout stays and the message carries the reason. borg already waits at
most a second for a lock (`--lock-wait 1`); nothing is changed for borg,
proxmox-backup-client or kopia beyond the same message.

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
| `ok` | Newest snapshot within `max_age_hours` ("Last backup 5 hours ago. Expected within 36 hours.") |
| `stale` | Newest snapshot older than that |
| `failed` | The env file, the tool or its output failed; `error` says how |
| `never` | The repository was read and holds no snapshots |
| `unknown` | Not checked yet, or the tool is not installed |

What each tool tells: restic gives hostname, paths and (0.17 and later) the
bytes processed. borg's listing gives only archive id and time (borg 1.x
prints local time without an offset, read in the host's zone), and the count
is among the newest 50. Proxmox Backup Server gives type, id, time and size;
`id` is `type/backup-id/time` and `host` the backup id. Kopia gives a
manifest id (`id` is its first 8 characters), the source host, user and
directory, start and end time and sizes; see "Kopia". "Newest" is across
the whole repository or namespace, whatever host or group made it, unless
`host` or `backup_id` narrows it.

`Covering(path)` names the backups whose newest snapshot holds `path` or a
directory above it, compared by whole path components after cleaning both.
Only restic and Kopia list paths; borg and Proxmox Backup Server archive names are not
host paths, so their `coverageKnown` is false and they are never named rather
than guessed. `Problems()` gives one sentence per stale, failed or never
backup with a stable key `backup:<name>:<state>`. A backup not checked yet is
not a problem; one whose tool is missing is (`backup:<name>:unchecked`, see
"Corrections to the two packages").

### Kopia

Kopia (`kind: "kopia"`) is read the same way, with the same states, age rule
and report, but it names a repository differently and keeps more state of
its own, so these are decided here. What is said about kopia's behaviour
comes from reading kopia's source (cli/app.go, cli/config.go,
cli/password.go, cli/update_check.go, cli/json_output.go,
cli/command_snapshot_list.go, repo/local_config.go, repo/open.go,
internal/logfile, snapshot/manifest.go, December 2026); it is still to be
confirmed against the real binary under the sandboxed unit.

**The repository is a config file.** Kopia does not take a repository
address per command: `kopia repository connect` writes a config file once
(storage location, its credentials, cache settings) and later commands read
it. So `repository` is the absolute path of a config file the person made for
diskyard, normally `/etc/diskyard/<name>.kopia.config`, validated as a clean
absolute path, and passed as `--config-file <repository>`, which kopia
prefers to `KOPIA_CONFIG_PATH` (diskyard does not set that). The file holds
the storage credentials, so it stays root's (kopia writes it 0600); it must
be outside `/root`, `/home` and `/run/user`, which the service cannot see.
Before running kopia, the check fails with what to do if the file does not
exist ("Run kopia repository connect with --config-file <path>", plus a sentence about `/root` and `/home` when the
path is under one) or is not a regular file (a FIFO would make kopia wait).
diskyard does not read the file's content. Setting it up, as root, for a
filesystem repository (other storage: `kopia repository connect s3 ...` and
so on, same flags):

```
kopia repository connect filesystem --path /mnt/backup/kopia \
  --config-file /etc/diskyard/kopia.kopia.config \
  --readonly --no-persist-credentials --no-check-for-updates
printf 'KOPIA_PASSWORD=%s\n' 'the repository password' > /etc/diskyard/backup-kopia.env
chmod 600 /etc/diskyard/backup-kopia.env
```

`--readonly` makes kopia refuse any write through this connection, a second
guard behind the listing being read-only. `--no-persist-credentials` keeps the
password out of a `.kopia-password` file beside the config;
`--no-check-for-updates` leaves no update-info file beside it. The connection
is diskyard's own: the backups are made with the person's usual kopia
config, which diskyard never uses.

**Read-only.** `snapshot list` is a reader action: kopia opens the
repository without a write session and runs no maintenance (maintenance
follows only snapshot-writing commands). Nothing is created, deleted,
repaired or maintained.

**The sandbox.** Kopia keeps its config in `~/.config/kopia`, its cache in
`~/.cache/kopia` and its logs in `~/.cache/kopia/logs`; the service has no
home (`ProtectHome=yes`, no `HOME`). diskyard gives it
`<dir of state_file>/kopia` (the prober's `KopiaDir`, made 0700 when the
first kopia backup is set up) and sets, after the env file's variables so the
env file cannot change them, in this order:

| Variable | Why |
|---|---|
| `KOPIA_CHECK_FOR_UPDATES=false` | No request to GitHub, and no `<config>.update-info.json` written beside the config file |
| `KOPIA_USE_KEYRING=false` | Never a keyring (already the default on Linux) |
| `KOPIA_PERSIST_CREDENTIALS_ON_CONNECT=false` | Never store a password (only a connect would) |
| `KOPIA_SEND_ERROR_NOTIFICATIONS=never` | Kopia otherwise sends the repository's configured error notifications (email, webhook) when a command fails without a terminal, which a failed check would trigger |
| `KOPIA_DISABLE_REPOSITORY_LOG=true` | Kopia's session log goes into the repository as `_log_` blobs during write sessions; off, so nothing could ever be written there |
| `KOPIA_DISABLE_COLOR=true` | No escape codes in an error message |
| `KOPIA_CACHE_DIRECTORY=<KopiaDir>/cache/<name in lower case>` | The cache; one per backup, as kopia's cache is per repository |
| `KOPIA_LOG_DIR=<KopiaDir>/logs` | Kopia's own log files |
| `KOPIA_LOG_DIR_MAX_FILES=100`, `KOPIA_CONTENT_LOG_DIR_MAX_FILES=100` | A check every 30 minutes writes a log file each time; kopia deletes the oldest beyond these (its defaults, 1000 files, 720 hours and 1000 MB, still apply too) |

- **Which cache wins.** The connected config file records a cache directory
  of its own (by default under the connecting user's `~/.cache`).
  `KOPIA_CACHE_DIRECTORY` overrides it when kopia loads the file, so the
  config's directory is never used. The listing may write to the cache: it
  is diskyard's, under the state directory, and without it a remote
  repository's index and manifest blobs would be fetched in full every 30
  minutes. Its size limits are the config file's (`--content-cache-size-mb`
  and `--metadata-cache-size-mb` at connect). A renamed backup leaves its old
  cache directory behind; it may be deleted.
- **The password.** From `KOPIA_PASSWORD` in the env file, a secret like
  every env value. Kopia uses it as given and looks nowhere else. Without
  it, kopia reads `<config>.kopia-password` if a connect left one (only a
  read), and otherwise asks on stdin, which is empty and not a terminal, so
  it fails at once ("get password: password prompt error"); it never waits.
- **Logs.** Kopia writes a debug log of each run under `KopiaDir/logs`
  (mode 0700 directory). It holds no password; it may hold the storage
  location.

**Which snapshots count.** `--all` lists every user's and host's snapshots
(with `--json` kopia lists them all anyway). Without `host` every snapshot
counts; with `host` (the same host-name rule as restic's) only snapshots
whose source host matches, ignoring case, so a stale machine is not hidden by
another. Not passed to kopia: the parsed list is filtered, and every entry is
still read, so a malformed listing still fails.

**Parsing.** `--json` prints one array of snapshot manifests:
`{"id", "source": {"host", "userName", "path"}, "startTime", "endTime",
"stats": {"totalSize", ...}, "rootEntry": {"summ": {"size", ...}},
"incomplete": "<reason>", "retentionReason": [...], ...}`. Unknown fields
are ignored; missing ones are tolerated, except that a complete snapshot
needs a readable time (`startTime`, else `endTime`, RFC 3339). Time is the
start, as for restic. `incomplete` is a reason string (a checkpoint of an
interrupted run); such a snapshot is neither counted nor the newest, so it
never passes for a good backup. `true` counts as incomplete too, as does
any other unexpected value; empty, `false` and null are complete. Size is
`stats.totalSize`, else `rootEntry.summ.size`, else unknown. A snapshot that
skipped files with errors still counts.

**Coverage.** Kopia snapshots one directory (a source) at a time, so the
newest snapshot holds one directory. `paths` are the directories of every
counted source whose own newest complete snapshot is within `max_age_hours`
before the newest snapshot: what the latest run backed up. A directory
backed up long ago and since retired (kopia keeps old snapshots for years by
its retention) is not counted as covered, and when the whole backup goes
stale the paths stay those of its last run, as with restic. `coverageKnown`
is true. Without `host`, paths from other machines are listed too; set
`host` so they are this host's.

**Failures.** After kopia's own message (`kopia exited with status <n>:
<first stderr lines>.`), matched on kopia's wording:

| stderr contains | Sentence |
|---|---|
| `invalid repository password` | Wrong repository password. Set KOPIA_PASSWORD in this backup's env file. |
| `get password` | No repository password. Set KOPIA_PASSWORD in this backup's env file. |
| `repository is not connected` or `not connected to a repository` | No Kopia connection at `<repository>`. Run kopia repository connect with --config-file `<repository>`, then check again. |
| `error loading config file` or `error decoding config json` | kopia couldn't read `<repository>` as its config file. Use the file kopia repository connect --config-file wrote, outside /root and /home. |

Anything else keeps kopia's message alone.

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
`packaging/config.backups.example.json` shows all four kinds. The type is
`system.BackupConfig` (and `backup.Config` is an alias of it): `backup`
imports `system` for its runner, so the config type and `ValidateBackups`
live in `internal/system/backups.go`; the env file handling stays in
`backup`. Two optional filters, so one stale machine is not hidden by
another sharing a repository:

- `host` (restic and kopia): a host name (letters, digits, dashes, dots;
  each label starts with a letter or digit, so never `-`; at most 253
  bytes); for restic passed as `--host <host>` after `snapshots`, for kopia
  a filter on the parsed list (see "Kopia").
- `backup_id` (pbs only): `type/id`, type `vm`, `ct` or `host`, id as PBS
  writes it. Not passed to the tool: the parsed list is filtered, so only
  that group's snapshots are counted and the newest is that group's. Every
  entry is still read, so a malformed listing still fails.

restic's cache is `<dir of state_file>/cache/restic`, borg's home
`<dir of state_file>/borg` and kopia's directory `<dir of state_file>/kopia`
(on the fake host under its directory), each made with mode 0700 when the
first backup of that kind is set up.

**`App.Storage(ctx, refresh)`** returns the last report and `checkedAt`
(UTC). A report younger than 60 seconds is reused; `refresh` probes again
once it is 10 seconds old. Concurrent callers share one probe, which runs on
its own 45-second deadline (not the caller's context, so a caller that gives
up does not cut it short for the others; that caller gets its context
error). Files are read through the host root (`System.ReadLimited`), so on
the fake host `DIR/proc/mdstat` stands in for `/proc/mdstat`; messages have
the root removed: problems, alert texts, source errors, disk health errors
and pool summaries.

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
| POST | `/api/backups/check` | Asks for a recheck; 204. Not in the audit log: it changes nothing. Within a minute of the last check starting, the recheck runs when the minute is up (it used to be dropped). |

`GET /api/session` gains `"features": {"storage": true, "backups": <any
backup configured>, "audit": true}`, in demo mode too.

### Command line

- `diskyard storage [--json]`: a disks table (path, size, model, serial,
  transport, health, temperature, power-on hours), a pools table (name, kind,
  state, size, used, mountpoint, summary), then "Notes:" (each source error,
  and why a disk's health is unknown), then the problems, or "No problems
  found.", and the time it was read. The health column says `ok`,
  `failing`, `asleep`, `unknown` or `no SMART` (for `unsupported`).
- `diskyard backups [--json]`: checks every backup now, then prints a table
  (name, kind, state, last snapshot, count, summary), a shares table ("backed
  up by" names, "none", or "unknown; no folder list from <backups>"), then
  the problems. With none configured it says so.
- Both exit 0 when the report was read, whatever it says; `--json` prints
  what the HTTP API returns. Both take `--config` and `--dev DIR`.
- `diskyard storage health`: what `diskyard-smart.service` runs (see "Disk
  health through a helper unit"); root only, no `--dev`. Its summary counts
  the disks by health, `unsupported` among them, and names both reports; a
  line `lvm: ...` gives the LVM read's error or note, or how many volume
  groups it read.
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
| `restic-<name>.json`, `borg-<name>.json`, `pbs-<name>.json`, `kopia-<name>.json` | the backup `<name>`, found from the repository on the command line (two backups on one repository share the first one's file). Installed with any file of that tool. A kopia backup's config file is checked under `DIR` (`DIR/etc/diskyard/...`); the fake tool is given the path as configured. |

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
covered by offsite, scans and backups are "Unknown".

### Corrections to the two packages

- storage: smartctl exit bit 0 with a message ("/dev/sdi: Unknown USB bridge
  [...]") is "smartctl couldn't read this disk: <message>"; the "7.0 or
  later" hint is kept only when the output is not JSON at all. A USB disk
  whose health is unknown is not counted in the `smartctl` source's error,
  and was never a problem.
- backup: a backup whose tool is not installed stays `unknown` and is in
  `Problems()`: "Backup X can't be checked: restic isn't installed.", key `backup:<name>:unchecked`. A backup not checked yet is
  still not a problem. borg is unchanged (no `--format`, coverage unknown).

The "Storage status" section's "not yet wired into the app" and the "Backup
status" section's "unknown is not a problem" are superseded by this section.

## Settings made on the page

Where alerts go (the `alerts` block) and the heartbeat (the `heartbeat`
block) can be set on the Alerts page instead of in the config file. diskyard
never edits the config file; what is set on the page is kept in its own files
beside the state file.

### Files

- `settings.json`, mode 0600, written atomically under the change lock:
  `{"version": 1, "alerts": {...}, "heartbeat": {...}}`. One section per
  kind, each in the config file's own shape (`alerts` is an `alert.Config`,
  `heartbeat` a `heartbeat.Config`), so the same validation applies. A
  section diskyard does not know is kept as it is when another is saved. The
  `backups` and `snapshots` sections are described in the next part. A
  missing file is "nothing set". A damaged file, or one with a newer
  `version`, is an error: it is never saved over, the alert check of that
  cycle is skipped, and the error is shown on the page and in `lastError`.
- `secrets/`, mode 0700 (checked and corrected on each write). Each secret is
  one file, mode 0600, named `<section>-<16 hex digits>` by diskyard, and
  `settings.json` refers to it the way the config does (`url_file`,
  `token_file`, `user_file`, `password_file`). Only files that match
  that name inside `secrets/` are ever removed. A secret is at most 4 KiB, one
  line, with no control characters.

### The config file wins, a whole block at a time

If the config has an `alerts` block, the page shows those destinations
read-only with one line saying how to move them to the page (remove the block
and restart), and every change to them is refused with that line. The same
holds for `heartbeat`. The two sources are never merged: with an `alerts`
block in the config, a `settings.json` alerts section is not used at all. The
log line at start says which source is in force.

### Live, without a restart

Nothing is cached. Each alert cycle, each heartbeat tick and each read of the
page resolves the block in force from the config or from `settings.json`, and
builds its notifier from that read. A save is therefore in force from the next
check (at most five minutes; the heartbeat loop is woken at once and reports
in a minute). The alert state (`alerts.json`: open problems, reminders, the
outbox) is kept across a change; an event owed only to a destination that was
removed is dropped by the outbox's existing rule. Writes are serialised by the
change lock and are atomic renames, so a cycle reads the old file or the new
one, never half of either.

A save is checked before anything is kept: the new secrets are written, the
whole block passes `alert.Config.Validate` (or `heartbeat.Config.Validate`),
then the new destination's secrets are read back exactly as a send would read
them. On any failure the new secret files are removed and `settings.json` is
not touched. Old secret files are removed only after the new `settings.json`
is in place.

### Secrets are write-only

- No API response, log line, audit line, error or MCP result contains a
  stored secret. Responses say which secrets are set (`"secrets": {"url":
  true}`); the page shows "Set" with a Replace button.
- An edit that leaves a secret out keeps it; an empty string removes an
  optional one; a value replaces it. A secret the kind does not take is
  dropped.
- Errors from validation and from a test are passed through a scrubber that
  replaces every secret value of that destination with `[redacted]` and
  removes the secret file paths and file field names. URLs in errors are
  already only scheme and host (`internal/alert`).
- Deleting a destination or turning the heartbeat off removes its secret
  files.
- The audit line names the destination and what changed, never a value:
  `alerts.destination.change webhook:phone (ntfy): name, URL replaced`.

### API

All under the session, admin role:

| Route | Does |
| --- | --- |
| `GET /api/settings/alerts` | Source, read-only flag, remind hours, the destinations and the heartbeat, with which secrets are set |
| `POST /api/settings/alerts/destinations` | Add one (201) |
| `PUT /api/settings/alerts/destinations/{id}` | Change one |
| `DELETE /api/settings/alerts/destinations/{id}` | Remove one and its secrets |
| `POST /api/settings/alerts/destinations/{id}/test` | Send a test to that one; the result in words |
| `PUT /api/settings/alerts/remind` | `{"remindHours": n}` |
| `PUT`, `DELETE /api/settings/heartbeat` | Set, turn off |
| `POST /api/settings/heartbeat/test` | Report in now |

A destination's id is `webhook:<name>` or `email` (there is one email
destination). A webhook cannot be changed into email or back; delete and add.
The page's `remind_hours` also applies with no destination, to browsers with
notifications on.

### Who can change it

- Only an admin may change or test; `GET /api/settings/alerts` is admin-only
  too. A viewer sees destination names and kinds through `GET /api/alerts`,
  as before, and no controls.
- Admin API keys may change and test (they already may change shares).
- OAuth app tokens may read but not change or test, whatever their scope:
  where alerts go decides where the server sends data, which is not a power
  an app connected for MCP should get by being approved once.
- No MCP tool reads or sets a destination or a secret.
- The CLI has no `alerts add|set|rm`: it would need its own secret entry
  (secrets on a command line end up in shell history and `ps`), and the page
  already does it under the change lock. `diskyard alerts` says "Set on the
  Alerts page." for destinations set there.
- The demo (`App.NoOutbound`) refuses every change and test with "This demo
  sends nothing anywhere.", runs no
  heartbeat, and writes no `settings.json` or `secrets/`; with nothing set,
  its alert checks have no destination to send to.
  The page is still shown so visitors can see it.

### What an admin can make the server call

Setting a destination makes diskyard, running as root, call out. The rules
are those of the config file, applied the same way:

- Webhooks (ntfy, Discord, Slack, Gotify, Pushover, Telegram, Apprise, JSON):
  an HTTPS POST to any host and port, or plain HTTP only to a loopback,
  private (RFC 1918, fc00::/7) or link-local address written as an IP. A host
  name over HTTP, `localhost` included, is refused. Redirects are not
  followed. The body is diskyard's alert text; only the status code is read,
  and only it is reported back, so the page cannot be used to read another
  server's responses.
- Email: SMTP to any host and port with STARTTLS or TLS; no encryption only
  to this machine.
- Heartbeat (Uptime Kuma, Healthchecks, Gatus): the same HTTPS/HTTP rule,
  redirects not followed, status only.

So an admin can make the server send a request with fixed content to an
address on the private network or the internet and learn whether it answered
with success. That is less than an admin can already do (an admin can share
any folder), and it is the same as the config file allows. It cannot make
diskyard read a reply, follow a redirect to another address, or reach a
host name over plain HTTP.

## Backups and snapshot schedules set on the page

An admin can add, change, test and delete backups on the Backups page, both
kinds: a job diskyard runs (restic, from folders on this server, on a
schedule, with retention, a scheduled test and a heartbeat) and a repository
something else writes that diskyard only watches (restic, Borg, Kopia,
Proxmox Backup Server). An admin can also turn a share's snapshot schedule on,
change it and turn it off, in the share editor and in "See snapshots". The
foundation is the one above: `settings.json`, `secrets/`, `settingsChange`
(change lock, audit line, event, the demo's refusal), nothing cached.

### Sections

- `"backups": [...]` is a list of `system.BackupConfig`, the config's own
  `backups` entries, validated by `system.ValidateBackups` together with the
  config's (names unique ignoring case, a job's rules, the heartbeat's). A
  backup's secrets are one env file under `secrets/` (`backups-<16 hex>`),
  named by `env_file` and read by the same parser as a person's env file.
- `"snapshots": [...]` is a list of `system.SnapshotConfig`, validated by
  the config's rules, for shares that exist and can be snapshotted.

### Precedence: the config wins by name

The config file's entry wins for a backup name (ignoring case) or a share it
names; a page entry with the same name is not in force. That is decided in
one place per kind: `backups()` (config entries in config order, then the
page's the config does not name, plus the shadowed ones) and
`snapshotsInForce()` / `snapshotEntry(share)`. The scheduler, status checks,
health, alerts, metrics, the CLI, MCP and the units' commands
(`diskyard backup run|verify NAME`, `diskyard snapshot run SHARE`) all read
through them, so a page job runs under the same `diskyard-backup@` units as a
config job and nothing in the unit files changed: the backup units run as
root with no sandbox, and the snapshot unit has `CAP_DAC_OVERRIDE` to read
`settings.json` (0600) in the state directory.

- A config entry is shown with "Set in the config file" and how to move it
  (remove it from the config, restart diskyard, add it on the page); every
  change to it is refused with those words.
- Adding a backup whose name the config already has is refused. A page entry
  the config overtook later (a person added the name to the config) is listed
  as "not in use" with a Delete that removes only the page entry and its
  secrets; the job's state directory belongs to the config's job.
- A backup's name and kind cannot be changed; add a new one and delete the
  old.

### Live, and what happens to history

A save calls the status check at once with the new list (`backupsChanged`):
unchanged backups keep their status, a new or changed one reads "Not checked
yet." until its read finishes. The job scheduler and the snapshot scheduler
read the list in force on each tick, so a job or schedule added on the page is
picked up without a restart and a deleted one is no longer started.

- A new job or schedule waits for its first due time after diskyard first saw
  it (`since`); nothing runs on save. Check now only reads the repository.
- Deleting a page job moves its state directory (history, logs, records) to
  `<state>/backup-removed/<name>-<UTC time>/`, kept for a person to read or
  delete, and the audit line names the place. A backup added later with the
  same name starts with no history and waits for its first time. Refused
  while a run holds the job's lock (`409 running`).
- A schedule's state (`snapshots/<share>/`) is left where it is when the
  schedule is turned off, so its run history is still there if it is turned
  on again; scheduled snapshots already taken are kept (turning a schedule
  off deletes nothing; snapshots are deleted by hand as before).
- Renaming a share moves its page schedule to the new name
  (`snapshot.schedule.rename`); the run history stays under the old name and
  the schedule waits for its next time under the new one. Deleting a share
  drops its page schedule. A hand-edited
  `settings.json` naming a share that does not exist is a problem on the
  Problems list that says to run `diskyard snapshot unschedule SHARE`.
- A damaged `settings.json` is never saved over. The backups and schedules
  in the config file still run; the problem `snapshot:settings` (and the
  backup page's error) say what is wrong.

### What the page cannot set

Kept to the config file, because each can make a root process start another
program or read a file the admin names:

- `before` and `after` commands (hooks). The input has no field for them,
  and an entry that somehow has them is refused: "Before and after commands
  and exclude files can only be set in the config file."
- `exclude_file`, LVM snapshot sources and pull sources.
- Folders outside `share_roots` (the page's folders pass the same
  `CheckPath` as a share's folder).
- restic repositories other than a folder, `sftp:`, `rest:`, `s3:`, `b2:`
  and `azure:` (so not `rclone:`, `swift:`, `gs:` or an option form), and any
  environment variable other than the fixed list below.

The SFTP repository is tested by the repository Test, which runs `restic
snapshots` as the status check does; `diskyard backup test-ssh` covers pull
sources, which the page cannot set.

### Every page value that reaches a command, the environment or a path

| Value | Reaches | Rule |
| --- | --- | --- |
| Name | state paths, unit instance, audit | the config's backup name rule; unique with the config's, ignoring case |
| Repository (restic) | `--repo <value>` | a clean absolute path; or `sftp:[user@]host:path` with a host name or IP and a path of `A-Za-z0-9._/+@%=,:~-` not starting with `-`; `rest:http(s)://host/...` with no user in it; `s3:`, `b2:bucket[:path]`, `azure:container:/path` by pattern; at most 1024 characters |
| Repository (Borg) | after `--` | a clean absolute path, `ssh://[user@]host[:port]/path` or `[user@]host:path`, same host and path characters |
| Repository (PBS) | `--repository <value>` | `[user@realm[!token]@]host[:port]:datastore` |
| Repository (Kopia) | `--config-file <value>` | the config's rule (a clean absolute path) |
| Namespace, backup group, host (PBS, watched) | arguments | the config's rules (namespace pattern, `type/id` with type vm, ct or host, host name) |
| Folders | arguments after `--` | `CheckPath`: inside `share_roots`, clean absolute, at most 64 |
| Excludes | `--exclude=<pattern>` | non-empty, no control characters, at most the config's count and length |
| Tags, host (job) | `--tag`, `--host` | the config's tag and host name patterns |
| Upload limit | `--limit-upload` | an integer 0 to 2^30 |
| Retention | `forget --keep-*`, `prune --max-unused` | counts 0 to 100000, at least one; `prune_on` a weekday or daily; `max_unused` a percent, a size or `unlimited` |
| Test | `check --read-data-subset=`, restore sample | a percent, `n/t` or a size; folders to restore from are clean absolute paths |
| Schedules (job, test, snapshots) | timers | `at` HH:MM, days `mon`..`sun` or day of month 1 to 28; snapshot keep counts 0 to 1000, one above 0 |
| Heartbeat kind and Gatus keys | the report URL | the config's heartbeat rules; the URL itself is a secret and passes `heartbeat.CheckURL` (HTTPS, or HTTP to a private IP) |
| Secrets | the env file | one line, at most 4 KiB, no control characters; written quoted so the env parser reads them back exactly, then read back before the save is kept |

The env file's variable names are fixed by diskyard, chosen by the
repository's kind and prefix, never typed: `RESTIC_PASSWORD`,
`BORG_PASSPHRASE`, `PBS_PASSWORD`, `KOPIA_PASSWORD`, `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY`, `B2_ACCOUNT_ID`, `B2_ACCOUNT_KEY`,
`AZURE_ACCOUNT_NAME`, `AZURE_ACCOUNT_KEY`, `RESTIC_REST_USERNAME`,
`RESTIC_REST_PASSWORD`, `PBS_FINGERPRINT`, `DISKYARD_HEARTBEAT_URL`,
`DISKYARD_HEARTBEAT_TOKEN`, `DISKYARD_HEARTBEAT_VERIFY_URL`. None names a
program, a library or a file.

A secret not typed in an edit is kept only while the repository stays the
same; a changed repository needs its password typed again, so a stored
password is never sent to an address it was not typed for. Heartbeat
secrets are kept either way.

### API

| Route | Role | Does |
| --- | --- | --- |
| `GET /api/settings/backups` | admin | each page backup with its source, whether shadowed, the job's fields and which secrets are set |
| `POST /api/settings/backups` | admin | add one (201) |
| `PUT`, `DELETE /api/settings/backups/{name}` | admin | change, delete |
| `POST /api/settings/backups/test` | admin | read a repository as typed, before saving; nothing is kept |
| `POST /api/settings/backups/{name}/test` | admin | the same for an edit, using the stored secrets not typed |
| `POST /api/backups/{name}/check` | viewer | read one repository now (any backup in force) |
| `PUT`, `DELETE /api/shares/{name}/snapshots/schedule` | admin | set or turn off a share's page schedule |

`GET /api/backups` and the volume view now carry `source` (`config` or
`page`) and `scheduleSource`. Admin API keys may change and test; OAuth app
tokens may read but not change or test, for the reason given for alerts. No
MCP tool sets a backup, a schedule or a secret. The CLI has `diskyard
snapshot unschedule SHARE` (no secrets involved); backups are added on the
page only, for the secrets reason above. Audit actions:
`backup.settings.add|change|remove`, `backup.test`,
`snapshot.schedule.set|remove|rename`, each naming the backup or share and
what changed, never a value. The demo refuses every change and test with
"Backups can't be set up in the demo." or "Snapshot schedules can't be
changed in the demo."

## Folder permissions

A share decides who may connect; the folder decides what they can do once
in. diskyard reads and changes who may open a folder inside a share root:
its owner, its group, what the owner, the group and everyone else may do,
the set-group-ID bit, and its POSIX access lists, the folder's own and the
one new entries inherit. Files are never edited one by one; a folder's
change can be made to everything inside it.

### What is shown

`system.FolderPerms`, in words first: owner and group by name (the number
when the host has no name, `known: false`); for the owner, the group, each
named entry and everyone else a `Level` (`bits`, `can` = `rw`, `r` or
`none` when the bits are one of the three offered, else `""`, and `words`:
"read and write", "read only", "nothing", or what odd bits really allow,
such as "list names only"); the mode as four octal digits, shown small;
`newFilesTakeGroup` (set-group-ID, "new files take this folder's group");
`setuid` and `sticky` shown, never added; the mask, when there is one, and
for each named entry and the group whether the mask cuts it (`cutByMask`,
`effective`), so the dialog can say "read and write, limited to read-only by
the ACL mask"; `defaults`, what new files and folders inside
inherit, or null; `acls` false with `aclNote` when the filesystem keeps no
lists; `canChange` false with `whyNot`; `version`, the first 16 hex digits
of a SHA-256 over uid, gid, mode and both raw lists.

### Access lists

Read and written as the `system.posix_acl_access` and
`system.posix_acl_default` extended attributes, through `fgetxattr`,
`fsetxattr` and `fremovexattr` on a descriptor (raw syscalls; the standard
library has no wrapper that takes a descriptor). The codec (`acl.go`) is
the kernel's format: a little-endian u32 version 2, then 8-byte entries
(u16 tag, u16 perm, u32 id), tags USER_OBJ, USER, GROUP_OBJ, GROUP, MASK,
OTHER, the id 0xffffffff for the unnamed ones. Decoding takes what the
kernel takes (`posix_acl_valid`): strict on version, length, known tags,
perm bits, tag order, one of each unnamed entry, a mask whenever anything
is named; an invalid list is an error, never read as empty. The kernel
does not require named entries sorted by id or each id once (its access
check takes the first that matches), so Decode sorts them and keeps the
first of an id named twice; such a folder reads and changes like any
other. Encoding writes them sorted and once, as setfacl does, and refuses
an invalid list before anything is written. With a mask, the mode's group
bits are the mask (acl(5)); the mask is worked out again (the union of the
group and every named entry) only when the group's level or a named entry
changes, as setfacl does, so a change of owner leaves a narrower mask
someone set on purpose. A list with nothing named and no mask is removed
(the mode says it all). `ENODATA` is "no list"; `EOPNOTSUPP` means the
filesystem keeps none: owner, group and levels can still change, list edits
are refused with `aclNote`, which on ZFS names the dataset and the property
("zfs set acltype=posixacl xattr=sa DATASET").

### Where it runs and how a path is opened

In the web service itself: no helper unit, no unit or capability change.
`diskyard.service` already has `CAP_CHOWN`, `CAP_FOWNER`, `CAP_FSETID` and
`CAP_DAC_*`, `ReadWritePaths=-/mnt -/srv`, and `@system-service`, which
holds the `f*xattr` calls. A share root outside those paths is read-only
under the unit and is reported as such, pointing at a drop-in.

- The folder is opened as every folder operation opens it (`openDir`): from
  `/` one component at a time with `O_NOFOLLOW|O_DIRECTORY`, inside a share
  root after resolving the roots. A share root itself is shown and never
  changed; nothing outside the roots, no root's parent, never `/`.
- Refused before anything is written: a share root; a path through `.zfs`
  or `.snapshots`; a folder on an NFS or SMB mount ("Change its permissions
  on the server that exports it."); a read-only filesystem; list edits where
  there are none.
- Inside, each entry is opened relative to its folder's descriptor with
  `O_PATH|O_NOFOLLOW` and `fstat`ed first. Left as they are, counted, and
  the first 20 named with why: a symbolic link (never followed); a device,
  pipe or socket; a folder on another device than the top folder
  (`st_dev`), not entered; and a folder named `.zfs`, `.snapshots` or
  `.diskyard-restore-*` **only when uid 0 owns it**, as diskyard and the
  snapshot tools make them. A share user cannot make a root-owned folder,
  so one they name `.snapshots` to keep its owner and lists through a
  revoke is changed like any other. A folder deeper than 128 levels is not
  entered and is a failure, not a skip.
- **Hard links.** A regular file with `st_nlink > 1` has another name
  somewhere on the same filesystem, possibly outside the folder and every
  share root; chown, chmod and the lists act on the inode, so changing it
  changes it under every name. A share user who can write in the folder
  could link in a file they can read and write but do not own, and "owner
  alice, everything inside" would hand it to them. So such a file is left
  as it is by default, counted (`hardLinks`) and named (first 20), and the
  preview says so. `hardLinks: true` on the preview and the change (page:
  a checkbox shown only when the preview found some; CLI `--hard-links`)
  changes them too, and the preview then says they change under every
  name. The legitimate case is a media library whose download tool
  hard-links finished downloads into it. `fs.protected_hardlinks=1` does
  not make this safe: it only stops a user linking a file they could not
  already read and write, so it does not cover a file they can (the case
  above), links that already exist, hosts where it is 0, or links made
  through the kernel NFS server, which does not apply it.
- A folder is then reopened from that very descriptor (`openat(fd, ".")`),
  a file through `/proc/self/fd/N` with `O_RDONLY|O_NONBLOCK|O_NOCTTY`,
  never by name, so swapping a name for a link after the look changes
  nothing. Every change is made on that descriptor. A folder's names are
  read 256 at a time, so a folder with a million names is never held in
  memory.
- An entry removed or replaced while the walk looks at it (`ENOENT`,
  `ENOTDIR`) is passed over. Any other error listing, opening or reading an
  entry (a file under a lease, `EACCES`, `EIO`) is a failure, counted with
  its path, and the walk goes on; only an error on the top folder itself
  ends the run, so a share user who keeps making and removing a folder
  cannot stop it.
- Owner and group are checked against the same rule as the page's choices:
  the owner a share user (`pdbedit`, never uid 0) or an ordinary account
  (uid 1000 to 59999, from `getent passwd`, so a host that serves NFS only
  has owners to pick), the group `users` or an ordinary group (gid 1000 to
  59999). Named entries come from names that
  exist on the host (getent). Nothing is ever given to a typed number;
  uid 0 or gid 0 is shown but never given ("has id 0 (root) and can't be
  named in folder permissions"). To take out an entry whose account
  is gone, a revoke may name the number the read shows (digits only, below
  2^32-1), and an existing entry for id 0 may be taken out by "0".

### A change

`model.PermChange`: `owner`, `group`, `ownerCan`, `groupCan`, `othersCan`
(`rw`, `r`, `none`), `newFilesTakeGroup` (bool), `grant`
(`[{kind: user|group, name, can}]`), `revoke` (`[{kind, name}]`),
`defaultGrant`, `defaultRevoke`. Validation refuses an empty change, root,
a name that is not a user name (a number only in a revoke), a level that
is not one of the three, a name twice in one list or both given and taken
out, more than 64 entries.
On a folder `rw` is rwx and `r` is r-x; on a file `rw` is rw plus x where
the file had any x, and never adds x (chmod's `X`). Set-group-ID and the
inherited list apply to folders only; chown clears set-user-ID and
set-group-ID on a file and diskyard never puts them back. The order on one
entry is chown, the access list, the inherited list, chmod. Taking entries
out of the inherited list of a folder that has none writes none (writing
one would make new entries ignore the creator's umask from then on); taking
out the last named entry of one removes it.

- **Check before change.** The preview (`PlanFolderPerms`) works out the
  result from what is on disk and says it in sentences (`ChangeWords`:
  "bob will be able to read and write here.", "Everyone else loses
  access.", "The mode changes from 0755 to 2770.", "New files and folders
  made here will give bob read-only access."). A change carries the `version` the
  page read; a different one is `stale` (409).
- **The folder alone** is all or nothing: when a step fails, everything
  already written is put back and the error says "The old permissions
  were restored.", or says that putting it back failed too; the audit line then
  keeps the folder's before-state in its detail.
- **Everything inside.** The preview counts first (folders, files, hard
  links, skipped, failures) and refuses more than 20,000 entries looked at
  (`PermLimit`, counting what is left alone too, so a tree of millions of
  links costs no more than 20,000 files: about ten system calls an entry,
  about a minute on cold metadata) with a pointer to `chown -R`, `chmod -R`
  and `setfacl -R` in a terminal. It says before it starts that it cannot
  be undone as a whole and can be stopped. The one run slot is taken
  before the folder itself is changed, so a second request is refused
  (`running`, 409) before it changes or audits anything. The folder is
  changed first (as above); its device and inode are kept, and the run
  reopens the path, checks it is still that folder ("was replaced by
  another folder after the change", nothing changed otherwise) and repeats the share
  root, snapshot and filesystem checks. Then each entry inside gets the
  same edits applied to what it has (not a copy of the folder's result). An
  entry whose change fails half way is put back as the folder would be; if
  that fails too it is counted as partly changed (`partly`, also in
  `failed`). If the tree grew past the limit since the preview, the run
  stops there and says how many it looked at and changed. The record
  (`folder-perms.json` beside the state file: path, who, start, progress,
  outcome, the folder's before-state in words, the message) is saved at
  the start, every 20 seconds as entries go and on a timer between them,
  and at the end; one still saying `running` and not updated for two
  minutes reads as `interrupted` (the process that ran it stopped). A
  record that cannot be read or is damaged is an error on
  `GET /api/folders/permissions/run`, and `runError` on the folder's view,
  never "no run". On a server the run goes on after the answer, which
  carries the record; the page reads `GET /api/folders/permissions/run`
  each second and can stop it. The CLI runs it in the foreground; Ctrl-C
  stops it.

### What the shares make of it

`notes`, one sentence each, for each share whose folder holds this one: a
forced user ("connects everyone as alice, so only alice's access
counts"), a forced group, Windows permissions (`acl_xattr`: "both must
allow access"), a public share (the guest gets what
everyone else gets), an NFS export (checked against the numbers each client
sends). `warnings` name people a plain share allows whom the folder does
not let in: "bob is allowed into share docs, but this folder does not let
bob in.", "...the folder /mnt/docs/a on the way does not let bob in.",
"...does not let bob see what is in it.", "alice may write in share docs,
but this folder does not let alice write." They are worked out with the
acl(5) check on every folder from the share's folder down (enter on the
way; enter, read and, for `rw`, write on the target) for each listed user,
with their primary and supplementary groups from getent. Covered: SMB
shares with users listed, without a forced user or group, without Windows
permissions, not public. Silent, rather than wrong, for those, for NFS, for
a listed user the host does not have, and for capabilities or Samba's
`admin users`. When what the check needs cannot be read (a folder on the
way, a user's entry, a group's members) it says so in a sentence ("Couldn't
check whether bob (allowed into share docs) can open this folder:
..."), never no warning.
No health problem is raised: health reads never walk folders, and a getent
per listed user on every health read is not cheap.

### API, roles, CLI, MCP, audit

| Method and path | Body | Result | Role |
|---|---|---|---|
| `GET /api/folders/permissions?path=P` | | `FolderPerms` + `shares`, `notes`, `warnings`, `choices` (`users`, `groups`, and an error for either that could not be read), `run` (the latest run when it was for P), `runError`, `limit` | viewer |
| `POST /api/folders/permissions/preview` | `{path, change, recursive, hardLinks}` | `{before, after, changes, notes, warnings, inside, undo}` | admin |
| `PUT /api/folders/permissions` | `{path, version, change, recursive, hardLinks}` | `{changes, after, run}` | admin |
| `GET /api/folders/permissions/run` | | `{"run": record or null}` | viewer |
| `POST /api/folders/permissions/run/stop` | | 204; `not_found` when none | admin |

Reading follows reading folder names (`GET /api/folders`): any role but a
member. Changes are admin only: a person signed in as admin, an admin API
key, or an app's OAuth token approved to change, as for every other folder
and share change. `choices.users` are the share users (root never);
`choices.groups` are `users` (gid 100) and the groups with gid 1000 to
59999, at most 500, sorted. A failed read is an error, never an empty list.

A viewer sees folder names only. The counts of a run (`folders`, `files`,
`skipped`, `hardLinks`, `failed`, `partly`) go to everyone who may read;
the paths inside (`failures`, `skippedNames`, `hardLinkNames`) only to an
admin. For anyone else `GET /api/folders/permissions`,
`GET /api/folders/permissions/run` and `GET /api/audit` give the lists
empty and the `folder.perms.inside` detail cut before its " Inside: " part
("(file names hidden; admins can see them)"); the MCP tool never names them.

CLI: `diskyard folder perms PATH [--json]` shows them; with `--owner`,
`--group`, `--owner-can`, `--group-can`, `--others-can` (`rw|r|none`),
`--new-files-take-group yes|no`, `--grant NAME:LEVEL` or `@GROUP:LEVEL`,
`--revoke NAME|@GROUP` (both repeatable; a revoke may be a number),
`--default` (the grants and revokes edit the inherited list), `--recursive`,
`--hard-links` (with `--recursive`), `--dry-run`, it changes them. Paths it
could not change or left as they are print quoted (`%q`), so a file name
cannot carry terminal escapes. MCP: `get_folder_permissions {path}`,
read-only, with the run's counts and no file names; no tool changes
permissions, so there is no `hardLinks` parameter.

Audit: `folder.perms` (target the folder, `detail` "before: ...; after:
..." in words, plus "then everything inside (N files and folders)"), `folder.perms.inside` (outcome `ok`,
`partial` or `stopped`, `detail` how far it got, then " Inside: " and the
first paths not changed, hard links and others left as they were, for
admins), `folder.perms.stop`. Activity shows the detail under the line.

### Page, demo, tests

The Files page lists the folders inside the share roots, one level at a
time, each with Permissions; a share's editor links to its folder's from
"File ownership and permissions". The dialog shows the words, picks people
and groups from `choices` (never a typed number; an entry shown by number
is removed by that number), previews each edit, shows the hard-link
checkbox only when the preview found some, lists what will be or was left
as it is and what failed (admins), and during a run shows progress and
Stop; the last run on the folder shows when it opens. Help:
`docs/permissions.md`.

The fake host's `FakeOwners` implements the operations (`PermOps`):
owners, groups, modes and lists are recorded in `owners.json`; the mode is
also set on the real directory with the owner's bits kept open. The demo
seeds plausible permissions (documents: alice and family, bob reads, with
inherited entries; scans: scanner and users, alice reads) and a reset puts
them back and empties documents and scans.

Unit tests cover the codec against the kernel's bytes, the words, the
validation and refusals, the walker's refusals (links, special files, other
filesystems, the limit, a stop), roles, the CLI and the MCP tool;
`test/perms_integration_test.go` checks against getfacl and setfacl on
Debian, Ubuntu and Arch, and the refusals on real links and a tmpfs mounted
inside, and a hard link out of the folder left alone. What only a real
machine shows (a change under the real unit, a share user gaining and
losing access over SMB, a hard link) is in `test/trial.sh`; ZFS with and
without `acltype=posixacl` in `test/snapshot-trial.sh`. NFSv4 ACLs (ZFS's
`acltype=nfsv4`) are not read or written; such a dataset reads as keeping
no POSIX lists.

Known limits, left as they are:

- Taking out the last named entry of the inherited list removes the whole
  list, also its owner, group and other entries if they differed from the
  folder's mode.
- A bind mount of part of the same filesystem inside the folder has the
  same `st_dev`, so the walk goes into it.
- The command line and the service each keep their own run slot: a change
  to everything inside started from a terminal while the service runs one
  is not refused.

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
  found; "Samba is too old to list connections. It needs 4.17 or later."
  when it refuses `--json` (there is no fallback to the text form);
  "Samba isn't running." when it exits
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

## Folders from other servers

Another server's SMB share or NFS export, mounted at a folder here, so that
the folder can be a share's folder, a backup's source, or only watched. The
Storage page has a section for them; `diskyard remote` and the MCP tool
`get_remote_folders` do the same. Help page: `docs/remote-folders.md`.

### What diskyard owns

- **One systemd unit per folder**, `NAME.mount` in `/etc/systemd/system`,
  plus `NAME.automount` for "Connect when first used". NAME is systemd's
  escaping of the folder (`model.EscapeSystemdPath`, the same as
  `systemd-escape --path`, compared with it in `test/integration.sh`), and
  is also the folder's ID in the API (`mnt-photos\x2dnas`; clients encode
  it). Each unit starts `# Generated by diskyard: do not edit.` and is listed
  in diskyard's record. **`/etc/fstab` is never edited.**
- **The record** is `remotes.json` beside the state file (0600, `version`
  1, at most 64 folders): each folder's settings, its credentials file,
  whether diskyard made the folder, and when it was added. A damaged record
  is an error everywhere and the problem `remote:unreadable`, never an empty
  list.
- **The password** of an SMB folder is in `secrets/remote-<16 hex>` beside
  the state file (0600, root), in mount.cifs's `credentials=` form
  (`username=`, `password=`, `domain=`). It never appears on a command line,
  in a unit, a log, an error, the record, an API answer or the audit log. An
  edit keeps it unless a new one is typed; a changed server
  (case-insensitive) needs it typed again, so a password only goes to the
  server it was typed for.
- **Refused**: a folder where something diskyard did not write already is:
  a unit of the same name in `/etc/systemd/system`, `/run/systemd/system`,
  `/run/systemd/transient` or the packaged unit directories (named, with its
  path), a leftover diskyard unit not in the record, or an `/etc/fstab` line
  for the same folder (named with its line number). Mounts made outside
  diskyard (any cifs, smb3, nfs or nfs4 mount in `/proc/self/mountinfo`
  that is not one of diskyard's) are listed read-only as "Set outside
  diskyard".

### Where the folder may be

Inside the share roots, reached without a symlink, and either a new folder
(made root:root 0755, and removed again with the units if diskyard made it)
or an existing empty one. Refused: a non-empty folder, a file, a share root
itself, a folder that is a mount point already, a folder that is, holds or
is inside a share's folder, and one that is, holds or is inside another
folder from another server. The folder may hold only letters, digits,
`. _ + @ -` and single spaces between them, and its unit name must fit in
255 bytes.

### What can be set

No free-form options. Every value passes `model.Remote.Validate` (and
`ValidateRemotePassword`) before it reaches a unit, a credentials file or a
command line:

| Field | Rule |
|---|---|
| server | a host name (dot-separated labels of letters, digits and inner dashes, at most 253) or an IP address; IPv6 for NFS only (SMB by name); no zone, IPv4-mapped, multicast or unspecified address |
| share (SMB) | letters, digits, `$ . _ -` and single inner spaces, at most 80 |
| sub-folder (SMB) | `a/b` of names of letters, digits, `. _ -` and single inner spaces, at most 255, no `.` or `..` |
| export (NFS) | absolute and clean, components of letters, digits and `. _ + @ -`, at most 1024 |
| user (SMB) | `^[A-Za-z0-9][A-Za-z0-9._@+-]{0,103}$` |
| domain (SMB) | optional; letters, digits, dots and dashes, at most 255 |
| password (SMB) | one line, valid UTF-8, no control characters, at most 256 bytes |
| owner, group (SMB) | an existing share user (or `nobody`) and an existing group, never root |
| version | SMB: automatic, 3.1.1, 3.02, 3.0 (never SMB1); NFS: automatic, 4.2, 4.1, 4, 3 |
| switches | read-only, connect when first used, allow running programs |

The mount options are fixed words around those values:

- SMB: `credentials=FILE,uid=N,forceuid,gid=N,forcegid,file_mode=0664,dir_mode=0775`.
  Every file appears to belong to the chosen user and group here; the other
  server still decides what its account may do.
- `vers=V` when a version is chosen; `ro` or `rw`.
- Always `nosuid,nodev`, and `noexec` unless "Allow running programs" is
  on. Its warning says that anyone here who can reach the folder can then
  run what is there, and whoever can write on the other server could put
  it there.
- SMB `soft` (mount.cifs's default: a call fails instead of hanging). NFS
  `hard` when read-write, since nfs(5) warns that `soft` can lose writes
  silently, and `soft` when read-only; both `timeo=150,retrans=3` (15
  seconds, growing, three tries before the server counts as not
  responding).
- `_netdev,nofail`, and `TimeoutSec=20s` on the unit: one attempt is
  bounded, and a server that is off neither holds up nor fails the boot
  (`WantedBy=remote-fs.target`, which only wants it). An on-demand folder's
  automount unit is the enabled one; its mount unit has no `[Install]`.

### Making a change

Add, change, connect and remove are the same steps, in `internal/system`:

1. Check the folder and the units in the way (above), and that the mount
   helper is installed: `mount.cifs` from `cifs-utils`, `mount.nfs` from
   `nfs-common` (Debian, Ubuntu, Proxmox VE) or `nfs-utils` (Arch). The page
   names the package and the install command for this distribution.
2. Write the units (and make the folder), `systemctl daemon-reload`,
   `systemctl enable` and `start -- NAME.mount` (or `.automount`).
3. Read `/proc/self/mountinfo` back: the folder must now be a cifs or nfs
   mount of the expected source, or an autofs point for an on-demand one.
4. On failure, stop and disable the units, remove them, the credentials
   file and the folder if it was made, reload, and say why in a sentence:
   the last lines of the unit's journal, scrubbed, plus a plain hint for
   the common causes (user or password refused, no such share, server not
   reachable, export refused, helper missing). A failed change puts the old
   units back and starts them again.
5. Remove stops (unmounts) first. It is refused while a share's folder or a
   backup's source is on the folder, naming them and anyone connected to
   those shares now; an unmount that fails because files are open says so.

Every command is checked by `system.CheckRemoteCommand`: only
`systemctl daemon-reload`, `systemctl start|stop|enable|disable -- UNIT...`
and `journalctl --unit UNIT --since @T --lines 8 --no-pager --quiet
--output cat`, for a remote folder's own unit names. diskyard never runs
`mount` itself; systemd does, from the unit.

### The helper unit

The web service cannot write `/etc/systemd/system` (it is sandboxed), so it
uses **`diskyard-remote@ID.service`**, as volumes use `diskyard-volume@`.
It writes the credentials file itself, then `<state>/remote/ID.json`
(`{"op", "old", "new"}`, never a password), and runs `systemctl start --
diskyard-remote@ID.service`, which blocks until `diskyard remote do ID` has
taken the request (deleting it), checked it as a client's input and against
the record (a change or removal must name a folder in the record; a
credentials file must be diskyard's own under `secrets/`), made the change
and left `ID.result.json`. The command line and stdio MCP make the change
in their own process.

- The unit has no mount namespace on purpose (no `ProtectSystem`,
  `PrivateTmp`, `PrivateDevices`, `ProtectKernel*`): the units it writes and
  the folder it makes must be the host's. It mounts nothing itself, so it
  needs no `CAP_SYS_ADMIN` and no network: `NoNewPrivileges`,
  `CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_DAC_OVERRIDE
  CAP_DAC_READ_SEARCH`, `DevicePolicy=closed`,
  `SystemCallFilter=@system-service`, `RestrictAddressFamilies=AF_UNIX`
  (for systemctl and journalctl), `IPAddressDeny=any`, `RestrictNamespaces`,
  `MemoryDenyWriteExecute`, `TimeoutStartSec=3min`.
- `diskyard.service` needs nothing new: it reads `/proc/self/mountinfo` and
  `statfs` (its namespace receives the host's mounts) and writes the
  credentials file in its own state directory.
- Without the unit, the section says so and gives the commands; `diskyard
  remote` still works. A refused start is `503 start_failed`.

### Seeing them

`GET /api/remotes` gives each folder with its settings, `source`
(`//server/share[/sub]`, `server:/export`, `[v6]:/export`), its units,
`state`, `problem` (one sentence), size, used and free (from `statfs`, at
most 3 seconds and one at a time per folder, so a server that hangs cannot
hang the page), the shares on it, `secrets: {"password": bool}` and
`madeFolder`; then `outside`, `tools`, `helper`, the owner and group
choices, the versions and `checkedAt`. A look is reused for 30 seconds
(`refresh=1` looks again); the monitor looks every minute while there are
any.

- `state`: `connected`; `waiting` (on demand, not used yet); `down`;
  `not-answering` (mounted, but `statfs` timed out); `other` (something
  else is mounted there).
- **Problems** (source `remotes`, prefix `remote:`): `remote:ID:down`
  (degraded) for a folder that is not connected, not answering or covered;
  for a folder that shares are on, `remote:ID:shares-down` instead (failed:
  those shares cannot be reached). `remote:unreadable` when the record
  cannot be read. They are alerts like any other.
- The Storage page shows a notice at the top while any is not connected,
  and the Shares page says "On FOLDER from SERVER, which isn't connected."
  under a share whose folder is on one.

### Shares on a folder from another server

- **SMB** is allowed, with a warning in the editor and on save: every file
  travels twice over the network, and the share cannot be reached while the
  other server is off.
- **NFS is refused** for both kinds. An SMB mount: the kernel's NFS server
  cannot export cifs. An NFS mount: exports(5) needs an explicit `fsid=`
  (or `reexport=`) to export a filesystem without a stable UUID, which
  diskyard does not write, and clients' file handles and locks do not
  survive a restart of either server. The refusal says to let NFS clients
  mount the other server directly.
- A share whose folder holds a remote folder is warned that NFS clients of
  the share see it as an empty folder.

### API, command line, MCP, roles, audit

| Route | Body | Answer |
|---|---|---|
| `GET /api/remotes[?refresh=1]` | | the view above |
| `POST /api/remotes` | settings and `password` | 201, the folder |
| `PUT /api/remotes/{id}` | settings; `password` only to replace it | 200, the folder |
| `POST /api/remotes/{id}/connect` | | 200, the folder |
| `DELETE /api/remotes/{id}` | | 204 |

- Reading follows the Storage page. Changes are admin only; an app's OAuth
  token is refused for them, as for page settings ("An app's token
  can't change remote folders."); an admin API key may. `features.remotes` is true. Errors: 422
  (with the hint), 404, 409 in use, 503 `start_failed`.
- `diskyard remote list|add|set|rm|check|connect`: `add FOLDER --smb
  //SERVER/SHARE[/SUB] --user U --owner U --group G` or `--nfs
  SERVER:/EXPORT`, with `--read-only`, `--on-demand`, `--allow-exec` and
  `--version`. The password is asked for, or read as one line from stdin,
  never an argument (`set --password` reads a new one). `check` looks again
  and exits 1 when any is not connected. `remote do ID` is the helper's.
- MCP: `get_remote_folders` (read-only, `refresh`).
- Audit: `remote.add`, `remote.change`, `remote.connect`, `remote.remove`,
  with the folder and its source as the target, never a secret.

### Demo and the fake host

- The demo seeds two folders: `//oldnas.example.com/Photos` at
  `/mnt/old-nas-photos`, connected, and
  `offline-archive.example.com:/export/archive` at `/mnt/archive-server`,
  down. Every change is refused: "This demo connects to no other server."
- On the fake host `FakeRemotes` plays systemd and the mount table from
  `remote-mounts.json`: a server whose first label is `offline` cannot be
  reached, an SMB password containing `wrong` is refused, a share called
  `missing` does not exist, an NFS export containing `denied` is refused.

### Proof

Unit tests: the escaping against systemd's own rules, golden units, every
validation and refusal, the mountinfo reader with escaped and awkward
lines, rollback, the helper's checks, roles, the command line, and no
password anywhere it should not be. `test/integration.sh` compares the
escaping with `systemd-escape` and runs `systemd-analyze verify` on
generated units. Browser recipes: `features/remote-folders.md`. What only a
real machine shows (a real mount, the sandbox, a server going away):
`test/remote-trial.sh`.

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
  ("Dropped N older alerts that couldn't be delivered."). The error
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
  - `gotify`: `url_file` holds the server (e.g.
    `https://gotify.example.com`); one POST to `<url>/message` (the URL's
    query kept) of `{"title", "message", "priority"}`, the application token
    from `token_file` in `X-Gotify-Key`. `token_file` may be left out when
    the URL ends in `?token=...`; with neither, nothing is sent. Priority 8
    when anything is new, 5 for reminders and the test, 2 when only
    resolved or a note. Body cut at 16,000 bytes (Gotify states no limit).
  - `pushover`: no URL file; one form POST to
    `https://api.pushover.net/1/messages.json` of `token` (from
    `token_file`), `user` (the user or group key, from `user_file`),
    `title` (at most 250 characters), `message` (at most 1024 characters,
    cut at a line with "…more in diskyard.") and `priority` 1 when anything
    is new (bypasses quiet hours), 0 for reminders and the test, -1 when only
    resolved or a note.
  - `telegram`: no URL file; `token_file` holds the bot token (checked as
    digits, a colon, then letters, digits, `-` or `_`, because it is part of
    the URL path) and `chat_id` the chat (its number, negative for a group,
    or `@channelname`; not a secret). POST
    `https://api.telegram.org/bot<token>/sendMessage` of `{"chat_id",
    "text", "link_preview_options": {"is_disabled": true}}`, plain text (no
    `parse_mode`, so nothing in a sentence is markup), split at line
    boundaries into messages of at most 4096 characters (UTF-16 length).
  - `apprise`: `url_file` holds an Apprise API server; one POST to
    `<url>/notify/<key>` (a saved configuration) or, without `key`, to
    `<url>/notify` (the server's `APPRISE_STATELESS_URLS`), of `{"title",
    "body", "type", "tag"}`. `type` is `warning` when anything is new or
    still there, `success` when only resolved, `info` for the test and
    notes. `tag` is sent only when set: without it Apprise notifies only the
    saved URLs that have no tag, `all` notifies every one.
  - Which fields a format takes is checked by `Validate`: a field the format
    does not use is refused rather than ignored. Every token is read at each
    send under the same rule as `url_file`, must be printable ASCII with no
    spaces, and is scrubbed from every error, as are the URL and any URL
    built from it.

  ```json
  "webhooks": [
    {"name": "gotify",   "format": "gotify",   "url_file": "/etc/diskyard/gotify.url",
     "token_file": "/etc/diskyard/gotify.token"},
    {"name": "pushover", "format": "pushover", "token_file": "/etc/diskyard/pushover.token",
     "user_file": "/etc/diskyard/pushover.user"},
    {"name": "telegram", "format": "telegram", "token_file": "/etc/diskyard/telegram.token",
     "chat_id": "-1001234567890"},
    {"name": "apprise",  "format": "apprise",  "url_file": "/etc/diskyard/apprise.url",
     "key": "nas-alerts", "tag": "admin"}
  ]
  ```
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
`Disks and pools: "diskyard storage". Backups: "diskyard backups".`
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
- `storage:too-many-pools`;
- the disk health reader, once, never per disk: `storage:smart-reader:not-installed`,
  `:start-failed`, `:stale`, `:bad-report` (see "Disk health through a
  helper unit").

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
  or `mcp`): one check 60 seconds after start, then every 5 minutes. Since
  Web Push it runs with or without an alerts block, so a browser with
  notifications on hears of problems when nothing else is configured; it
  returns at once only when there is no alerts block and push is off (demo).
  Without an alerts block no Notifier is built, nothing is queued for any
  destination (`outbox` stays empty) and the "alerts enabled" start-up line
  is not logged; `alerts.json` is still kept, so raising stays damped. A check gathers problems from:
  storage `alerts`; backup `Problems()` once every configured backup has been
  checked; file services (`service:samba:stopped`, `service:nfs:stopped`:
  installed, used by at least one share, not active); generated files out of
  sync (`files:drift`); what exportfs refuses in exports files a person wrote
  (`files:exports:...`, see Operations); the Samba include line missing while SMB shares exist
  (`samba:include-missing`). Then `alert.Evaluate`, `Notifier.Flush`, and the
  state saved to `alerts.json` beside the state file (0600) every cycle.
- **A failed read resolves nothing.** Each source owns key prefixes (storage:
  `disk:`, `pool:`, `storage:`; backups: `backup:`; remotes: `remote:`;
  services: `service:`; files: `files:`, `samba:`). A source that could not be read (the storage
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
  running the loop (`""` and null elsewhere). `pushSubscriptions` counts the
  browsers with notifications on (see "Web Push"). `configured` is whether
  there is an alerts block. With no alerts block and no browser subscribed,
  `current` is what the sources report now, with `since` null; with a
  browser subscribed it comes from `alerts.json` as above, because alerts
  are being sent. `POST /api/alerts/test` (session) sends the test message to
  every destination and every subscribed browser and returns `{"results":
  [{destination, label?, ok, error?}]}`, a browser as destination
  `push:<id>` with its label; it is in the audit log as `alerts.test`
  (target: the failed destinations; outcome `ok`, `failed`, or `invalid`
  with no alerts block and no browser, which is a 422: "Alerts aren't
  set up. Add a destination on the Alerts page or turn on notifications."). It does not take the
  change lock: it changes nothing on the host and may take a minute.
- **Command line.** `diskyard alerts [--json]` shows the same as the GET;
  `diskyard alerts test [--json]` loads the config and sends from the CLI
  process, printing one line per destination and exiting 1 when any failed.
- **MCP.** `get_alerts`, read-only. Nothing sends, tests or silences alerts
  over MCP.
- **Demo.** Never configured and never sends: the demo config has no alerts
  block, push is off (`App.PushOff`), the loop is not started, `alerts test` is refused, and a test
  asserts that the demo process builds no Notifier (`app.NotifiersMade`), so
  it can make no outbound request. `GET /api/alerts` lists the demo's
  problems as they stand: `disk:WD-DEMO0003:reallocated` and, once the
  backups have been checked, `backup:local:stale`.
- **Sandbox.** `packaging/diskyard.service` allows `AF_INET` and `AF_INET6`
  and sets no `IPAddressDeny`/`IPAddressAllow`, so outbound HTTPS and SMTP are
  allowed. `ProtectHome=yes` hides `/root` and `/home`: `url_file` and
  `password_file` must live elsewhere, such as `/etc/diskyard`. `alerts.json`
  is in the state directory, which is writable.

## Round 6: folders, a read-only role and a recycle bin

### API additions

| Method and path | Body | Result | Viewer |
|---|---|---|---|
| `GET /api/session` | | adds `"role": "admin"`, `"viewer"`, or `""` when not signed in; `features.folders: true` | yes |
| `GET /api/folders?path=P` | | `{"path", "roots", "isRoot", "entries": [{"name", "link"}], "truncated", "owner": {"owner", "group", "mode"} or null}` | yes |
| `POST /api/folders` | `{"path", "group"?, "mode"?}` | 204 | no |
| `PUT /api/folders` | `{"path", "group"?, "mode"?}` | 204 | no |

Errors may carry `detail`. The only one so far: a share (create, update or
preview) whose folder does not exist is `invalid`, "Share "x": the folder
/mnt/new doesn't exist. Create it first.", with `"detail": {"missingFolder":
"/mnt/new"}`, which the UI can offer to create with `POST /api/folders`.
Other errors have no `detail` key.

### Folders

A share's folder had to exist already, with the right owner. Now diskyard can
list, create and set the permissions of folders, and nothing more: it never
creates parents, never recurses (but see "Folder permissions"), never deletes.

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
  folders back to 0755 and forgets the recorded groups, then records the sample permissions ("Folder permissions").

### Roles

- `admin` and `viewer`, and for API keys only `monitor` (see
  "Monitoring"). The admin password always gives admin. Single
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
  `POST /api/preview`, `POST /api/logout`, `POST /api/backups/check`, and
  (Web Push) `POST /api/push/subscriptions` and `DELETE
  /api/push/subscriptions/{id}`, which change no share or host but only
  whether their own browser is notified, and (OAuth) `POST
  /api/oauth/requests/{id}/approve`, `.../deny` and `DELETE
  /api/oauth/grants/{id}`, where a viewer can give an app no more than
  viewer and revoke only what they approved. Anything
  else, routes added later included, is 403 `forbidden`, "This account is
  read-only.", logged in the audit log as action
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

### Recycle bin (SMB)

One field on a share's `smb`, off by default: `recycleBin`. A state saved
before it loads with it off and renders byte for byte as before (tested
against the output of the round-5 binary).

- **Rendered**: `vfs objects = recycle`, with
  `recycle:repository = .recycle/%U`, `recycle:keeptree = yes`,
  `recycle:versions = yes`, `recycle:touch = yes`, `recycle:directory_mode =
  0770`. Nothing empties it: it grows until someone deletes from it on the
  host. It is allowed with any access mode. A share without it gets no
  `vfs objects` line.
- **Module.** testparm accepts `vfs objects` naming a module that is not
  installed, and smbd then refuses the share when a client connects. So
  before a share with the recycle bin is saved or previewed, `recycle.so` is
  looked for in `/usr/lib/*/samba/vfs` (Debian, Ubuntu multiarch),
  `/usr/lib/samba/vfs` (Arch) and `/usr/lib64/samba/vfs`; if it is missing
  the share is refused, naming the module, the directories checked (or that
  no Samba module directory was found) and advice that fits the host, from
  the ID and ID_LIKE words of `/etc/os-release` (read through the host-file
  layer, so tests and dev mode use the fake root). Debian family (`debian`
  or `ubuntu`): install samba-vfs-modules, or reinstall samba on releases
  where the modules moved into it. Arch (`arch`): "Reinstall Samba (pacman
  -S samba)."
  Anything else, or no os-release: "Reinstall Samba, or check that its
  package includes them." Only
  the Debian advice names apt. On the fake host the module counts as
  present.
- **Unknown settings in the state file.** The state file is decoded
  strictly: an unknown field is damage and loading fails. (Builds between
  Time Machine's removal and its return dropped `timeMachine` and
  `timeMachineMaxGB` on load; they are fields again, see "Time Machine
  (beta)".)
- CLI: `--recycle-bin` (takes `=false`). MCP schema: `recycleBin`.
- `test/integration_test.go` checks that real Samba on each distribution
  accepts a recycle bin share beside ordinary ones, and that `testparm -s`
  shows it with its recycle options and one `vfs objects` line.

## Restoring from a snapshot

An admin browses a snapshot of a share (see "Round 8: datasets, limits and
snapshots") and copies one file or folder back into the live share, at the
same place. Nothing in the share is ever replaced, merged into or removed.

- **No rollback.** diskyard does not roll a share back to a snapshot
  (`zfs rollback`, or swapping a Btrfs subvolume). It throws away every
  change since, for every user, cannot be undone, and on ZFS also destroys
  every newer snapshot. A restore of the top folder is refused for the same
  reason: "Choose a file or folder in the snapshot to restore. A whole
  share can't be rolled back."
- **Browsing.** `GET /api/shares/{name}/snapshots/{snapshot}/files?path=`
  lists one folder of the snapshot's files (`.zfs/snapshot/NAME` or
  `.snapshots/NAME` in the share's folder): name, kind (folder, file, link,
  other), size, modified time, a link's target and whether it can be
  restored (not "other" kinds, such as devices and sockets, nor names that
  are not UTF-8). Folders first, then names in case-insensitive order; at
  most 1000 entries (`total` says how many there are, `more` that there
  were more than 200 000 to count). Snapshots are read-only, so the page
  says so once rather than per row.
- **Admin only, browsing too.** Viewers see folder names in the folder
  picker but never file names, and a snapshot is a share's files. So both
  GETs (`.../files` and `GET /api/shares/{name}/restore`) are in
  `adminGETs`, and the restore is an admin change like any other. The page
  shows Browse only to admins.
- **Paths.** `path` is relative to the snapshot's top: no NUL, no leading
  `/`, no empty, `.` or `..` component, no component over 255 bytes. The
  snapshot's own folder (`.zfs`, `.snapshots`) and diskyard's private copy
  folders are refused at the top. Both the snapshot folder and the
  destination folder are opened one component at a time from `/` with
  `O_NOFOLLOW|O_DIRECTORY`, so a symbolic link anywhere on either path is
  refused ("... is a symbolic link, which isn't followed.").
  What is restored may itself be a link: it is copied as a link.
- **Where it goes.** The same folder in the share, which must still exist
  ("Restore the folder instead of ..." when it does not). Under its own
  name when that is free; otherwise beside it as `NAME (from YYYY-MM-DD
  HH-MM).EXT`, in the server's time zone, with `, 2`, `, 3` up to 99 when
  that is taken too. The extension is kept when the name has a dot that is
  not its first character and the extension is at most 10 characters
  without spaces. No character in it is invalid on Windows, and it is cut
  to 255 bytes on a UTF-8 boundary.
- **The copy.** `cp -a --preserve=xattr --reflink=auto
  --no-target-directory -- /proc/self/fd/3/NAME /proc/self/fd/4/NAME`, run
  by absolute path from the allowlist with no shell. Descriptor 3 is the
  opened snapshot folder and 4 a private folder `.diskyard-restore-<12
  letters>` (mode 0700) that diskyard makes inside the destination folder,
  so cp never sees a path a client could swap. `-a` keeps owner, group,
  mode, times and links as links; `--preserve=xattr` makes a failure to
  copy an extended attribute an error, where plain `-a` drops
  `security.NTACL` (the Windows ACL Samba keeps) without a word when it
  cannot set it. `--reflink=auto` shares blocks on Btrfs and copies
  elsewhere. `-T` and the empty private folder matter: cp onto an existing
  folder merges into it, and cp onto a planted link follows it. GNU cp 9.1
  (Debian 12), 9.4 (Ubuntu 24.04), 9.5 (Ubuntu 25.10), 9.7 (Debian 13,
  Ubuntu 26.04) and 9.12 (Arch) behave the same, with names that start with
  a dash or hold a newline; uutils cp 0.10 (shipped but not the default on
  Ubuntu 26.04) also fails on the attribute it cannot set.
- **Into place.** The copy is moved from the private folder to its name
  with `renameat2(RENAME_NOREPLACE)`; when the name was taken meanwhile,
  the next name is tried. Where the filesystem does not support it (ZFS
  before 2.2), a file or link is placed with `linkat` (which never
  replaces) then unlinked from the private folder, and a folder with
  `renameat` after checking the name is free: the one thing that could be
  replaced is an empty folder made in that instant. Then the private folder
  is removed; on failure the partial copy goes with it.
- **Room.** Before copying, diskyard adds up the allocated size of what is
  restored (without following links) and compares it with the free space
  of the destination's filesystem, and with the share's limit less what it
  uses. Short of room it refuses in words: "Films needs about 4.2 GB, and
  media has only 1.1 GB free. Make room first, or restore something
  smaller." On Btrfs there is no check: the copy shares its blocks with
  the snapshot.
- **Where it runs.** A copy can take hours, and the web service is
  sandboxed and may restart, so it never makes one. It writes the request
  to `<state>/snapshots/<share>/restore/request.json` and starts
  `diskyard-restore@<share>.service` with `systemctl start --no-block`.
  This is a unit of its own rather than `diskyard-volume@`, which the web
  service waits for (two minutes at most) and which needs no xattr or
  ownership capabilities. The restore unit is keyed by share like
  `diskyard-snapshot@`, so starting it again while it runs does nothing.
  It has no mount namespace (a ZFS snapshot is mounted when it
  is opened, and that mount must be the host's), and the capabilities a
  faithful copy needs: `CAP_SYS_ADMIN` (for `security.*` attributes),
  `CAP_CHOWN`, `CAP_FOWNER`, `CAP_FSETID` and `CAP_DAC_*`. The command line
  (`diskyard snapshot restore`), the stdio MCP server and the fake host
  copy in their own process.
- **One at a time.** The run holds the share's restore lock
  (`<state>/snapshots/<share>/restore/lock`). A second restore is refused
  while one runs ("A restore into media is already running. Wait for it
  to finish."), and so is deleting the snapshot it reads
  from. A scheduled prune does not wait for it: the restore then fails and
  removes its partial copy. A record that says running while nobody holds
  the lock reads as failed after a minute; the next restore removes the
  private folder a killed one left.
- **The record.** `restore.json` keeps the share's latest restore: share,
  snapshot, when it was taken, path, kind, the folder it went into, the
  name it was given, bytes, who asked, the unit, start and end, outcome
  (running, ok, failed) and a sentence: "Restored report.docx to
  Projects." or "Restored report.docx to Projects as report (from
  2026-03-01 02-00).docx, next to the existing one." The page reads it
  through `GET /api/shares/{name}/restore`, so a reload shows the same
  restore running, then how it ended.
- **Audit.** `snapshot.restore`, target `share@snapshot:path -> placed`
  (placed is the path in the share it was given), by the admin who asked,
  when it ends; a refusal is audited at once.
- **Page.** Each snapshot row has Browse. Browsing replaces the list with
  breadcrumbs back (All snapshots, the share, its folders) and "As it was
  3 days ago, on 9 Dec 2026, 02:00. Read-only." Each row has Restore,
  confirmed with one sentence ("The copy from 1 March 02:00 goes into
  Projects. Restoring never replaces existing files."). While it runs
  the row says Restoring and the other Restore buttons are off; the result
  comes as a message.
- **CLI and MCP.** `diskyard snapshot ls SHARE SNAPSHOT [PATH] [--json]`,
  `diskyard snapshot restore SHARE SNAPSHOT PATH` (with `--` before a path
  that starts with a dash) and `diskyard snapshot restore-run SHARE` (what
  the unit runs). MCP has `restore_from_snapshot` as a change tool, offered
  only with allow-changes. There is no MCP tool that lists a snapshot's
  files, because no MCP tool shows file names anywhere else.
- **Demo.** The demo's media and archive shares hold a few pretend files,
  and every pretend snapshot holds them as they were: some deleted since,
  some changed. A restore copies within the demo's own folder, in the
  background, and at most 20 per share until the next reset, which puts
  the files back as they were.

## Restoring from a backup

An admin browses a snapshot of a restic backup and gets one file or folder
back into a share, where it came from or into a folder they choose. As with
a snapshot, nothing in the share is ever replaced, merged into or removed.

- **Which backups.** Every restic backup in force (`a.backups()`: the config
  file's and the page's, the config file winning by name), whether diskyard
  runs it or only watches it. Borg, Kopia and Proxmox Backup Server are
  refused in words that name the tool's own command ("local is a Borg
  backup, and only restic backups can be restored here. Use borg
  extract ..."); their cards say so and link to Help ("Restoring from
  Borg"). A whole backup (`/`) is refused like a whole share.
- **Browsing.** `GET /api/backups/{name}/snapshots` lists the snapshots
  (time, host, paths, tags, short id) and the latest restore.
  `GET /api/backups/{name}/snapshots/{snapshot}/files?path=` lists one
  folder with `restic ls --json` (not recursive), read one line at a time:
  folders first, at most 1000 entries, and the folder the path is in now
  when a share holds it and it is there (`original`), else null. A name
  that is not UTF-8 is shown with U+FFFD and can only be restored with its
  folder. Both run in the web service through the runner's `RunEnv`: three
  minutes at most, output bounded. Both GETs and
  `GET /api/backups/{name}/restore` are in `adminGETs`; viewers see no
  button. `snapshot` is a restic id (8 to 64 lower-case hex digits) or
  `latest`, which a restore resolves to the newest snapshot's id first.
- **What reaches restic.** Three argument shapes and no others
  (`CheckResticFilesArgs` refuses anything else before anything runs):
  `--repo REPO --no-lock --json snapshots`; `--repo REPO --no-lock --json
  ls [--recursive] -- ID DIR`; and `--repo REPO --no-lock --json restore
  --target /proc/self/fd/3/restored --include=PATTERN -- ID`. REPO is the
  backup's repository as configured, never empty, never starting with `-`
  and without control characters; ID is hex as above; DIR and the
  restored path are absolute and clean, without NUL, at most 4096 bytes,
  each name at most 255 bytes (any other byte, a newline included, is
  allowed: each is one argument); PATTERN is the path with restic's glob
  characters (`* ? [ ] \`) escaped byte by byte. `--no-lock` because these
  only read, and a lock fails on append-only or no-delete keys. The
  password and the rest of the environment come from the backup's env file
  as for its status check; the refusal error does not repeat the
  arguments, and every message from restic has each env-file value
  redacted before it reaches the record, the page or the audit log. Nothing
  secret is ever an argument.
- **Where it goes.** By default the folder it came from, when a share holds
  that folder and it is there now (reached without a link); otherwise the
  page asks for a folder (the folder picker, which can make one), and the
  API refuses ("... is no longer in a share. Choose a folder in a share to
  restore ... to."). A chosen folder must be absolute and clean, under the
  share roots, inside or equal to a share's folder, and not inside a
  snapshot folder or a private copy folder. Under its own name when free;
  otherwise beside it as `NAME (from backup YYYY-MM-DD HH-MM).EXT` (the
  snapshot's time, in the server's time zone), with the snapshot restore's
  numbering, extension and length rules.
- **The restore.** restic restores into `restored`, a folder diskyard makes
  inside a private folder `.diskyard-restore-<12 letters>` (mode 0700) in
  the destination folder, passed to restic as descriptor 3. Not
  `/proc/self/fd/3` itself: restic 0.17 and later tries to remove a target
  that is a link. What it restored is then found below `restored` one
  component at a time with `O_NOFOLLOW` and put in place with the snapshot
  restore's no-replace rename (`viaStaging`); a link in the backup is
  restored as a link, never followed. restic keeps owner, mode, times and
  extended attributes. The private folder is then removed; on failure, or
  when stopped, it goes with everything in it.
- **Room.** First a recursive `ls` of what is restored adds up its sizes;
  when the destination's filesystem, or the share's limit less what it
  uses, has less room the restore fails in words before restic restores
  anything, as the snapshot restore does.
- **Where it runs.** A restore can take hours, so the web service never
  runs one. It writes the request to
  `<state>/backup/<name>/restore-files/request.json` and starts
  `diskyard-backup-restore@<name>.service` with `systemctl start
  --no-block`, which runs `diskyard backup restore-run NAME`. The unit has
  no filesystem sandbox (it writes into any share), `NoNewPrivileges`,
  idle I/O and `KillMode=mixed`. When it is not installed the page says so
  and gives the command to run as root instead (`diskyard backup restore
  NAME ID PATH --to FOLDER`). The command line and stdio MCP restore in
  their own process; the fake host in a goroutine.
- **One at a time, and stopping.** The run holds
  `<state>/backup/<name>/restore-files/lock`; a second restore from the
  same backup is refused while it runs ("A restore from offsite is already
  running. Wait for it, or stop it."). `POST
  .../restore/stop` writes who asked to `stop.json` and stops the unit
  (`systemctl stop --no-block`; restic gets SIGTERM) or cancels the
  goroutine; the private folder is removed and the record says "NAME
  stopped the restore. Nothing was restored." A run that was killed outright leaves its private folder named in
  the record, and the next restore from that backup removes it first.
- **The record.** `restore.json` in the same folder: backup, snapshot and
  short id, when it was taken, path, kind, where it went, share, the name
  it was given, bytes, progress (restic's `--json` status, saved every two
  seconds; the page polls while it runs), who asked, the unit, start and
  end, outcome and a sentence ("Restored Notes.txt to /mnt/media as Notes
  (from backup 2026-01-08 20-00).txt, next to the existing one."). A record
  that says running while nobody holds the lock reads as failed after a
  minute.
- **Audit.** `backup.restore`, target `name@shortid:path -> placed` (the
  folder when it did not get that far), when it ends; a refusal at once.
  `backup.restore.stop` for a stop.
- **CLI and MCP.** `diskyard backup ls NAME [SNAPSHOT [PATH]] [--json]`
  (snapshots, then one folder; names with odd bytes quoted), `diskyard
  backup restore NAME SNAPSHOT PATH [--to FOLDER]` and `diskyard backup
  restore-run NAME` (what the unit runs). MCP has `restore_from_backup` as
  a change tool, offered only with allow-changes, and no tool that lists a
  backup's files, as for snapshots.
- **Demo.** The demo's offsite backup holds a pretend tree (documents, a
  name with a newline, 40 photos). A restore runs in the background at a
  pace slow enough to stop, at most 20 per backup until the next reset,
  which empties what was restored.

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
  case. `role`: `viewer` (the default), `admin`, or `monitor` (reads only
  `/api/health` and `/metrics`; see "Monitoring"). A `keys.json` holding a
  monitor key is refused as damaged by a diskyard older than this change. `prefix`: the first 10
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
| `POST /api/keys` | `{"name", "role"}` (`role` is `viewer`, `admin` or `monitor`; empty means viewer) | 201 `{"key": "dy_...", "entry": {...as listed}}` | admin session |
| `DELETE /api/keys/{id}` | | 204; 404 `not_found` for no such key | admin session |
| `GET /api/session` | | adds `features.keys` (false in demo mode); a request with a key is `authenticated` with the key's role | anyone |

- **Bearer keys.** Every `/api` route that needs a session also takes
  `Authorization: Bearer <key>`, and the key's role applies exactly as a
  session's does (`requireSession`, the one place). An OAuth access token
  (`dya_`) goes the same way; see "OAuth for MCP clients" for what differs. A viewer key is refused
  with "This key is read-only." Only the `Bearer` scheme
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
  whatever cookie is beside it ("Sign in to the web UI as an admin to
  manage API keys."), and to a viewer session ("Only an
  admin can see and manage API keys."). So a leaked admin key cannot mint a
  key that outlives its revocation. The refusals are audited as `request`
  `forbidden`, like a viewer's. `GET /api/keys` is the one GET a viewer may
  not call: the list says which automation exists.
- **`POST /api/logout`** with a viewer or admin key answers 204 and does
  nothing: there is no session to end. A monitor key gets 403 there, as on
  every route but its two.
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
  keys aren't available in the demo."), every bearer header is 401 without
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
  2025-03-26, 2025-06-18, 2025-11-25), else 400; the tools behave the same
  in all four.
- **Transport factored, not copied.** `mcp.HandleMessage` answers one whole
  message with the same code that answers a stdio line (`handleLine`), so the
  rules for ids, notifications and errors are one set. `internal/web` builds
  an `mcp.Server` per request with the same tools.
- **Auth.** A bearer key or an OAuth access token; a session cookie is not
  accepted, since `/mcp` is for programs. No key is 401 with
  `WWW-Authenticate: Bearer` (with `resource_metadata` when OAuth is on) and
  says how to make one. A key that matches nothing goes through the same throttle and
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
  `demo-reset` (and `oauth`, see "OAuth for MCP clients", whose tokens have
  actor `oauth:<client name> (<grant id>) for <approver>`).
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

## OAuth for MCP clients

An MCP client that supports OAuth can be pointed at `https://shares.example.com/mcp`
and needs nothing pasted in: it registers itself, opens a browser, a person
signs in to diskyard and approves it, and the client gets its own token.
API keys are unchanged and still work everywhere they did.

diskyard is its own small authorization server. It does not hand the client
on to the single sign-on provider: the person proves who they are with the
web UI's own session (password or single sign-on, whichever they use), and
the approval page is part of the UI. That keeps one model of who may do what
(the roles), works with password-only installs, and needs nothing from the
provider beyond what sign-in already uses.

Written against the MCP authorization specification 2026-07-28 (and
checked against 2025-11-25, the one before), which builds on OAuth 2.1
(draft-ietf-oauth-v2-1), RFC 9728 (protected resource metadata), RFC 8414
(authorization server metadata), RFC 7591 (dynamic client registration),
RFC 8707 (resource indicators), RFC 7636 (PKCE), RFC 9207 (`iss` in the
authorization response) and OAuth Client ID Metadata Documents
(draft-ietf-oauth-client-id-metadata-document).

### When it is on

- **`public_url`** in the config: the address people and clients use, such
  as `https://shares.example.com` or `https://example.com/diskyard`. It must
  be `https` (or `http` to `127.0.0.1`, `[::1]` or `localhost`), with no
  query, fragment or credentials, and a plain path without `.` or `..`
  segments; the scheme and host are lower-cased and a trailing slash is
  dropped. Without it, the base of `oidc.redirect_url` (that URL without
  `/api/oidc/callback`) is used, since single sign-on already had to know
  the public address. With neither, OAuth is off. diskyard cannot work the
  address out from a request: behind a proxy, `Host` and the scheme are
  whatever the proxy sends, and tokens and metadata must name one fixed
  address.
- `GET /api/session` has `features.oauth`: true when it is on, so the UI
  offers the approval page and the connected-apps list.
- **Off** means every route below is 404 (any method), `features.oauth` is
  false, a 401 carries a plain `WWW-Authenticate:
  Bearer realm="diskyard"`, and a `dya_` bearer token is refused like any
  key that matches nothing. `serve` logs which it is at start: "OAuth for MCP
  clients enabled: the MCP endpoint is https://shares.example.com/mcp", or
  "... is off: set public_url ...".
- **Demo**: always off, whatever the config says.
- **Dev mode** (`--dev`): when the config sets no `public_url`, it is the
  listen address (`http://127.0.0.1:8482` for the verify skill), so OAuth is
  on with no extra config.
- **Below a path.** With `public_url` `https://example.com/diskyard`, the
  proxy is expected to strip `/diskyard`, as it already must for the UI. The
  metadata documents are served both where the proxy sends them stripped
  (`/.well-known/oauth-protected-resource/mcp`) and with the path after the
  well-known part (`/.well-known/oauth-protected-resource/diskyard/mcp`, the
  form RFC 9728 puts at the host's root), so a proxy that passes `/.well-known/`
  through to diskyard serves the spec's address too.

### Routes

| Method and path | Who | Does |
|---|---|---|
| `GET /.well-known/oauth-protected-resource/mcp` | anyone, CORS | RFC 9728 metadata for the MCP endpoint |
| `GET /.well-known/oauth-protected-resource/api` | anyone, CORS | the same for the HTTP API |
| `GET /.well-known/oauth-authorization-server` | anyone, CORS | RFC 8414 metadata |
| `POST /oauth/register` | anyone, CORS | RFC 7591 registration, public clients only |
| `GET /oauth/authorize` | a browser | checks the request, then 302 to the UI's approval page |
| `POST /oauth/token` | the client, CORS | redeems a code; trades a refresh token |
| `GET /api/oauth/requests/{id}` | a session | the request the approval page shows |
| `POST /api/oauth/requests/{id}/approve` | a session | approves it; returns where to send the browser |
| `POST /api/oauth/requests/{id}/deny` | a session | turns it down; returns where to send the browser |
| `GET /api/oauth/grants` | a session | connected apps: an admin sees all, a viewer their own |
| `DELETE /api/oauth/grants/{id}` | a session | disconnects an app; its tokens stop at once |

Protected resource metadata:

```json
{"resource": "https://shares.example.com/mcp",
 "authorization_servers": ["https://shares.example.com"],
 "bearer_methods_supported": ["header"], "resource_name": "diskyard"}
```

Authorization server metadata: `issuer` (`public_url`),
`authorization_endpoint`, `token_endpoint`, `registration_endpoint`,
`response_types_supported: ["code"]`, `response_modes_supported:
["query"]`, `grant_types_supported: ["authorization_code",
"refresh_token"]`, `code_challenge_methods_supported: ["S256"]`,
`token_endpoint_auth_methods_supported: ["none"]`,
`client_id_metadata_document_supported: true`,
`authorization_response_iss_parameter_supported: true`. No
`scopes_supported` (below).

**The 401.** With OAuth on, every 401 from `/mcp` and `/api` carries
`WWW-Authenticate: Bearer realm="diskyard",
resource_metadata="<public_url>/.well-known/oauth-protected-resource/mcp"`
(`/api` for the API), and for a token that was refused also
`error="invalid_token", error_description="..."`. That header is how a
client finds the rest.

### Registration (`POST /oauth/register`)

- `application/json`, 16 KiB at most. Read: `redirect_uris` (1-10, each
  `https`, or `http` to `127.0.0.1`, `[::1]` or `localhost`; at most 2000
  characters, no fragment, no credentials, and at most 4000 characters
  together, `app.MaxOAuthRedirectBytes`, so a client cannot grow
  `oauth.json` to megabytes), `client_name` (1-100
  characters, no control or formatting characters; "Unnamed app" when
  absent), `client_uri` (`https`), and `grant_types`, `response_types`,
  `application_type`, `token_endpoint_auth_method` only to refuse what
  cannot work. Other metadata is ignored, as RFC 7591 asks.
- **Public clients only.** No secret is ever issued; a client asking for a
  secret-based method gets `token_endpoint_auth_method: "none"` back, which
  RFC 7591 allows. PKCE is what proves a client is the one that started.
- 201: `{"client_id", "client_id_issued_at", "client_name",
  "redirect_uris", "grant_types": ["authorization_code", "refresh_token"],
  "response_types": ["code"], "token_endpoint_auth_method": "none",
  "client_uri"?}`. `client_id` is 24 random lower-case base32 characters.
- **Limits.** 10 registrations a minute from one client address (the
  address as "Client address" in "Security" works it out; an IPv6 address
  counts by its /64), and 60 a minute over all addresses as a backstop, so
  one caller cannot use up everyone's share (429 `temporarily_unavailable`,
  `Retry-After`). The table of addresses keeps at most 4096: those idle for
  a minute are forgotten first, then the one idle longest. At most 100 clients
  (`app.MaxOAuthClients`): when full, the client without a grant that was
  active longest ago makes room (never one registered in the last 10
  minutes, whose person may be approving it now); if there is none, 503
  `temporarily_unavailable`. A client that never connected is dropped after
  24 hours, and one whose grants are all gone 90 days after its last use; a
  client with a grant is kept while the grant lasts.

| Refusal | Status | `error` | `error_description` |
|---|---|---|---|
| not POST | 405 | `invalid_request` | Register with POST. |
| over the rate for the address | 429 | `temporarily_unavailable` | Too many apps registered from this address. Try again in a minute. |
| over the rate for all | 429 | `temporarily_unavailable` | Too many apps registered. Try again in a minute. |
| not JSON | 400 | `invalid_client_metadata` | Send the client metadata as application/json. |
| over 16 KiB | 413 | `invalid_client_metadata` | The client metadata is larger than 16 KiB. |
| bad JSON or types | 400 | `invalid_client_metadata` | The client metadata isn't valid JSON of the expected types. |
| no `authorization_code` | 400 | `invalid_client_metadata` | grant_types must include authorization_code. Only authorization_code and refresh_token are supported. |
| no `code` | 400 | `invalid_client_metadata` | response_types must include code. |
| `application_type` | 400 | `invalid_client_metadata` | application_type must be native or web. |
| a redirect URI | 400 | `invalid_redirect_uri` | e.g. Redirect URI "http://example.com/cb" must use https, or http to 127.0.0.1, [::1] or localhost. |
| none, or over 10 | 400 | `invalid_redirect_uri` | redirect_uris must list 1-10 URIs. |
| over 4000 characters together | 400 | `invalid_redirect_uri` | redirect_uris may hold at most 4000 characters together. |
| name or URI | 400 | `invalid_client_metadata` | Client_name must be 1-100 characters without leading or trailing spaces. (and the like) |
| full | 503 | `temporarily_unavailable` | There are already 100 registered apps, the maximum. An admin can revoke unused ones. |

### Client ID metadata documents

A `client_id` that starts with `https://` is a URL whose JSON document
describes the client (the MCP specification's preferred way; registration is
kept for clients that do not do it yet). diskyard fetches it when the
authorization request arrives, and the fetch is fenced, since anyone can
make the server fetch a URL of their choosing:

- `https` on port 443 only, a path, no credentials, query, fragment or `.`
  and `..` segments, at most 2000 characters.
- The dialler checks the address it actually connects to, after DNS (so a
  name that resolves to an inside address is caught, and so is a rebinding
  between lookups): only public unicast addresses. Refused: loopback,
  private (RFC 1918, `fc00::/7`), link-local, CGNAT `100.64.0.0/10`,
  multicast, unspecified, documentation and benchmarking ranges, `0.0.0.0/8`,
  `192.0.0.0/24`, `240.0.0.0/4`, `100::/64`, site-local `fec0::/10`, and the
  IPv6 forms that carry an IPv4 address (IPv4-compatible `::/96`, NAT64
  `64:ff9b::/96` and `64:ff9b:1::/48`, 6to4 `2002::/16`, Teredo
  `2001::/32`; an IPv4-mapped address is judged as the IPv4 address it
  holds).
- No proxy from the environment, no redirects, 5 seconds, 5 KiB, and the
  answer must be `application/json`. 10 fetches a minute from one client
  address and 60 over all addresses, counted as for registration.
  Nothing is cached: each authorization request fetches afresh.
- The document must have `client_id` equal to the URL, `client_name`,
  `redirect_uris` (the same rules as registration), and no
  `token_endpoint_auth_method` other than `none`.
- A client known this way is stored only when its approved code is
  redeemed, so fetching documents fills nothing; its name, URI and redirect
  URIs are refreshed from the document each time it connects again.

Every refusal is shown in the UI, never sent to a redirect URI, since the
document was what said which redirect URIs to trust: "The app's client id
isn't an address that can be fetched: ...", "Too many apps are connecting
from this address. Try again in a minute.", "Too many apps are connecting.
Try again in a minute.", or "Couldn't load the app's description at URL.
Try again later." (the detail goes to the server log).

### Authorization (`GET /oauth/authorize`)

Parameters (each at most once): `client_id`, `redirect_uri`,
`response_type=code`, `code_challenge` with `code_challenge_method=S256`,
`state`, `resource`, `scope`.

- **Redirect URI.** Must match a registered one exactly, except that for
  `http` to a loopback address the port may differ, as OAuth 2.1 requires
  for native apps that take whatever port is free. It may be left out only
  when the client registered exactly one that is not loopback.
- **Every refusal is shown in the UI, never sent to the client.** Nothing
  goes to a redirect URI until a person approves or denies, so the endpoint
  can never bounce a browser to an address of the asker's choosing (an open
  redirect through the error response, which RFC 9700 warns of for a
  client anyone can register). That covers the refusals before the redirect
  URI is trusted (no or unknown client, a parameter sent twice, a redirect
  URI not registered, a metadata document that fails) and the ones after
  (below): the request is kept as a failed one and the browser goes to the
  approval page as usual, which shows the sentence (the GET below answers
  422 `invalid`), the "Can't connect this app" page. The server log
  has the OAuth error code: "oauth authorize \"Example client\":
  unsupported_response_type".

| Problem | Sentence shown |
|---|---|
| `state` over 4096 characters | The app sent a state longer than 4096 characters. Start again from the app. |
| `response_type` not `code` | Only response_type=code is supported, so this app can't connect. |
| no `code_challenge` | The app didn't use PKCE with S256, which is required, so it can't connect. |
| method not S256 | The app's PKCE method isn't S256, so it can't connect. |
| challenge not 43 base64url characters | The app's code_challenge isn't a base64url SHA-256 (43 characters). Start again from the app. |
| `resource` not ours | The app asked for the wrong resource. Point it at …/mcp or …/api and start again. |
| `scope` not well formed | The app sent a malformed scope. Start again from the app. |

- **Rate.** 30 authorization requests a minute from one client address
  (counted as for registration): past that, 429 `rate_limited`, "Too many
  app requests from this address. Wait a minute, then start again from the
  app.", with `Retry-After`, and nothing is kept.
- **Resource.** `<public_url>/mcp` or `<public_url>/api`, compared after
  lower-casing the scheme and host and dropping a default port and a
  trailing slash. Absent means `/mcp`.
- **Scope.** diskyard has no scopes: what an app may do is the role the
  person gives it. A well-formed `scope` is accepted and ignored.
- **Then** the request is kept in memory (10 minutes, at most 1000) under a
  16-character id, and the answer is `302` with `Location:
  ../#/authorize/<id>`, relative so it works below a proxy's path. Nothing
  is stored on disk until a person approves.
- **When 1000 are kept**, room is made by dropping the oldest refused request
  no session has opened, then the oldest waiting request no session has
  opened. A request a session has opened is never dropped, so a flood of
  requests from strangers cannot take away the one a person is approving.
  When every kept request is opened by some session, a new one is refused:
  503 `busy`, "Too many app requests are waiting for approval. Try
  again in a few minutes.", `Retry-After: 60`.

### The approval page

The UI's route `#/authorize/<id>`. It asks the API:

`GET /api/oauth/requests/{id}` (any signed-in role):

```json
{"id": "abcdefgh23456723",
 "client": {"id": "...", "name": "Example client", "uri": "https://example.com",
            "redirectHost": "127.0.0.1:43210", "redirectLocal": true,
            "registeredAt": "2026-12-08T10:00:00Z", "metadata": false,
            "idHost": ""},
 "resource": "https://shares.example.com/mcp",
 "roles": ["viewer", "admin"],
 "expiresAt": "2026-12-08T10:10:00Z"}
```

`client.name` and `client.uri` are whatever the client said: the page shows
them as the app's claim, beside `redirectHost`, the one thing diskyard
checked (`redirectLocal` is true when it is this computer). For a client
known by its metadata document, `client.id` is the document's URL,
`metadata` is true, `registeredAt` null, and `idHost` the host of that URL
in lower case (`example.com`), where diskyard fetched the description from:
the page can name it as who published the app's claim. `idHost` is `""`
for a registered client. `roles` is what this person may give: an admin
either role, a viewer only `viewer`.

For a request whose resource is the MCP endpoint while changes over MCP are
off (`mcp_allow_changes`, see "MCP over HTTP"), there is nothing to choose:
approved as `admin` or not, an app there gets the reading tools only. `roles`
is then `["viewer"]` whatever the person's role, and the answer has
`"changesOff": true`; the page shows one sentence instead of a choice. A
request for `/api` is not affected.

`POST /api/oauth/requests/{id}/approve` with `{"role": "viewer"|"admin"}`
answers `{"redirect": "<redirect_uri>?code=...&state=...&iss=..."}`;
`.../deny` (no body) answers `{"redirect": "<redirect_uri>?error=access_denied&error_description=...&state=...&iss=..."}`.
The UI then sets `location` to `redirect`. Each request is answered once.

| Refusal | Status | `code` | Sentence |
|---|---|---|---|
| no session | 401 | `unauthorized` | (as every `/api` route) |
| unknown, expired, answered, or another session's | 404 | `not_found` | This request has expired or was already answered. Start again from the app. |
| refused at `/oauth/authorize` | 422 | `invalid` | the reason, e.g. The app asked to return to an address it didn't register. |
| a role the person does not have | 422 | `invalid` | The role must be one you have: viewer or admin. (a viewer: "viewer.") |
| `admin` for a `/mcp` request while changes over MCP are off | 422 | `invalid` | Changes over MCP are turned off. Approve the app as a viewer, or set "mcp_allow_changes": true in the config and restart diskyard. |
| 64 grants already | 422 | `invalid` | There are already 64 connected apps, the maximum. Revoke one first. |
| an API key or app token | 403 | `forbidden` | Apps can only be approved or revoked in the web UI. |
| OAuth off | 404 | `not_found` | Connecting apps needs public_url. Set it in the config and restart diskyard. (demo: Connecting apps isn't available in the demo.) |

- **Bound to one browser.** The first session that opens a request owns it;
  any other session gets the 404 above. Someone who sends a person a link to
  a request they started cannot then watch or answer it from their own
  session.
- **Approve and deny are viewer POSTs**: a viewer may connect an app as a
  viewer, never more than their own role.
- **Back after signing in.** A person who is not signed in sees the sign-in
  page first, and the page must come back to `#/authorize/<id>`:
  - Password: the sign-in form is on the same page and the hash stays in
    the address bar, so after `POST /api/login` the UI routes on the hash
    it already has.
  - Single sign-on leaves the page, so the UI sends the id along:
    `GET /api/oidc/login?authorize=<id>` (16 characters of `a-z2-7`, else
    the parameter is ignored). The id is kept with the sign-in's state, and
    the callback page's refresh and Continue link go to
    `../../#/authorize/<id>` instead of `../../`.

### Tokens (`POST /oauth/token`)

`application/x-www-form-urlencoded`, 16 KiB at most, each parameter at most
once, `client_id` in the body.

- `grant_type=authorization_code` with `code`, `redirect_uri` (when the
  authorization request had one, the same string), `client_id`,
  `code_verifier` and optionally `resource` (the same as approved).
- `grant_type=refresh_token` with `refresh_token`, `client_id`, optionally
  `resource` (the grant's).
- 200, `Cache-Control: no-store`, `Pragma: no-cache`:
  `{"access_token": "dya_...", "token_type": "Bearer", "expires_in": 3600,
  "refresh_token": "dyr_...", "scope": "viewer"|"admin"}`. `scope` reports
  the role the person gave.
- **Codes** are 32 random bytes, kept in memory as their SHA-256, work for
  2 minutes, and are spent by the first request that names one, whatever
  follows, so a stolen code is spent too. A spent code is remembered for 10
  minutes, and a second use revokes the grant the first made (OAuth 2.1).
  When the second use arrives while the first is still storing its grant,
  the code is marked replayed; the first use then revokes the grant as soon
  as it exists and answers `invalid_grant` too, so neither gets a token
  that works.
- **Access tokens** last one hour; **refresh tokens** 90 days from their
  last use; neither past the grant's own end, **365 days after it was
  approved** (`app.OAuthGrantLife`), however often it was refreshed, so
  `expires_in` can be less than 3600 in its last hour. Then a refresh is
  400 `invalid_grant`, "This app was approved more than 365 days ago.
  Connect it again to renew the approval.", the grant is gone, and the app must be approved again. Every refresh
  issues both anew; the old refresh token stops
  working, and the old access token with it. A refresh token that was
  already traded in means someone holds a copy: the whole grant is revoked,
  and the person must connect the app again. The last 8 retired refresh
  tokens of each grant are remembered for that.
- **Form.** `dya_` or `dyr_` and 32 bytes from `crypto/rand` in lower-case
  base32, like keys, so a token pasted where it should not be is easy to
  find, and an access token on `/api` or `/mcp` is told from a key by its
  prefix alone.

| Refusal | Status | `error` | `error_description` |
|---|---|---|---|
| not POST | 405 | `invalid_request` | Use POST. |
| not a form | 400 | `invalid_request` | Send the token request as application/x-www-form-urlencoded. |
| over 16 KiB | 413 | `invalid_request` | The token request is larger than 16 KiB. |
| a parameter twice | 400 | `invalid_request` | code is sent more than once. |
| `Authorization` header or `client_secret` | 401 | `invalid_client` | Only public clients are supported. Send client_id in the body and no client secret. |
| no `client_id` | 401 | `invalid_client` | client_id is required. |
| no `grant_type` | 400 | `invalid_request` | grant_type is required. |
| another grant type | 400 | `unsupported_grant_type` | Only the authorization_code and refresh_token grants are supported. |
| unknown code | 400 | `invalid_grant` | The authorization code isn't valid. |
| code used before | 400 | `invalid_grant` | The authorization code was already used, so its access has been revoked. |
| code over 2 minutes | 400 | `invalid_grant` | The authorization code has expired. Start again. |
| another client's code | 400 | `invalid_grant` | The authorization code was issued to another client. |
| `redirect_uri` differs | 400 | `invalid_grant` | redirect_uri doesn't match the authorization request. |
| bad verifier | 400 | `invalid_grant` | code_verifier must be 43-128 unreserved characters. / code_verifier doesn't match the code_challenge. |
| `resource` differs | 400 | `invalid_target` | resource doesn't match the one this code was approved for. / The resource isn't the one this grant was approved for. |
| unknown refresh token | 400 | `invalid_grant` | The refresh token isn't valid. It may have expired or been revoked. |
| grant over 365 days old | 400 | `invalid_grant` | This app was approved more than 365 days ago. Connect it again to renew the approval. |
| refresh token used before | 400 | `invalid_grant` | This refresh token was already used, so the app's access was revoked. Connect the app again. |
| another client's refresh token | 400 | `invalid_grant` | The refresh token was issued to another client. |
| client gone | 401 | `invalid_client` | This client isn't registered anymore. Register it again. |
| 64 grants | 400 | `invalid_grant` | There are already 64 connected apps, the maximum. |
| throttled | 429 | `temporarily_unavailable` | Too many refused token requests. Try again in a minute. |

**Throttle.** Refused token requests count like keys that match nothing: 5
in a minute and, for a minute, further refusals are 429 with `Retry-After`.
A request that would succeed still does, so junk from a stranger cannot stop
a working client.

### Using a token

- `Authorization: Bearer dya_...` works where a key does: `/mcp`, and every
  `/api` route a key may use, with the role the person gave (`admin` or
  `viewer`; never `monitor`), through the same `requireSession` and the same
  limits. On `/mcp` an admin app may change shares only when
  `mcp_allow_changes` is on, exactly like an admin key; a viewer app's
  refusal says "This app was approved as a viewer, which can only read; to
  change anything, a person must connect it again and approve it as admin."
- **Audience, strictly per resource.** A token is for `/mcp` or for `/api`,
  as the client asked (RFC 8707), and is refused on the other: 401
  `invalid_token`, "This access token was issued for
  https://shares.example.com/mcp, not for this endpoint." The two are not
  the same power: `/api` has user and password routes that MCP deliberately
  lacks, so a token the person approved for an assistant must not open them.
  A client that wants the API asks for `resource=<public_url>/api`, and the
  approval page names which it is.
- **Not on key or app routes.** A token cannot list or make API keys
  ("Sign in to the web UI as an admin to manage API keys.") or approve or revoke apps (the 403 above), so a leaked
  token cannot make itself a longer-lived credential.
- **Refusals.** An unknown or revoked token: 401 "The access token isn't
  valid or was revoked.", counted by the key throttle and audited
  as `key.failed` like a key that matches nothing. An expired one: 401
  "The access token has expired. Use the refresh token to get a new one."
  Both carry the `WWW-Authenticate` above.
- **Lookup** reads `oauth.json` on every request, like keys, so a grant
  revoked from the command line is refused at once. Last use is written at
  most once a minute per grant, without waiting for the change lock.
- **Junk is refused before the file is read.** A `dya_` token that is not
  `dya_` and 52 characters of `a-z2-7` cannot match, so it is refused
  without reading `oauth.json`. While the key throttle holds, a well-formed
  token is looked up only if it is one of the last 256 access tokens that
  worked or were issued (kept in memory by hash until its hour is up);
  any other is 429 at once. So junk cannot make the server parse the file
  for each request, and an app whose token works keeps working through a
  lockout, and is still refused at once if its grant is revoked.
- **Event streams.** A stream opened with an app's token for `/api`
  (`GET /api/events`) checks the token again at each heartbeat the same
  way, resource included, and ends (`bye expired`) once the token has
  expired or its grant is revoked.
- **Actor** in the audit log: `oauth:<client name> (<grant id>) for
  <approver>`, e.g. `oauth:Example client (k3m9qx2a) for sub:abc123
  <a@example.com>`, via `mcp` or `api`. The client name is the client's own
  claim; the grant id and the approver are diskyard's, so a line can always
  be traced to the person who said yes.

### Grants

`GET /api/oauth/grants`: `{"grants": [{"id", "client": {"id", "name",
"uri"}, "role", "approvedBy", "resource", "createdAt", "lastUsedAt"}]}`,
newest first. An admin sees every grant; a viewer only those they approved
(`approvedBy` is their actor). `DELETE /api/oauth/grants/{id}` is 204; an id
that does not exist, or a grant a viewer did not approve, is 404 "There is
no connected app \"ID\"." At most 64 grants (`app.MaxOAuthGrants`). A grant
whose refresh token went unused for 90 days is dropped, and so is one
approved 365 days ago, however much it is used.

**A grant does not outlive its approver's say for ever.**

- `diskyard passwd` disconnects every app approved by signing in with the
  admin password (approver `admin`), each audited as `oauth.revoke` via
  `cli` ("disconnected 2 app(s) approved with the admin password; they
  need approving again"). If that fails, the
  password is still saved and the command exits 1 saying to use
  `diskyard oauth list` and `diskyard oauth revoke ID`. The password is the
  only local account; its sessions are in memory and end with the restart
  the new password needs, so there is no separate session revocation.
- For a single sign-on user, diskyard learns about a change at the provider
  only when the person signs in again. Removing someone from the admin or
  viewer group therefore does **not** disconnect the apps they approved:
  those keep the role they were given until their 365 days are up, their
  refresh token goes 90 days unused, or someone disconnects them (in the
  UI, or `diskyard oauth revoke ID`; `diskyard oauth list` shows who
  approved each).

### Stored

`oauth.json` beside `keys.json`, mode 0600, replaced atomically, changed only
under the change lock:

```json
{"clients": [{"id", "name", "uri", "redirectUris", "metadata",
              "registeredAt", "lastUsedAt"}],
 "grants": [{"id", "clientId", "role", "approvedBy", "resource",
             "createdAt", "lastUsedAt", "accessHash", "accessExpiresAt",
             "refreshHash", "refreshExpiresAt", "retiredRefreshHashes"}]}
```

Only SHA-256 hashes of tokens, compared in constant time; never a token or a
code. A missing file is no clients and no grants; a damaged one (bad JSON,
an unknown field, trailing data, `null` lists, an entry that does not check
out) is an `internal` error, "The OAuth file is damaged: ...", and nothing is
saved over it. Pending requests and codes are in memory only: a restart
drops them, and a person approving at that moment starts again.

### Audit

- `oauth.approve`, target `<client name> (<role>)`, actor the person, via
  `web`, for every outcome.
- `oauth.deny`, target the client name.
- `oauth.revoke`, target `<client name> (<role>)` (the id when there is no
  such grant), via `web` or `cli`.
- `oauth.reuse`, outcome `revoked`, when a code or refresh token is used
  twice and the grant is revoked; the actor is the grant's actor and via
  `oauth`, the new `via` for the token endpoint.
- Registration, authorization requests and token issues are lines in the
  server log only ("oauth register \"Example client\" from ADDRESS: ok"):
  anyone can make them, so they must not fill the audit log. Never a token,
  a code, a verifier or a hash in either log.

### Command line

| Command | Does |
|---|---|
| `oauth list [--json]` | connected apps: id, app, role, resource, approved by, created, last used; `--json` prints the `grants` array |
| `oauth revoke ID` | disconnects the app; its tokens stop working now |

Both take `--config` and `--dev DIR` and need no running server.

### Hardening, in one list

- Constant-time comparison of every token, code and verifier, after hashing.
- Size limits: 16 KiB request bodies, 4096-character `state`, 1000-character
  `scope`, 2000-character URIs, 100-character names, 5 KiB metadata
  documents, 4000 characters of redirect URIs per client; in-memory
  requests and codes capped at 1000 each, and a request a person opened is
  never dropped to make room.
- No open redirect: nothing goes to a redirect URI before a person approves
  or denies, and only to one that is registered (or in the client's own
  document); every refusal at the authorize endpoint is shown in the UI,
  whose redirect is a fixed relative path.
- `state` is passed back byte for byte, never read.
- `Cache-Control: no-store` on everything under `/oauth/`, the token answer
  also `Pragma: no-cache`.
- CORS (`Access-Control-Allow-Origin: *`, never with credentials) only on
  the metadata documents, registration and the token endpoint, which a
  browser-based client must reach. Those two POST routes skip
  `http.CrossOriginProtection`: they take no cookie, so there is nothing for
  it to protect. The UI's `/api/oauth/...` routes keep the cookie and the
  check.
- Rate limits: authorization requests 30 a minute per client address;
  registration and metadata fetches 10 a minute per address each, 60 over
  all addresses; refused token requests through a throttle; the key
  throttle for unknown tokens, consulted before `oauth.json` is read.
- Grants end: 365 days after approval at the latest, and at once for the
  ones approved with the admin password when it is changed.
- No secrets in logs; the audit line names the client and the approver.

### Where the specification and the first outline differ

- **Loopback ports.** The outline matched redirect URIs exactly. OAuth 2.1
  requires a server to accept any port for `http` loopback redirects, so
  diskyard does, for loopback only.
- **No custom schemes.** RFC 8252 allows private-use schemes for native
  apps; MCP clients use loopback or `https`, and a custom scheme is
  something any app on the machine can claim, so diskyard does not accept
  them.
- **`iss` on every authorization response** (RFC 9207), and advertised, as
  the 2026-07-28 revision recommends against mix-up attacks.
- **Client ID metadata documents** are built (with the fence above): they
  are what the 2026-07-28 revision prefers, and dynamic registration is
  kept because clients still use it (that revision deprecates it but still
  allows it).
- **No scopes.** The specification lets a server name scopes in the 401 and
  metadata. diskyard has roles, chosen by the person on the approval page,
  so it names none; the token answer's `scope` reports the role.
- **No metadata at the root.** RFC 9728's root form
  (`/.well-known/oauth-protected-resource`) is not served: diskyard has two
  resources, each with its own document, and the 401 names the right one.
- **Strict audience** between `/mcp` and `/api` (above).

## Time Machine (beta)

A share can be a Time Machine destination for Macs. It was built, removed
(63fe113) and is back as a beta: tested against real Samba and Avahi on
Debian, Ubuntu and Arch, never yet with a real Mac. Every place that turns it
on says so in one sentence (`model.TimeMachineBeta`): the editor, the CLI's
help and `share time-machine`, the MCP schema, and the save's warnings. A
share in the list carries a `Time Machine (beta)` tag.

- **Fields.** `smb.timeMachine` (bool) and `smb.timeMachineMaxGB` (int, 0 is
  no limit, at most 1048576). A cap without Time Machine is refused. State
  files from before the removal (with the fields) and from after it
  (without) both load; `internal/store` tests both, through a save.
- **Rendered**, checked against the vfs_fruit man page and the Samba wiki's
  "Configure Samba to Work Better with Mac OS X":

      vfs objects = fruit streams_xattr
      fruit:metadata = stream
      fruit:veto_appledouble = no
      fruit:wipe_intentionally_left_blank_rfork = yes
      fruit:delete_empty_adfiles = yes
      fruit:time machine = yes
      fruit:time machine max size = 500G   (only with a cap)

  The module order with every switch on is `full_audit shadow_copy2 fruit
  streams_xattr acl_xattr recycle`, one `vfs objects` line. `fruit` must
  come before `streams_xattr` (man page). The four `fruit:` options are the
  wiki's per-share recommendations; `fruit:time machine` itself turns on
  durable handles and turns off kernel oplocks, kernel share modes and
  POSIX locking for the share (man page), so diskyard sets none of those.
  The cap is written as `<N>G`, which Samba reads as N x 1024^3 bytes, and
  is an approximation Time Machine honours, not a quota (man page).
- **Left out, and why.** `catia`: only needed with `fruit:encoding =
  native`, which diskyard does not set (the old code loaded it anyway).
  `fruit:posix_rename`: the wiki marks it obsolete from 4.23 (and 4.22.6).
  `fruit:aapl`, `fruit:nfs_aces`, `fruit:model` and `fruit:copyfile` are
  global-only (man page): diskyard never edits `smb.conf`, and none is
  needed (`fruit:aapl` defaults to yes; `fruit:model` only changes the icon
  Finder shows). `min protocol` (SMB2 by default since 4.11) and `ea
  support` (yes since 4.9) need nothing either.
- **Refused**, before anything is written, with sentences that say what to
  choose: Time Machine on a `public` or `secure` share (it signs in as a
  person: "Only people you choose", with read and write); with nobody given
  read and write; with the recycle bin (Time Machine deletes old backups,
  the bin would keep them, nothing empties it); with an extra `ea support =
  no` (streams_xattr keeps the Mac metadata in xattrs). `fruit:` and
  `streams_xattr:` options are not offered as extras ("the Time Machine
  switch").
- **Modules.** `fruit.so` and `streams_xattr.so` are looked for like
  `recycle.so`. Ubuntu 24.04 ships them in `samba-vfs-modules`, a
  Recommends; without it the share is refused naming the package. Debian 13
  ships both in `samba`; Arch in `samba`.
- **Extended attributes.** Saving or previewing a Time Machine share whose
  folder's filesystem refuses xattrs (`ENOTSUP` from `listxattr`) warns,
  naming ZFS's `xattr=sa`.
- **Being found.** Macs find Time Machine shares through Bonjour. Samba
  announces them itself when built with Avahi support and `multicast dns
  register` is yes (the default): `_smb._tcp`, plus `_adisk._tcp` with
  `dk<N>=adVN=<share>,adVF=0x82` per share with `fruit:time machine`
  (`source3/smbd/avahi_register.c`). It registers only when smbd starts or
  its Avahi client reconnects, **not on a reload** (proven by the
  integration test), so diskyard says to restart Samba after a share
  becomes a Time Machine share or is renamed: in the save's warnings, and in
  the editor before the first save. diskyard writes no Avahi service file
  and installs nothing.
- **Status** (`System.TimeMachine`, read only): `GET
  /api/smb/timemachine[?share=NAME]` (any signed-in role), CLI `diskyard
  share time-machine [NAME]`, MCP `get_time_machine`. Without a name it asks
  about every saved Time Machine share. It checks, in order: Samba's unit is
  active; `smbd -b` shows `WITH_AVAHI_SUPPORT`; the hand-written `[global]`
  (through testparm, as the import reads it) has no `multicast dns register
  = no` or `fruit:aapl = no`; the `avahi-daemon` unit is active. Then, when
  `avahi-browse` is installed, `avahi-browse --resolve --parsable
  --terminate --no-db-lookup _adisk._tcp` lists what this host announces
  (matched by the short host name, the NetBIOS name, or the host name cut to
  15 characters). The state is `blocked` (a problem, each named with its
  fix), `probably` (all in place, announcement not checkable), `restart`
  (Avahi answers but a share is missing: Samba has not restarted since), or
  `advertised`. Anything but `advertised` also gives the way in by hand:
  Finder, Go, Connect to Server, `smb://<address>/<share>`. `smbd` and
  `avahi-browse` are on the runner's allowlist with one fixed argument list
  each (`fixedArgs`); any other arguments are refused before running.
- **Per distribution.** Debian 12 (4.17), Debian 13 (4.22), Ubuntu 24.04
  (4.19) and Arch (4.25) all build Samba with Avahi support. Debian and
  Ubuntu do not install `avahi-daemon` with Samba (`apt install
  avahi-daemon`; `avahi-browse` is in `avahi-utils`). Arch's samba depends
  on `avahi`, but the service is not enabled (`systemctl enable --now
  avahi-daemon`). The advice names apt only on the Debian family.
- **First connection.** Samba negotiates Apple's extensions (AAPL) on the
  first tree connect of a connection: a Mac that opens a share without
  `fruit` first gets none for the whole connection, Time Machine share
  included. diskyard loads `fruit` only on Time Machine shares, so the help
  page tells people to eject the server's other shares and connect to the
  Time Machine share first if backups fail. Loading `fruit` on every share
  would change how every share looks to Macs, so it is not done.
- **Import.** A hand-written share with `fruit` in `vfs objects` and
  `fruit:time machine = yes` imports with Time Machine on; `fruit:time
  machine max size` in whole GB (any K/M/G/T/P suffix that divides exactly)
  becomes the cap, anything else is a problem; other `fruit:` and
  `streams_xattr:` options are replaced by diskyard's.
- CLI: `--time-machine` (takes `=false`, which also drops the cap) and
  `--time-machine-max-gb N` on `share add` and `share set`. MCP schema:
  `timeMachine`, `timeMachineMaxGB`.
- **Tests.** `test/timemachine_test.go` (integration build tag) runs on
  each distribution's real Samba with D-Bus and avahi-daemon in the
  container: testparm accepts the lines; smbclient signs in and writes; the
  cap shows as the share's size; a named stream is stored; a malformed
  `AFP_AfpInfo` stream is refused as `fruit` refuses it (and a share without
  Time Machine refuses it differently); `smbd -b` has Avahi;
  `avahi-browse` sees the share; a second share turned on by a reload is
  not announced until smbd restarts. It cannot prove what a Mac does: the
  AAPL negotiation, a sparsebundle, the cap being honoured. The trial
  (`test/trial.sh`) repeats this under systemd, installing Avahi part way.

## Cloud mirrors

A cloud mirror keeps a copy of one folder at a cloud provider with rclone,
on a schedule. It is not a backup: it keeps no history, so a file deleted,
damaged or encrypted here is soon the same there. The page, the help and
`diskyard mirror` say so and point to backups for history. Not in this
round: OAuth remotes or crypt remotes made from the page, bisync, mounting,
pruning.

- **rclone.** Run by absolute path from the runner's allowlist, never
  through a shell, with no time limit (a first mirror may take days). The
  minimum is **rclone 1.60** (Debian 12's; every flag and S3 provider used
  is in it): `rclone version` is read before each run and an older one is
  refused in words. When rclone is missing the section says so with
  `apt install rclone` and `pacman -S rclone`; the deb `Suggests: rclone`,
  the Arch package lists it in `optdepends`.
- **Where remotes come from.** Two places, and no other:
  - *Root's rclone config*, read-only. Its remotes are what `rclone
    listremotes [--config FILE]` prints; FILE is `rclone_config` in the
    config file, else rclone's default. diskyard never writes that file.
    OAuth remotes (Google Drive, OneDrive, Dropbox and the rest) and crypt
    remotes are made there with `rclone config`, and a crypt remote is used
    like any other. The web service cannot read root's home
    (`ProtectHome`), so the list is made by the unit's `_remotes` instance
    and saved to `<state>/mirror/remotes.json` (names, rclone's version,
    when, the error); the scheduler makes it once when it is missing, and
    **Refresh** (`POST /api/mirrors/remotes`) asks again. On the fake
    host and in the command line it is made in-process.
  - *Remotes set on the page*: Backblaze B2 and S3-compatible only (`kind`
    b2 or s3; S3 `provider` one of AWS, Cloudflare, Wasabi, Minio, Ceph,
    DigitalOcean, Scaleway, Other, with an endpoint unless AWS, and a
    region). A remote is the env file rclone reads for it,
    `RCLONE_CONFIG_<NAME>_<KEY>`, KEY from the kind's own list (TYPE,
    ACCOUNT and KEY for B2; TYPE, PROVIDER, ENDPOINT, REGION, ACCESS_KEY_ID
    and SECRET_ACCESS_KEY for S3), written whole to a new file under
    `secrets/` (0600) on every save and read back before it is used. The
    name is a letter then up to 31 letters, digits and underscores, and
    may not match a root's-config remote ignoring case. Keys typed once
    are never sent back (`keys` says only which are set); keys not sent on
    an edit are kept. A remote in use by a mirror cannot be removed.
- **What reaches rclone.** `RcloneArgs` builds, and `CheckRcloneArgs`
  reads back, rebuilds and compares, exactly: `copy|sync --use-json-log
  --log-level INFO --stats 5s --stats-log-level NOTICE [--dry-run]
  [--max-delete N] [--bwlimit NK] [--exclude=PATTERN]... [--config FILE]
  -- SOURCE REMOTE:PATH`, plus `listremotes` and `version`. The source is
  an absolute clean folder; the destination passes `ParseDestination`
  (remote: letters, digits, `_` and `-`, not starting with `-`; path:
  relative, no leading `-` or `/`, no `.`, `..` or empty element, no colon,
  backslash or control character). The environment is only
  `RCLONE_CONFIG_*` variables of the shape above, from a page remote's
  file, or from a config-file mirror's `env_file` (which may also hold its
  heartbeat's variables; any other `RCLONE_` variable there is an error).
  Every env value is redacted from rclone's words before they reach the
  record, the log, the page, the API, MCP, the CLI or the audit log.
- **The model.** `name` (the backup-name rules), `source` (inside the
  share roots, reached without a link; on the page also a share's folder
  or inside one), `destination` (`REMOTE:path`), `mode`, `schedule` (the
  backup-job schedule), `max_delete`, `limit_upload_kib` (`--bwlimit`),
  `excludes` (rclone's `--exclude`, at most 256), and in the config file
  only `env_file` and `heartbeat`. **Copy** (the default, and the only
  mode a new page mirror can have) is `rclone copy`: nothing is ever
  deleted at the destination. **Mirror** is `rclone sync` with
  `--max-delete` (default 1000, 0 to 1,000,000) and never `--backup-dir`.
  Config-file mirrors are in `mirrors`; page ones in `settings.json`
  (`mirrors`, `mirror_remotes`), and the config file wins by name (the page
  one is shown as not in use, with Remove).
- **Never wipe the far side.** Before every run and check,
  `CheckMirrorSourceReady` refuses a source that is missing, reached
  through a link, empty, slow to answer (30 s: a hung network mount), or
  under an `/etc/fstab` mount point that is not mounted. An unmounted ZFS
  dataset leaves a missing or empty folder, which the first checks catch.
  rclone's `--max-delete N` deletes up to N files and gives up at the next;
  a run that hit it counts what is still to delete with a dry run (no
  limit), fails, says how many deletions were refused, and how to
  allow them once: `diskyard mirror run NAME --allow-deletes N` or **Delete
  N files and run** on the card, after a confirmation (N is those
  deleted plus those refused; it must exceed the mirror's limit and is for
  that run only). MCP's `run_mirror` cannot allow deletions: that stays
  with a person.
- **Try it first.** **Dry run** and `diskyard mirror
  check NAME` run the same command with `--dry-run` and without
  `--max-delete` (rclone counts a dry run's deletions against it, and a
  check must see them all): counts, and the first
  50 names (action, name, size). A check of a copy can be made as a mirror
  (`{"mode":"mirror"}`, `--as-mirror`). A page mirror becomes a mirror only
  with a check made as a mirror that worked, less than a day old, whose
  fingerprint (sha256 of mode, source, destination and excludes) is the
  new settings'; other changes are saved first with it still a copy. The
  page shows the check's names and a tick box before Save.
- **Where it runs.** `diskyard-mirror@NAME.service` (Type=oneshot, no time
  limit, `KillMode=mixed`, Nice 19, idle I/O, batch CPU,
  `NoNewPrivileges`; no filesystem sandbox, as it reads any share and root's
  rclone config) runs `diskyard mirror run-unit --config
  /etc/diskyard/config.json NAME`, which takes `request.json` (a run or a
  check, who asked, allow-deletes) or, without one, a scheduled run. The
  web service only writes the request and runs `systemctl start
  --no-block` or `stop --no-block`. One run per mirror: the run holds
  `<state>/mirror/<name>/lock`. The existing scheduler (`RunMirrors`, every
  30 s, catching up a missed time once) starts due runs; a start that
  fails is recorded and raises a problem. `diskyard mirror run|check` run
  in the terminal (Ctrl-C stops rclone); the fake host runs in a goroutine
  with a fake rclone (`fake/rclone-remotes.txt`, a folder per remote) that
  keeps `--dry-run` and `--max-delete` as rclone does.
- **Status.** `run.json`, `check.json` and the last 30 of each in
  `history.json`, with a log per kind. The card shows the last run (files
  and bytes, deletions, the last error, redacted), the next run, progress
  while running (rclone's stats), and **Out of date** when no run worked
  within twice the schedule's interval. Problems, alert source `mirrors`:
  `mirror:NAME:failed` (a failed or refused run), `mirror:NAME:stale`,
  `mirror:NAME:start-failed`; `diskyard_problems{source="mirrors"}`.
  Events reuse `backups` with `{"mirror": NAME}`. A config-file mirror may
  report each run to a heartbeat, as a backup job does.
- **Who sees what.** `GET /api/mirrors` for everyone signed in; a viewer
  gets a check's counts but no file names. The log, `GET
  /api/settings/mirrors` and every change are admin-only; the settings
  routes refuse an app's OAuth token, as backups' do. Audit:
  `mirror.run`, `mirror.check`, `mirror.stop`,
  `mirror.settings.add|change|remove`, `mirror.remote.add|change|remove`
  (target the name; never a key).
- **Surfaces.** Page: "Cloud mirrors" under the backups on the Backups
  page, the third add choice "Mirror a folder", a
  "Cloud storage" list. API: `/api/mirrors`, `/api/mirrors/remotes`,
  `/api/mirrors/{name}/run|check|stop|history|log`,
  `/api/settings/mirrors[/{name}]`,
  `/api/settings/mirrors/remotes[/{name}]`. CLI: `diskyard mirror
  list|show|run|check|stop|log|run-unit`. MCP: `get_mirrors` (read) and
  `run_mirror` (change; `check` for a dry run). Demo: one healthy mirror,
  `documents-offsite`, restored by a reset; the demo refuses changes.

## Backup jobs (`internal/job`)

A restic entry of `backups` may carry a `job`: diskyard then makes that
backup itself, on a schedule, instead of only reporting on it. The status
check (`internal/backup`) is unchanged and still only reads; the job runs in
`diskyard backup run|verify`, started by systemd units outside the web
service's sandbox. The web service reads the job's state files and starts
units, nothing more.

### Config

```json
{"name": "offsite", "kind": "restic", "repository": "s3:https://s3.example.com/nas",
 "env_file": "/etc/diskyard/backup-offsite.env",
 "job": {
   "schedule": {"at": "02:30", "days": ["mon", "thu"]},
   "host": "nas.example.com", "tags": ["nightly"],
   "sources": [
     {"path": "/srv/documents", "require_content": true},
     {"lvm_snapshot": "vg0/vm-101-disk-0", "mount": "/mnt/snap101", "mount_options": "ro,noload"},
     {"pull": "backup@router.example.com:/etc/config/", "into": "/var/lib/staging/router"},
     {"pull": "backup@192.0.2.20:/var/backups/db-*", "pick": "latest"}
   ],
   "exclude_file": "/etc/diskyard/offsite.exclude", "excludes": ["*.tmp"],
   "limit_upload_kib": 20000,
   "retention": {"keep_last": 0, "keep_daily": 7, "keep_weekly": 4, "keep_monthly": 12,
                 "keep_yearly": 0, "prune_on": "sun", "max_unused": "10%"},
   "verify": {"schedule": {"at": "12:00", "day_of_month": 1}, "read_data_subset": "5%",
              "restore_sample": true, "sample_under": ["/srv/documents"]},
   "heartbeat": {"kind": "gatus", "url_env": "GATUS_URL", "token_env": "GATUS_TOKEN",
                 "endpoint": "backups_offsite", "verify_endpoint": "backups_offsite-verify"},
   "before": [["/usr/bin/systemctl", "stop", "example-app.service"]],
   "after": [["/usr/bin/systemctl", "start", "example-app.service"]]
 }}
```

Validation (`internal/system/backupjob.go`) is strict and every message says
`config: backup "NAME": job: ...`. Unknown keys are refused, as in the rest
of the config.

- Only `kind: restic`: "jobs can only run restic backups, not KIND".
- `schedule` (required): `at` is `HH:MM`. `days` lists any of
  `mon`..`sun`, with no repeats; leave it out for every day. `day_of_month`
  is 1-28, so every month has it. Give `days` or `day_of_month`, not both.
  Times are local.
- `host` (optional) is restic's `--host`. Without it the entry's `host` is
  used, else this machine's host name, which must be a valid DNS name. `tags`
  holds at most 16 tags, each 1-64 of `[A-Za-z0-9._-]`. They go to backup as
  `--tag a,b`, and select snapshots for forget and ls the same way.
- `sources`: 1-64, each with exactly one of `path`, `lvm_snapshot` and
  `pull`.
  - `path` is a clean absolute path.
  - `lvm_snapshot` is `vg/lv`, each a valid LVM name (no `snapshot` or
    `pvmove` prefix, no reserved suffix). The snapshot is named
    `diskyard-<backup>-<lv>`; that name and its device-mapper name must fit
    LVM's 127 bytes.
    - `mount` (optional) is a clean absolute path other than `/`. The
      default is `<state>/backup/<name>/snap/<lv>`, so two volumes with the
      same lv name need a `mount` on one of them.
    - `mount_options` defaults to `ro,noload`. That default suits ext4; XFS
      wants `ro,nouuid,norecovery`.
    - Thin volumes only: `lvcreate -s` is given no size.
  - `pull` is `[user@]host:/path`.
    - The user is `[A-Za-z0-9._-]`. The host is a DNS name or an IPv4
      address, never starting with `-`.
    - The path is clean and absolute, of `[A-Za-z0-9._/+@%=,:~-]` only, so
      it is safe for the remote shell that ssh and rsync go through. A
      trailing `/` copies a folder's contents, as in rsync.
    - `pick: "latest"` makes the last element a glob pattern (`*?[]!`
      allowed); the newest match by name is copied.
    - `into` (optional) is a clean absolute path other than `/`. The default
      is `<state>/backup/<name>/pull/<n>`, where n counts pull sources from
      1, so reordering pulls moves their staging directories.
  - `require_content` (any kind): before the backup, the directory must
    answer within 30 seconds and hold something; a file must be non-empty.
    This catches an unmounted disk or share before restic records an empty
    tree.
  - Mount and staging directories must be unique and not nested in each
    other. They must not equal, contain or sit inside a `path` source: a
    mount would hide those files, and a pull would delete them.
- `exclude_file` is a clean absolute path. `excludes` holds at most 256
  non-empty patterns without control characters. `limit_upload_kib` is
  0-2^30 (restic `--limit-upload`).
- `retention` (optional; without it, nothing is forgotten):
  - The `keep_*` counts are 0-100000, and at least one must be set.
  - `prune_on` is a weekday, `daily`, or left out for never.
  - `max_unused` (`10%`, `5G` or `unlimited`; default `10%`) is allowed only
    with `prune_on`.
- `verify` (optional):
  - `schedule` has the same rules as the job's.
  - `read_data_subset` is `N%`, `n/t` or a size.
  - `restore_sample` restores one file per verify.
  - `sample_under` limits the sample to paths under the clean absolute
    paths listed, and is allowed only with `restore_sample`.
- `heartbeat` (optional) needs `env_file`, because the URL is a secret read
  from it. Variable names are `[A-Z_][A-Z0-9_]*`.
  - `gatus` needs `url_env`, `token_env` and `endpoint`. `verify_endpoint`
    is optional, and Gatus endpoint keys are `[A-Za-z0-9._-]`.
  - `healthchecks` and `uptime-kuma` take `url_env` and, optionally,
    `verify_url_env`; the whole check URL is the secret.
- `before` and `after` hold at most 16 commands each. Each command is an
  argv of at most 64 arguments. The program is a clean absolute path, and
  arguments are at most 4096 bytes without control characters (they may
  start with `-`). They run without a shell, as root, with
  `DISKYARD_BACKUP=<name>` set.

**Env files** (also for the status check) now accept `export NAME=VALUE`. A
heartbeat's variables (`url_env`, `token_env`, `verify_url_env`) are not
passed to restic. Every value in the env file is a secret: redacted from
logs, records and errors.

### Steps and the exact commands

Programs are found by name in `/usr/sbin`, `/usr/bin`, `/sbin` and `/bin`,
from a separate allowlist (`system.JobExec`): restic, rsync, ssh, lvcreate,
lvchange, lvremove, lvs, mount, umount. Hooks run by their own absolute
path.

Each program runs in its own session (setsid) with
`LC_ALL=C`, `PATH=/usr/sbin:/usr/bin:/sbin:/bin`, and `HOME` set to the
user's home from the account database: a systemd service has none, and ssh,
rclone and hooks look there. Then come the job's variables, which may not set
`LC_ALL`, `PATH` or `LD_*`. A stop sends SIGTERM to the process group, and
SIGKILL 30 s later. restic gets the env file, less the heartbeat's
variables, plus `RESTIC_CACHE_DIR=<state>/cache/restic` (the status check's
cache) unless the env file sets one.

`diskyard backup plan NAME` prints all of this for one job, as found on the
host, without secrets and without running anything. `R` below is
`restic --repo <repository>`; `H` is the host; `T` is `--tag a,b` when tags
are set.

| Step | Commands (timeout) |
|---|---|
| prepare | read the env file, work out the host |
| cleanup-leftovers | per LVM source: `umount <mount>` if mounted (per `/proc/self/mountinfo`); `lvs --noheadings -o lv_name vg/<snap>` and, if it exits 0, `lvremove -fy vg/<snap>` (2 min each); remove `<state>/backup/<name>/restore` |
| unlock | `R unlock` (10 min) |
| before | each hook (1 h each) |
| snapshot | per LVM source: `lvcreate -qq -s -n <snap> vg/lv`, `lvchange -qq -ay -K vg/<snap>`, mkdir, `mount -o <options> /dev/vg/<snap> <mount>` (2 min each) |
| pull | per pull source, with pick: `ssh -o BatchMode=yes -o ConnectTimeout=10 -- <dest> ls -1dp -- <path>` (2 min); keep lines in that directory whose base name matches and whose path passes the character rule; the last by name wins. Then, for a directory or no pick: `rsync -a --delete -e '<ssh> -o BatchMode=yes -o ConnectTimeout=10' <dest>:<path> <into>/` (no timeout). For a picked file: `rsync -a --delete --delete-excluded --include=/<file> --exclude=* -e ... <dest>:<dir>/ <into>/`, so only the newest file is kept |
| guard | `require_content` sources (30 s each) |
| backup | `R backup --json --host H T [--limit-upload N] [--exclude-file=F] [--exclude=P]... -- <dirs in source order>` (no timeout) |
| forget | with retention: `R forget --host H T --keep-daily N ...` (1 h) |
| prune | on `prune_on` (local weekday of the start, or daily): `R prune --max-unused M` (no timeout) |
| after | each hook (1 h each) |
| cleanup | as cleanup-leftovers, LVM sources only |
| heartbeat | see below |

- A failed step stops the run. The steps after it are skipped, except:
  - after runs whenever unlock succeeded (so a service a before hook stopped
    is started again);
  - cleanup always runs;
  - the heartbeat is always sent.
- A failure in after or cleanup after an earlier failure is appended to the
  first error.
- On SIGTERM or SIGINT (unit stop, Ctrl-C), the running command gets SIGTERM
  and the run is marked "Run stopped (SIGTERM or SIGINT) during <step>.". after and cleanup then run
  on a fresh 3-minute context, and the heartbeat is sent.
- restic backup's JSON lines:
  - `status` and `verbose_status` stay out of the log;
  - `error` lines are counted, and the first three are kept;
  - `summary` gives the record's summary and snapshot id.
- Exit 3 (some files unreadable) makes the run a **warning**: the snapshot
  is kept, retention still runs, and the run counts as failed for the
  heartbeat and alerts. Any other non-zero exit fails the run, with restic's
  last stderr lines (JSON `exit_error` unwrapped).

Verify (`diskyard backup verify NAME`) shares the job's lock.

| Step | Commands |
|---|---|
| prepare | env file, host, remove `<state>/backup/<name>/restore` |
| unlock | `R unlock` (10 min) |
| check | `R check [--read-data-subset=S]` (no timeout) |
| sample | with `restore_sample`: `R ls --json --host H T latest` (1 h), then `R restore <snapshot id> --target <state>/backup/<name>/restore --include=<path, glob-escaped>` (1 h); restore dir removed after |
| heartbeat | to `verify_endpoint` / `verify_url_env`, if set |

How the sample is chosen:

- It is one regular file of 1,000 to 50,000,000 bytes from the listing,
  under `sample_under` if set, picked uniformly by reservoir sampling, so the
  listing is never held in memory.
- Paths that are not clean, or that hold control characters, are skipped.
- The restored file must exist, be a regular file and have the listed size.

### Heartbeats

| Kind | Success | Failure |
|---|---|---|
| gatus | `POST $URL/api/v1/endpoints/<endpoint>/external?success=true&duration=<s>s`, `Authorization: Bearer $TOKEN` | same with `success=false&error=<why>` |
| healthchecks | `POST $URL`, body `ok` | `POST $URL/fail`, body the error |
| uptime-kuma | `GET $URL?status=up&msg=OK&ping=<ms>` | `status=down&msg=<why>` |

- The error text is collapsed to one line of at most 300 characters.
- The URL must be https. Plain http is allowed only to a loopback, private
  or link-local IP literal, the same rule as alert webhooks.
- Redirects are not followed.
- Delivery makes up to 3 attempts, 2 s and 5 s apart, on a network error,
  a 5xx or a 429. Each attempt has a 15 s timeout.
- A failed heartbeat does not fail the run. It is stored as the record's
  `heartbeatError`, which names only the scheme and host, never the path,
  query or token.
- A second run refused by the lock sends nothing.

### State files

All of a job's files are in `<state dir>/backup/<name>/` (mode 0700), where
the state dir is the state file's directory. Each file is written atomically
(temp file and rename) with mode 0600.

- `run.json`, `verify.json`: the latest record of each kind, rewritten at
  each step.
- `history.json`: the last 30 finished records of both kinds, newest first.
- `run.log`, `verify.log`: the latest run's log, with the previous run's in
  `.1`.
  - Lines are timestamped and redacted.
  - A log is capped at 16 MiB.
  - `diskyard backup run` also prints each line to stdout, so the journal
    has it.
- `lock`: flock, shared by backup and verify, and released when the process
  ends, so it is never stale. A run that cannot take it within 2 s fails at
  once with "backup NAME is already running". The web service tests it with
  a non-blocking shared lock.
- `request-backup.json`, `request-verify.json`: `{trigger, at}`, left by the
  daemon for the run it starts. The run takes and deletes it. One that is
  missing, older than an hour or in the future means `manual`.
- `scheduler.json`: `{since, lastBackup, lastVerify, startError}`, written
  by the daemon.
- `snap/`, `pull/`, `restore/`: the default mount, staging and restore
  directories.

A record (`job.Record`, the same in files, API and MCP):

```json
{"kind": "backup|verify", "trigger": "schedule|catch-up|manual",
 "started": "RFC3339", "finished": "RFC3339|null",
 "state": "running|ok|warning|failed", "step": "", "error": "",
 "durationSeconds": 0, "snapshotId": "8 hex|[redacted]",
 "summary": {"filesNew": 0, "filesChanged": 0, "filesUnmodified": 0,
             "dirsNew": 0, "dirsChanged": 0, "dataAdded": 0,
             "dataAddedPacked": 0, "totalFilesProcessed": 0,
             "totalBytesProcessed": 0} | null,
 "pruned": false, "sampledFile": "", "heartbeatError": ""}
```

- `step` is the running step, or the step that failed. Errors are at most
  1000 characters.
- A record that says `running` while nobody holds the lock is shown as
  `failed`, with error "interrupted: the run didn't finish (the
  server restarted or the process was killed)".

### Units

`packaging/diskyard-backup@.service` runs `/usr/local/bin/diskyard backup
run --config /etc/diskyard/config.json %i`, and
`packaging/diskyard-backup-verify@.service` runs `backup verify` the same
way. Both are installed into `/etc/systemd/system/` next to
`diskyard.service`; nothing needs enabling, because the daemon starts them.

- `Type=oneshot`, `TimeoutStartSec=infinity`.
- `KillMode=mixed` with `TimeoutStopSec=5min`, so diskyard gets SIGTERM
  first and can clean up.
- `Nice=19`, `IOSchedulingClass=idle`, `CPUSchedulingPolicy=batch`. The run
  also lowers itself (`setpriority` and `ioprio_set` on every thread), so
  `diskyard backup run` by hand is gentle too.
- `After=` and `Wants=network-online.target`.
- No filesystem sandboxing, on purpose, as the unit's comment says: a run
  needs device-mapper, mounts, arbitrary source paths and hooks that manage
  other services.

The web service keeps its sandbox; starting a unit only needs D-Bus
(`AF_UNIX`), which it already has. A config other than the default path
needs a drop-in that overrides `ExecStart` in both units.

### Scheduler

`diskyard serve` with any job runs `App.RunJobs`, which looks at every job
every 30 s:

- A job first seen is given `since = now` in `scheduler.json`, so a new job
  waits for its first scheduled time.
- The last start is the later of `scheduler.json`'s `lastBackup` and
  `run.json`'s `started`.
- A run is due when the latest scheduled time at or before now is after
  both the last start and `since`.
  - Its trigger is `schedule`, or `catch-up` if it is more than 10 minutes
    late.
  - Any number of missed times give one catch-up run, like
    `Persistent=true`.
- Starting a run writes the request file, then runs
  `systemctl start --no-block diskyard-backup@NAME.service` (or
  `diskyard-backup-verify@`).
  - The start time, and the start error if any, go in `scheduler.json`, so
    a failed start is not retried until the next scheduled time.
  - A failed start is an alert, `job:NAME:start-failed`. Its message is
    the same sentence the API gives (below): for a unit that is not
    installed (systemctl exit 5, or "Unit ... not found"), "The unit
    diskyard-backup@.service is not installed, so
    diskyard-backup@NAME.service can't start. Copy packaging/diskyard-backup@.service to
    /etc/systemd/system/ and run "systemctl daemon-reload"."; for any other
    refusal, "systemd would not start UNIT: " and systemctl's own message
    (white space collapsed, at most 300 characters).
- While the lock is held nothing starts. A backup that is due goes before a
  verify that is due.
- When a run's or a verify's `finished` changes, the status check reads
  that one backup again at once (`Checker.RecheckOne`: only that entry, not
  rate-limited), so the new snapshot shows within seconds. The first run a
  job ever has counts: a record first seen already finished, or a job that
  had no record at the previous look, is a change. (Before this, the first
  run never triggered a recheck, and the recheck it would have asked for
  went through the rate limit below and was dropped.)
- `POST /api/backups/check` (and the full recheck after a reset) is limited
  to one full check a minute, counted from when the last one started. A
  request inside that minute is no longer dropped: it is deferred until the
  minute is up and then runs. The "Run now" pretence on the fake host also
  rechecks its one entry when it ends.

Schedule times are local wall-clock times, worked out with `time.Date` in
the local zone:

- On the day clocks go forward, a time in the skipped hour runs that much
  later (02:30 becomes 03:30).
- On the day they go back, the time is one of the two instants, whichever
  Go picks. Due-ness compares instants with the last start, so the job runs
  once that day, never twice.
- A host time-zone change takes effect at the next look.

### API, MCP, features

- `GET /api/backups`: each entry of `backups` is the old status plus `job`.
  That is `null` without a job, else:

  ```json
  {"schedule": {"at": "02:30", "days": ["mon"], "dayOfMonth": 0, "text": "02:30 on mon"},
   "nextRun": "RFC3339|null", "running": false, "runningKind": "backup|verify|",
   "step": "", "lastRun": Record|null, "lastVerify": Record|null,
   "verifySchedule": Schedule|null, "nextVerify": "RFC3339|null",
   "sources": [{"kind": "path|lvm|pull", "label": "/srv/documents", "requireContent": true}],
   "retention": {"keepLast": 0, "keepDaily": 7, "keepWeekly": 4, "keepMonthly": 12,
                 "keepYearly": 0, "pruneOn": "sun", "maxUnused": "10%"} | null,
   "heartbeat": {"kind": "gatus", "verify": true} | null,
   "startError": "", "error": ""}
  ```

  `error` says why the job's state files could not be read. The rest of
  the response (`checking`, `problems`, `shares`) is unchanged.
- `POST /api/backups/{name}/run` and `POST /api/backups/{name}/verify`:
  - They need an admin (session or admin key) and are audited as
    `backup.run` / `backup.verify`, target the name.
  - Success is `202 {"name": "offsite", "kind": "backup|verify", "unit": "diskyard-backup@offsite.service"}`,
    with `unit` set to `""` on the fake host.
  - `409 running` while a run of the job holds its lock.
  - `404 not_found` for an unknown backup, or one without a job.
  - `422 invalid` for verify on a job without `verify`.
  - `503 start_failed` when systemd would not start the unit, with the
    sentence above (unit not installed, or systemctl's own message). The
    server log line is `backup run "NAME": start_failed: <sentence>`, never
    `internal:`. `500 internal` is left for systemctl itself not running.
- `GET /api/backups/{name}/log?which=run|verify` (any signed-in role):
  `{"name", "which", "text", "truncated"}`, the last 64 KiB starting at a
  line. `text` is `""` when there is no log yet; any other `which` is a 422.
- `GET /api/backups/{name}/history` (any role): `{"runs": [Record...]}`,
  newest first.
- `GET /api/session` `features.backupJobs`: true when any backup has a job.
- MCP:
  - `get_backups` includes `job` and describes it.
  - `run_backup {name, verify?}` is a changing tool, listed only when
    changes are allowed, and returns the 202 body.
- Alerts: the source is `jobs` (key prefix `job:`), with these keys:
  - `job:NAME:run-failed`: the last backup failed or was a warning;
  - `job:NAME:verify-failed`;
  - `job:NAME:start-failed`.

  A job whose state cannot be read marks the source failed, carrying its
  earlier problems forward, rather than clearing them.

### Command line

| Command | Does |
|---|---|
| `backup list [--json]` | each job: schedule, next run, last run and state, last verify; `--json` is `[{name, job}]` with `job` as above |
| `backup plan NAME` | every step and command of a run and a verify, changing nothing |
| `backup run NAME` | a backup run now, in the foreground (what the unit runs) |
| `backup verify NAME` | a verify run now |
| `backup log NAME [--verify]` | the end of the latest log |

- All of these take `--config`, and must run as root.
- `list`, `plan` and `log` also take `--dev`. `run` and `verify` refuse it.
- The exit status is non-zero when the run did not end ok: failed, warning,
  already running.

### Dev and demo

On the fake host (dev and demo) nothing runs:

- The scheduler does nothing.
- A job with no history is seeded on first view with a week of nightly
  runs. One of them is a warning, and there is a verify six days back.
- "Run now" pretends a run: running through three steps, 2 s each, then ok
  with a new snapshot id and summary, and rechecks that backup's status.
- Every seeded or pretended run writes the log a real run would
  (`job.DemoLog`): the steps, the exact commands (repository redacted with
  `RedactURLPassword`, env file named, no value from it), restic's summary
  and the heartbeat to `https://status.example.com`. Seeding writes
  `run.log` (the newest run), `run.log.1` (the warning run) and
  `verify.log`; a pretended run moves the old log to `.1` first.

The demo's `offsite` entry has a job (LVM, pull, guard, retention, verify,
gatus heartbeat). Its env file is written with made-up values, and its
history is reseeded at every reset.

### Also fixed

The status check now redacts an env-file secret found in a snapshot id
before cutting the id to 8 characters, for every kind. It used to cut first,
so part of a secret could slip through. The full ids are kept (unexported)
for this, and covered by `TestSecretIDRedactedBeforeTruncation`.

## Replication to another server

Replication keeps a copy of a share's snapshots on another pool or another
server: `zfs send | zfs receive` for a ZFS dataset, `btrfs send | btrfs
receive` for a Btrfs subvolume. Each run sends only what changed since the
last one; the copy has the same history of snapshots as the share and is
only as good as the last run. The code is `internal/repl` (commands, plan,
run, SSH, state, the fake), `internal/app/replication.go` (views,
scheduler, problems) and `internal/app/replsettings.go` (the page's
settings, keys, trust, set-up, test).

Not in scope: receiving copies as a managed feature, whole pools,
syncoid or sanoid, promoting a copy or failing over, mbuffer and
compression of the stream.

### Which shares

Only a share whose folder is a ZFS dataset or a Btrfs subvolume of its own
(`Volume.Snapshottable`). Any other share is refused with one sentence
(`repl.NotReplicable`): it has no snapshots to send; keep a copy with a
backup. The copy suits the folder (`repl.TargetMismatch`): a dataset's copy
is a dataset, a subvolume's goes in a Btrfs subvolume, and a copy on this
server is never the share's own dataset or folder, inside it or above it.

### Config

`replications` in the config file, one entry per share; the page's are in
`settings.json`'s `replications` section, and the config file's entry wins
by share name (the page's is then not in use, as with backups).

```json
"replications": [{
  "share": "media",
  "target": {"host": "backup.example.com", "port": 22, "user": "diskyard",
             "dataset": "tank/copies/media"},
  "schedule": {"at": "01:00", "days": ["mon"]},
  "limit_kib": 20480,
  "keep": {"hourly": 24, "daily": 14, "weekly": 8, "monthly": 12}
}]
```

- `target.host` empty is this server (then no `port` or `user`); exactly
  one of `dataset` (ZFS) and `path` (Btrfs) is set. `user` is required for
  another server (the page fills in `diskyard`); a Btrfs copy on another
  server needs `root`, since `btrfs receive` does.
- Validation (`system.ValidateReplications`, `internal/model`): the share a
  valid name; the host a DNS name or an IP literal, never starting with a
  dash, no white space or control characters (`ValidateReplHost`); the port
  1 to 65535; the user lower-case letters, digits, `_` and `-`, starting
  with a letter or `_`, at most 32 (`ValidateSSHUser`); the dataset by ZFS's
  own rules, with a parent, never a pool's root (`ValidateZFSDataset`); the
  Btrfs folder absolute, in its simplest form, not `/`, no control
  characters (`ValidateBtrfsTarget`). Spaces and other characters a dataset
  or folder may have are allowed: every far argument is single-quoted
  (`model.ShellQuote`) and every local one is its own argv word. The unit
  tests feed hostile names (quotes, `$(...)`, `;`, newlines, leading
  dashes) to the validators and to the quoting, and the command allowlist
  (`repl.CheckCommand`) checks each argv before it runs.
- `schedule` absent: the replication runs after each scheduled snapshot of
  the share (the run starts when the share's snapshot run has finished ok
  or with a warning, with a snapshot the scheduler has not yet replicated
  after). A share with no snapshot schedule then runs daily at 03:00, and
  the page says so. `schedule` present: the backup job schedule's shape and
  `sched.Due`, catch-up included.
- `keep` absent keeps everything sent on the copy. Present, it prunes the
  copy by the snapshot keep rule's shape, over the snapshots diskyard sent
  only (by name and ZFS guid, or Btrfs received UUID), never the newest one
  both sides have; it needs `destroy` in the far account's `zfs allow`.
- `limit_kib` caps the stream in the Go pipe (an average since the start,
  in chunks of a tenth of a second); 0 is no limit.

### SSH, owned by diskyard

- diskyard's own ed25519 key: `ssh-keygen -q -t ed25519 -N '' -C
  diskyard-replication -f <secrets>/replication_ed25519`, made when the page
  shows the set-up steps or by `diskyard replicate key` (audited
  `replication.key`). The private key is 0600 in the secrets directory; the
  trusted host keys are `<secrets>/replication_known_hosts`. Root's
  `~/.ssh` is never read or written.
- Every ssh: `ssh -F none -o BatchMode=yes -o StrictHostKeyChecking=yes -o
  UserKnownHostsFile=<file> -o GlobalKnownHostsFile=/dev/null -o
  UpdateHostKeys=no -o CheckHostIP=no -o IdentitiesOnly=yes -o
  IdentityAgent=none -o ConnectTimeout=15 -o ServerAliveInterval=30 -o
  ServerAliveCountMax=4 -o LogLevel=ERROR -T -x -a -i <key> -p PORT -l USER
  -- HOST 'env' 'PATH=...' 'zfs' ...`. No shell on this side (argv to
  `exec`); on the far side every word is single-quoted, so the far
  account's login shell must be POSIX.
- Trust: the page (or `diskyard replicate trust HOST`) runs `ssh-keyscan
  -T 10 -t ed25519,ecdsa,rsa -p PORT -- HOST` and shows each key's SHA256 fingerprint. The admin
  checks it on the server and trusts it; trusting scans again and keeps a
  key only if the server still offers the very fingerprint shown (audited
  `replication.trust`). A changed key is a hard failure of every run and of
  the test: it is never accepted on its own, and the page warns, shows the
  old fingerprint and asks before trusting a new one.
- Set-up steps the page shows (`repl.Setup`), exact commands with the real
  key: `useradd --system --create-home --shell /bin/sh --password '*' USER`
  (a password that matches nothing but is not `!`, which sshd without PAM
  refuses); the key installed as `restrict ssh-ed25519 ...` in the account's
  `authorized_keys`; `zfs create -p PARENT`; and `zfs allow -u USER
  create,mount,receive PARENT` (`zfs-allow(8)`, `zfs-receive(8)`: `receive`
  to receive, `create` to make the copy's dataset, `mount` which `receive`
  needs; `destroy` too when the copy is pruned). Btrfs: `btrfs subvolume
  create PATH`, and the page says honestly that the account is root.

### A ZFS run

1. Look: the share's dataset and encryption, its snapshots and bookmarks;
   the copy's dataset, its `receive_resume_token` and its snapshots.
2. A share without a snapshot schedule: take `diskyard-daily_<UTC>` under the
   share's snapshot lock, so the pruner treats it like the others.
3. A resume token: `zfs send -t TOKEN | zfs receive -u -s TARGET`, then go on.
4. Plan (`repl.Plan`): the newest snapshot both sides have is found by guid,
   not name. None on a new copy: send the oldest diskyard snapshot in full,
   then each newer one with `-i` (only diskyard's own snapshots, so the
   copy's history matches the share's schedule). Diverged (the copy has
   snapshots after the common one, has no snapshot in common, or exists
   with none): fail with one sentence and the two ways out (roll the copy
   back there, or a new target), and change nothing; there is no `-F`,
   ever. A copy written to since its newest snapshot is found when `zfs
   receive` refuses the stream, and is worded the same way.
5. Send: `zfs send -L -e -c [-i BASE] SNAP`, or `-w` (raw) for an
   encrypted dataset, piped in Go to `zfs receive -u -s TARGET` (unmounted,
   resumable). The pipe (`repl.Pipe`) keeps both exit codes and both stderr,
   counts bytes against `zfs send -n -P`'s estimate for progress, and applies
   the limit.
6. After each send: `zfs bookmark SNAP SHARE#NAME`, and the bookmark before
   it is destroyed. The next run can start from the bookmark even once the
   snapshot is pruned here; bookmarks, not holds, so the share's own pruner
   is never blocked. A snapshot this run took itself, and earlier ones it
   took, are removed once the copy has a newer one.
7. Prune the copy when `keep` is set.

A stopped run (`SIGTERM` to the unit) leaves the receive's partial state
on the copy; the next run resumes it. Outcomes: `ok`, `warning` (sent, but
pruning or removing its own snapshot did not fully succeed), `failed`,
`stopped`.

### A Btrfs run

`btrfs send -q [-p PARENT] SNAP | btrfs receive DIR`. The parent is the
newest share snapshot whose UUID is the received UUID of a read-only
subvolume in DIR; with none, the first send is full. A subvolume in DIR
of the same name that did not come from the share is a divergence, as
above.

### Units and state

- `packaging/diskyard-replicate@.service`: oneshot, `ExecStart=diskyard
  replicate run-unit --config /etc/diskyard/config.json %i`,
  `KillMode=mixed`, `TimeoutStopSec=2min`, idle IO, batch CPU, Nice 10,
  `NoNewPrivileges`. No mount namespace or `ProtectHome`: it runs `zfs` and
  `btrfs` against the pools and ssh with its own files. One run per share
  (a lock in the state directory).
- The web service only starts units (`systemctl start --no-block`) and
  reads state; on the fake host the run is a goroutine.
- State per share in `<state>/replication/<share>/`: `run.json` (the run
  going on or the last, with its progress), `history.json` (the last 50),
  `copy.json` (what was sent, by name and guid, the newest, the snapshots
  runs took), `scheduler.json` and `run.log`.

### Status, problems, alerts

Each replication's view: the last run, whether one runs now, the next run,
the newest snapshot here that the copy should have and the copy's newest,
how far the copy is behind (`behindSeconds`), whether the share is sent raw,
whether the server is trusted, a start error, and its problems. The alert
source is `replication` (key prefix `replication:`, between `snapshots` and
`services`); all degraded:

- `replication:SHARE:failed`: the last run failed (its sentence);
- `replication:SHARE:behind`: the copy is more than twice its interval
  behind the share (the share's smallest snapshot period, or the longest
  gap in the replication's own schedule), and no run is going on;
- `replication:SHARE:start-failed`: the unit could not be started;
- `replication:SHARE:missing`: an entry for a share that is gone;
- `replication:settings`: the page's replications could not be read (the
  config file's still run).

A stopped run is not a problem. `diskyard_problems{source="replication"}`
counts them.

### API, command line, MCP

- `GET /api/replications`, `GET /api/replications/{share}` (404 when the
  share is not replicated), `GET .../history` (`{runs}`), `GET .../log`;
  `POST .../run` (202; audited `replication.run`) and `POST .../stop` (202;
  `replication.stop`).
- Admin only, never an app's OAuth token, like the backup settings:
  `POST /api/settings/replications`, `PUT` and `DELETE
  /api/settings/replications/{share}` (`replication.settings.add`,
  `.change`, `.remove`; remove refuses while a run goes on and leaves the
  copy), `POST /api/settings/replications/setup` (the steps; may make the
  key), `.../test` (signs in as a run would, asks `zfs version` or `btrfs
  version` there and looks for the parent dataset or the subvolume; sends
  nothing), `.../scan` and `.../trust` (`{host, port, fingerprint}`).
- Live event `replication` (`{"share": ...}`): set up, changed, removed, a
  run started, moved on or ended.
- Command line: `diskyard replicate list|show SHARE|run SHARE|stop SHARE|log
  SHARE|key|trust HOST [--port N] [--fingerprint SHA256:...]|remove SHARE`,
  and `run-unit SHARE` (what the unit runs; refuses `--dev`). All but
  `run-unit` take `--dev DIR`.
- MCP: `get_replications` (read) and `run_replication` (a change).
- A run's audit line is `replication.finished` by `diskyard` via
  `replication`.

### The page

Backups page, "Replication": a card per replication, admins
add through the add choices ("Replicate a share", a form in three steps: what and where, when, set it up there).
A share's snapshot dialog says in one line where it is replicated. Viewers
see the cards without buttons. Help: `docs/replication.md`.

### Dev and demo

- Dev: `replications.json` beside the other config parts, and
  `replication.json`, the fake world (`repl.FakeExec`): far servers with
  host keys, datasets and folders, speeds, `unreachable`, `refuseKey`, a
  `modified` copy, and this server's bookmarks. Every command a run makes,
  ssh and the quoted far command included, is played there and streamed
  through the real pipe, so first runs, incrementals, a stop and a resume,
  a changed copy, a changed host key and an unreachable server are the
  run's own code. A far server asked for its key for the first time gets
  one. The fake host's SSH files are in `<root>/replication-keys`.
- Demo: media replicated to `diskyard@backup.example.com:tank/copies/media`,
  healthy, with twelve runs of history; reset restores it. Its settings are
  config-level, so the page cannot change them ("In the demo, replications and
  trusted servers are read-only.").

### Decisions

- After each scheduled snapshot is the default: the copy is then at most
  one snapshot behind and no second schedule needs keeping in step. A share
  without a snapshot schedule falls back to daily at 03:00, and each run
  takes its own snapshot.
- Bookmarks, not holds: a hold would stop the share's pruner.
- The web service runs `ssh-keyscan`, `ssh-keygen` and the test itself
  (they are short); runs go through the unit.
- The far account gets `--password '*'`, not a locked password.

## Routine operations (`internal/maint`)

diskyard scrubs a ZFS pool, checks an md array and syncs and scrubs
SnapRAID, on demand and on a schedule, and keeps a history of each. It never
repairs anything: an md check only counts mismatches, a ZFS scrub repairs
only what ZFS itself repairs while reading, and diskyard never runs
`snapraid fix`, `zpool clear` or a `repair` write.

| Pool kind | Operations | What runs |
|---|---|---|
| `zfs` | `scrub` | `zpool scrub POOL`; a stop is `zpool scrub -s POOL` |
| `mdadm` | `check` | `check` written to `/sys/block/mdX/md/sync_action`; a stop writes `idle`; the result is `mismatch_cnt` |
| `snapraid` | `sync`, `scrub` | `snapraid -c /etc/snapraid.conf diff`, then `sync`; `scrub -p N -o M` (defaults 8 and 10) |

Every pool the storage report finds offers its operations on demand,
scheduled or not. SnapRAID is one pool named `snapraid`.

### What is shared with backup jobs

A maintenance run is a second kind of job, built from the same parts. What
moved into `internal/sched` is used by both `internal/job` and
`internal/maint`, unchanged in behaviour for jobs:

- `Prev`, `Next`, `Due` and `Describe` (the schedule rules of "Scheduler"
  above: local wall-clock times, one catch-up run after any number of missed
  times, `catch-up` when more than 10 minutes late), and the trigger words.
- The state helpers: strict JSON reads, atomic writes, the flock `lock`
  (never stale, 2 s wait), request files (`TakeRequest`) and the run log
  (timestamped lines, rotated to `.1`, capped at 16 MiB, echoed to stdout so
  the journal has it).
- In `internal/app`, `startUnit` writes the request, runs `systemctl start
  --no-block`, records the start and any start error, and publishes the
  event; `startFailure` turns systemctl's refusal into the same sentences
  (unit not installed, with the template derived from the unit name, or
  systemctl's own words), and `503 start_failed` in the API.
- The scheduler has the same shape as `RunJobs`: a look every 30 s, `since`
  on first sight, the last start the later of the scheduler file and the
  record, nothing started while the lock is held, and one start per pool per
  look.
- A record that says `running` while nobody holds the lock is shown as
  `failed` with "The run was interrupted by a restart or a killed
  process. Start it again." A run's end is noticed by the next
  look (a storage event, and a storage probe so the pool's own state shows
  it), the way a job's end triggers a recheck.

What differs: a request carries who started it and "sync anyway"
(`{trigger, at, by, force}`; both are dropped from a `schedule` or
`catch-up` request, and a manual one's `by` is cut to 200 characters), the
history keeps 50 runs, and the lock is per pool, not per job.

### Config

```json
"maintenance": [
  {"pool": "tank", "operation": "scrub", "schedule": {"at": "03:00", "day_of_month": 1}},
  {"pool": "md0", "operation": "check", "schedule": {"at": "02:00", "day_of_month": 15}},
  {"pool": "snapraid", "operation": "sync", "schedule": {"at": "01:30"},
   "max_deleted": 50, "max_updated": 500},
  {"pool": "snapraid", "operation": "scrub", "schedule": {"at": "04:00", "days": ["sun"]},
   "scrub_percent": 8, "scrub_older_than_days": 10}
]
```

Checked when the config loads (`system.ValidateMaintenance`); any of these
is a load error naming the entry, "config: maintenance entry N (POOL OP):
...":

- at most 64 entries; `schedule` is required and is the backup job schedule;
- `pool` is a valid ZFS pool name (`^[A-Za-z][A-Za-z0-9_.:-]{0,199}$`, not
  `mirror`, `raidz`, `draid`, `spare` or `log` at the start, not `c`
  followed by a digit) or md name (`md` then 1-6 digits, or `md_` and up to 32
  of `[A-Za-z0-9_]`); `snapraid` passes as a ZFS-shaped name;
- `operation` is `scrub`, `check` or `sync`; the same pool and operation
  twice is refused;
- `scrub_percent` (1-100) and `scrub_older_than_days` (0-3650) only on a
  scrub of `snapraid`; `max_deleted` and `max_updated` (0-1000000000) only on
  a sync.

Whether the pool exists, and whether its kind offers the operation, is not a
load error: pools come and go. Once every pool backend has been read without
error, an entry whose pool is missing is the problem
`maintenance:POOL:OP:missing`, and one whose pool does not offer the
operation (a check of a ZFS pool) is `maintenance:POOL:OP:unsupported`.

### Guards

Before every run, in the run itself (the web service only reads):

- One operation per pool: the pool's lock. A second start is `409 running`,
  and a scheduled one is skipped.
- ZFS: refused when the pool is `FAULTED`, `UNAVAIL` or `SUSPENDED`, while
  it resilvers, or while a scrub started elsewhere runs; a paused scrub is
  resumed (`zpool scrub` resumes it). A resilver that starts during a scrub
  shows as the step "waiting for a resilver"; the kernel orders the two.
- md: refused for raid0, linear or an array without `sync_action`, an
  array that is not running (`array_state` inactive, clear or suspended),
  a degraded one (`degraded` not 0), or one already checking, repairing,
  resyncing, recovering or reshaping. A check that sees the array degrade, or
  start anything other than its check, ends as failed.
- SnapRAID, before diff:
  - `/etc/snapraid.conf` must list data disks, a content file and parity;
  - each data disk's directory must exist and must not be on the root
    filesystem (walking up to the first existing directory and comparing
    `st_dev` with `/`), so an unmounted disk is "isn't mounted";
  - each content file's directory must exist; with no content file anywhere
    a first sync is allowed and a scrub is refused ("Run a sync first."); with
    some present and some missing, refused.
- SnapRAID sync: `diff` runs first. Exit 0 or 2 (2 means differences) with
  its complete summary (all seven counts and the closing line) goes on; any
  other exit or a cut summary is failed.
  - "All the files previously present are missing" (a disk not mounted) is
    refused, always, even with sync anyway.
  - No differences: ok, "Sync finished: nothing changed since the last
    sync.", and no sync runs.
  - More removed than `max_deleted` (50) or more updated than `max_updated`
    (500): refused, "Sync refused: 212 files would be removed from parity,
    more than the 50 allowed. If that's expected, use Sync anyway."
  - Sync anyway (`force`) passes those two limits only. It is accepted only
    on a SnapRAID sync started by hand by an admin (`422 invalid`
    otherwise), recorded in the run (`force: true`, `by`) and audited as
    `pool.sync.force`. A scheduled run never forces.
- A ZFS scrub's outcome is `errors` when the scan line reports errors, when
  the pool has data errors, or when the scrub repaired anything ("repaired
  N" in `zpool status -p`): ZFS counts damage it repaired from redundancy
  as 0 errors, but a disk returned bad data, so the result says to check
  its SMART health and `zpool clear` the counts.
- No `snapraid touch`: it changes files' sub-second timestamps on the data
  disks, which is a change to people's files, and diskyard owns only what
  it generates. A sync then reports zero-sub-second files the way SnapRAID
  always does.
- The change lock (`app.lock`, for the share files) is not taken. A run
  touches no generated file, and holding the lock for a day-long scrub would
  stop every share change. The pool lock is the only lock.

### Safety

- The instance name `KIND-OPERATION-POOL` is the only input a unit gets. It
  is parsed (`system.ParseMaintInstance`) and every part validated again
  before anything runs.
- Commands go through `system.MaintExec`, whose own allowlist
  (`CheckMaintCommand`) accepts exactly: `zpool scrub P`, `zpool scrub -s P`,
  `zpool status -p P`, and `snapraid -c /etc/snapraid.conf` followed by
  `diff`, `sync` or `scrub -p N -o M` (plain integers). The program must be
  an absolute, clean path in the runner's tool directories. No shell.
- The md writer (`system.WriteMDSyncAction`) writes only `check` or `idle`,
  only to `/sys/block/NAME/md/sync_action` after resolving symlinks and
  checking the resolved path is that array's attribute under `/sys`. It
  opens with `O_WRONLY|O_TRUNC|O_NOFOLLOW` and never creates a file. Reads go
  through the same check and an allowlist of attributes (`level`,
  `sync_action`, `sync_completed`, `degraded`, `array_state`,
  `mismatch_cnt`), 4 KiB at most.
- snapraid runs with its output split on carriage returns, so progress
  lines are seen; a stop sends SIGTERM (snapraid saves its state and says
  "Stopping for interruption") and waits up to 9 minutes before SIGKILL.

### Units and the sandbox

`packaging/diskyard-maintenance@.service` runs `/usr/local/bin/diskyard pool
run --config /etc/diskyard/config.json %i`: `Type=oneshot`,
`TimeoutStartSec=infinity`, `KillMode=mixed`, `TimeoutStopSec=10min`,
`Nice=19`, `IOSchedulingClass=idle`, `CPUSchedulingPolicy=batch`, and no
sandboxing (`zpool` needs `/dev/zfs`, the sysfs write needs `CAP_SYS_ADMIN`,
snapraid reads and writes every disk). Nothing needs enabling.

Every operation runs in that unit, never in the web service, whose sandbox
is unchanged except for one line. Found while checking it:
`PrivateDevices=yes` hides `/dev/zfs`, so `zpool list` and `zpool status`
failed inside the service and a ZFS pool never reached the storage page.
`diskyard.service` now has `BindPaths=-/dev/zfs` and `DeviceAllow=/dev/zfs
rw`, that one node and nothing else. The same setting hides `/dev/sd*`, and
SMART reads need `CAP_SYS_RAWIO`, which the service does not have, so
smartctl cannot read a disk from inside the service either; "Disk health
through a helper unit" fixes that.

Reviewed with it: `PrivateDevices=yes` gives the service a tmpfs `/dev`
with the pseudo devices and implies `DevicePolicy=closed`; systemd mounts a
`BindPaths=` entry under `/dev` after making that tmpfs, and a bind mount of
a device node keeps working there, so the pair is right and enough for
libzfs (which opens `/dev/zfs` read-write). With the `-` prefix a missing
`/dev/zfs` is skipped and the service starts; `DeviceAllow=` by path is
resolved once at start and only logged when the node is absent. Both are
settled at start, so the unit is ordered `After=zfs.target` (ordering only,
nothing pulled in), so that on a host whose ZFS module loads late the node
exists when the service starts; a module loaded after that needs a restart
of diskyard. The helper approach is not needed for zpool: it is one node,
the commands only read, and no capability is involved.

### State files

Each pool has `<state dir>/maintenance/<kind>-<name>/` (0700; files 0600,
written atomically):

- `<op>.json`: the latest record of that operation.
- `history.json`: the last 50 finished records of all its operations,
  newest first.
- `<op>.log` and `<op>.log.1`: the latest and previous run's log.
- `lock`, `request-<op>.json`, and `scheduler.json`: `{"operations": {"scrub":
  {"since", "lastStart", "startError"}}}`.

A record (`maint.Record`, the same in files, API and MCP):

```json
{"operation": "scrub|check|sync", "trigger": "schedule|catch-up|manual",
 "by": "", "force": false, "unit": "diskyard-maintenance@zfs-scrub-tank.service",
 "started": "RFC3339", "finished": "RFC3339|null",
 "outcome": "running|ok|errors|failed|refused|stopped",
 "step": "", "percent": 41.5, "result": "Scrub finished: no errors.",
 "durationSeconds": 0,
 "numbers": {"errors": 0, "repairedBytes": 0, "mismatchCount": 0, "equal": 0, "added": 0,
             "removed": 0, "updated": 0, "moved": 0, "copied": 0,
             "restored": 0, "fileErrors": 0, "ioErrors": 0, "dataErrors": 0} | null}
```

- `by` is the name of who started a manual run (`""` for a schedule or a
  terminal run); `unit` is `""` for a run in a terminal.
- `numbers` holds only what that operation reports: ZFS `errors` and
  `repairedBytes`, md `mismatchCount`, SnapRAID the diff counts and
  `fileErrors`, `ioErrors`, `dataErrors`.
- `result` is one sentence, at most 1000 characters, that says what to do
  next, for example "Check finished: 128 mismatched sectors. On raid1 this
  can be harmless (swap, or an interrupted write). Check again and look
  closer if the count grows."
- The run saves the record at each step, at the first percent, and then at
  each whole percent at most every 5 s. It reads progress every 5 s for md
  (`/proc/mdstat`'s "check = N%", which moves with every block, falling back
  to `sync_completed`, which the kernel moves only in sixteenths of the
  array) and every 10 s for ZFS (`zpool status -p`); SnapRAID reports its own
  progress lines. A stopped md check reads the percent once more before it
  writes `idle`, so "Check stopped at N%" is current.
- `GET /api/storage` reads every pool's records on each request, and the
  pool's own `state`, `summary` and `lastCheck` (SnapRAID and md) are worked
  out from them then too, so a finished run shows at once, not at the next
  storage probe. `/api/health` and the alerts are a separate look, reused for
  15 s.

### Storage status changes

- A SnapRAID pool's `lastCheck` is the last sync diskyard made, and its
  state is `healthy` after an ok sync, `degraded` when the last sync or scrub
  found errors, else `unknown`. Its summary says what diskyard knows and that
  runs started outside diskyard aren't shown. An array with a disk that is
  not mounted keeps the storage report's `degraded` and its summary.
- An md array's `lastCheck` is the last check diskyard made.
- A ZFS pool's `scrub-overdue` problem and alert, when no scrub of it is
  scheduled, end with " To scrub it monthly, add a scrub of
  NAME to maintenance in the config."

### API

`GET /api/storage`: each entry of `pools` gains (the report's own fields are
unchanged):

```json
{"operations": [{"name": "scrub", "label": "Scrub", "canStart": true, "reason": "",
                 "schedule": Schedule|null, "nextRun": "RFC3339|null",
                 "lastRun": Record|null, "startError": "",
                 "options": {"scrubPercent": 8, "scrubOlderThanDays": 10,
                             "maxDeleted": 50, "maxUpdated": 500} | null}],
 "running": {"operation": "scrub", "started": "RFC3339", "percent": 12.0,
             "step": "scrubbing", "trigger": "manual", "by": "admin",
             "canStop": true, "stopReason": ""} | null,
 "lastRun": Record|null, "maintenanceError": ""}
```

- `operations` is `[]` for a mergerfs mount. `options` holds the scrub
  options on a SnapRAID scrub and the limits on a sync (defaults filled in),
  else null. `reason` says why `canStart` is false (running, the pool
  resilvering or degraded, the tool not installed, ...). `canStop` is false
  for a run in a terminal ("... Stop it there with Ctrl-C.").
- `POST /api/storage/pools/{name}/{operation}`, body empty or
  `{"force": true|false}` (unknown fields refused): admin only, audited as
  `pool.scrub`, `pool.check`, `pool.sync` or `pool.sync.force`.
  - `202 {"pool": "tank", "kind": "zfs", "operation": "scrub", "force": false, "unit": "diskyard-maintenance@zfs-scrub-tank.service"}`;
    `unit` is `""` on the fake host.
  - `404 not_found`: no such pool, or not one of scrub, check, sync.
  - `422 invalid`: the pool does not offer that operation ("tank offers
    scrub, not check."), `force` on anything but a SnapRAID sync, or
    `canStart` false (the reason).
  - `409 running`: an operation holds the pool's lock.
  - `503 start_failed`: systemd would not start the unit.
- `POST /api/storage/pools/{name}/stop`: admin only, audited as
  `pool.stop`. `202 {"pool", "operation", "unit"}` once `systemctl stop
  --no-block` is accepted; the record says `stopped` when the run has
  stopped. `422 invalid` when nothing is running or the run is in a
  terminal, `404` for no pool.
- `GET /api/storage/pools/{name}/history` (any role, viewer key too):
  `{"runs": [Record...]}`, newest first.
- `GET /api/storage/pools/{name}/log[?operation=scrub|check|sync]` (any
  role): `{"pool", "operation", "text", "truncated"}`, the last 64 KiB;
  without `operation`, the latest run's. An operation the pool does not
  offer is 422.
- `GET /api/session` `features.maintenance`: always true (every pool offers
  its operations on demand).
- Events: `storage` with `{"pool": NAME}` when a run starts, moves or ends.

### Alerts and metrics

The alert source is `maintenance` (key prefix `maintenance:`, unreadable key
`maintenance:unreadable`, a health source between `jobs` and `services`):

- `maintenance:POOL:OP:failed`: the last run failed or was refused
  ("The last sync of snapraid was refused: Sync refused: ...");
- `maintenance:POOL:OP:errors`: the last md check or SnapRAID run found
  errors (a ZFS scrub's errors stay the storage report's `scrub-errors`);
- `maintenance:POOL:OP:start-failed`;
- `maintenance:POOL:OP:missing`, `:unsupported` (above).

All are degraded. A pool's records count even before the first storage
probe; once the pools have been read in full, a pool that is gone is left
out.

| Metric | Labels | Value |
|---|---|---|
| `diskyard_maintenance_last_run_timestamp_seconds` | `pool`, `kind`, `operation` | when the last finished run ended |
| `diskyard_maintenance_last_run_success` | same | 1 ok, 0 otherwise |
| `diskyard_maintenance_last_run_outcome` | same, `outcome` | 1 for the last outcome, 0 for the others |
| `diskyard_maintenance_last_run_duration_seconds` | same | seconds |
| `diskyard_maintenance_running` | same | 1 while running |
| `diskyard_maintenance_next_run_timestamp_seconds` | same | next scheduled run |

### Command line

| Command | Does |
|---|---|
| `pool list [--json]` | each pool: operations, schedules, next and last run, running |
| `pool scrub NAME`, `pool check NAME`, `pool sync NAME [--force]` | the operation now, in the foreground, audited as from the command line |
| `pool stop NAME` | stop the unit's run |
| `pool history NAME [--json]` | the last 50 runs |
| `pool log NAME [--operation OP]` | the end of the latest log |
| `pool run INSTANCE` | what the unit runs |

All take `--config` and need root; `scrub`, `check`, `sync` and `run` refuse
`--dev`. The exit status is non-zero unless the run ended ok.

### MCP

`get_pool_history {name}` and `get_pool_log {name, operation?}` are
read-only; `start_pool_operation {name, operation, force?}` and
`stop_pool_operation {name}` are changing tools, listed only when changes
are allowed. `get_storage` describes `operations` and `running`.

### Dev and demo

On the fake host nothing runs and the scheduler only notices runs:

- A start pretends the run: about 20 s in ten steps (a SnapRAID sync shows a
  diff step with counts first), moving the fake `zpool status`, `mdstat` and
  `sync_action` along, then ok with numbers, a record, a log and history. A
  stop ends it as stopped.
- The demo has tank (a monthly scrub schedule, a manual scrub and three
  scheduled ones), md0 (raid1, check offered, one manual check), and
  SnapRAID on three disks (a nightly sync and a weekly scrub; a week of
  syncs, one refused for 212 removed files and the forced sync after it,
  three scrubs). It is reseeded at every reset.
- `DIR/maintenance.json` holds the dev host's `maintenance` list.

## Performance history

How hard the server has worked and how full its pools are getting, over up
to two years, without a database and without running anything. Code:
`internal/history` (parsers, rings, the file, the forecast, the fake host),
`internal/app/history.go`, the Performance page (`Performance.svelte`,
`PerfChart.svelte`, `PerfSpark.svelte`, `ui/src/lib/perf.ts`).

### What is recorded

Every 10 seconds `diskyard serve` (and the demo) runs `App.RunHistory`,
which reads five files and nothing else: `/proc/diskstats`, `/proc/net/dev`,
`/proc/stat`, `/proc/loadavg`, `/proc/meminfo`. No command runs and nothing
joins the tool allowlist. Once a minute it also looks at `/sys/block` and
`/sys/class/net` to decide which disks and interfaces count.

| Group | Subject | Metric | Unit | From |
|---|---|---|---|---|
| `disk` | each disk, and `""` for all of them | `read`, `write` | B/s | sectors read and written (always 512 bytes) |
| `disk` | each disk | `busy` | % | time doing I/O (`io_ticks`), capped at 100 |
| `net` | each interface, and `""` for all of them | `in`, `out` | B/s | `rx_bytes`, `tx_bytes` |
| `system` | `""` | `cpu` | % | `/proc/stat` cpu line: 100 − (idle + iowait) share |
| `system` | `""` | `load` | — | 1-minute load average |
| `system` | `""` | `memory` | B | MemTotal − MemAvailable; capacity MemTotal |
| `space` | each pool | `used` | B | the last storage report; capacity the pool's size |
| `clients` | `smb` | `connected` | — | the last clients report |

- **Disks** are the entries of `/sys/block` that pass `PhysicalDiskName`,
  are not `hidden` and have a size. Left out: loop, ram, zram, device-mapper
  (LVM, LUKS, multipath), md, ZFS volumes (`zd*`), nbd, optical and floppy
  drives, NVMe per-path devices (`nvme0c0n1`), eMMC boot and RPMB areas.
  Everything left out sits on top of a counted disk, so including it would
  count the same bytes twice; partitions are not in `/sys/block` at all.
- **Interfaces** (`Shown`): never `lo`, never one with a `master` (a bridge
  or bond member: on Proxmox VE every guest's `tap`, `veth`, `fwpr` and
  `fwln` port and the physical port under `vmbr0`). Of the rest, one that
  holds an address (a route in `/proc/net/route`, or an IPv6 address in
  `/proc/net/if_inet6` that is not link-local) or a physical device
  (`/sys/class/net/X/device` exists) that is up. A guest's firewall bridge
  (`fwbr`) has neither, so it is left out too. The bridge carries its
  members' traffic, so the total is not counted twice.
- **Space and clients** come from what diskyard already holds
  (`shared.peek` of the storage and clients reports the monitor reads), if
  read in the last 15 minutes. The history never starts a probe of its own.
  A pool without both a size and a used figure (Linux RAID, SnapRAID)
  has no line. Nor has an LVM volume group: its used figure is
  the space handed to its volumes, and a group that is fully handed out
  is normal, not a pool about to fill.
- Caps: 32 disks, 16 interfaces, 16 pools. Past a cap the subject is not
  recorded and the view's notes say so; when a subject has to make room,
  the one whose newest data is oldest goes.

### Rates, resets and gaps

A rate is the counter's change over the time between two readings, and is
recorded only when there is a previous reading, the time between is from 1
to 25 seconds, the counter did not go back, and the rate is under 10^12 per
second. Anything else (the first reading, a pause, a clock that moved, a
counter reset by a reboot or a device coming back, a 32-bit wrap) records
nothing for that step, so it shows as a gap, never as a spike or a negative
rate. Downtime is a gap. Values are kept as float32.

### Tiers

Each series has four fixed rings; each bucket holds the mean and the peak of
the 10-second samples in it (NaN when nothing was recorded).

| Tier | Step | Kept | Buckets |
|---|---|---|---|
| 0 | 10 s | 1 hour | 360 |
| 1 | 1 min | 1 day | 1440 |
| 2 | 15 min | 30 days | 2880 |
| 3 | 1 day (UTC) | 2 years | 730 |

A sample goes into all four at once; a bucket's mean is the mean of the
samples that reached it. Peak is always the highest single 10-second sample.
Memory held is at most about 6.6 MB (every series at every cap); a host
with 12 disks and three interfaces holds about 2 MB.

### The file

`history.json.gz` beside the state file (`/var/lib/diskyard`), written with
`fileutil.WriteAtomic`, mode 0600, every 10 minutes and when the server
stops. One gzip-compressed JSON document: `version` (1), `savedAt`,
`since`, and per series its key, capacity and four tiers, each ring as
little-endian float32s in base64. Reading is strict: the version, each key
against the known groups and metrics, no duplicates, each tier's step and
size, no unknown fields, and the series count against the caps; a failure
changes nothing in memory. The file is at most `MaxFileBytes` (10 MiB)
decompressed; the most this build can write is about 8.6 MB.

A file that cannot be read (damaged, or written by a newer diskyard,
`ErrNewer`) is never overwritten: at start it is renamed to
`history.json.gz.unreadable` (replacing an older one), the log says so, the
view's notes say so, and recording starts afresh. A failed save is logged
once and retried at the next save.

### Range views

`View(range)` reads one tier and combines buckets so each range is at most
720 points:

| Range | Tier | Point | Points |
|---|---|---|---|
| `hour` | 0 | 10 s | 360 |
| `day` | 1 | 2 min | 720 |
| `month` | 2 | 1 hour | 720 |
| `year` | 3 | 1 day | 365 |

Each series has `mean` (null for no data), `peak` (absent for the hour,
where a point is one sample), `now` (the newest point, only if at most two
points old, three for the hour), `average` (mean of the recorded points),
`max` (the highest peak), `capacity` for memory and space, and `fullIn` for
space when there is a forecast. `since` is when recording began; `notes`
carry the caps, read errors and a set-aside file.

### Forecast

For a pool only, from the daily means of the last 30 days: least squares of
used bytes against time. A forecast needs at least 14 daily points spanning
at least 13 days, a rising slope, a fit with R² of at least 0.8, and growth
over the span of at least 0.1% of the pool's size. The days to full are
counted from the fitted line's value now, and must be at most five years.
Anything else (flat, falling, noisy, too short, too far) says nothing.
`fullIn` is `{days, basedOnDays, bytesPerDay}`; the page says "At this
rate, full in about 5 months."

### API, command line, MCP

- `GET /api/history?range=hour|day|month|year` (default `hour`): the view
  above; any other range is 422 `range must be hour, day, month or year.`
  Admins, viewers and keys of either role may read it; members may not
  (403), as for every route but their own account's. Nothing changes
  anything.
- `diskyard history [--range R] [--json]`: a table of WHAT, NOW, AVERAGE and
  PEAK per series, then the forecasts and notes; `--json` prints the view.
  It reads the file the server saves, so it is up to 10 minutes behind and
  says so; without a file it says nothing has been saved yet. Reading the
  file needs root (it is 0600); takes `--dev`.
- MCP `get_history {range, points?}`, read-only: the view without the
  `mean` and `peak` arrays unless `points` is true.

### The page

Performance, after Storage in the navigation. One row of range buttons
above four same-size charts on one time axis: Disks (read, written),
Network (in, out; SMB clients in its table), Processor and memory (both in
%, load in the table), Space used (the three fullest pools in %, every
pool and its forecast listed under it). Under each chart a table of now,
average and peak.

- SVG drawn by hand, no chart library. At most three lines a chart, in the
  series colours `--series-1..3` (violet, orange, magenta; the protocol and
  state colours are left alone), each also solid, dashed or dotted, and a key
  beside each table row, so no line relies on colour. Gaps are breaks in the
  line; a lone point is a dot.
- One cursor for the page: pointing at a chart, or the arrow keys, Page
  Up/Down, Home, End on a focused chart (`role="slider"`, the readout as
  `aria-valuetext`), shows the same moment on every chart and sparkline.
  Escape or leaving lets go, and the readout rests on the newest point.
- Twelve disks: small multiples, not a pick-list. Each disk and interface
  gets a card with a sparkline on one shared scale (stated in words above
  the cards) and its own now, average and peak, so a disk that is busier
  than its neighbours stands out without choosing it first. A pick-list
  would hide exactly the disk worth noticing.
- Polling, not the event stream: the page reads the range again every
  10 s for the hour, 60 s for the day, 5 minutes for the month and
  15 minutes for the year, only while the page is visible, keeping the old
  numbers on screen until the new ones arrive. A sample every 10 s for
  every open page would be the only event at that rate, and a chart's
  scale moves only when a nicer round number is needed.
- Empty: "Recording started N minutes ago.", and a chart with fewer than two points says "Not enough history
  yet".

### Cost

`BenchmarkSample` (12 disks and a bridge, the files served from memory, the
minute's look at `/sys` left out): about 4.7 µs to parse and record one
sample, with no allocations in the steady state; the buffers are reused.
What remains is the kernel's work for the five `/proc` reads, tens of
microseconds, every 10 s. The look at `/sys` reads a few small files per
disk and interface once a minute. Saving is one gzip of at most a few MB
every 10 minutes.

### Dev and demo

The dev host and the demo have a fake `/proc` and `/sys`: a deterministic
model (`history.FakeModel`, `DemoModel`: nvme0n1, sda to sdc and a sleeping
sdd; `vmbr0` with an address, its port `enp3s0`, a guest's `tap100i0`,
`veth101i0` and `fwbr102i0`, `tailscale0`; 8 CPUs, 32 GB) written under the
host root before each sample, so the same parsers run against it. Rates are
sums of waves with periods from a minute to a season, and counters are
their exact integrals, so they never go back. Memory stays bounded by the
same rings.

- The demo seeds two years of past at start (`Seed`, 730 days). A pool or
  the SMB clients first read later (the monitor's first read) are backfilled
  over the same span, space rising 0.08% of the pool a day to its value now.
- `serve --dev DIR` seeds the number of days in `DIR/fake/history-seed.json`
  (`{"days": N}`, 1 to 730) when no history was saved; without the file it
  starts empty. A verify recipe seeds it through `DISKYARD_VERIFY_SEED`.
- The history file is saved beside the dev host's state as on a real host.

### The unit

`packaging/diskyard.service` needs no change: `ProtectSystem=strict` leaves
`/proc` and `/sys` readable, `PrivateDevices` does not hide `/sys/block` or
`/proc/diskstats`, there is no `PrivateNetwork` (so `/proc/net/dev` is the
host's), and `StateDirectory=diskyard` makes `/var/lib/diskyard` writable
for the file.

## Monitoring

One overall answer for monitors and people (`GET /api/health`, MCP
`get_health`), numbers for Prometheus (`GET /metrics`), and a heartbeat that
diskyard itself pushes. All three come from the problems the alerts gather
(`gatherProblems`), so there is no second evaluation to disagree with the
alerts. Code: `internal/app/monitor.go`, `internal/app/metrics.go`,
`internal/heartbeat`.

### Reading without probing

`diskyard serve` (and the demo) runs `App.RunMonitor`: it reads the
connected clients every minute and the disks and pools every 5 minutes, or
sooner after a page read them. With it running, a health look or a scrape
reads only what is in memory (`shared.peek`): it never runs smartctl, zpool
or restic, and a scrape every 15 s costs nothing. Backups come from the
background status check's latest results; jobs from their state files. A
one-shot process (the stdio MCP server) has no monitor, so there a look reads
the storage and checks the backups first, as `get_storage` and
`get_backups` do. One look is shared for 15 s. Only a storage read starts
`diskyard-smart.service`; a look or a scrape never does.

### `GET /api/health[?strict=1]`

Any signed-in role, or any key (monitor included).

```json
{
  "status": "failed",
  "problems": [
    {"key": "disk:WD-ABC123:failing", "source": "storage", "level": "failed",
     "message": "Disk sda (serial WD-ABC123) is failing its SMART health check. Copy its data off and replace it.",
     "since": "2026-03-01T09:00:00Z"},
    {"key": "backup:offsite:stale", "source": "backups", "level": "degraded",
     "message": "Backup offsite is out of date. Last backup 30 hours ago. Expected within 26 hours.",
     "since": "2026-03-01T08:30:00Z"}
  ],
  "notes": ["Some backups haven't been checked yet."],
  "checkedAt": "2026-03-01T09:00:05Z",
  "version": "1.4.0"
}
```

- `status` is the worst `level` among `problems`: `ok` with none.
- **failed** is "act now": something is down or one failure from data
  loss. Exactly: `disk:*:failing` (SMART says the disk is failing);
  `pool:*:failed`, `pool:*:inactive`, `pool:*:degraded`,
  `pool:*:failed-member`, `pool:*:data-errors` (a pool or array lost its
  redundancy, failed, is not running, or has errors in data);
  `service:*:stopped` (Samba or the NFS server is not running while it has
  shares); `samba:include-missing` (smb.conf does not include diskyard's
  file, so no share is offered); `remote:*:shares-down` (a folder from
  another server that shares are on is not connected).
- **degraded** is everything else: it needs attention but nothing is down.
  A stale or failed backup, a failed job run or start, a scrub overdue, a
  hot or wearing disk, generated files that drifted, a source that could
  not be read, a pool maintenance run that failed, was refused or found
  errors, a snapshot schedule's problems (round 8), and any key added
  later until it is placed here.
- `source` is `storage`, `backups`, `jobs`, `maintenance`, `snapshots`
  (round 8), `remotes` (folders from other servers), `services` or `files`.
- `since` is when diskyard first saw the problem: the alert state's first
  sight when alerts are configured (it survives restarts), else this
  process's; never null today, nullable in the schema.
- A source that could not be read keeps the problems it had at the last
  look and adds `<source>:unreadable` (`storage:unreadable`,
  `backup:unreadable`, `job:unreadable`, `maintenance:unreadable`,
  `snapshot:unreadable`, `remote:unreadable`, `service:unreadable`, `files:unreadable`), level degraded, "Couldn't read the disks
  and pools: <why>. Earlier problems there stay listed until it can be read." So a
  failing disk does not turn ok because smartctl timed out.
- `notes` say what the answer could not include yet (a source not read
  since start: the backups before every one was checked, the storage before
  the first probe) and "Couldn't send the heartbeat: <why>" while the
  heartbeat fails. Notes never change `status`; `[]` when none.
- `strict=1` answers 503 with the same body when `status` is not `ok`, for
  monitors that look only at the HTTP status. `strict` absent or `0` is
  always 200; any other value is 422 `invalid`.
- `version` is the running build.

### `GET /metrics`

The Prometheus text format 0.0.4, written by hand (no client library), with
`Content-Type: text/plain; version=0.0.4; charset=utf-8` and `no-store`.
Every family has `# HELP` and `# TYPE` (all gauges). Label values escape
`\`, `"` and newline, and invalid UTF-8 becomes `?`. Labels are only names
from the config, disk device names and serials, and fixed words, never a
path or an error, so the series are bounded by what is configured. A family
with nothing to report is left out rather than written as 0.

| Metric | Labels | Value |
|---|---|---|
| `diskyard_up` | | 1 |
| `diskyard_build_info` | `version` | 1 |
| `diskyard_health_status` | | 0 ok, 1 degraded, 2 failed |
| `diskyard_problems` | `source` (every source, always) | open problems |
| `diskyard_backup_last_snapshot_timestamp_seconds` | `name`, `kind` | newest snapshot, Unix time |
| `diskyard_backup_snapshots` | `name` | snapshot count when last read (states ok, stale, never) |
| `diskyard_backup_state` | `name`, `state` (ok, stale, failed, never, unknown) | 1 for the current state, 0 for the others |
| `diskyard_backup_check_timestamp_seconds` | `name` | when the repository was last read |
| `diskyard_job_last_run_timestamp_seconds` | `name`, `kind` (backup, verify) | when the last finished run ended |
| `diskyard_job_last_run_success` | `name`, `kind` | 1 ok, 0 failed or warning |
| `diskyard_job_last_run_warning` | `name`, `kind` | 1 if it ended with a warning |
| `diskyard_job_last_run_duration_seconds` | `name`, `kind` | seconds |
| `diskyard_job_last_run_added_bytes` | `name` | data added by the last backup run |
| `diskyard_job_running` | `name`, `kind` | 1 while running |
| `diskyard_job_next_run_timestamp_seconds` | `name`, `kind` | next scheduled run |
| `diskyard_pool_healthy` | `name`, `kind` | 1 healthy, 0 degraded or failed; absent when unknown |
| `diskyard_pool_size_bytes` | `name`, `kind` | |
| `diskyard_pool_used_bytes` | `name`, `kind` | |
| `diskyard_pool_last_scrub_timestamp_seconds` | `name`, `kind` | last finished scrub, check or sync |
| `diskyard_disk_healthy` | `device`, `serial` | 1 ok, 0 failing; absent when unknown, asleep or unsupported (no SMART) |
| `diskyard_disk_temperature_celsius` | `device`, `serial` | |
| `diskyard_disk_power_on_hours` | `device`, `serial` | |
| `diskyard_shares` | `protocol` (smb, nfs) | shares offered |
| `diskyard_clients` | `protocol` | connected clients, for each protocol that could be read |

The `diskyard_maintenance_*` families are listed under "Routine operations".

A golden file (`internal/app/testdata/metrics.golden`) fixes the output, and
a small parser in the test checks every line: a TYPE before every sample,
names matching `diskyard_[a-z0-9_]+`, valid escapes, numeric values, no
series twice.

### Who may read them

`requireSession` stays the one place. A session or a key is needed; nothing
is anonymous. Admin and viewer (sessions and keys) may read both. A key with
role `monitor` (`diskyard key add NAME --role monitor`, or `POST /api/keys`
`{"name": "prom", "role": "monitor"}`) may read only `GET`/`HEAD
/api/health` and `/metrics`: every other route, the `/api/` catch-all, and
`POST /mcp` are 403 `forbidden`, "Monitor keys can only read /api/health
and /metrics." (on `/mcp`: "... Use a viewer or admin key for
MCP."), audited like a viewer's refusals. Any role diskyard does not
know is refused the same way. A request to either route with no key and no
session gets `WWW-Authenticate: Bearer realm="diskyard"` with the 401.
`/metrics` gets the same bearer bypass of the cross-origin check as `/api`.
`GET /api/session` with a monitor key answers `authenticated` with role
`monitor`.

Prometheus:

```yaml
scrape_configs:
  - job_name: diskyard
    scheme: https
    authorization: {type: Bearer, credentials_file: /etc/prometheus/diskyard.key}
    static_configs: [{targets: ["nas.example.com"]}]
```

### Heartbeat for diskyard itself

A top-level `heartbeat` block makes `diskyard serve` push its overall health
to a monitor, so a dead diskyard, or a dead host, shows there as a missed
heartbeat. The same senders as the backup jobs' heartbeats
(`internal/heartbeat`).

```json
"heartbeat": {
  "kind": "gatus",
  "url_file": "/etc/diskyard/heartbeat.url",
  "token_file": "/etc/diskyard/heartbeat.token",
  "endpoint": "core_diskyard",
  "interval_minutes": 5,
  "fail_on_degraded": false
}
```

- `kind`: `gatus`, `healthchecks` or `uptime-kuma`.
- `url_file` (required): a root-only file (regular, at most 4 KiB, not
  readable by group or others) holding the Gatus base URL, the
  Healthchecks.io ping URL or the Uptime Kuma push URL. Read at every push.
- `token_file` and `endpoint`: Gatus only, both required there (the external
  endpoint's bearer token, and its key, `[A-Za-z0-9._-]{1,128}`); refused
  for the other kinds.
- `interval_minutes`: 1 to 1440, absent or 0 means 5. The first push goes a
  minute after start, so the first storage probe and backup check have run.
- `fail_on_degraded`: off by default, a degraded status is pushed as a
  success whose message names the problems (Uptime Kuma `msg`, the
  Healthchecks.io body; Gatus has no message on success); on, it is a
  failure. Failed is always a failure, with `healthText` (the status and the
  first two problems, "and N more") as its error.
- The URL must be https; plain http only to an IP address on this machine or
  a private network (127.0.0.0/8, ::1, 10.0.0.0/8, 172.16.0.0/12,
  192.168.0.0/16, fc00::/7 or link-local) written as the IP itself. The
  refusal says so, and why (a host name, or a public address).
- Each push: three attempts, 2 then 5 s apart, on network errors, 5xx and
  429; 15 s each; redirects never followed. A Healthchecks.io 200 whose body
  starts with "OK (" ("OK (not found)", "OK (rate limited)") is a failure.
- Logging: the first success once ("heartbeat: pushed to <scheme://host>;
  later pushes are logged only if they fail"), then a line only when pushing
  starts failing ("could not push to ...: <why>; this is logged again only
  once pushing works") and when it works again. While it fails,
  `/api/health` carries the note. Errors show the URL as scheme and host
  only.

### MCP

`get_health`, read-only, no arguments, always listed: the same object as
`GET /api/health`, its description says what failed and degraded mean.

## Live updates (`GET /api/events`)

One server-sent event stream per open page tells it what changed, so it
fetches that again instead of polling. Events are small pointers, never the
data itself: the page still reads everything through the ordinary routes,
with the ordinary checks. Code: `internal/app/events.go` (the broker),
`internal/web/events.go` (the stream).

- **Who.** A signed-in session, an admin or viewer key, or an app's OAuth
  token for `/api` (see "OAuth for MCP clients"). A monitor key is
  403 like any route but `/api/health` and `/metrics`; nobody else gets a
  stream (401). Works the same in demo mode.
- **Framing.** `Content-Type: text/event-stream; charset=utf-8`,
  `Cache-Control: no-store`, `X-Accel-Buffering: no` (so nginx does not
  buffer it). First `retry: 5000` (the browser waits 5 s before
  reconnecting), then `event: hello` with `{"version"}`. Each event is
  `event: <name>` and `data: <JSON>`; a comment line `: ping` every 25 s keeps
  proxies from closing an idle stream.

  | Event | Data | Sent when |
  |---|---|---|
  | `hello` | `{"version"}` | first, on every connect |
  | `state` | `{"revision"}` | a share is created, changed, deleted or imported, the files are applied, a Samba user is added, changed or deleted, a service is started, or the demo is reset: the revision now stored |
  | `backups` | `{"name"}` | a backup's status was read again (`""`: the whole list, at the start and end of a check of all), a job was started, or a job's run changed (seen by the scheduler's 30 s look, at once for runs the fake host simulates) |
  | `alerts` | `{"count"}` | the problems `GET /api/health` lists changed (key, level or message; seen by the monitor's one-minute look), or the alert loop's tracked state changed; `count` is how many problems there are now |
  | `storage` | `{}`, or `{"pool"}` | the disks and pools read differently from the last read (`{}`), or a maintenance run on that pool started, moved or ended |
  | `clients` | `{}` | the connected clients read differently from the last read |
  | `push` | `{}` | a browser turned notifications on or off, or a send was recorded on a subscription (see "Web Push") |
  | `resync` | `{}` | this stream fell behind and events were dropped: fetch everything |
  | `bye` | `{"reason"}` | the server ends the stream: `signed-out`, `expired` (the session's 12 h are up or it is gone, or the key was revoked) or `shutdown` (diskyard is stopping or restarting); the page should not expect the stream to come back by itself after `signed-out` or `expired` |

  Other changes (folders, keys, the audit log) send nothing; the page reads
  them when it shows them.
- **Broker.** `App.SubscribeEvents()` gives a subscription with a queue of
  64 events; `App.Publish(name, data)` never blocks: an event that does not
  fit drops the whole queue and the subscriber next takes one `resync`.
  Publishers are the places that already know a change happened: `App.change`
  after a successful change (by action), the storage and clients caches when
  a fresh read differs from the one it replaces, the backup status checker
  (`OnChange`), the job starter and scheduler, the monitor, the alert loop and
  the push bookkeeping. Only the serving process publishes: a change made by
  the CLI in another process is seen by the page at its next read, as before.
- **Limits.** At most 32 streams at once over the whole server (503
  `too_many_streams`, `Retry-After: 30`, "32 live update streams are already
  open, the limit. Close a few diskyard tabs. The page still works without
  live updates."). The page should fall back to its
  timers when it gets no stream. A browser opens at most about 6 HTTP/1.1
  connections to one origin, so the page should share one stream between its
  views (HTTP/2 behind a reverse proxy lifts that).
- **Timeouts.** The server's 30 s read timeout would cancel a stream's
  request, and its 2-minute write timeout cut it: the handler clears the read
  deadline and gives each write its own 15 s deadline instead
  (`http.ResponseController`). It returns when the client goes away (a write
  fails, or the request context ends), on shutdown (`RegisterOnShutdown`
  ends every stream with `bye shutdown`, so `Shutdown` does not wait on
  them), or when its sign-in ends.
- **Sign-in ends the stream.** Signing out ends that session's streams at
  once (`bye signed-out`). A session's stream ends at its expiry (a timer),
  and every heartbeat checks the session or key again, so a session dropped
  any other way, a revoked key, or an app's token that has expired or been
  revoked ends within 25 s (`bye expired`).

## Web Push

A browser, or the app added to a phone's Home Screen, can get alerts as
notifications with nothing configured on the server: no alerts block, no
third-party account. Standard Web Push: VAPID (RFC 8292) and message
encryption (RFC 8291, `aes128gcm`, RFC 8188), in the standard library
(`crypto/ecdh`, `crypto/ecdsa`, `crypto/hkdf`, `crypto/aes`). Code:
`internal/push` (keys, encryption, sending, checks), `internal/app/push.go`
(storage and use), `internal/web/push.go` (routes).

- **Key.** A P-256 key pair, made on first use (the first `GET /api/push` or
  subscription), in `push-vapid.key` beside the state file: PKCS #8 PEM, mode
  0600, created atomically (written to a temporary file and hard-linked into
  place, so two processes cannot both make one) and never replaced. A damaged
  or loose file is an error saying to move it aside, never a new key, since a
  new key silently ends every browser's subscription. Logged once: "push:
  made the notification (VAPID) key <path>".
- **JWT.** `{"typ":"JWT","alg":"ES256"}`, claims `aud` (the push service's
  origin, `https://<host>`), `exp` (12 h from now, the most RFC 8292 allows
  is 24 h) and `sub`. Header `Authorization: vapid t=<jwt>, k=<public key>`.
- **Contact (`sub`).** Optional config `"push": {"contact":
  "mailto:admin@example.com"}`; `mailto:` with one plain address, or an
  `https://` URL with a host and no user, at most 256 characters, no spaces
  or angle brackets (Apple has refused `mailto: <address>`), checked at load.
  The default is `mailto:diskyard@example.com`: Apple refuses a token whose
  `sub` is not a mailto: or https URL, and has been reported to refuse a
  `.local` host; Mozilla's autopush does not check `sub` at all; Google
  wants it present. `example.com` is reserved, names no site, and has been
  reported to work with Apple. Set a real contact so a push service can tell
  you before it blocks you.
- **Subscriptions** in `push.json` beside the state file, mode 0600,
  replaced atomically under the change lock: `{"subscriptions": [{"id",
  "endpoint", "p256dh", "auth", "label", "owner", "createdAt", "lastOk",
  "lastError", "lastErrorAt"}]}`. Read strictly: unknown fields, an invalid
  entry, duplicate ids or `null` are an error that says the file is damaged,
  never an empty list. At most 20 (`MaxPushSubscriptions`); the 21st is
  `invalid`, "20 browsers already have notifications on, which is the
  limit. Turn them off in one you no longer use." `owner` is
  who subscribed, as the audit log names them (`admin`, `sub:... <email>`,
  `key:<name>`). `id` is 5 random characters.
- **Checks on a subscription.** The endpoint must be `https`, port 443 or
  none, no user or fragment, at most 2048 bytes, on a known push service:
  exactly `fcm.googleapis.com` (Chrome, Edge, Android) or
  `updates.push.services.mozilla.com` (Firefox), or under `.push.apple.com`
  (Safari and iOS, `web.push.apple.com`) or `.notify.windows.com` (WNS).
  diskyard posts to the endpoint as root on the server's network, so an
  arbitrary URL would let any signed-in viewer make it send requests to
  internal hosts; the allowlist closes that. A browser on another service
  gets `invalid`, "The subscription's endpoint (<host>) isn't a supported
  push service. Use Google, Mozilla, Apple or Microsoft push." `p256dh` must be
  base64url of a 65-byte uncompressed point on P-256 (checked with
  `ecdh.P256().NewPublicKey`), `auth` 16 bytes. The label is cleaned (one
  line, at most 80 characters, "Browser" when empty).
- **Sending.** `aes128gcm` with one record (record size 4096, a fresh salt
  and ephemeral key per message), so the plaintext may be at most 3993
  bytes; the payload is `{"title", "body", "tag", "url": "#/alerts"}`, cut to
  at most 2048 bytes (the body is shortened with "…"), so the encrypted body
  stays well under the 4096 bytes every push service accepts. Headers `TTL`
  (24 h for alerts, 1 h for a test), `Urgency` (`high` when a problem is
  newly raised, else `normal`), `Topic` (`reminders` when a batch is only
  reminders, `test` for a test, so an undelivered one is replaced; none
  otherwise), `Content-Encoding: aes128gcm`, `User-Agent: diskyard`. 15 s
  per attempt, response bodies read at most 4 KiB, TLS 1.2 or later,
  redirects never followed; one more attempt 2 s later on a network error,
  429 or 5xx. 404 or 410: the subscription is gone and is removed (logged,
  not audited: it is bookkeeping, not anyone's change). 401 or 403 is a
  failure whose error adds that the push service refused the notification
  key or contact (with Apple's `reason` when it gives one). Every outcome is
  recorded on the entry (`lastOk`, or `lastError` and `lastErrorAt`) under
  the change lock (giving up after 30 s), and the page is told (`push`
  event). Sends run in parallel, so one slow or failing browser delays or
  blocks no other, nor the alerts block's destinations.
- **What is sent.** The alert loop (see "Alerts in the app") sends every
  batch of events (raised, reminders, resolved) to every subscription,
  beside the alerts block's destinations and with the same wording: the
  title is the subject ("diskyard on <host>: 1 new problem"); the body is
  the one sentence when there is one event, else the message's lines (at
  most 1000 bytes). The tag is
  `diskyard-alerts`, so a newer notification replaces an older one on the
  device. Push has no outbox: a send that fails (after its retry) is not
  repeated at the next cycle; a raised problem is announced again at its
  next reminder.
- **Never logged or returned.** An endpoint is a capability URL (whoever has
  it can push to that browser), so it is never logged, never in an error
  (errors and log lines name the push service's host and the subscription
  id) and never in any response; nor are the keys. The JWT and the private
  key are never logged.
- **Roles.** Turning notifications on and off concerns only the caller's own
  browser, so a viewer may (`POST /api/push/subscriptions`, `DELETE
  /api/push/subscriptions/{id}`), as may an admin or viewer key. A viewer
  sees and removes only their own (another's is `not_found`, as it is not
  listed); an admin sees and removes all. Sending a test is admin only: it
  sends to everyone's browsers, like the alerts test. A monitor key may
  touch none of it.
- **Audit.** `push.subscribe` (target the label) when a subscription is
  added or changed: the same subscription sent again, as a page does on
  every load, is answered without the lock and without an audit line.
  `push.unsubscribe` (target `<label> (<id>)`). `push.test` (target the ids
  that failed; outcome `ok`, `failed`, or the error code).
- **Demo.** `App.PushOff`: `features.push` is false, `GET /api/push` is
  `{"available": false, "publicKey": "", "subscriptions": []}`, the changing
  routes are 403 "Notifications aren't available in the demo.", no key is
  made and nothing is sent.
- **Sandbox.** `packaging/diskyard.service` allows `AF_INET` and `AF_INET6`
  and sets no `IPAddressDeny`, so outbound HTTPS to the push services works;
  unchanged. The server needs outbound HTTPS to the push service hosts above;
  the browser needs the page over HTTPS (or `localhost`), and on an iPhone or
  iPad (iOS 16.4 or later) the app must be added to the Home Screen first.

### API

| Method and path | Body | Result | Viewer |
|---|---|---|---|
| `GET /api/session` | | adds `features.events` (always true) and `features.push` (false in demo mode) | anyone |
| `GET /api/events` | | the event stream above | yes |
| `GET /api/push` | | `{"available", "publicKey", "subscriptions": [{"id", "label", "owner", "mine", "createdAt", "lastOk", "lastError", "lastErrorAt"}]}`; `publicKey` is the base64url uncompressed point for `pushManager.subscribe`'s `applicationServerKey`; a viewer gets only their own subscriptions | yes |
| `POST /api/push/subscriptions` | the browser's `PushSubscription.toJSON()`: `{"endpoint", "expirationTime", "keys": {"p256dh", "auth"}, "label"?}` | 201 with the subscription when new, 200 with it when the endpoint was known (keys, label and owner updated); the same object as in the list | yes (own) |
| `DELETE /api/push/subscriptions/{id}` | | 204 | yes (own) |
| `POST /api/push/test` | empty, or `{"id"}` | `{"results": [{"id", "label", "ok", "gone", "error"?}]}`; 422 when no browser has notifications on, 404 for an unknown id | no |
| `GET /api/alerts` | | adds `pushSubscriptions` (see "Alerts in the app") | yes |

`lastOk`, `lastErrorAt` are RFC 3339 or null; `lastError` is `""` when the
last send worked. `gone` is true when the push service said the
subscription no longer exists, and diskyard has forgotten it.

## Round 7: extra Samba options, presets, import, disconnect, services, schedules, SSH test

Feature flags in `GET /api/session` `features`: `smbOptions`, `smbPresets`,
`import`, `disconnect`, `serviceStart`, `schedulePreview`, `shareAudit` (all
always true) and `testSSH` (true when any backup has a job, like
`backupJobs`).

### Extra Samba options (`internal/model/smboptions.go`)

A share's `smb` gains `extra`: a map of smb.conf parameter to value, for
what diskyard does not model (`veto files`, `hosts allow`, ...). smb.conf
has parameters that run programs as root (`root preexec`, `magic script`,
every `* command`), read other files (`include`, `copy`) or reach outside
the share (`wide links`, `path`), so this is an **allowlist**: a name not in
the catalogue is refused whatever its value. A name the catalogue does not
hold but that is known to be dangerous (`model.Dangerous`) gets a sentence
saying so.

- **Catalogue.** 37 share-level parameters of Samba 4.19 to 4.25, each with
  a kind whose check is the only way a value reaches the file. Kinds:
  `boolean` (yes or no), `enum` (one of `values`), `integer` (`min` to
  `max`), `mode` (four octal digits starting with 0), `hosts` (what NFS
  clients take: address, CIDR network, host name with optional `*.`, `*`,
  and `EXCEPT` between two entries), `patterns` (`/name/name/`; `*` and `?`
  allowed, no `/` inside a name) and `users` (account names or `@group`).
  No value may hold a control character, a backslash, a quote or `%` (Samba
  expands `%U` and the like; no allowed parameter needs it). A value never
  starts a line, so `;` and `#` cannot start a comment. At most 64 extras
  per share, 1024 bytes and 64 entries per value.
- **Users kind.** Each account named must exist on the host (`getent
  passwd`), each `@group` must exist (`getent group`), checked in
  `checkShare` with the rest of the host checks.
- **Rendered** after the share's own lines and the presets, sorted by name,
  as `name = value`. An extra may not set a parameter a switch writes
  while that switch is on (`map acl inherit`, `store dos attributes` with
  Windows permissions).
- **Left out on purpose**: `map archive`, `map hidden`, `map system` (Samba
  warns about them beside the default create mask), `allocation roundup
  size` (deprecated in 4.22).
- `GET /api/smb/options` (any role): `{"options": [{"name", "kind",
  "values": [] | null, "min": n | null, "max": n | null, "default",
  "description", "group"}], "auditOperations": ["mkdirat", "renameat",
  "unlinkat"]}`, sorted by name; `group` is `files`, `access`,
  `permissions` or `performance`.
- `test/smboptions_test.go` (integration, every distribution) puts every
  option with a sample value, and every enum value, through the real
  `testparm` and checks it comes back unchanged and without a warning.
- CLI: `diskyard share options [--json]`; `share add|set --option
  NAME=VALUE` (repeatable), `share set --no-option NAME`. MCP: `smb.extra`
  in the share schema, `get_smb_options`.

### Presets: Windows permissions and an audit log

Two switches on `smb`, off by default; a state saved before them loads
with them off and renders byte for byte as before.

- **`windowsAcls`**: `acl_xattr` (the access list kept in the
  `security.NTACL` extended attribute), `map acl inherit = yes`, `store dos
  attributes = yes`. A save or preview warns (never refuses) when the
  folder's filesystem lacks extended attributes or POSIX ACLs, saying how to
  turn them on (ext4 and XFS have them; ZFS `xattr=sa`,
  `acltype=posixacl`). Nothing is checked on the fake host.
- **`audit`**: `full_audit` to syslog, `full_audit:prefix = %u|%I|%S`,
  `full_audit:success = mkdirat renameat unlinkat`, `full_audit:failure =
  none`, `full_audit:facility = LOCAL5`, `full_audit:priority = NOTICE`.
  journald keeps the lines under the identifier `smbd_audit` (full_audit's
  `openlog`), as `user|address|share|operation|ok|path`. A file written is
  not recorded: Samba has no operation for a new file apart from every open
  (`openat`, `create_file`), reads included, which would bury the rest. These are diskyard's own
  fixed strings; `%` never comes from a client.
- **Module order** is fixed: `vfs objects = full_audit acl_xattr recycle`
  (whichever are on), so the audit sees every operation first and the
  recycle bin moves files last. Each module is looked for like `recycle`
  before a save. Time Machine adds `fruit streams_xattr` (see "Time
  Machine (beta)").
- **Reading the audit log.** `GET /api/shares/{name}/audit?lines=N`
  (admin only: it shows file paths; N 1 to 500, default 100) reads the
  newest 5000 `smbd_audit` lines (`journalctl --no-pager -q -o json
  --output-fields=MESSAGE -t smbd_audit -n 5000`) and returns the share's,
  oldest first: `{"share", "enabled", "lines": [{"time", "user",
  "address", "operation", "result", "path"}], "command"}`. `command` is
  the journalctl line to read more by hand: `journalctl -t smbd_audit
  --grep '^[^|]*\|[^|]*\|NAME\|'` (a regular expression, so `|` and the
  dots of the name are escaped, and the name must be the third field).
  `path` is relative to the share's folder (full_audit writes it absolute;
  a path outside the folder stays absolute), and a renameat's is `from|to`,
  each relative. Newer Samba makes a folder under a temporary name
  (`.::TMPNAME:D:...`, beside it) and renames it when it has attributes or
  permissions to set; that mkdirat and the renameat from the temporary name
  are shown as one mkdirat of the real name, at the mkdirat's time. No journalctl is `internal`.
  CLI `diskyard share audit NAME [-n 50] [--json]`.
- CLI: `--windows-acls`, `--audit` (each takes `=false`). MCP:
  `windowsAcls`, `audit`.

### Import of hand-written shares (`internal/adopt`, `internal/app/importer.go`)

diskyard still never edits a file a person wrote. Import reads them, maps
each share onto diskyard's model, and adds the chosen ones as diskyard's
own; the person then removes the hand-written lines and writes the files
again (`POST /api/apply`: "Check again" on the web console's notice,
`diskyard apply`).

- **What is read.** Samba: `testparm -s` on a private copy of the main
  smb.conf with diskyard's include line left out (the hand-written view as
  Samba reads it: canonical names, includes followed, duplicate sections merged with the
  later value winning), plus a scan of the files themselves for where each
  section's lines are (`HandSections`: the main file and files it
  includes). NFS: `/etc/exports` and `/etc/exports.d/*.exports` except
  diskyard's own, parsed as exports(5) does (continuation lines,
  `-defaults`, quoted paths, `host(opts)` and the bare `(opts)` client).
  A file that cannot be read is in `errors`, never an empty list.
- **Skipped**, with a reason: `[global]`, `[homes]`, `[printers]`,
  `[print$]`, and any section with `printable = yes`.
- **Mapping (Samba).** `path`, `comment`, `browseable`, `force user`,
  `force group`, `create mask`, `directory mask` map to fields. Access:
  `guest ok` with `read only = no` is public; `guest ok` read-only is
  secure, with `write list` as read-write users; `valid users` (with `read
  only`, `write list`, `read list`) is private; no `valid users` and no
  guests is blocked (diskyard's private share lists its users), as are
  `@group` or `+group` entries, guests mixed with valid users, and `guest
  only`. `vfs objects`: `recycle`, `acl_xattr`, `full_audit` turn the
  switches on (their own module options are **replaced** by diskyard's);
  modules that change only how files look or perform (`fruit`,
  `streams_xattr`, `catia`, `shadow_copy2`, ...) are **dropped**, except
  `fruit` with `fruit:time machine = yes`, which turns Time Machine on (see
  "Time Machine (beta)"); any other
  module is a problem. Any other parameter: in the extra-option catalogue
  and with a value its kind takes, it is kept as an extra (testparm
  spellings normalised: `Yes` to `yes`, `0755` octal, `server smb encrypt`
  synonyms); on a short list of performance and name-mangling parameters
  it is dropped; a dangerous one, or anything else, is a problem.
- **Mapping (NFS).** Each client becomes an NFS client: `rw`/`ro`, `sync`/
  `async`, `root_squash`/`no_root_squash`/`all_squash`, `anonuid`,
  `anongid`, one `fsid` number. Dotted masks become CIDR. Netgroups,
  Kerberos (`sec=krb5*`, `gss/`), `fsid=0`/`root`/UUIDs and unknown options
  are problems. Options that can only make an export stricter or slower
  (`insecure`, `subtree_check`, `nohide`, `crossmnt`, ...) are dropped,
  each with what dropping it means. An export of the same folder as a Samba
  section joins that item; an export on its own becomes a share named after
  its folder with SMB off. The same folder exported twice by hand is a
  problem.
- **Host checks** as for any share: the folder exists and is under a share
  root (when not, and it is not directly under `/`, `addRoot` names the
  root to add to `share_roots`); the name is not taken; diskyard does not
  already export the folder over NFS; every user listed is a diskyard share
  user with an SMB password (when not, `usersWithoutPassword` names them and
  the problem says `diskyard user add NAME`).
- **Status** per item: `ready`, `partial` (something would be dropped:
  importing needs `acceptDropped`), `blocked` (problems).
- `GET /api/import` (admin only: it shows the hand-written settings):
  `{"revision", "items": [{"name", "status", "samba": [{"file", "lines",
  "section"?}], "nfs": {"file", "lines"} | null, "share": <share>,
  "replaced": [], "dropped": [], "problems": [], "notes": [], "addRoot",
  "usersWithoutPassword": [], "removeFrom": [{"protocol", "file", "lines",
  "what"}]}], "skipped": [{"name", "file", "lines", "reason"}], "errors":
  [], "shareRoots": []}`. `notes` say which definition wins until the
  lines are removed: Samba merges a section that appears twice, and a
  setting both give takes the value read last (diskyard's include line is
  normally last, so diskyard's), while settings only the hand-written
  section gives stay in force; for NFS the line read first applies.
- `POST /api/import` `{"revision", "names": [1 to 256], "acceptDropped"?}`:
  all or none, under the lock: the plan is made again, every name must be a
  ready item (or partial with `acceptDropped`); then one `Apply`, one save,
  one new revision. 200 `{"revision", "warnings": [], "imported": [{"name",
  "removeFrom": []}], "next"}`; `next` is the sentence to show ("Imported ...
  Remove the listed lines from FILE, then choose Check again on the notice
  or run diskyard apply. Until then each share is defined twice."). The hand-written export and
  diskyard's of the same folder make exportfs report a duplicate, which does
  not fail the import (see Operations). Stale 409,
  unknown name 404, blocked or partial 422. One audit line `share.import`
  per name, for every outcome.
- **Until the lines are removed**, `status.duplicates` lists
  `{"share", "protocol", "file", "lines", "what"}` for each share a
  hand-written file still defines, and health has the degraded problem
  `files:duplicate:<smb|nfs>:<share>` ("Share X is also defined in FILE
  (lines L, WHAT). Remove those lines, then choose Check again in the web
  console or run diskyard apply."). Editing such a share is refused like any
  share whose name clashes with a hand-written section.
- CLI: `diskyard import [--dry-run] [--accept-dropped] [--json] [NAME...]`:
  no names or `--dry-run` previews; names import them. `diskyard status`
  has a `hand-written` row. MCP: `preview_import` (listed only with
  `--allow-changes`, since it shows the hand-written settings) and
  `import_shares`. Demo: smb.conf has `[projects]` (ready, with an export of
  the same folder) and `[photos-old]` (blocked: `root preexec`, the `fruit`
  module); a reset puts them back.

### Disconnect on change and delete

Samba applies a changed share to new connections only; people already
connected keep what they had.

- `PUT /api/shares/{name}` takes `"disconnect": true`, `DELETE` takes
  `?disconnect=1` (`0`, `1`, `true`, `false`; anything else 422). After the
  change is saved, diskyard reads who has the share open (`smbstatus`,
  fresh), runs `smbcontrol smbd close-share NAME` (the old name for a
  rename) and adds to the result `"disconnect": {"share", "sessions": n |
  null, "users": [], "closed", "error", "nfs", "message"}`. `message` is
  the sentence to show; `nfs` says that NFS clients keep their mounts and
  see the new rules at their next request (only when the share had NFS).
  A failure to close (smbd not running) never undoes the change: `closed`
  is false and `error` says why. Without the flag the result has no
  `disconnect` key. Audit: `share.disconnect` (target the share), apart
  from the change's own line.
- `GET /api/shares/{name}/clients` (any role): `{"share", "smb":
  [sessions], "sessions", "users": [], "smbAvailable", "smbError", "nfs",
  "checkedAt"}`: who has the share open over SMB now, from the clients
  cache.
- CLI: `share set ... --disconnect`, `share rm --disconnect`, `share
  clients NAME [--json]`. MCP: `disconnect` on `update_share` and
  `delete_share`; `get_share_clients`.

### Starting a stopped service

- `status.samba` and `status.nfs` gain `enabled` (what `systemctl
  is-enabled` prints: `enabled`, `disabled`, `static`, `masked`, ...;
  `unknown` when there is no unit) and `canStart` (the unit exists, is not
  masked, and is stopped or not enabled).
- `POST /api/services/{smb|nfs}/start` (admin): `systemctl enable --now --
  UNIT` under the change lock, audit `service.start`. 200 `{"service",
  "installed", "active", "unit", "enabled", "canStart"}` read afterwards.
  Not installed or masked is 422; systemd refusing is `start_failed` 503
  with its words; another service name is 404.
- Health: a stopped service with shares is `service:<samba|nfs>:stopped`
  (failed, as before); running but disabled while it has shares is
  `service:<samba|nfs>:disabled` (degraded). Both sentences name `diskyard
  service start smb|nfs`. Events: `state`.
- CLI `diskyard service start smb|nfs [--json]`. MCP `start_service`.

### Schedule preview

- `GET /api/schedule/preview?at=HH:MM[&days=mon,thu|&day_of_month=N][&count=5]`
  (any role): the schedule checked exactly as the config is
  (`system.ValidateSchedule`), and its next `count` (1 to 10) runs in the
  host's time zone: `{"schedule": {"text", ...}, "runs": [RFC 3339],
  "zone"}`. Anything invalid is 422 with the config's sentence.
- Job views (`job`) and maintenance operations gain `nextRuns`: the next
  three runs (`nextRun` is the first).
- CLI `diskyard schedule preview --at HH:MM [--days mon,thu |
  --day-of-month N] [--count N] [--json]`. MCP `preview_schedule`.

### SSH test for pull sources

A job's `pull` sources are fetched over SSH as root at night; a host key
not yet accepted or a missing folder should show before then.

- The web service cannot read root's SSH keys (`ProtectHome`), so
  `POST /api/backups/{name}/test-ssh` (admin) starts
  `diskyard-backup-ssh@NAME.service` (Type=oneshot, unsandboxed like the
  backup unit, `TimeoutStartSec=45`), which runs `diskyard backup test-ssh
  --save NAME` and writes `ssh-test.json` (0600) in the job's state
  directory; the service waits for the unit and reads it. The CLI and MCP
  in a root shell run the test directly.
- **Each pull source** is tried at once, 20 s each, with what the run
  would do: a `pick: latest` source lists the remote folder as the run
  does; any other runs `ssh -o BatchMode=yes -o ConnectTimeout=10 -- DEST
  test -e PATH`. BatchMode means no prompt and no new host key is ever
  accepted. The answer is `{"name", "results": [{"source", "host", "ok",
  "seconds", "error"}], "testedAt"}`; `error` is a plain sentence for a
  changed or unknown host key (with the `ssh-keygen -R` or `ssh DEST true`
  to run), a refused key, a name that does not resolve, a refused or timed
  out connection, and a folder that does not exist.
- A job with no pull sources is 422; an unknown backup 404; the unit not
  installed or refused `start_failed` 503. Audit `backup.test-ssh`.
- CLI `diskyard backup test-ssh [--json] [--save] NAME` (root; exits 1
  when a source fails), audited as `backup.test-ssh` via `cli` like the
  route, for every outcome. With `--save` it is not: that is the unit the
  route starts, and the route writes the line. MCP `test_backup_ssh`. Demo and the fake host: the
  first source answers, the others say their host key is not accepted.
- `packaging/diskyard-backup-ssh@.service`; the install line in
  `docs/backups.md` and the trial scripts copy it.

### Roles

Every new POST is admin only. Two GETs are admin only too (`adminGETs` in
`internal/web`), refused to viewers with "Only an admin can see this.":
`GET /api/import` and `GET /api/shares/{name}/audit`, since they show what
viewers see nowhere else (hand-written settings, file paths).

## Round 8: datasets, limits and snapshots

A share can live on a ZFS dataset or a Btrfs subvolume of its own, with a
size limit, and have snapshots taken by hand and on a schedule, kept by
retention, shown to Windows as Previous Versions and to NFS clients under
their mount. Everything here is in `internal/system/volume*.go` (the host),
`internal/snap` (schedule, retention, the run), `internal/app/volumes.go`
(the operations) and `internal/web/volumes.go`.

### What a share's folder is

`system.Volumes` looks at a folder without privilege (the web service's
sandbox has no `CAP_SYS_ADMIN`):

- `statfs` gives the filesystem. On ZFS the folder's device number finds its
  line in `/proc/self/mountinfo`; the mount's source is the dataset. The
  folder is a dataset of its own when it is that mount's mount point, and
  the dataset has a parent (a pool's root dataset is never changed). Its
  sizes come from `zfs list -Hp -o
  name,used,referenced,refquota,usedbysnapshots,mountpoint,snapdir DATASET`
  (through `/dev/zfs`, already let into the sandbox).
- On Btrfs a folder whose inode is 256 is a subvolume's top. The unprivileged
  `BTRFS_IOC_GET_SUBVOL_INFO` gives its id, uuid, parent uuid, creation
  time and flags (the read-only flag is the root item's bit 0,
  `BTRFS_ROOT_SUBVOL_RDONLY`, not the snapshot ioctls' bit 1);
  `BTRFS_IOC_FS_INFO` gives the filesystem's uuid, and
  `/sys/fs/btrfs/<uuid>/qgroups/0_<id>/{referenced,exclusive,max_referenced,limit_flags}`
  the sizes and limit. That directory exists only while quotas are on.
- Anything else is a plain folder (`directory`), whatever filesystem.

### Making a folder a dataset or subvolume

`POST /api/folders` (round 6) takes `"kind"`: `directory` (the default),
`dataset` or `subvolume`, and `"limitBytes"` (a new dataset's refquota).
`GET /api/folders/options?path=` says beforehand what the folder could be.
A dataset is offered only directly in a dataset's own folder whose
`mountpoint` puts the child exactly at the path, with a name of letters,
digits and `_ . : -`. A subvolume is offered anywhere on Btrfs.

Never: converting an existing folder (a folder that exists is refused, as
in round 6; the share then shows "not available, because ..."), `zfs create
-p`, or any recursive or forced command. After making it diskyard looks at
the path again: it must now be the kind asked for, reached without a link,
and then gets its group and mode as round 6 does. Any failure after it was
made takes it away again (`zfs destroy` / `btrfs subvolume delete` of the
empty new volume only).

A subvolume is never given a limit at creation ("Set a subvolume's limit
after it's shared."): the quota group exists
only once the subvolume does, and a second step that can fail would leave a
subvolume nobody asked for without a limit.

Deleting a share never touches its dataset or subvolume, nor its
snapshots.

### Limits

- **ZFS: `refquota`, not `quota`.** `quota` counts the dataset's snapshots
  and children; `refquota` counts only the data the share can see. With
  `quota`, retained snapshots would eat the share's space: a share at its
  limit could not be freed by deleting files (the blocks stay in the
  snapshots) and would fill up as retention kept older versions. With
  `refquota` a person deletes files and gets the space back; what snapshots
  hold is shown apart (`snapshotsBytes`, ZFS `usedbysnapshots`).
- **Btrfs: the subvolume's quota group `max_referenced`** (`btrfs qgroup
  limit BYTES|none PATH`), only when quotas are already on. diskyard never
  runs `btrfs quota enable`: turning quotas on rescans the whole filesystem,
  slows every write and snapshot deletion, and is a decision for whoever
  runs the filesystem. Without them `canSetLimit` is false and
  `limitReason` says so ("Btrfs quotas are off on the filesystem of ...
  To set limits, turn them on with btrfs quota enable on its mount point.
  ...").
- A limit is 1 MiB to 1 EiB, or none (`null`).

### Snapshots

- **Names.** `diskyard-<kind>_<YYYY-MM-DD>_<HH.MM.SS>Z`, UTC, kind
  `frequent`, `hourly`, `daily`, `weekly`, `monthly` (scheduled) or
  `manual` (by hand). A name is diskyard's only if it parses back to
  exactly itself (`model.ParseSnapshotName`). Every command that deletes a
  snapshot is checked against that, in the allowlist itself: diskyard
  never deletes a snapshot it did not take, whoever asks.
- **ZFS**: `zfs snapshot DATASET@NAME`, `zfs destroy DATASET@NAME`; listed
  with `zfs list -Hp -t snapshot -d 1 -o name,creation,used,referenced`.
- **Btrfs**: a read-only snapshot `btrfs subvolume snapshot -r PATH
  PATH/.snapshots/NAME`; `.snapshots` (mode 0755, root) is made by
  diskyard on the first snapshot. Listed are the entries of `.snapshots`
  that are read-only subvolumes whose parent uuid is the share's own
  subvolume: snapper's numbered folders and anything else put there are
  left out. Used and referenced sizes need quotas.
- Other tools' snapshots (sanoid, snapper, a person's `before-upgrade`) are
  listed as `origin: "other"`, `canDelete: false`, and never pruned.
- No rollback or restore this round (Roadmap): a rollback throws away
  everything written since, and on ZFS needs every newer snapshot destroyed
  first; that wants its own design. A person copies a file back from
  Previous Versions, from `.snapshots` or `.zfs/snapshot`, or rolls back by
  hand.

### Schedules: config, not state

```json
"snapshots": [
  {"share": "media", "keep": {"frequent": 0, "hourly": 24, "daily": 7, "weekly": 4, "monthly": 6},
   "at": "00:00", "weekday": "sun", "day_of_month": 1}
]
```

In `/etc/diskyard/config.json`, or set by an admin on the page and kept in
`settings.json` (see "Backups and snapshot schedules set on the page"); the
config's entry wins for a share it names. The API shows the schedule in
force (`snapshots.schedule`, with `scheduleSource` `config` or `page`).
Each share at most
once (ignoring case), at most 256 entries; `keep` 0 to 1000 per period and
at least one above 0; `at` HH:MM (default 00:00) is when daily, weekly
(on `weekday`, default sun) and monthly (on `day_of_month` 1 to 28,
default 1) snapshots are due, in the host's time; frequent is every quarter
hour, hourly on the hour.

- **One snapshot per run.** A run takes the largest period that is due
  (whose latest due time is after the newest snapshot of that period or a
  larger one) and labels the snapshot with it; it counts for every smaller
  period, so midnight on the 1st makes one `monthly` snapshot, not five.
- **Retention.** For each period with `keep: N`, the N newest diskyard
  scheduled snapshots of that period or a larger one are kept; every other
  scheduled snapshot is deleted, oldest first. Manual and other snapshots
  are never counted or deleted. A snapshot dated more than 5 minutes after
  the host's clock means the clock went back: pruning is refused (outcome
  `warning`, nothing deleted) rather than keeping the wrong ones.
- **A new schedule waits** for its first due time after diskyard first saw
  it (`since`), as backup jobs do. A run that is late by more than 10
  minutes is a `catch-up`; each due time starts one run.
- **State** in `/var/lib/diskyard/snapshots/<share in lower case>/`:
  `run.json` (the latest run), `history.json` (newest 50), `run.log`,
  `scheduler.json` (`{"since", "lastStart", "startError"}`), the request
  file and the lock. One lock per share, held by a run and by every change
  made through diskyard (`409 running` while held).

A run record: `{"trigger": "schedule|catch-up", "unit", "started",
"finished", "outcome": "running|ok|warning|failed", "result": "<sentence>",
"snapshot", "period", "removed": [], "durationSeconds"}`. `warning` means
the snapshot was taken (or none was due) but pruning was refused or a
deletion failed. A run whose record says running and whose lock nobody
holds reads as failed ("The run was interrupted by a restart or a killed
process. ...").

### Previous Versions (SMB) and snapshots over NFS

Two per-share switches, each refused on a plain folder with the reason
("Share "docs" can't use Previous Versions. /srv/docs is a plain folder,
so it can't be snapshotted. ..."),
and on a ZFS dataset with `snapdir=disabled`:

- `smb.previousVersions` writes `vfs_shadow_copy2` with
  `shadow:mountpoint` (the share's folder), `shadow:snapdir`
  (`.zfs/snapshot` or `.snapshots`), `shadow:snapprefix =
  ^diskyard-[a-z][a-z]*$`, `shadow:delimiter = _`, `shadow:format =
  _%Y-%m-%d_%H.%M.%SZ`, `shadow:localtime = no`, `shadow:sort = desc`.
  Samba splits a name at the first delimiter, matches the part before it
  against the prefix and reads the rest, delimiter included, with the
  format; so only diskyard's snapshots are listed, at the right UTC times.
  Module order: `full_audit shadow_copy2 acl_xattr recycle`: the audit log
  sees every request as the client made it; shadow_copy2 must turn an
  `@GMT` path into the snapshot path before acl_xattr reads that file's
  ACL; recycle is last so a delete is moved within the live share.
- `nfs.browseSnapshots` ("let NFS clients browse snapshots"): on ZFS each
  snapshot under `.zfs/snapshot` is a filesystem of its own, mounted on
  demand; knfsd follows (and triggers) that mount only with `crossmnt`, so
  each client of the export gets `crossmnt`. Proven on Ubuntu 24.04
  (OpenZFS 2.2): without it a client sees an empty directory; with it NFS
  v4 and v3 clients list `.zfs/snapshot/<name>` and read from it, also
  with an explicit `fsid` (mountd gives the snapshot its own id, not the
  export's). `crossmnt` also lets clients into any other filesystem
  mounted inside the share's folder, such as a child dataset, with the
  export's rules. On Btrfs nothing is added: a snapshot is a subvolume on
  the same mount, which knfsd crosses anyway; so NFS clients see
  `.snapshots` whether or not this is on (`alwaysVisible: true`). Clients
  see the snapshot with the share's device number (and inode 256 for each
  subvolume's top), so tools that detect loops by device and inode may
  warn.
- **Read-only, whatever the export allows.** A ZFS snapshot is read-only,
  and diskyard's Btrfs snapshots are made read-only; a write from a client
  whose root is not squashed fails too (proven over NFS v3 and v4 on every
  trial system).
- **Hidden `.zfs`.** diskyard does not change `snapdir`: with the default
  `hidden`, `.zfs` is not in listings but is reachable by typing it, over
  SMB, NFS and locally.
- `previousVersionsFrom` and `snapshotsFrom` (`zfs` or `btrfs`) are set by
  diskyard from the folder at every save; what a client sends is replaced.
  Each is "" while its switch is off.

### Units and the sandbox

- **`diskyard-volume@ID.service`** makes a change for the web service: a
  folder as a dataset or subvolume, a limit, a snapshot taken or deleted by
  hand. The web service writes `/var/lib/diskyard/volume/ID.json` (ID: 16
  letters a-z, 2-7) and runs `systemctl start -- diskyard-volume@ID.service`,
  which blocks until the oneshot ends; the unit runs `diskyard volume do
  ID`, which takes the request (deleting it), checks it as a client's
  input, makes the change in-process and leaves `ID.result.json`
  (`{"ok", "code", "message", "share", "snapshot"}`). The command line and
  stdio MCP make the change themselves; the fake host too.
- **`diskyard-snapshot@SHARE.service`** is one scheduled run, started
  `--no-block` by the daemon as backup jobs are.
- Both run without a mount namespace (no `ProtectSystem`, `PrivateTmp`,
  `PrivateDevices`): `zfs create` mounts the new dataset, and the mount must
  be the host's. They keep `NoNewPrivileges`, a capability bounding set
  (`CAP_SYS_ADMIN` and the file ones), `DevicePolicy=closed` with only
  `/dev/zfs`, `SystemCallFilter=@system-service @mount`, `AF_UNIX` only,
  `IPAddressDeny=any`, `RestrictNamespaces`, `MemoryDenyWriteExecute`.
- `diskyard.service` needs nothing new: it reads through `statfs`,
  `/proc/self/mountinfo`, `zfs list` over `/dev/zfs`, the unprivileged
  Btrfs ioctls and sysfs, and sees a new dataset's mount because its
  namespace receives the host's mount events (proven in the trial).
- Every command is checked by `system.CheckVolumeCommand` before it runs:

```
zfs list -Hp -o name,used,referenced,refquota,usedbysnapshots,mountpoint,snapdir DATASET
zfs list -Hp -t snapshot -d 1 -o name,creation,used,referenced DATASET
zfs create [-o refquota=BYTES] POOL/CHILD
zfs set refquota=BYTES|none POOL/CHILD
zfs snapshot POOL/CHILD@DISKYARD-NAME
zfs destroy POOL/CHILD@DISKYARD-NAME | POOL/CHILD (an empty one just made)
btrfs subvolume create PATH
btrfs subvolume snapshot -r PATH PATH/.snapshots/DISKYARD-NAME
btrfs subvolume delete PATH/.snapshots/DISKYARD-NAME | PATH (an empty one just made)
btrfs qgroup limit BYTES|none PATH
```

  Each with a two-minute timeout.

### HTTP API

| Method and path | Body | Result | Role |
|---|---|---|---|
| `GET /api/volumes[?refresh=1]` | | `{"volumes": [Volume], "checkedAt"}`, a look up to 60 s old unless `refresh=1` | any |
| `GET /api/shares/{name}/volume` | | `Volume`, looked at now | any |
| `GET /api/folders/options?path=` | | `{"path", "options": [{"kind", "available", "reason", "dataset", "canLimit", "limitReason"}]}`, directory, dataset, subvolume in that order | any |
| `POST /api/folders` | adds `"kind"`, `"limitBytes"` | 204 | admin |
| `PUT /api/shares/{name}/limit` | `{"limitBytes": N\|null}` (required) | 200 `Volume` | admin |
| `GET /api/shares/{name}/snapshots` | | `{"share", "volume": Volume, "snapshots": [Snapshot], "checkedAt"}`, newest first | any |
| `POST /api/shares/{name}/snapshots` | none | 201 `{"share", "snapshot"}` | admin |
| `DELETE /api/shares/{name}/snapshots/{snapshot}` | | 204 | admin |
| `GET /api/shares/{name}/snapshots/history` | | `{"runs": [Record]}`, newest first | any |
| `GET /api/shares/{name}/snapshots/log` | | `{"share", "text", "truncated"}` | any |

`Volume`:

```json
{"share": "media", "path": "/tank/media", "kind": "dataset", "filesystem": "zfs",
 "dataset": "tank/media", "subvolumeId": 0,
 "usedBytes": 1234, "limitBytes": 4398046511104, "snapshotsBytes": 5678,
 "canSetLimit": true, "limitReason": "",
 "snapshots": {"canSnapshot": true, "reason": "", "count": 42, "diskyard": 40,
               "newest": "RFC3339|null",
               "schedule": {"keep": {"frequent": 0, "hourly": 24, "daily": 7, "weekly": 4, "monthly": 6},
                            "at": "00:00", "weekday": "sun", "dayOfMonth": 1,
                            "text": "hourly (keep 24), daily at 00:00 (keep 7), ..."} | null,
               "nextRun": "RFC3339|null", "lastRun": Record|null, "running": false,
               "startError": "", "listError": ""},
 "snapshotDir": ".zfs/snapshot",
 "previousVersions": {"enabled": true, "canEnable": true, "reason": "",
                      "where": "In Windows: Properties, Previous Versions. ..."},
 "nfsSnapshots": {"enabled": true, "canEnable": true, "reason": "", "path": ".zfs/snapshot",
                  "listed": false, "alwaysVisible": false,
                  "where": "Under the mount, in .zfs/snapshot/<snapshot>, read-only. ..."},
 "error": ""}
```

`usedBytes`, `limitBytes` and `snapshotsBytes` are null when unknown or
none. `reason`s say why not; `canEnable` is also false while the share's
SMB (or NFS) is off. `listed` is false for a dataset with `snapdir=hidden`.
`error` is set when the folder could not be read, and the rest is then
empty.

`Snapshot`: `{"name", "created": "RFC3339|null", "origin":
"scheduled|manual|other", "period", "usedBytes", "referencedBytes",
"canDelete", "keptAs"}`; `keptAs` is the period retention keeps a
scheduled snapshot for, "" when the next run deletes it.

Errors: `422 invalid` (a plain folder, no quotas, a limit out of range,
deleting another tool's snapshot, a subvolume with a limit at creation,
`limitBytes` missing or not a whole number), `404 not_found` (no share, no
such snapshot), `409 running` (the share's lock is held, or a manual
snapshot was taken this very second), `503 start_failed` (systemd would not
start `diskyard-volume@.service`). A share's JSON gains
`smb.previousVersions`, `smb.previousVersionsFrom`,
`nfs.browseSnapshots`, `nfs.snapshotsFrom`. `GET /api/session` features
gain `volumes`, `snapshots`, `previousVersions`, `nfsSnapshots` (all true).
Event `snapshots` with `{"share"}` after a change or a run.

### Audit, alerts, metrics

- Audit actions: `folder.create` (target the path), `share.limit`,
  `snapshot.create` and `snapshot.delete` (target `share@snapshot`), and
  `snapshot.run` (actor `diskyard` via `schedule`; outcome `ok`, `warning`
  or `failed`).
- Alert source `snapshots` (between `maintenance` and `services`; unreadable
  key `snapshot:unreadable`), all degraded:
  `snapshot:SHARE:missing` (a schedule for a share that is gone),
  `:unsupported` (a schedule on a folder that cannot have snapshots),
  `:failed` (the last run failed), `:prune-refused` (the last run's outcome
  was warning), `:start-failed`, and `:overdue` (the smallest period's due
  time passed more than 30 minutes ago with no run since).
- Metrics, label `share`: `diskyard_share_used_bytes`,
  `diskyard_share_limit_bytes` (absent without a limit),
  `diskyard_snapshots`, `diskyard_snapshot_newest_timestamp_seconds`,
  `diskyard_snapshot_last_run_timestamp_seconds`,
  `diskyard_snapshot_last_run_success`, `diskyard_snapshot_running`. The
  volume figures come from the last look (refreshed every 5 minutes by the
  monitor).

### Command line and MCP

| Command | Does |
|---|---|
| `folder add PATH [--as directory\|dataset\|subvolume] [--limit SIZE]` | a new folder of that kind |
| `volume list [--json] [--refresh]` | every share's folder: kind, where, used, limit, snapshots, schedule |
| `volume limit SHARE SIZE\|none` | set or remove the limit (SIZE: bytes, or 500G, 1.5T, 2TiB) |
| `volume options PATH [--json]` | what a new folder could be |
| `volume do ID` | what `diskyard-volume@ID.service` runs |
| `snapshot list SHARE [--json]` | the snapshots, the schedule, and where SMB and NFS clients find them |
| `snapshot take SHARE`, `snapshot rm SHARE NAME` | by hand |
| `snapshot history SHARE [--json]`, `snapshot log SHARE` | the runs |
| `snapshot run SHARE` | what `diskyard-snapshot@SHARE.service` runs |
| `share add\|set ... --previous-versions --nfs-snapshots` | the two switches (`=false` turns off) |

All need root except with `--dev`; `snapshot run` refuses `--dev`. MCP:
`get_volumes`, `list_snapshots {share}`, `get_folder_options {path}`
(read-only); `create_snapshot {share}`, `delete_snapshot {share,
snapshot}` (destructive), `set_share_limit {share, limitBytes}`;
`create_folder` gains `kind` and `limitBytes`; the share schema gains the
four fields.

### Dev and demo

`DIR/volumes.json` describes the fake host's datasets, Btrfs filesystems
(with or without quotas) and subvolumes and their snapshots;
`DIR/snapshots.json` its `snapshots` list. On the fake host every change and
every scheduled run happens in-process. The demo has `media` on ZFS dataset
`tank/media` (4 TiB limit; hourly 24, daily 7, weekly 4, monthly 6, with
seven months of retained snapshots, one manual and two of sanoid's;
Previous Versions and NFS browsing on), `archive` on a Btrfs subvolume at
`/srv/archive` (quotas off, so no limit and why; daily 14, weekly 8 at
01:00; Previous Versions and NFS browsing on), and the plain-folder shares
showing why they cannot.
