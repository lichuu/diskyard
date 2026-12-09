# OAuth for MCP clients

An MCP client pointed at `/mcp` registers itself, sends the person's browser to diskyard's approval page, and gets its own token once the person signs in and approves it. Dev mode turns OAuth on by itself (`public_url` is the listen address), so the server log at launch says `OAuth for MCP clients enabled: the MCP endpoint is http://127.0.0.1:8482/mcp`.

## Sub-features

- `oauth-discovery` a 401 from `/mcp` names the resource metadata; the metadata documents name the server.
- `oauth-approve` the browser lands on `#/authorize/<id>`, the person approves, the client trades the code for tokens and lists the MCP tools. This instance has changes over MCP off, so the page offers no choice and says the app can only look.
- `oauth-sso-return` signing in with single sign-on from the approval page comes back to it.
- `oauth-refresh` a refresh gives new tokens; reusing the old refresh token is refused and revokes the app.
- `oauth-grants` connected apps are listed and can be disconnected (`diskyard oauth list`, `oauth revoke`, and the UI's list).

## How to get to it (user POV)

- In an MCP client, add the server `http://127.0.0.1:8482/mcp`. The client opens a browser at `/oauth/authorize?...`, which lands on `http://127.0.0.1:8482/#/authorize/<id>`.
- Not signed in: the sign-in page first, then the approval page. Signed in: the approval page straight away.
- The page names the app (as the app describes itself), where the answer goes, and offers the roles the person may give. Here the app asks for `/mcp` and this instance has `mcp_allow_changes` off (the default: dev mode builds its config in the program and reads no config file), so there is nothing to choose. The page says "This app can only look. Changes over MCP are turned off on this server." and Connect approves the app as a viewer.

## Driving it with verify

Preconditions:

- Baseline. `verify launch` has run.

- **Discovery.** `curl -si -X POST -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"ping"}' http://127.0.0.1:8482/mcp` is `401` with `WWW-Authenticate: Bearer realm="diskyard", resource_metadata="http://127.0.0.1:8482/.well-known/oauth-protected-resource/mcp"`. `curl -s http://127.0.0.1:8482/.well-known/oauth-authorization-server` has `"issuer":"http://127.0.0.1:8482"`.
- **Start.** `verify oauth start` registers "Verify client" and prints an `open=/oauth/authorize?...` line. Copy that line whole into the next step.
- **Approve in the browser.** `verify browser --run oauth signin '<the open= line>' 'see=Connect Verify client to diskyard?' 'see=An app on the computer this browser is on' 'see=This app can only look. Changes over MCP are turned off on this server.' 'gone=Look and change' shot=request 'click=button|Connect' 'true=location.pathname === "/verify-callback" && location.search.includes("code=")' 'js=location.href'`. The last step prints the address the browser was sent back to (`http://127.0.0.1:8482/verify-callback?code=...&state=...&iss=...`). Wait for the path before reading the address, or the step races the redirect. The two middle steps are what the page shows while `mcp_allow_changes` is off; with it on there is a `radio|Look and change` here instead, which no recipe in this skill can reach (see Gotchas).
- **Refuse.** The same up to the page, then `'click=button|Do not connect'` and `'true=location.search.includes("error=access_denied")'`.
- **Finish.** `verify oauth finish '<that address>'` prints seven `ok` lines: state unchanged, `iss`, code for tokens, `tools/list` with the token, refresh, reused refresh token refused, and the reuse revoking the grant.
- **Return after single sign-on.** `verify oauth start`, then `verify browser --run oauth-sso '<the open= line>' 'true=location.hash.startsWith("#/authorize/")' 'click=link|Sign in with Dev sign-in' 'true=location.hash.startsWith("#/authorize/")' shot=back`. The page must send the request id along (`/api/oidc/login?authorize=<id>`); the callback page then continues to `#/authorize/<id>`, not to the Shares page.
- **Connected apps.** An app is listed only once it has traded its code for tokens. Start with `verify oauth start api` (an app that asks for the HTTP API, so the page offers the choice), approve with `'click=radio|Look and change' 'click=button|Connect'`, then `verify oauth exchange '<that address>'` (one `ok` line; it stops there, so the app stays connected). Then `verify browser --run oauth-apps signin 'open=/#/keys' 'see=Connected apps' 'see=Verify client' 'see=Looks and changes' shot=apps 'click=button|Disconnect Verify client' 'click=button|Disconnect' 'see=Disconnected Verify client' 'see=No apps are connected.'`. From the command line: `.dev/verify/diskyard oauth list --dev .dev/verify/host`, then `oauth revoke ID`.
- **A request that is gone.** `verify browser --run oauth-gone signin 'open=/#/authorize/aaaaaaaaaaaaaaaa' 'see=This app cannot be connected' 'click=button|Go to diskyard'` lands on Shares.

## Gotchas

- A request belongs to the first browser session that opens it. Opening the same `#/authorize/<id>` in a second `verify browser` run (a new session) gives "This request to connect an app has expired or was already answered." Run `verify oauth start` again for each run.
- The instance `verify launch` starts has changes over MCP **off**: dev mode builds its config in the program (`system.DevHostConfig`, `mcp_allow_changes` false), reads no config file, and there is no flag for it. So an approval page for `/mcp` (`verify oauth start`) is the no-choice one. `verify oauth start api` asks for the HTTP API, where the choice is still offered; `internal/web/oauth_test.go` covers `/mcp` with changes on.
- Requests last 10 minutes and codes 2 minutes; run `finish` straight after approving.
- `finish` deliberately reuses a refresh token, which revokes the grant, so the app is gone from the list afterwards. Use `exchange` when the app should stay connected.
- Approving alone connects nothing: the list stays at "No apps are connected." until the code is exchanged.
- The redirect address `/verify-callback` is not a page diskyard has; the browser shows the UI or a 404 there. Only the address matters.
- Use `127.0.0.1`, not `localhost`: the issuer and the resource are the exact listen address.
- The demo (`verify launch demo`) has OAuth off: every `/oauth/` and `/.well-known/` path is 404 and `features.oauth` is false.
