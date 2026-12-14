# Placement access: NFS cases for a real kernel NFS server (not run)

Guest-side test for the NFS half of `internal/driver/placement_access.go`
(`scanNFS`), issue #14 "Obtain exclusive access". The container trial in
`test/placement-access/run` can only feed `scanNFS` text fixtures,
because a container cannot load the kernel NFS server. `checks.sh` runs
the real thing: it needs root inside a fresh, throwaway Debian 13 VM.
Per `.dev/swarm/RULES.md` only the coordinator runs such tests there
(Proxmox), never on this workstation and never on Unraid.

**Status: NOT RUN.** The earlier local-QEMU variant of this trial was
stopped by the owner before it reached its cases. The `scanNFS` fixes
already committed came from real evidence obtained read-only (see
below); the case script has never executed and proves nothing yet.

## Invocation (the coordinator runs this)

Build the validator on the workstation (plain Docker, unprivileged):

```sh
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache \
	-e GOMODCACHE=/src/.dev/gomodcache -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 \
	-v "$PWD":/src -w /src golang:1.27-bookworm go build -o bin/placement-access ./test/placement-access
```

Copy `checks.sh` and `bin/placement-access` into a fresh Debian 13 VM
and run, as root:

```sh
bash checks.sh /root/placement-access
```

It installs `nfs-kernel-server` and `mergerfs`, starts nfsd, and prints
`ok`/`FAIL` per case plus a `pass=/fail=` summary; exit code is
non-zero if any case failed. It changes the machine it runs on and
never edits `/etc/exports` (all exports are runtime `exportfs`). The
client mounts the VM's own export over loopback; if that ever proves
unreliable, the v4/v3 mount and writer steps separate cleanly into a
second VM — only the mount addresses change. Report the kernel and
nfs-utils versions it prints in its header.

## Cases and required verdicts

| Case | Situation | Required result |
| --- | --- | --- |
| exported-no-client | export published, nobody connected | export item reported; never clear |
| v4-idle | NFSv4.2 client mounted, idle | never clear; no client item unless the server really reports state (the script notes how many state lines an idle mount leaves) |
| v4-open | same client holding a file open | in_use; client item carrying the client address and its state count |
| v4-writing | same client writing | in_use |
| v3-writing | NFSv3 client mounted and writing | cannot tell, never clear (NFSv3 keeps no server-side open state) |
| withdrawn-export-with-state | `exportfs -u` while the v4 client still holds state | not clear until the state is gone |
| withdrawn-state-gone | export gone, state gone, nfsd still running | clear |
| sync-export / async-export | sync and async published exports | reported; cannot tell |
| export-through-view | directory reached by NFS only through a mergerfs view over it | the view export attributed to the directory (`nfs_export` + `mergerfs_view` items); never clear |
| all-removed-nfsd-running / nfsd-stopped | no exports; then nfsd stopped | clear |

The case verdict is the report's `nfs=` category status; the required
items are asserted with the validator's own `-assert` flags, so a
missing item fails the case even when the verdict matches.

## Fixes already made from real evidence (read-only)

1. **Client-state layout** — `scanNFS` read
   `/proc/fs/nfsd/clients/<id>/states` as a directory of per-state
   files. A live capture from the Unraid server's nfsd (kernel 6.18)
   and the kernel sources v5.15/v6.6/v6.12 show a single file with
   one `- 0x…: { type: open, access: …, filename: … }` line per
   state. Reading the directory failed ENOTDIR, so a client with
   files open could never be reported. Fixed; the wrong-shape fixture
   was replaced with the captured shape and a test reproduces it.
2. **Export withdrawn while state is held** — client state is now
   observed even when no export covers the directories any more,
   because `exportfs -u` does not drop state clients already hold.
   This second one is kernel semantics plus a fixture test; it has
   NOT been observed on a real server yet. The
   `withdrawn-export-with-state` case above is what will prove it.

## What the script cannot prove even when it passes

- Whether a given NFSv4 open state belongs to *these* directories:
  states are listed per client, and the `filename` field is a path
  inside the exported filesystem, not comparable to host paths across
  binds and views. Any client state therefore blocks the whole
  server, not just the tested subtree.
- Anything about NFSv3 clients: no server-side open state exists, so
  while an NFSv3-capable export is published the answer stays
  "cannot tell" — that is the rule, not a gap.
- A disconnected-but-not-yet-expired v4 client between operations
  holds no state and cannot be distinguished from one that will
  reconnect and write; the export must be withdrawn before the mover
  acts.
- Non-Linux NFS servers, Kerberos, pNFS layouts, and separate client
  hosts (the single-VM design mounts over loopback).
