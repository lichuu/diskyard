# placement-access trial

Real-environment verification for `internal/driver/placement_access.go`
(issue #14, "Obtain exclusive access" observation side). The workstation
only builds: `./run` compiles the validator in Docker and runs
`vm-fixture.sh`, a plain root script, in the shared Debian 13 test VM
through `.dev/swarm/testvm` (see `.dev/swarm/RULES.md`). It never runs
on a workstation: it makes a loop device, mounts filesystems and starts
Samba and the NFS server.

The checked directory is a Btrfs subvolume of a throwaway loop image,
so every file's device number differs from the filesystem's own. Each
of these must be reported:

- a stopped process with a file open and a file unlinked while open
- a file in a subvolume nested under the directory (its own device)
- programs run from under the directory (mapped), one unlinked while
  running
- a tmpfs mounted under the directory, with a file held open there
- a bind of a subdirectory: an open file and a working directory whose
  paths never pass the checked directory
- another mount namespace with a bind only it has: an open file, a
  working directory and an unlinked file
- a host bind, a mergerfs view, a loop device over an image, Samba
  sessions and an open file over SMB (through the view too), a swap
  file and an NFS export with a client writing through it

and the look-alikes must not be: a file on the second subvolume of the
same filesystem, directly and through a bind. A second build whose
mount-root step is broken on purpose must miss the bind and namespace
cases. With 200,000 files added under the directory the check is timed
(and the base branch's tree-walking check beside it). Everything is
then taken down and the directory must be exclusive; the script removes
its own directory and image from the VM.

`main.go` is the validator the script drives: `-dirs` to check,
repeatable `-assert` (a comma-separated set of substrings that must all
appear in one reported item), `-want-exclusive`, `-stats` (wall time and peak memory), `-json`.

## What a clear result does and does not mean

The observer proves presence of users, aliases and exports. It can
report that at this instant nothing was found. It cannot prove absence
of future writers, that a disconnected SMB client will not reconnect
and write, or — on an NFSv3-enabled export — that no client is
writing, because NFSv3 keeps no per-client open state on the server.
Consumers must treat any "cannot tell" as not exclusive.
