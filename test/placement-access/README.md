# placement-access trial

Real-environment verification for `internal/driver/placement_access.go`
(issue #14, "Writer exclusion" observation side). `./run` builds a
fixture inside one disposable privileged Debian trixie container and
asserts every channel is reported:

- a SIGSTOP'd process with an open file and an open-after-unlink file
- a process mapping an executable from under the directory
- a process in another mount namespace reaching the directory through a
  bind only it can see (device+inode match; no path match exists)
- a host bind mount, a mergerfs view over the directory, and
  container-style mounts attributed to the owning pid
- a loop device backed by a file under the directory
- Samba shares with a connected client holding a file open (real
  `smbd`/`smbstatus -j`, Samba 4.22)
- swap and NFS only when the host kernel lets the container use them
  (`nfsd` cannot load on every kernel; the run reports which ones were
  exercised)

After teardown it checks the directory reports `exclusive=true` while
defunct (zombie) children are still present, which only passes if the
observer correctly ignores reaped processes. Nothing outside the
uniquely named container is touched.

`main.go` is the validator the script drives: `-dirs` to check,
repeatable `-assert` (a comma-separated set of substrings that must all
appear in one reported item), `-want-exclusive`.

## What a clear result does and does not mean

The observer proves presence of users, aliases and exports. It can
report that at this instant nothing was found. It cannot prove absence
of future writers, that a disconnected SMB client will not reconnect
and write, or — on an NFSv3-enabled export — that no client is
writing, because NFSv3 keeps no per-client open state on the server.
Consumers must treat any "cannot tell" as not exclusive.
