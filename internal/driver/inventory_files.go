package driver

import "diskyard/internal/domain"

// assignDiskFilesystems sets HasFiles and Filesystems on each disk the
// system does not run from: every filesystem on it or its partitions that
// may hold files, with where it is mounted (a multi-device Btrfs filesystem
// counts as mounted on every one of its disks), whether read-only, and
// whether /etc/fstab mounts it there at boot. Such a disk is never
// Available: assignDiskUsage already counts its signature as a use.
func assignDiskFilesystems(disks []domain.Disk, tree []blockDev, mounts []procMount, fstab string) {
	nodes := map[string]blockDev{}
	for _, n := range tree {
		nodes[n.Path] = n
	}
	mountedAt := map[string]string{} // filesystem UUID -> a mount point
	walkTree(tree, func(n blockDev) {
		if n.UUID == "" || !holdsFiles(n.FSType) {
			return
		}
		for _, mp := range n.Mountpoints {
			if mp != "" && mp != "[SWAP]" && mountedAt[n.UUID] == "" {
				mountedAt[n.UUID] = mp
			}
		}
	})
	for i := range disks {
		d := &disks[i]
		n, ok := nodes[d.Path]
		if !ok || systemUse(n) != "" {
			continue
		}
		for _, f := range filesystemsOn(n) {
			fs := domain.DiskFilesystem{Device: f.Path, FSType: f.FSType, Label: f.Label, UUID: f.UUID, SizeBytes: f.Size, Adoptable: adoptableFS[f.FSType]}
			for _, mp := range f.Mountpoints {
				if mp != "" && mp != "[SWAP]" {
					fs.Mountpoint = mp
					break
				}
			}
			if fs.Mountpoint == "" && f.UUID != "" {
				fs.Mountpoint = mountedAt[f.UUID]
			}
			if fs.Mountpoint != "" {
				for _, m := range mounts {
					if m.Target == fs.Mountpoint {
						fs.ReadOnly = m.readOnly()
					}
				}
				fs.InFstab = fstabLine(fstab, fs.Mountpoint) != ""
			}
			d.Filesystems = append(d.Filesystems, fs)
		}
		d.HasFiles = len(d.Filesystems) > 0
	}
}
