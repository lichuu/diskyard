# Changelog

Each release has a section here. The release workflow publishes the section
of the version it builds as the release notes.

## 2.3.2

This version brings fixes only.

### Worth knowing before you upgrade

- **Restores over the original** could move a disk or dataset that is mounted
  inside the folder to the copy that is kept, and put the restored files on
  the disk around it. Such a restore is refused now. Until you upgrade, do not
  restore over a folder that has something mounted inside.
- **A single folder restored from a Rustic backup** lost its access list (ACL)
  and took over the one of the folder above it. If you restored one with an
  earlier version, check who can open it.
- **The audit log** may hold keys that earlier versions wrote there, and
  viewers can read it. Search it for `invalid pingUrl` (the key of a ping
  address) and `oidc token exchange` (the client secret of single sign-on),
  and replace what you find.

### Backups and jobs

- A pull with delete on emptied its copy when the disk on the other side was
  new or missing: a folder with only `lost+found`, a recycle bin or excluded
  files now counts as empty.
- **Restore** over the original works on mergerfs and NFS. It failed there
  after everything had been restored.
- A restore ends once the disk has the files, and fails when the disk refused
  them, before it touches the version that is there.
- A cancel or a restart no longer cuts off the commands after a backup, which
  left LVM snapshots mounted until the next run.
- Jobs are scheduled anew after the machine slept or its clock was set. They
  started late, and some ran twice.
- A run keeps its result when the database is busy or its disk is full. It was
  shown as interrupted.
- Deleting a job deletes its password too, unless another job uses it or it is
  the only copy of a repository's password.
- Repository credentials can be saved over an empty value, and an impossible
  file size no longer gives a negative repository size.
- Report and ping addresses need a host name. A ping keeps the rest of its
  address as it was typed, and a failure ping with `%2F` in its address
  reaches the right check.
- A stopped job leaves no rsync, rclone or other tool running behind it.

### Storage

- A storage plan does not start on another disk that has the same name by then.
- The disks of a new RAID array or ZFS pool are read right before they are
  used, and a pool is not erased when its devices cannot be checked.
- Replacing a RAID disk works while a check runs, and is refused when the
  array has no other copy to rebuild from.
- A mirror or RAID of disks of different sizes can be created. The plan says
  how much of each disk is used.
- A disk removed from a mergerfs pool stays out when its `/etc/fstab` line
  gives the branches modes, such as `/mnt/disk1=RW`.
- A SnapRAID replacement disk that is too small is refused when the old folder
  is on the system disk. A status that could not be read is no longer reported
  as 0 errors.
- NFS comes back after a plan or a restart of the helper in the middle of a
  mount change, and keeps the old exports when a change is broken off.
- When something is mounted over a parent folder, backups and folder moves no
  longer take the covered disk for the one in use.
- A remote mount can be removed while its server is switched off.
- Changes to `/etc/fstab`, Samba and NFS files survive a power cut once they
  are reported as done.

### Folder rules

- A drain, detach or activation waits for a move of the same rule. Side by
  side they could leave files missing from the folder and its shares off.
- Looking at a rule no longer stops the move that is under way.
- A file or destination folder with `chattr +i` is left where it is as write
  protected. It stopped every later move.
- Files held open by a program whose first thread has ended are seen, and a
  program that ends at the wrong moment no longer fails a move.
- A disk swapped after the approval, or one mounted over the approved one, is
  noticed. When Samba or NFS cannot say who is connected, no files are moved.
- A plan for a rule that changed since is refused, also after a restart and
  for AI assistants.
- A share that lost its folder no longer blocks every other share change after
  a move.

### Shares and snapshots

- Snapshots, restores, mounts and new share folders stay in the folder that
  was checked. Someone who could rename folders in a share was able to lead
  them elsewhere on the machine.
- Taking someone's access away by restoring an older version of a share, or by
  importing settings, disconnects them at once.
- Deleting a share user runs to its end when the browser is closed, and is
  refused while the shares cannot be read.
- A very large age for a recycle bin removes nothing. It emptied the bin.
- Restoring a folder from a snapshot keeps names that are not UTF-8.
- Removing the last extra right of a folder takes effect.
- A new ZFS share folder hides no files and takes over no other dataset.

### Accounts and security

- Passwords and keys in repository, storage, ping, alert and sign-on addresses
  are hidden in many places that still showed them: jobs, logs, error messages
  and the audit log.
- Deleting an account or a key also ends its browser alerts and the approvals
  of its assistants. A demotion takes effect for connected apps at once.
