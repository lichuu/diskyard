# Accounts, API keys and MCP

Diskyard has two kinds of users. **Accounts** sign in to the console, the API and MCP. **Share users** connect to SMB shares; they are described in [Shares](shares.md#share-users).

## Accounts

Manage them under **System → Accounts**. An account is an **Admin** or a **Viewer**:

| Role | May |
| --- | --- |
| Admin | everything: shares, storage, jobs, settings, accounts and keys |
| Viewer | see everything, including the audit log, and change nothing but their own password |

People who sign in with [single sign-on](sso.md) are listed there too. The last local admin cannot be deleted or made a viewer.

Setting an account's password signs that account out everywhere and disconnects the assistants it connected. An assistant never holds more than the person who connected it: when their role drops, at a single sign-on too, assistants with wider access are disconnected, and a change of the single sign-on settings disconnects everyone who came in that way, with their assistants.

To set the password of the account `admin` from the server, for example when no admin can sign in:

```bash
systemd-ask-password 'New password' | sudo -u _diskyard diskyard passwd
```

`passwd` creates `admin` as an admin when it does not exist.

After five failed sign-ins within a minute, an address (for IPv6, a /64 network) must wait until the oldest is a minute old. The audit log, **System → History** or `diskyard audit`, records sign-ins and every change.

## API keys

An API key is a bearer token for scripts, monitoring and MCP clients. Create one under **System → API keys** or with the command line:

```bash
sudo -u _diskyard diskyard key add backup-script --scopes read,jobs:run
```

The token starts with `dky_` and is shown once. Send it as `Authorization: Bearer dky_…`. A key carries one or more scopes:

| Scope | Allows |
| --- | --- |
| `monitor` | `/api/health` and `/metrics` only, for Prometheus, Gatus or Uptime Kuma. Cannot be combined. |
| `read` | seeing everything: status, disks, pools, shares, users, jobs, alerts and the audit log |
| `shares:write` | creating, changing and deleting shares and folders, restoring snapshot files |
| `users:write` | creating and deleting share users and setting their passwords |
| `storage:write` | planning and running storage changes such as creating pools and wiping disks |
| `jobs:run` | creating, running, cancelling and deleting jobs |
| `admin` | everything an admin can do, including settings, keys and accounts |

A key without scopes is `read`. Revoke a key under **System → API keys** or with `diskyard key rm NAME`.

The API reference, generated from the server, is at `/api/docs` on the console. `diskyard openapi` prints the same schema as JSON.

## MCP

Diskyard serves the Model Context Protocol in two ways.

### Over the network

The endpoint is `POST /api/v1/mcp`. Clients authenticate in one of two ways:

- with an API key: `Authorization: Bearer dky_…`. The key's scopes decide which tools work;
- with OAuth: an MCP client that supports it discovers the server, registers itself and sends you to a consent page in the console. An admin approves it there. The client gets an access token for the MCP endpoint only, valid for an hour, and a refresh token.

Each approval is listed under **System → Accounts → Connected apps**, where it can be revoked. It ends after a year, when the password of the account that approved it changes, or when that account is deleted.

### Over SSH

`diskyard mcp` speaks MCP on standard input and output, for a client that starts a command on the server:

```bash
ssh admin@nas.example.com sudo -u _diskyard diskyard mcp
```

It is read-only. With `--allow-changes` it can do everything an admin can.

Every MCP call is checked, validated and audited like the same call through the API.
