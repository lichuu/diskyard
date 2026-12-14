# Placement access: NFS cases against a real kernel NFS server (run, all pass)

Guest-side test for the NFS half of `internal/driver/placement_access.go`
(`scanNFS`), issue #14 "Obtain exclusive access". The container trial in
`test/placement-access/` can only feed `scanNFS` text fixtures; this
script runs the real kernel NFS server.

**Run and passing** on the shared Debian 13 test VM: 12/12 cases,
kernel 6.12.118+deb13-cloud-amd64, nfs-utils 2.8.3 (nfs-kernel-server
1:2.8.3-1), mergerfs 2.40.2. The run found three things about real
servers that the fixtures did not have (below); `scanNFS` was fixed for
each, with fixture tests reproducing the captured shapes (values
invented).

## Invocation

Build the validator on the workstation (plain Docker):

```sh
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOCACHE=/src/.dev/gocache \
	-e GOMODCACHE=/src/.dev/gomodcache -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 \
	-v "$PWD":/src -w /src golang:1.27-bookworm go build -o bin/placement-access ./test/placement-access
```

Stage the script and the binary in one directory and run in the shared
test VM (`flock`s against other agents; leave the VM as you found it):

```sh
mkdir -p .dev/nfs-access-run
cp test/placement-access-nfs/checks.sh bin/placement-access .dev/nfs-access-run/
.dev/swarm/testvm run nfs-access .dev/nfs-access-run \
	bash checks.sh ./placement-access
rm -rf /root/agents/nfs-access   # via testvm sh, once
```

It prints `ok`/`FAIL` per case plus a `pass=/fail=` summary; exit code
is non-zero if any case failed. The client mounts the VM's own export
over loopback; nothing else on the network is touched. All exports are
runtime `exportfs` — `/etc/exports` is never edited.

## Cases and results (all ok)

| Case | Situation | Verdict proved |
| --- | --- | --- |
| exported-no-client | export published, nobody connected | export item reported; never clear |
| v4-idle | NFSv4.2 client mounted, idle (server shows 0 state lines) | never clear |
| v4-open | same client holding a file open | in_use, with the client address and state count |
| v4-writing | same client writing | in_use |
| v3-writing | NFSv3 client mounted and writing (0 server-side state) | cannot tell, never clear |
| withdrawn-export-with-state | `exportfs -u` while the v4 client still holds state | in_use until the state is gone |
| withdrawn-state-gone | no exports, no state, nfsd running | clear |
| sync-export / async-export | sync and async published exports | reported; cannot tell |
| export-through-view | directory reached by NFS only through a mergerfs view | the view export attributed to the directory (`nfs_export` + `mergerfs_view` items); never clear |
| all-removed-nfsd-running / nfsd-stopped | no exports; then nfsd stopped | clear |

The case verdict is the report's `nfs=` category status; required items
are asserted with the validator's `-assert` flags, so a missing item
fails the case even when the verdict matches.

## What the real server taught (and what was fixed)

1. **Client-state layout** — `/proc/fs/nfsd/clients/<id>/states` is a
   single file with one `- 0x…: { type: open, … }` line per state
   (captured live from Unraid kernel 6.18, confirmed v5.15–v6.18 in
   source and on this VM). Reading it as a directory failed ENOTDIR,
   so clients with files open could never be reported. Fixed; fixture
   replaced with the captured shape.
2. **State outlives the export** — client state is observed even when
   no export covers the directories any more, because `exportfs -u`
   does not drop state clients already hold. Observed live: with state
   held, the withdrawn export still reads `in_use`. Stronger than the
   sources suggested: after a withdrawal, a CLOSE arriving for a file
   that was open at withdrawal is not effective — the state lingers
   (open/courtesy) past umount and lease, while the identical
   kill+umount without a withdrawal releases it immediately. So "not
   clear" can persist long after the client is gone; only an nfsd
   restart reliably drops it (the script demonstrates and documents
   this).
3. **NFSv4 pseudo-roots** — while anything is exported, the kernel
   export table keeps read-only `v4root` entries covering every path
   above it (`/`, `/srv`, `/srv/nfs` were all present for one export
   of `/srv/nfs/exported`). They export nothing; counting them would
   make every directory on the machine permanently "cannot tell".
   `scanNFS` now skips them; `TestAccessNFSIgnoresV4PseudoRoots`
   reproduces the captured shape.

Script-side facts learned the same way (encoded in `checks.sh`):
nfs-utils ≥ 2.8 refuses a bare path (`Invalid export syntax`) — the
client must be spelled out (`"*:/path"`); root clients need
`no_root_squash` to write through their own mount; and a FUSE-backed
(mergerfs view) export is refused unless it sets `fsid=` — the reason
real NAS view exports carry an fsid.

## What the script cannot prove even passing

- Whether a given NFSv4 open state belongs to *these* directories:
  states are listed per client and the `filename` field is a path
  inside the exported filesystem, not comparable to host paths across
  binds and views. Any client state therefore blocks the whole
  server, not just the tested subtree.
- Anything about NFSv3 clients: no server-side open state exists, so
  while an NFSv3-capable export is published the answer stays
  "cannot tell" — that is the rule, not a gap.
- A disconnected-but-not-yet-expired v4 client holds no state and
  cannot be distinguished from one that will reconnect and write; the
  export must be withdrawn and the state drop confirmed before the
  mover acts (see finding 2 for how long that can take).
- Non-Linux NFS servers, Kerberos, pNFS, and separate client hosts
  (the single-VM design mounts over loopback).