- A refresh token presented twice leaves no access behind.
- A single sign-on under way can no longer be pushed out by a flood of others.
- When the database cannot be read, the console says so. It showed the sign-in
  or the first-run page.
- Failed changes are in the audit log too.

### Console and assistants

- On a slow or broken connection, forms stay filled in and ready to try again,
  and a late answer no longer closes another form, goes to another folder or
  puts an old list back.
- A double click creates, sends or starts just one.
- Saved settings can be read while the host applies a change.
- AI assistants can use the tools that read, change or delete over the network
  again. They worked only on the machine itself.
- Alerts go to all devices at once, and one that does not answer holds up no
  other.

### Installation

- The Debian package installs on Ubuntu 22.04.
- A copy of Diskyard's settings that fails leaves the copy before it. When you
  restore one, delete the old `-wal` and `-shm` files first: see
  [Backing up Diskyard](docs/backup-diskyard.md).

## 2.3.1

### Storage

- A ZFS scrub that took more than a day was reported as failed.
- With OpenZFS 2.2 or later, a running scrub or resilver shows its progress
  again.
- A sequential ZFS resilver (`zpool replace -s`) is shown while it runs.
  Once it is done, the last scrub is still shown; it used to look as if the
  pool had not been scrubbed.
- A Btrfs filesystem whose stored device count is damaged, for example on a
  USB disk, no longer makes the agent use up all memory.

### Schedules

- A time zone without a schedule, such as `TZ=UTC`, is refused with an error.
  It crashed the command line and broke the preview of a schedule while it
  was being typed.

### Security

- `diskyardd` does not start when `/etc/diskyard/agent.json` belongs to
  another user than root. It was meant to refuse such a file, but the check
  never ran. The packages install the file as root, so only a file that was
  given to another user is affected:
  `chown root:root /etc/diskyard/agent.json`.
- Changing a password, or the rules for single sign-on, also stops a sign-in
  that is under way at that moment. It could still open a session of up to 12
  hours.

## 2.3.0

### Protection

- **Protection** starts with your shares: which are backed up, which are not,
  and whose backup check failed, is missing or is out of date. From there you
  can back a share up, run or add a check, restore, or say that a share needs
  no backup.
- A notice about several shares names them, and opens them on **Protection**.
  So do the lines of the Protection card on the Overview.
- The state beside the Protection title counts the shares too. It said "All
  jobs successful" while shares had no backup.
- A backup check that is older than the backup's settings, overdue, stopped
  or paused is called out of date. It used to say that the backup had not
  been checked.
- The opened row of a backup job shows how big its repository is, how it grew
  and about what it costs a month. On S3 and Backblaze B2 it includes the old
  versions that the provider keeps, and bills, after a prune. Repositories are
  measured after each backup, or with **Measure now**. The price is filled in
  for Backblaze B2 and can be set for any other storage. Also in the API, MCP
  and `diskyard backup size`, `measure` and `price`.
- The line under a backup job's name is short: a few folders, how many more,
  and the provider or host they go to. The opened row lists every folder, the
  repository's address and the program.
- A new backup job for a repository whose password is saved no longer needs
  the password typed again.

### Backups and restores

- Rustic is enough for backups; restic is optional. Without restic, Rustic's
  own check now comes before a job's first prune, and checks, monitoring,
  browsing and restoring use Rustic. Backup jobs that use restic stay with it
  until you change them, and fail if it is not installed.
- Rustic also reaches SFTP, REST server, Azure, Google Cloud Storage and Swift
  repositories, with the addresses and logins restic uses. SFTP needs an SSH
  key stored with the repository and refuses a host key that is not trusted.
- Rustic must be 0.12.0 or later. With an older one, browsing, restoring,
  checking and pruning now say so.
- **Program** can be changed for monitoring jobs too, and with
  `diskyard job program`, the API and MCP.
- Rustic's check could pass over damage to the index and snapshot files of a
  repository it had a good copy of in its cache. Each check now starts with an
  empty cache of its own.
- Rustic takes more exclude patterns: `?*`, `[^.]*`, `..` and several `**`.
- A backup that holds file names that are not UTF-8 can be browsed and checked
  with Rustic.
- Opening a folder of a backup with Rustic opens the repository once instead of
  twice, so browsing a remote repository is faster.
- Going back to a folder you already opened in a backup shows it at once. It
  used to be read from the repository again.
