---
name: practice-restore
description: Practise losing the server - rebuild Diskyard on an empty throwaway VM from a real restic or Rustic backup repository, and check that settings, shares, jobs, stored passwords, a way to sign in and a folder's files come back. Use when asked for a practice or test restore, a recovery drill, whether the backup really works, or after changing the settings copy, docs/backup-diskyard.md or docs/restore.md.
---

# Practice restore

The tests restore made-up data. This uses the real repository and the real
login, and follows `docs/backup-diskyard.md` on a machine that has nothing.

## Run it

    DISKYARD_TRIAL_PVE=root@<host> .claude/skills/practice-restore/practice FOLDER... < LOGIN

- `FOLDER` is a folder in the backup, best a small one that is also a share.
- `LOGIN` holds the repository's address, password and keys, for restic and
  quoted as in a shell:

      RESTIC_REPOSITORY=s3:https://...
      RESTIC_PASSWORD='...'
      AWS_ACCESS_KEY_ID=...
      AWS_SECRET_ACCESS_KEY=...

- `DISKYARD_RESTORE_NAS=root@<nas>` also compares shares, jobs and the
  folder's files with the live server. It only reads there.

Ask for the hosts if you don't know them, and for a yes before starting: the
VM holds the user's real settings and keys while it runs. Never write a host,
a login or a folder of the user's into the repository, and never print the
login. Pipe it in; don't put it in a file here.

The login should come from where the user would find it with the server gone,
such as a password manager. One read from the server itself shows that the
backup is good, but not that the user could open it. Say which one it was.

It takes two to three minutes and downloads the folder and the repository's
index. The repository is only read (`restic --no-lock`).

## Why the VM loses its network

The restored settings are the real ones: real jobs, due since the backup was
made, and real alerts. Started with a network, Diskyard would write to the
real repository. So `vm.sh` takes the network away once the files are there,
checks that it is gone, and only then starts Diskyard; `rebuild.sh` also
switches the jobs and alerts off. Keep both when you change the scripts.

## The files

- `practice` - runs here, and compares with the live server.
- `vm.sh` - runs on the host. Makes the VM (id 9101, as in trial-diskyard),
  takes its network away, destroys it.
- `rebuild.sh` - runs in the VM: `fetch` with the network, `check` without.

The output and the lists are in `.dev/practice-restore/`. They name the
user's files, so they stay out of the repository.

## Reading the result

- "the same shares/jobs/files as now" may fail only because something changed
  after the backup was made. Look at the lines before you call it a fault.
- A check that fails because the documentation leaves a step out is a fault of
  the documentation. Fix it there as well.
- After a change to the scripts, see them fail: a wrong `RESTIC_PASSWORD` must
  end with `FAIL  open the repository` and the VM destroyed.

With `DISKYARD_TRIAL_KEEP=1` the VM stays, without a network: look around with
`qm guest exec 9101 -- ...` on the host, and destroy it when done.

Not covered: disks, pools and mounts, share users' old passwords, and the
machines and containers that are in the backup besides Diskyard.
