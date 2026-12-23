package driver

import (
	"context"
	"io"

	"diskyard/internal/domain"
)

// Host is the single clean seam between the unprivileged web/control plane
// and privileged Linux host operations.
//
// In production:
//   - diskyardd wraps *LinuxHost with agent.Server over /run/diskyard/agent.sock (SO_PEERCRED).
//   - diskyard-web uses *agent.Client implementing Host over that Unix socket.
//
// In dev/demo/tests:
//   - Both use *MockHost in memory (zero fake /proc or /sys files on disk).
type Host interface {
	// Status & Config Apply
	Status(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.HostStatus, error)
	ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error)
	SetupSambaInclude(ctx context.Context, cfg domain.SystemConfig) error

	// Share Users (Samba + nologin Linux accounts)
	ListUsers(ctx context.Context) ([]domain.ShareUser, error)
	CreateUser(ctx context.Context, name, password string) error
	SetUserPassword(ctx context.Context, name, password string) error
	DeleteUser(ctx context.Context, name string) error

	// Unraid config folder import (read-only inspection; applying is the
	// store's).
	// InspectUnraidShares reads an Unraid config folder and maps its shares
	// and users; shares whose folder does not exist yet are unsupported.
	InspectUnraidShares(ctx context.Context, dir, root string) (domain.UnraidImport, error)
	// ImportUserHash gives a share user the password hash from an
	// smbpasswd-format file, creating the Unix account when missing, so
	// their password keeps working. found is false when the file holds no
	// password for the user.
	ImportUserHash(ctx context.Context, file, name string, uid int) (found bool, err error)
	// CreateUnraidOwner creates the account for user 99 that imported
	// Unraid shares write new files as, when no account has that ID. Its ID,
	// name and group are fixed; see domain.UnraidOwnership.
	CreateUnraidOwner(ctx context.Context) (domain.UnraidOwnership, error)

	// Folders & POSIX ACLs (confined to cfg.ShareRoots, O_NOFOLLOW)
	ListFolders(ctx context.Context, roots []string, path string) ([]domain.FolderEntry, error)
	CreateFolder(ctx context.Context, roots []string, path, owner, group, mode string) error
	GetFolderPerms(ctx context.Context, roots []string, path string) (domain.FolderPerms, error)
	// SetFolderPerms changes a folder (and with req.Recursive what is inside
	// it), or with req.DryRun only reports what it would change.
	SetFolderPerms(ctx context.Context, roots []string, req domain.SetFolderPermsRequest) (domain.FolderPermsReport, error)
	// InspectShareFolder says which filesystem holds a share's folder and
	// whether the folder is a ZFS dataset or Btrfs subvolume of its own.
	InspectShareFolder(ctx context.Context, roots []string, path string) (domain.ShareFolder, error)
	// WatchPlacementRules reports, for each active placement rule given with
	// its approved assignments, whether the storage under every branch is
	// still the approved storage and whether the view at the client path is
	// mounted with exactly the recorded branches. Read-only: it changes
	// nothing.
	WatchPlacementRules(ctx context.Context, rules []PlacementWatchRule) ([]PlacementRuleWatch, error)

	// Real Storage Inspection + Plan-Preview-Execute (ZFS, Btrfs, mdadm, LVM, SMART)
	InspectStorage(ctx context.Context) (domain.StorageReport, error)
	PlanStorageOp(ctx context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error)
	// ExecuteStoragePlan runs a confirmed plan and waits for it to end;
	// cancelling ctx stops it. Jobs (scheduled scrubs and syncs) use it.
	ExecuteStoragePlan(ctx context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error
	// StartStoragePlan starts a confirmed plan and returns at once: the
	// operation runs in diskyardd, whatever happens to the caller. It is
	// refused while another operation works on the same pool or disk.
	StartStoragePlan(ctx context.Context, req domain.ExecutePlanRequest) (domain.StorageOperation, error)
	// ListStorageOperations lists running and recent operations, newest
	// first, without their output.
	ListStorageOperations(ctx context.Context) ([]domain.StorageOperation, error)
	// GetStorageOperation returns one operation with its output.
	GetStorageOperation(ctx context.Context, id string) (domain.StorageOperation, error)
	// StopStorageOperation stops a running operation (and what its step set
	// going, such as a scrub) and returns it as it ended.
	StopStorageOperation(ctx context.Context, id string) (domain.StorageOperation, error)
	// PlacementMountTable returns the machine's mount table, the text of
	// /proc/mounts: what the placement findings compare saved rules against.
	// The demo machine answers with what its pools mount.
	PlacementMountTable(ctx context.Context) (string, error)

	// Phase 2: Snapshots (ZFS & Btrfs)
	ListSnapshots(ctx context.Context, shareName, sharePath string) ([]domain.Snapshot, error)
	CreateSnapshot(ctx context.Context, shareName, sharePath, snapName string) (domain.Snapshot, error)
	DeleteSnapshot(ctx context.Context, shareName, sharePath, snapName string) error

	// Phase 2: Cloud Remotes & Mirrors (rclone — full UI remote management)
	ListCloudRemotes(ctx context.Context) ([]domain.CloudRemote, error)
	// SaveCloudRemote creates or edits a remote of a type the page manages
	// (domain.CloudProviderFields). A secret field absent from secrets keeps
	// its stored value.
	SaveCloudRemote(ctx context.Context, remote domain.CloudRemote, secrets map[string]string) error
	DeleteCloudRemote(ctx context.Context, name string) error
	RunCloudMirror(ctx context.Context, req domain.CloudMirrorRequest, logOut io.Writer) (string, error)

	// InspectSource reports whether a folder a job reads or fills is really
	// there: it exists, holds something, and the filesystem it should be on
	// is mounted. It changes nothing.
	InspectSource(ctx context.Context, path string) (domain.SourceState, error)
	// PlacementPoolID names the stable pool a placement directory sits on:
	// the pool's own id for a pooled filesystem (Btrfs, ZFS, md, LVM), the
	// filesystem's UUID for a single disk, and "" when the machine cannot
	// place the directory. It changes nothing; folder placement budgets are
	// folded per pool from these answers.
	PlacementPoolID(ctx context.Context, dirPath string) (string, error)
	// TestCloudRemote runs a cheap real call (rclone lsd) against a saved
	// remote and returns rclone's error when it fails.
	TestCloudRemote(ctx context.Context, name string) (string, error)
	// ListImportableRemotes lists the remotes in root's own rclone config
	// (made with `rclone config`, e.g. OAuth providers), without secrets.
	ListImportableRemotes(ctx context.Context) ([]domain.CloudRemote, error)
	// ImportCloudRemotes copies the named remotes, and the remotes they wrap,
	// from root's rclone config into Diskyard's; it never replaces one
	// Diskyard already has. It returns the names copied.
	ImportCloudRemotes(ctx context.Context, names []string) ([]string, error)

	// Phase 2: Backups & Side-by-Side Restore (restic)
	// jobID scopes restic tags (--tag diskyard-job:<jobID>) so retention NEVER deletes another job's snapshots.
	// req.Engine is the program that makes the backup; it is never replaced
	// by the other one.
	RunBackup(ctx context.Context, req domain.BackupRequest, logOut io.Writer) (domain.BackupResult, error)
	// BackupEngines names the installed programs that can make a backup
	// (domain.BackupEngine*).
	BackupEngines(ctx context.Context) ([]string, error)
	// MeasureRepository is how much storage a restic repository takes, with
	// the old versions the provider keeps where it can tell. It only reads.
	// engine is the program asked when the storage cannot be.
	MeasureRepository(ctx context.Context, repo string, creds domain.RepoCredentials, engine string) (domain.RepoSize, error)
	// OwnFilesystemUsed is how much path holds when it is a filesystem of
	// its own (a mounted disk, a ZFS dataset), which the kernel knows
	// without reading the disks; 0 when it is not or cannot tell.
	OwnFilesystemUsed(path string) int64
	// ListBackupSnapshots and ListBackupFiles read the repository with
	// engine (domain.BackupEngine*, "" for restic); a restore names its
	// engine in the request.
	ListBackupSnapshots(ctx context.Context, repo string, creds domain.RepoCredentials, engine string) ([]domain.BackupSnapshot, error)
	// ListBackupFiles lists one folder of a snapshot (restic ls), at most
	// domain.MaxBackupFiles entries.
	ListBackupFiles(ctx context.Context, repo string, creds domain.RepoCredentials, engine, snapshotID, dir string) (domain.BackupFilesResponse, error)
	// RestoreBackup restores a file, folder or whole snapshot into a new
	// folder, or with req.InPlace over the original (see backup_restore_linux.go).
	RestoreBackup(ctx context.Context, req domain.BackupRestoreRequest, creds domain.RepoCredentials, logOut io.Writer) (string, error)
	// RunBackupHooks runs a backup job's commands before or after the
	// backup, as root, one after another; the first that fails stops it.
	RunBackupHooks(ctx context.Context, req domain.BackupHooksRequest, logOut io.Writer) error
	// MountLVMSnapshots snapshots each volume, mounts the snapshot read-only
	// and returns the folders to back up, in order. On an error some may be
	// mounted: ReleaseLVMSnapshots removes them.
	MountLVMSnapshots(ctx context.Context, jobID string, srcs []domain.LVMSnapshotSource, logOut io.Writer) ([]string, error)
	// ReleaseLVMSnapshots unmounts and removes the job's snapshots of srcs,
	// whether this run or a crashed one took them. A volume of that name that
	// Diskyard did not take, or another mount on the folder, is reported and
	// left alone.
	ReleaseLVMSnapshots(ctx context.Context, jobID string, srcs []domain.LVMSnapshotSource, logOut io.Writer) error

	// Backup verification & external backup freshness (run as root so
	// root-owned 0700 local repositories are readable).
	// VerifyBackup runs `restic check` (optionally --read-data-subset)
	// and, when verifyRandomFile is set, test-restores one random file of at
	// most maxSampleMB from the latest snapshot into a private temp directory
	// and checks its size and SHA-256. Bounded only by ctx. engine is the
	// program that reads the repository (domain.BackupEngine*, "" for
	// restic).
	VerifyBackup(ctx context.Context, repo string, creds domain.RepoCredentials, engine, readDataSubset string, verifyRandomFile bool, maxSampleMB int, logOut io.Writer) (string, error)
	// WatchExternalBackup lists snapshots of an external restic, borg, kopia
	// or pbs repository and returns the tool's raw JSON output. namespace is
	// a Proxmox Backup Server namespace ("" for the root namespace).
	WatchExternalBackup(ctx context.Context, tool, repo string, creds domain.RepoCredentials, namespace, engine string) (string, error)

	// Phase 2: Snapshot Replication (ZFS / Btrfs send|recv)
	// jobID names the job's own repl-<jobID>-<time> snapshots, the only ones it removes.
	// keepOnCopy is how many of them the copy keeps (0: the default); the
	// share keeps only the newest, which the next run starts from.
	RunReplication(ctx context.Context, jobID, sharePath, target, sshHost string, keepOnCopy int, logOut io.Writer) (string, error)

	// Phase 3: Remote Mounts (SMB / NFS from other servers)
	MountRemote(ctx context.Context, m domain.RemoteMount, password string) error
	UnmountRemote(ctx context.Context, mountpoint string) error
	IsMounted(ctx context.Context, mountpoint string) bool

	// Connected Clients & Existing Share Import
	ListClients(ctx context.Context) ([]domain.ConnectedClient, error)
	DisconnectShareClients(ctx context.Context, shareName string) error
	InspectImportableShares(ctx context.Context, cfg domain.SystemConfig, existing []domain.Share) ([]domain.ImportableShare, error)

	// Maintenance & Data Hygiene
	PruneRecycleBin(ctx context.Context, roots []string, sharePath string, olderThanDays int) (int, error)

	// Datasets, Quotas, Local Snapshot File Recovery & Permission Conflict Checks
	EnsureShareDataset(ctx context.Context, roots []string, path, backend string, quotaGB int) error
	ListSnapshotFiles(ctx context.Context, roots []string, sharePath, snapName, relPath string) ([]domain.SnapshotFile, error)
	RestoreSnapshotFile(ctx context.Context, roots []string, sharePath, snapName, relPath, destDir string) (string, error)
	CheckSharePermConflicts(ctx context.Context, roots []string, sh domain.Share) ([]domain.PermissionWarning, error)
}
