package driver

import (
	"slices"

	"diskyard/internal/domain"
)

// mockMounts is the demo machine's /proc/mounts: every mounted filesystem in
// its block tree, and its mergerfs pools.
func (m *MockHost) mockMounts() []procMount {
	ro := m.ensureStorage().roMounts
	var out []procMount
	walkTree(m.tree, func(n blockDev) {
		for _, mp := range n.Mountpoints {
			if mp == "" || mp == "[SWAP]" {
				continue
			}
			opt := "rw"
			if ro[mp] {
				opt = "ro"
			}
			out = append(out, procMount{Source: n.Path, Target: mp, FSType: n.FSType, Options: []string{opt}})
		}
	})
	for _, p := range m.pools {
		if p.Kind == "mergerfs" && p.Mountpoint != "" {
			out = append(out, procMount{Source: p.Name, Target: p.Mountpoint, FSType: "fuse.mergerfs", Options: []string{"rw"}})
		}
	}
	return out
}

func (e mockStorageEnv) BlockTree() ([]blockDev, error) {
	tree := cloneBlockTree(e.tree)
	for i := range tree {
		tree[i].ByID = pickByID(tree[i].Path, e.byID)
	}
	return tree, nil
}

func (e mockStorageEnv) Mounts() []procMount { return slices.Clone(e.mounts) }

func (e mockStorageEnv) BtrfsUUID(uuid string) (btrfsInfo, bool) {
	info := btrfsInfo{UUID: uuid}
	walkTree(e.tree, func(n blockDev) {
		if n.FSType == "btrfs" && n.UUID == uuid {
			info.Devices = append(info.Devices, n.Path)
			if len(n.Mountpoints) > 0 && info.Mountpoint == "" {
				info.Mountpoint = n.Mountpoints[0]
			}
		}
	})
	return info, len(info.Devices) > 0
}

// mockNode finds the block tree node at path (a by-id link resolved).
func (m *MockHost) mockNode(path string) *blockDev {
	if t, ok := m.byID[path]; ok {
		path = t
	}
	var find func(nodes []blockDev) *blockDev
	find = func(nodes []blockDev) *blockDev {
		for i := range nodes {
			if nodes[i].Path == path {
				return &nodes[i]
			}
			if n := find(nodes[i].Children); n != nil {
				return n
			}
		}
		return nil
	}
	return find(m.tree)
}

// applyAdopt changes the demo machine the way an adopt or release plan
// changes a real one; the plan's own steps already edited /etc/fstab.
func (m *MockHost) applyAdopt(req domain.StorageOpRequest, plan domain.StoragePlan) {
	st := m.ensureStorage()
	if st.roMounts == nil {
		st.roMounts = map[string]bool{}
	}
	if len(plan.Mountpoints) == 0 || len(req.Devices) == 0 {
		return
	}
	mp := plan.Mountpoints[0]
	n := m.mockNode(req.Devices[0])
	if n != nil && n.Type == "disk" {
		if fss := filesystemsOn(*n); len(fss) == 1 {
			n = m.mockNode(fss[0].Path)
		}
	}
	if n == nil {
		return
	}
	switch {
	case req.Action == "release_disk":
		n.Mountpoints = nil
		delete(st.roMounts, mp)
	case req.Layout == "readwrite":
		delete(st.roMounts, mp)
	default:
		n.Mountpoints = []string{mp}
		st.roMounts[mp] = true
	}
}
