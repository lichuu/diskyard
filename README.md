# diskyard v2

A clean-slate, privilege-separated web console, CLI, and MCP server for Linux file servers (Debian, Ubuntu, Arch, Proxmox VE).

## Architecture (All Phases Complete)

- **True 2-process privilege separation (2 systemd units total)**:
  - `diskyard-web.service` runs as unprivileged `_diskyard` with **zero Linux capabilities** (`CapabilityBoundingSet=`) and no `/etc` write access. Serves the Svelte 5 UI, OpenAPI 3.1 API, SSE live updates, Argon2id + external OIDC (`coreos/go-oidc/v3`) auth, scoped API keys, Prometheus `/metrics`, HTTP MCP (`/api/v1/mcp`), and the unified Job Engine.
  - `diskyardd.service` runs privileged with **no HTTP stack and no network (`PrivateNetwork=yes`)**, listening exclusively on `/run/diskyard/agent.sock` with Linux `SO_PEERCRED` peer UID verification.
- **Single WAL-mode SQLite database** (`modernc.org/sqlite`, `CGO_ENABLED=0`) with AES-256-GCM envelope-encrypted secrets, unified configuration (no `config.json` vs `settings.json` split; optional `--declarative` flag), audit log, active alerts, job runs, and indexed time-series metrics (`raw`/`hourly`/`daily` rollups).
- **Single OpenAPI 3.1 contract**: Huma v2 generates `/api/openapi.json` & `/api/docs` directly from Go handlers; `openapi-typescript` generates the Svelte 5 TypeScript client (`ui/src/lib/api.gen.ts`) with zero hand-maintained `types.ts`.
- **One unified Job Engine** (`internal/jobs`) powered by `robfig/cron/v3` with 6 pluggable drivers: `snap.create` (ZFS/Btrfs snapshots + retention), `backup.restic`, `mirror.rclone` (with direct UI remote configuration), `repl.send` (ZFS/SSH replication), `maint.scrub` (ZFS/Btrfs/mdadm), and `recycle.prune` (SMB recycle bin auto-pruning).
- **Real Plan-Preview-Execute Storage Operations**: Inspect disks (SMART with `--nocheck=standby`), ZFS, Btrfs, mdadm, and LVM, plus Remote SMB/NFS Mounts. Preview exact commands and execute confirmed `create_pool`, `add_disk`, `replace_disk`, `wipe_disk`, and `scrub_pool` plans.
- **Alerts & Observability**: SQLite performance charts, Prometheus `/metrics`, and notifications to ntfy, Discord, Slack, Gotify, Telegram, Webhook, or SMTP.
- **Scoped MCP & Cobra CLI**: Full admin parity over `POST /api/v1/mcp` (scoped Bearer keys) and `diskyard mcp [--allow-changes]` (stdio).

## Develop & Build

```bash
make tidy     # resolve Go modules (Docker)
make vet      # go vet + gofmt check
make test     # go test -race ./...
make ui       # export OpenAPI 3.1 -> generate TS client -> svelte-check -> Vite build
make build    # build static CGO_ENABLED=0 binaries: bin/diskyard & bin/diskyardd
./bin/diskyard dev --listen 127.0.0.1:8480   # password: dev-password
```

## Install (2 Systemd Units)

```bash
sudo install -m 0755 bin/diskyard bin/diskyardd /usr/local/bin/
sudo install -m 0644 packaging/diskyardd.service packaging/diskyard-web.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now diskyardd diskyard-web
```
