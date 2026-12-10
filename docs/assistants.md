# Scripts and AI assistants

Scripts and AI assistants can do everything the page does. There are three
ways to connect:

| Method | For | Setup |
| --- | --- | --- |
| [`diskyard mcp` over SSH](#mcp-over-ssh) | Assistants on a machine with root SSH to the server | None |
| [API key](#api-keys-and-mcp-over-http) | Scripts, monitoring, assistants that accept a header | `diskyard key add` |
| [OAuth](#mcp-clients-that-sign-in-oauth) | Assistants that sign in through a browser | `public_url` or single sign-on |

Assistants are read-only until you allow changes. No tool reads or sets a
password.

## MCP over SSH

Use this as the assistant's MCP command:

```sh
ssh root@server diskyard mcp
```

It's read-only. To let it create, change and delete shares and create
folders, add `--allow-changes`:

```sh
ssh root@server diskyard mcp --allow-changes
```

## API keys and MCP over HTTP

API keys let scripts and assistants in without a browser sign-in or root
SSH.

1. **Create a key on the server.** It's shown once. Only its hash is
   stored.

   ```sh
   sudo diskyard key add backup-script
   ```

2. **Send it as a bearer token.** From a script:

   ```sh
   curl -H "Authorization: Bearer dy_..." https://diskyard.example.com/api/state
   ```

   For an MCP client, use `https://diskyard.example.com/mcp` with the
   header `Authorization: Bearer dy_...`.

Choose the key's role with `--role`:

| Role | Shown as | Access |
| --- | --- | --- |
| `viewer` | Read-only | Read everything. The default. |
| `admin` | Read and write | Read and change. |
| `monitor` | Health and metrics only | `/api/health` and `/metrics` only. |

List and revoke keys. Revoking takes effect immediately.

```sh
sudo diskyard key list
sudo diskyard key rm backup-script
```

Keys can't create or revoke keys. Use the command line, or sign in to the
page as an admin.

### Allow changes over HTTP

Every key gets the read tools. The tools that change shares need both:

1. An `admin` key.
2. This line in `/etc/diskyard/config.json`, then a restart:

   ```json
   "mcp_allow_changes": true
   ```

## MCP clients that sign in (OAuth)

MCP clients that support OAuth don't need a key. You approve them once in
the browser.

1. **Set the public address** in the config, and restart:

   ```json
   "public_url": "https://diskyard.example.com"
   ```

   With single sign-on set up, skip this. The address in
   `oidc.redirect_url` is used.

2. **Point the client at `https://diskyard.example.com/mcp`.** Nothing
   else is needed. It registers itself and opens a browser.

3. **Sign in and approve the app** as **Read-only** or **Read and write**.

The app gets its own token and renews it automatically. Without
`public_url` or single sign-on, OAuth is off and only keys work.

### What a connected app can do

- Its token works like a key with the access you approved. Changing shares
  still needs **Read and write** and `"mcp_allow_changes": true`. While
  that's off, the approval page only offers read-only access.
- A token for `/mcp` doesn't work on the HTTP API.
- No token can manage keys or approve other apps.
- Read-only users can connect apps too, as read-only.

### Seeing and disconnecting apps

Connected apps are listed under API keys (or Connected apps for read-only
users). From a terminal:

```sh
sudo diskyard oauth list
sudo diskyard oauth revoke ID
```

A disconnected app's tokens stop working immediately.

### When an approval ends

- **After a year.** Apps must be approved again after 365 days, however
  often they're used.
- **When the admin password changes.** `diskyard passwd` disconnects apps
  approved by a password sign-in.
- **Not when someone leaves a single sign-on group.** diskyard can't see
  changes at the provider, so their apps keep working until the year is up
  or you disconnect them. `diskyard oauth list` shows who approved each
  app.

### Served below a path

If diskyard is at `https://example.com/diskyard`, use that as `public_url`.
Clients look for two addresses at the host's root, so have the proxy pass
these to diskyard too:

- `/.well-known/oauth-protected-resource/diskyard/...`
- `/.well-known/oauth-authorization-server/diskyard`


[Back to the README](../README.md)