- Restoring with Rustic opens the repository fewer times, so a small restore
  from a remote repository takes less time.
- After restoring Diskyard's settings on another machine, the backup job they
  came from can run at once. It could be refused as already running for up to
  two minutes.
- `diskyard doctor` says which backup programs are installed.

### Shares and storage

- Saving an SMB share no longer has the NFS server look up its clients' names
  again. While the name server did not answer, each save took 20 seconds and
  the clients that are given by name lost their NFS exports.
- A folder rule can be activated when a tier is an ordinary folder on a
  mounted Btrfs filesystem. It was refused with "not a valid btrfs
  filesystem". A folder in a subvolume that is not mounted itself is still
  refused, and the message says why.
- An NVMe drive is held to the temperature limits it states for itself, not to
  the 70 °C for SSDs, which such drives reach in normal use. SSD limits you
  chose yourself stay in force; the switch is under **Alert limits**.
- A storage operation that fails with a very long error, such as a SnapRAID
  sync that names every changed file, shows the start and the end of it. The
  whole text used to be sent with every refresh of the Storage page, and
  pushed the earlier output out of the operation's log.

### The console

- The console works in more than six tabs of one browser over plain HTTP. The
  seventh used to stay empty, because every open tab kept a connection.
- A change made while the console's live connection was interrupted shows up
  once it is back. It used to be missing until the next change or a reload.
- A storage operation that takes a moment, such as activating a folder rule,
  shows as done right after it ends. The page used to look only every two
  seconds.
- The 24-hour view of **Activity** on the Overview downloads about a tenth of
  what it did and appears sooner on a slow connection or an old device.
  `GET /api/v1/metrics/history` takes `series` and `points` to ask for less.
- **Protection** reads the snapshots of every share only when its Snapshots tab
  is open. It used to ask for all of them on every tab and at every change.
- The state of backups and the snapshot lists load faster on a server with
  Btrfs snapshots. Diskyard ran the `btrfs` command once for each snapshot.
- The Overview and the snapshot lists are faster on a server with many ZFS
  datasets, such as one where Docker keeps its layers on ZFS.
- The diskyard name and icon at the top of the sidebar lead to the Overview.

### Alerts and NixOS

- A Heartbeat destination tells Gatus what is wrong, and no longer needs a
  failure address for it.
- On NixOS, Diskyard refuses to change files the NixOS configuration makes,
  such as `/etc/fstab`, before it changes anything, and says what to set
  there. Share users work with and without `users.mutableUsers`. The flake
  provides a Rustic that is new enough.

## 2.2.0

### The console

- A new look. Shares, users, pools, disks and jobs are lists you open in
  place, and the jobs on **Protection** are rows instead of cards. States
  that are fine are quiet, so a failed or paused job stands out. On wide
  screens the content stays in the middle.
- Overview says when a backup or its check failed, was stopped or is
  overdue. It used to say only when the last attempt was. When the backup
  status cannot be read, it says so.
- An alert destination can be switched off and on in its form. The form now
  has the Apprise service URLs and the Pushover API address, and an edit
  keeps the options it does not show.
- Turning SMB or NFS off and on again in the share form keeps the access
  rules. A new share no longer starts with a user or an example NFS network
  filled in.

### Backups and restores

- Restoring a folder in place keeps a file that someone saves there while
  the restore runs.
- File and folder names with a space at either end can be restored.
- A Rustic command that was interrupted counts as failed, even when Rustic
  exits as if it had finished. An incomplete list of snapshots or locks now
  stops a prune.
- Editing a job keeps its share, retention and report settings, and large
  numbers in its settings stay exact. A job edit and its passwords are saved
  together or not at all. A form opened before someone else changed the job
  is refused.
- A share moved to another folder shows as not verified until its first
  backup there has been checked.
- A job refuses a source folder that is suddenly empty even when its last
  successful run is no longer in the kept history.

### Folder moves and storage

- A move interrupted by a crash waits for you when the permissions of the
  original changed in the meantime. Moved files do not take over ACLs from
  the temporary folder.
- Two runs that reach the same destination through different paths, such as a
  symbolic link, no longer run at once.
- A remote folder whose name or mountpoint is already in use is refused
  before anything is mounted.

### Alerts and settings backups

- The settings backup file no longer holds the private addresses and tokens
  of alert destinations. A restore keeps those already on the server, and
  switches off a destination that lacks them. Files downloaded from earlier
  versions may hold them: keep those private.
- An alert that could not be queued is tried again instead of being lost.

### Stricter input

