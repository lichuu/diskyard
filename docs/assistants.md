# Scripts and AI assistants

Everything the page does can also be done by a script or an AI assistant.
There are three ways in, from the simplest to the most convenient:

| Way in | For | Needs |
| --- | --- | --- |
| `diskyard mcp` over SSH | an assistant on a machine with root SSH to the server | nothing to set up |
| An API key | scripts, monitoring, assistants that take a header | `diskyard key add` |
| OAuth | assistants that can sign in through a browser | `public_url` or single sign-on |

In every case an assistant can only read until you allow changes, and no
tool reads or sets a password.

## MCP over SSH

`diskyard mcp` serves the Model Context Protocol on stdin and stdout. It is
read-only unless started with `--allow-changes`, which adds creating, changing
and deleting shares and creating folders. No tool reads or sets a password, in
either mode. Over SSH, for a client that takes a command:

    ssh root@server diskyard mcp

## API keys and MCP over HTTP

An API key lets a script or an assistant use the HTTP API, and MCP over
HTTP, without a browser sign-in or root SSH. Make one on the host; it is
printed once and only its hash is kept:

    diskyard key add backup-script                 # viewer: reads only
    diskyard key add assistant --role admin
    diskyard key list
    diskyard key rm backup-script                  # refused from now on

Send it as a bearer token:

    curl -H "Authorization: Bearer dy_..." https://diskyard.example.com/api/state

For an MCP client, point it at `https://diskyard.example.com/mcp` with the
header `Authorization: Bearer dy_...`. Any key gets the read-only tools. The
tools that change shares need an admin key and `"mcp_allow_changes": true`
in `/etc/diskyard/config.json` (then restart diskyard). Keys cannot create or
revoke keys; that takes the command line or an admin signed in to the web UI.

## MCP clients that sign in (OAuth)

An MCP client that supports OAuth needs no key. Point it at
`https://diskyard.example.com/mcp` and nothing else: it registers itself and
opens a browser, you sign in to diskyard as usual (password or single
sign-on) and approve it as a viewer or an admin, and it gets its own token,
which it renews by itself. A viewer can connect apps too, as a viewer only.

diskyard has to know the address clients use, so set it in
`/etc/diskyard/config.json` and restart:

    "public_url": "https://diskyard.example.com"

With single sign-on configured, the address in `oidc.redirect_url` is used
when `public_url` is not set. Without either, OAuth is off and only keys
work. If diskyard is served below a path (`https://example.com/diskyard`),
use that as `public_url`, and have the proxy pass
`/.well-known/oauth-protected-resource/diskyard/...` and
`/.well-known/oauth-authorization-server/diskyard` to diskyard as well,
since clients look for those at the host's root.

An app's token works like a key with the role you gave it: changing shares
over MCP still needs an admin approval and `"mcp_allow_changes": true`. A
token for `/mcp` does not open the HTTP API, and no token can manage keys or
approve other apps. See and disconnect connected apps in the web UI, or:

    diskyard oauth list
    diskyard oauth revoke ID                      # its tokens stop now

While `mcp_allow_changes` is off, the approval page for an app that asks for
`/mcp` says the app can only look and offers no choice.

An approval lasts at most a year: after 365 days the app must be approved
again, however often it was used. Changing the admin password with
`diskyard passwd` disconnects the apps approved by signing in with the
password. For single sign-on users diskyard cannot see changes at the
provider: removing someone from the admin or viewer group does not
disconnect the apps they approved, which keep working until their year is
up or someone disconnects them (`diskyard oauth list` shows who approved
each; `diskyard oauth revoke ID`).


[Back to the README](../README.md)
