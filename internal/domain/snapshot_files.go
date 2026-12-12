package domain

// SnapshotFile represents one file or directory entry inside a local ZFS or
// Btrfs snapshot.
type SnapshotFile struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"isDir"`
	SizeBytes int64  `json:"sizeBytes"`
	ModTime   string `json:"modTime"`
}

// PermissionWarning describes a conflict between a share's SMB/NFS access
// configuration and the underlying Linux filesystem permissions or POSIX ACLs.
type PermissionWarning struct {
	Share    string `json:"share"`
	Path     string `json:"path"`
	Severity string `json:"severity"` // info | warning | error
	Message  string `json:"message"`
}