Scripts that sent any of these now get an error instead of a guess:

- `diskyard share apply`, `--from-json` and the MCP share tools refuse
  unknown and repeated fields. Before, a misspelled `hostsAllow` removed the
  restriction without a word.
- `--from-json` refuses a share with another ID or an older revision, and
  `--nfs` and `--users` refuse contradicting options.
- The MCP tool `create_share` no longer makes a public SMB share when neither
  SMB nor NFS is enabled. The tool that sets a quota needs `quotaGb`; 0
  removes the limit.

### Also fixed

- `diskyard-web` checks its address and TLS certificate before it changes any
  share, and refuses to start with a database key that does not match.
- Metrics: one series per share, however its name is written in a job, and
  scrub dates only from scrubs that finished.
- The Unraid import reads configuration folders with special characters in
  their path, and takes shares that only use NFS.
- The package refuses to install when `/var/lib/diskyard` is a symbolic link.

## 2.1.1

- Editing a job through the API or MCP without a schedule no longer clears
  the schedule, which stopped the job from running on its own. A field left
  out of an edit now keeps the job's value, and `"schedule": ""` still
  clears it.
- Rustic backups are now also tested with a real Backblaze bucket through
  its `b2:` address.
- Restoring a folder backed up by Rustic no longer fails where the
  destination cannot hold ACLs, such as a mergerfs pool mounted with
  `xattr=nosys`. The folder gets the owner and mode of the current one
  without its ACL, and the log says so. If the mode alone would let in more
  people than the ACL did, only `root` can open the restored folder.
- A new backup job whose folder is a symbolic link, or is below one, now
  gets restic. It used to get Rustic and then fail every run. Choosing
  Rustic for such a job is refused when you save it. A folder that does not
  exist yet does not stop the job from being saved.
- The new job form no longer sends the program it shows unless you pick
  one. The server chooses it when it saves the job, from the repository,
  the share and the exclude patterns, so an exclude pattern Rustic cannot
  apply gives restic instead of an error. The form shows the program the
  job will get, and says which one it got once it is saved.
- A new backup job sent with `"engine": null` now gets its program chosen
  as one that leaves `engine` out. It used to run restic without naming it.
  An edit with `"engine": null` keeps the job's program.
- After a backup run that fails, the next prune with Rustic is checked with
  `restic check` first, as after a run with restic. When restic fails to
  remove old snapshots, the run now says that the backup was made and is
  kept, as it does with Rustic.

## 2.1.0

### Backups with Rustic

