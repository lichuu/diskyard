# Security

## Reporting a vulnerability

Report it privately on GitHub: open the repository's **Security** tab and
choose **Report a vulnerability**. Please do not open a public issue or pull
request for it. Say what an attacker can do, what they need first (network
access to the console, an account and its role, an API key and its scopes,
a local account on the server), and how to reproduce it. You will get an
answer within a week, and credit in the advisory if you want it.

## Supported versions

Fixes go into the latest release, as a new patch release (2.0.1 after
2.0.0). Earlier releases, pre-releases (`-rc`) and development builds
(`-dev`) get no fixes: upgrade to the latest release.

## Design

Diskyard runs as two processes:

- `diskyard-web` serves the console, the API and the MCP server. It runs as
  the unprivileged `_diskyard` account and holds the database, sessions and
  API keys.
- `diskyardd` runs as root and makes every change to the machine: Samba and
  NFS files, accounts, disks, pools and mounts. It listens on a Unix socket
  that only root and `_diskyard` may connect to, checked with `SO_PEERCRED`,
  accepts a fixed set of typed requests, and refuses paths outside the
  folders `/etc/diskyard/agent.json` allows. That file is root's: the web
  process cannot widen it.

A flaw in `diskyard-web` is therefore limited to what `diskyardd` accepts
from it; a flaw in `diskyardd` or in how it checks requests is the most
serious kind.
