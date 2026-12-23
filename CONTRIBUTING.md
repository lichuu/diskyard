# Contributing

## Build

You need Docker and Make. Go (`golang:1.27-bookworm`) and the UI build
(`node:22-bookworm-slim`) run in Docker. The browser tests and
`make screenshots` also need Node.js 22 and npm.

```bash
make ui build            # the console, then bin/diskyard and bin/diskyardd
./bin/diskyard dev       # a demo on 127.0.0.1:8480 with a simulated host, password dev-password
make package             # dist/diskyard_<version>_amd64.deb
```

The version comes from the `VERSION` file through `packaging/version.sh`:
a build is `VERSION-dev` unless HEAD carries a `v*` tag.

## Test

```bash
make check               # go vet and gofmt, Go tests with -race, govulncheck and npm audit,
                         # UI type check and tests, Debian container integration, browser tests
make package-test        # the .deb installed in a Debian container
make release-rehearsal RELEASE_TAG=v2.0.0-rc.1
                         # everything a release tag runs, up to creating the GitHub release
```

The browser tests start their own server; set `DISKYARD_E2E_PORT` to run two
checkouts at once. Tests that need real disks, loop devices or a VM run on a
disposable machine, not in `make check`.

Every change in behaviour comes with a test that fails without it.

## Style

- Follow the code around the change, and reuse what is there before adding
  something new. New dependencies need a strong reason.
- Go is `gofmt`ed. The UI is Svelte 5 and TypeScript; `ui/DESIGN.md` holds
  its design rules.
- UI text is for technical readers: standard terms, short, no helper text.
- A setting in the API also reaches the CLI and the MCP server.
- Commits are small and logical, with a subject that says what changed for
  the person using Diskyard.

## Releases

Add the version's section to `CHANGELOG.md` and set `VERSION`, then push a
tag `vX.Y.Z` (or `vX.Y.Z-rc.N` for a pre-release). The release workflow
checks, builds, tests and attests it, and creates a draft release; a
maintainer publishes it.
