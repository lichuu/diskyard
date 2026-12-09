---
name: check-diskyard
description: Run diskyard's full check gate - Go vet, tests and lint, the UI type check and build, every browser recipe, and real Samba on Debian, Ubuntu and Arch containers. Use before calling any change done, before a commit, or when asked to "run the checks" or "run the tests".
---

# Check diskyard

One command, from the repository root:

    make check

It needs only `docker`, `node`, `npm` and a Chromium on `PATH`. Go is not
needed on the host; every Go step runs in the official Go image. It takes a
few minutes, most of it the three distribution containers.

It runs, in order, and stops at the first failure:

| Step | Alone | Proves |
| --- | --- | --- |
| `make vet` | seconds | `go vet`, and `gofmt` leaves nothing to change |
| `make test` | under a minute | unit tests of every package |
| `make lint` | under a minute | no unchecked errors (`errcheck`, pinned) |
| `make ui` | under a minute | `svelte-check` passes; rebuilds `internal/web/static` |
| `.claude/skills/verify-diskyard/all` | about a minute | every browser recipe against a fake host |
| `./test/integration.sh` | a few minutes | real Samba accepts what we generate, on three distributions |

Run a step alone while working on that area; run all of it before saying a
change is done.

## Reading the result

- `make ui` rewrites `internal/web/static`. Those files are committed, so a
  diff there after a UI change is expected and belongs in the same commit. A
  diff there when `ui/` was not touched means the committed build was stale.
- A failed browser recipe prints its name and leaves a screenshot and the
  accessibility tree under `.dev/verify/`. Reproduce one recipe with the
  `verify-diskyard` skill.
- `integration.sh` prints one PASS or FAIL line per distribution.

## Packages: a separate step

Not part of `make check`, because it downloads distribution packages. Run
it after any change under `packaging/`, to the units, or to what the
binary needs at install:

    make package VERSION=0.0.1     # dist/: tarballs, .deb, Arch packages, SHA256SUMS
    make package-test              # installs and removes them in debian:12, ubuntu:24.04, archlinux

`package-test` prints one `ok` or `FAIL` line per check and one PASS or
FAIL line per distribution: the package installs, `diskyard version`
prints the version, the units are where systemd looks and
`systemd-analyze verify` says nothing about them, nothing is enabled and
no config written, and removal leaves no file but `/etc/diskyard` and
`/var/lib/diskyard`. It runs the amd64 packages only. One distribution:
`./test/packages.sh archlinux`.

The workflows in `.github/workflows/` are checked with
`docker run --rm -v "$PWD":/repo -w /repo rhysd/actionlint:latest`.

## What it does not prove

No real kernel NFS server, no systemd sandbox, no real client signing in.
Changes to `packaging/diskyard.service`, to how commands are run
(`internal/system`), to NFS exports or to account handling also need the
real-machine trial: the `trial-diskyard` skill.

Report what ran and what did not. A skipped step is said, not implied.