- Backup jobs can use [Rustic](https://rustic.cli.rs) instead of restic to
  back up, forget and prune. Both work on the same repository.
- **Rustic is the default for new backup jobs** when the `rustic` program is
  installed and the repository is local, rclone, S3 or B2. Other
  repositories, and servers without Rustic, get restic.
- Jobs you already have stay on restic. To switch one, change **Program** in
  its edit form. It keeps its repository, snapshots and retention, and you
  can switch back the same way.
- Debian and Ubuntu do not package Rustic. Download it from
  [its releases](https://github.com/rustic-rs/rustic/releases), verify the
  SHA-256 checksum and install it as `/usr/bin/rustic`. Tested with 0.12.0.
- Keep restic installed. Before a job's first prune with Rustic, `restic
  check` must pass on the repository. Without restic, backups are made but
  nothing is pruned.
- New checks, browsing and restores use the program of the repository's
  backup job.
- Rustic does not store the owner and permissions of the backed-up folder
  itself, only of what is in it. This and the other differences are in the
  [documentation](docs/jobs.md#rustic), and so is what Diskyard cannot detect
  when something else writes to the same repository.
- Tested with a real Backblaze bucket through its S3 address, with Object
  Lock on. The `b2:` address has not been tested with a real one.

### Console

- The phone layout shows the Diskyard logo and name, with the sections in a
  row of their own.
- A sidebar shrunk on a wide window no longer hides the section names when
  the window gets narrow.

## 2.0.0

The first release. Diskyard runs a Linux file server: Samba and NFS shares,
the users who reach them, disks and pools, snapshots, backups and alerts,
from a web console, the `diskyard` command or an MCP client. It runs as two
processes: `diskyard-web`, an unprivileged web server, and `diskyardd`, a
small root agent that makes the changes to the machine and accepts requests
only from that one account.

### Shares and users

- SMB and NFS shares in one list, each with its users and permissions,
  recycle bin, Time Machine and Windows Previous Versions.
- Share users with Samba passwords; a share user can be linked to a
  single sign-on email.
- Folder owner, group, mode and POSIX ACLs, from the console and the CLI.
- Shares written by hand into `smb.conf` and `/etc/exports` can be imported,
  and so can an Unraid config folder, with its shares, users and, if you
  choose, Unraid's file ownership.
- When Samba's or NFS's files on disk no longer match Diskyard's database,
  the Overview says so and offers to apply them again.

### Disks and pools

- Disks with SMART health, temperature with a day of readings, and error
  counts; uncorrectable errors beyond the acknowledged count are a warning.
- ZFS, Btrfs, mdadm, LVM, mergerfs and SnapRAID pools: create, scrub,
  sync and recover, each change planned first and confirmed with a phrase.
- Disks that already hold files can be taken over without formatting them.
- A Btrfs pool shows its unallocated space and metadata use and can be
  balanced.
- SnapRAID: replace a failed data disk, refuse a new disk too small for the
  old one's files.

### Folder placement

- Folder rules keep new files on a fast pool and move finished files to a
  slow one, on a schedule, with a free-space budget per pool.
- A rule starts as a draft; activating it is a planned, confirmed storage
  operation, and pause, resume, drain and detach are too.
- Moves are restartable: a move interrupted by a crash is finished or undone
  when the agent starts.
- Moves work on disks that a mergerfs pool also covers: the folder is closed
  to the pool, SMB and NFS for the length of a move window.

### Snapshots and backups

- Scheduled ZFS and Btrfs snapshots, browsed and restored file by file,
  never over the current file.
- restic backups with retention, excludes, commands before and after, LVM
  snapshots as the source, checks and run reports; browse a backup and
  restore beside the original.
- rclone mirrors to cloud storage, and pulls from other machines over SSH
  with a pinned host key.
- Checks, browsing and restores can read a restic repository with Rustic
  instead, if you choose; restic still makes every backup.
- Watches of backups other tools make (restic, Borg, Kopia, Proxmox Backup
  Server) count as a share's backup.
- The Overview says which shares are not backed up, and which backups are
  unchecked or failing.
- Diskyard's own settings can be backed up to a file and restored.

### Alerts and history

- Alerts for disk health and temperature, pools filling or projected to be
  full, scrub age, failed or overdue jobs and Btrfs metadata, with limits
  you set.
- Alerts go to the browser (Web Push), email, ntfy, Gotify, Pushover,
  Telegram, Discord, Slack, PagerDuty, Apprise or a webhook; the bell keeps
  what needs a look until you dismiss it.
- Charts of activity and of each pool's space over time; an audit log of
  every change and who made it.

### Access

- An admin password, accounts with the admin or viewer role, and single
  sign-on (OIDC) with roles from groups, emails or subjects; password sign-in
  can be turned off.
- Scoped API keys, and OAuth 2.0 with PKCE for remote MCP assistants.
- HTTPS directly or behind a reverse proxy; sign-in limits per browser.
- The System page shows the version that is running.

### Packages

- Debian and Ubuntu packages for amd64 and arm64, an Arch Linux package for
  x86_64, and plain binaries for both architectures. Upgrades keep the
  database and your changes to `/etc/diskyard/diskyard.env` and
  `agent.json`; removing the package keeps both, purging removes only the
  two settings files.
- Tested on Debian 12 and 13 and Ubuntu 24.04 and 26.04 (amd64).

### Known limits

- Linux only, and one server per database: a second copy of either process
  refuses to start.
- The arm64 packages are built and checked by their contents and under
  emulation, not on arm64 hardware.
- The Arch Linux package is x86_64 only.
- NixOS support (the flake and its module) is **experimental**: x86_64 only,
  without the host management the Debian and Arch packages have. Do not let
  Diskyard edit files NixOS manages.
- The placement preview reads folders and reports what a move would do; its
  open-file check is a moment in time, and it reports redundancy as unknown.
- Reading backups with Rustic is new and opt-in. It is tested with local,
  rclone and S3 repositories, not yet with a real Backblaze B2 bucket; SFTP
  repositories are refused.
- The binaries install to `/usr/local/bin`.

### Upgrading from a development build

A package built from the source before this release is version
`2.0.0-dev`, which Debian sorts after `2.0.0`. Install this release over it
once with `sudo apt install --allow-downgrades ./diskyard_2.0.0_amd64.deb`;
the database and settings are kept as in any upgrade. Development packages
are now `2.0.0~dev` and sort before the release.
