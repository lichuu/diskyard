package domain

// SourceState is what the root agent finds at a folder a job reads (a
// backup's source, a mirror's share) or fills (a pull backup's destination),
// looked at just before the job touches it. The job decides from it, and from
// what the folder looked like at the job's last successful run, whether the
// folder is really there.
type SourceState struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	IsDir  bool   `json:"isDir"`
	// Empty: a directory with nothing in it but what Diskyard or the
	// filesystem put there (.snapshots, .recycle, lost+found).
	Empty bool `json:"empty"`
	// MountPoint is where the filesystem that holds Path is mounted, from
	// /proc/self/mountinfo; FSType and MountSource describe that mount.
	MountPoint  string `json:"mountPoint,omitempty"`
	FSType      string `json:"fsType,omitempty"`
	MountSource string `json:"mountSource,omitempty"`
	// MountIdentity identifies the mounted filesystem stably across reboots
	// when the host can tell (for example a block filesystem UUID, a ZFS
	// dataset, or a network/FUSE mount source), including any non-root mount
	// subtree. Volatile kernel device names like /dev/sdb1 are not used here.
	MountIdentity string `json:"mountIdentity,omitempty"`
	// Problem says why the folder is not where it should be, whatever its
	// history: it is under a mount point /etc/fstab names that nothing is
	// mounted on, its ZFS dataset is not mounted, or it did not answer.
	Problem string `json:"problem,omitempty"`
}

// Cloud mirror modes. Copy never deletes at the destination; sync makes the
// destination match the source, deleting at most the job's maxDelete files.
const (
	MirrorModeCopy = "copy"
	MirrorModeSync = "sync"
)

// CloudMirrorRequest is one run of a cloud mirror.
type CloudMirrorRequest struct {
	SrcPath    string `json:"srcPath"`
	RemoteName string `json:"remoteName"`
	DestPath   string `json:"destPath"`
	// Mode is MirrorModeCopy or MirrorModeSync; empty is copy.
	Mode      string `json:"mode,omitempty"`
	MaxDelete int    `json:"maxDelete"`
	DryRun    bool   `json:"dryRun"`
}

// Replication keeps this many of its own snapshots on the copy unless the
// job says otherwise: two weeks of daily runs to roll the copy back to after
// a deletion or ransomware on the share reaches it. The share itself keeps
// only the newest, which the next incremental run starts from.
const (
	DefaultReplicationKeepOnCopy = 14
	MaxReplicationKeepOnCopy     = 1000
)

// IsFilesystemsOwnName reports whether an entry does not make a folder hold
// something: Btrfs snapshots and the recycle bin are Diskyard's own,
// lost+found is in every new ext4 filesystem, and .zfs is ZFS's snapshot
// directory.
func IsFilesystemsOwnName(name string) bool {
	switch name {
	case ".snapshots", ".recycle", "lost+found", ".zfs":
		return true
	}
	return false
}
