# Scripts and AI assistants

Everything the page does can also be done by a script or an AI assistant.
There are three ways in, from the simplest to the most convenient:

| Way in | For | Needs |
| --- | --- | --- |
| [`diskyard mcp` over SSH](#mcp-over-ssh) | An assistant on a machine with root SSH to the server | Nothing to set up |
| [An API key](#api-keys-and-mcp-over-http) | Scripts, monitoring, assistants that take a header | `diskyard key add` |
| [OAuth](#mcp-clients-that-sign-in-oauth) | Assistants that can sign in through a browser | `public_url` or single sign-on |

In every case an assistant can only read until you allow changes, and no
tool ever reads or sets a password.

## MCP over SSH

Give the assistant this as its MCP command:

```sh
ssh root@server diskyard mcp
```

It can look at everything and change nothing. To let it create, change and
delete shares and create folders, add `--allow-changes`:

```sh
ssh root@server diskyard mcp --allow-changes
```

## API keys and MCP over HTTP

An API key lets a script or an assistant in without a browser sign-in or
root SSH.

1. **Make a key on the server.** It is printed once, and only its hash is
   kept.

   ```sh
   sudo diskyard key add backup-script
   ```

2. **Send it as a bearer token.** For a script:

   ```sh
   curl -H "Authorization: Bearer dy_..." https://diskyard.example.com/api/state
   ```

   For an MCP client, the address is `https://diskyard.example.com/mcp`
   and the header is `Authorization: Bearer dy_...`.

A key has one of three roles, chosen with `--role`:

| Role | What the key can do |
| --- | --- |
| `viewer` | Read everything. This is what you get without `--role`. |
| `admin` | Read and change. |
| `monitor` | Read `/api/health` and `/metrics`, nothing else. |

To list the keys and to revoke one, which works at once:

```sh
sudo diskyard key list
sudo diskyard key rm backup-script
```

A key cannot create or revoke keys. That takes the command line, or an
admin signed in to the page.

### Letting an assistant change things over HTTP

Any key gets the tools that read. The tools that change shares need both of
these:

1. An `admin` key.
2. This line in `/etc/diskyard/config.json`, then a restart:

   ```json
   "mcp_allow_changes": true
   ```

## MCP clients that sign in (OAuth)

An MCP client that supports OAuth needs no key. You approve it in the
browser, once.

1. **Tell diskyard the address people use for it**, in the config, and
   restart:

   ```json
   "public_url": "https://diskyard.example.com"
   ```

   With single sign-on set up you can skip this: the address in
   `oidc.redirect_url` is used.

2. **Point the client at `https://diskyard.example.com/mcp`** and give it
   nothing else. It registers itself and opens a browser.

3. **Sign in to diskyard as usual and approve the app**, as a viewer or as
   an admin.

The app gets a token of its own, which it renews by itself. Without
`public_url` or single sign-on, OAuth is off and only keys work.

### What a connected app can do

- Its token works like a key with the role you approved. Changing shares
  still needs an admin approval and `"mcp_allow_changes": true`. While that
  is off, the approval page says the app can only look, and offers no
  choice.
- A token for `/mcp` does not open the HTTP API.
- No token can manage keys or approve other apps.
- Someone who may only look can connect apps too, as a viewer only.

### Seeing and disconnecting apps

The page lists the connected apps. From a terminal:

```sh
sudo diskyard oauth list
sudo diskyard oauth revoke ID
```

A revoked app's tokens stop working at once.

### When an approval ends

- **After a year.** An app must be approved again after 365 days, however
  often it was used.
- **When the admin password changes.** `diskyard passwd` disconnects the
  apps that were approved by signing in with the password.
- **Not when someone leaves a single sign-on group.** diskyard cannot see
  changes at the provider. An app approved by someone you later removed
  keeps working until its year is up or someone disconnects it.
  `diskyard oauth list` shows who approved each app.

### When diskyard is served below a path

If diskyard is at `https://example.com/diskyard`, use that as `public_url`.
Clients look for two addresses at the host's root, so have the proxy pass
these to diskyard as well:

- `/.well-known/oauth-protected-resource/diskyard/...`
- `/.well-known/oauth-authorization-server/diskyard`


[Back to the README](../README.md)
