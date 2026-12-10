# diskyard

A small web console, CLI and MCP server for SMB and NFS shares on a Linux host
(Debian, Ubuntu, Arch; Proxmox VE is Debian). Read `DESIGN.md` before changing
behaviour: it is the contract, and it is updated in the same change.

## Rules

- Go standard library only. `go list -m all` prints one line. A new dependency
  is a design decision for the user, not an implementation detail.
- The program runs as root. Every value that reaches a command line or a
  generated file passes `internal/model` validation first. No shell; tools are
  run by absolute path from an allowlist (`internal/system/runner.go`).
- diskyard owns only the files it generates. It never edits a file a person
  wrote, except the one `include` line `setup` adds.
- Check before change, roll back on failure, and say what is true: a failed
  read is an error, never an empty list.
- Nothing about any one site goes in the repository: no addresses, host names,
  domains, share names or secrets. Examples use `example.com` and
  `192.0.2.0/24`.
- User-facing text is short, ordinary English in sentence case, the way a
  good product's settings pages read. Say the state and the next step, once.
  No hint under a field whose label is clear, one sentence of intro per
  section at most, two sentences at most in a notice or a confirm dialog.
  Contractions are fine. Explanations belong in `docs/`, linked with `Help`.

## Layout

- `cmd/diskyard` - the command line. `internal/app` - every operation, used by
  the web server, the CLI and the MCP server alike. `internal/system` - the
  host. `internal/model` - types and validation. `internal/render` - the
  generated files. `internal/web` - HTTP API and the embedded UI.
- `ui/` - Svelte 5 and TypeScript. It builds into `internal/web/static`, which
  is committed so the binary builds without Node. After editing `ui/`, run
  `make ui`.

## Proving a change

- `make check` before calling anything done (skill: `check-diskyard`).
- UI or API behaviour: drive it in a browser (skill: `verify-diskyard`), and
  add or update a recipe under that skill's `features/`.
- The systemd unit, command execution, NFS, accounts: the real-machine trial
  (skill: `trial-diskyard`).

Go is not installed on the development host; the Makefile runs it in Docker.
