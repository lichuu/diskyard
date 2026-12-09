package storage

import "strings"

// PoolOf finds the pool a folder is on: the ZFS pool its dataset is in,
// else the mdadm array, Btrfs filesystem, mergerfs mount or LVM logical
// volume mounted on the folder or the nearest directory above it, or the
// SnapRAID array whose data disk holds it. nil when it is on none diskyard
// knows (the root filesystem on a plain partition, for one).
func PoolOf(rep Report, folder, dataset string) *PoolRef {
	if dataset != "" {
		name, _, _ := strings.Cut(dataset, "/")
		for _, p := range rep.Pools {
			if p.Kind == "zfs" && p.Name == name {
				return &PoolRef{Kind: p.Kind, Name: p.Name}
			}
		}
	}
	if !strings.HasPrefix(folder, "/") {
		return nil
	}
	var best *PoolRef
	bestLen := -1
	consider := func(mp string, ref PoolRef) {
		if mp != "/" {
			mp = strings.TrimSuffix(mp, "/")
		}
		under := folder == mp || strings.HasPrefix(folder, mp+"/") || (mp == "/" && folder != "")
		if mp != "" && under && len(mp) > bestLen {
			best, bestLen = &ref, len(mp)
		}
	}
	for _, p := range rep.Pools {
		ref := PoolRef{Kind: p.Kind, Name: p.Name}
		if p.Mountpoint != "" && p.Kind != "zfs" {
			consider(p.Mountpoint, ref)
		}
		for _, lv := range p.Volumes {
			if lv.Mountpoint != "" {
				consider(lv.Mountpoint, ref)
			}
		}
		if p.Kind == "snapraid" {
			for _, m := range p.Members {
				if m.Role == "data" && m.Path != "" {
					consider(m.Path, ref)
				}
			}
		}
	}
	return best
}
