package driver

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// mockStorage is the part of the demo machine storage plans change: the
// files a plan edits and the pools that are exported.
type mockStorage struct {
	plans    *storagePlans
	files    map[string]string
	exported []domain.Pool
	ops      *storageOperations
	kernel   map[string]*mockWork // work running on a pool, by kind:pool
	opTime   time.Duration        // how long one long task takes
	roMounts map[string]bool      // mount points mounted read-only
}

func (m *MockHost) ensureStorage() *mockStorage {
	if m.storage == nil {
		m.storage = &mockStorage{
			opTime: mockStorageOpTime,
			plans:  newStoragePlans(),
			files: map[string]string{
				fstabPath: "UUID=8d1f0c2e-5b7a-4c1e-9f3d-2a6b4c8e0f11 /mnt/disk1 ext4 defaults,nofail 0 2\n" +
					"UUID=3e9a7b5c-1d2f-4a6e-8b0c-9f1e2d3c4b5a /mnt/disk2 ext4 defaults,nofail 0 2\n" +
					"UUID=6c4b2a1f-9e8d-4c7b-a6f5-0e1d2c3b4a59 /mnt/parity1 ext4 defaults,nofail 0 2\n" +
					"/mnt/disk1:/mnt/disk2 /srv/storage fuse.mergerfs allow_other,cache.files=off,category.create=mfs,fsname=storage,nofail 0 0\n",
				snapRAIDConfPath: "parity /mnt/parity1/snapraid.parity\ncontent /var/snapraid/snapraid.content\ncontent /mnt/disk1/snapraid.content\n" +
					"content /mnt/disk2/snapraid.content\ndata d1 /mnt/disk1/\ndata d2 /mnt/disk2/\n",
			},
		}
	}
	return m.storage
}

// mockStorageEnv answers planning questions from a copy of the mock's state.
type mockStorageEnv struct {
	tree     []blockDev
	byID     map[string]string
	disks    []domain.Disk
	pools    []domain.Pool
	files    map[string]string
	folders  map[string]bool
	exported []domain.Pool
	activity map[string]*domain.PoolActivity
	mounts   []procMount
}

func cloneBlockTree(src []blockDev) []blockDev {
	if len(src) == 0 {
		return nil
	}
	out := make([]blockDev, len(src))
	for i, n := range src {
		n.Mountpoints = slices.Clone(n.Mountpoints)
		n.Children = cloneBlockTree(n.Children)
		out[i] = n
	}
	return out
}

func (m *MockHost) storageEnv() mockStorageEnv {
	st := m.ensureStorage()
	disks, _ := mockDisks(m.tree, m.byID, m.smart, m.pools)
	e := mockStorageEnv{
		tree:     cloneBlockTree(m.tree),
		byID:     map[string]string{},
		disks:    disks,
		pools:    slices.Clone(m.pools),
		files:    map[string]string{},
		folders:  map[string]bool{},
		exported: slices.Clone(st.exported),
		activity: map[string]*domain.PoolActivity{},
		mounts:   m.mockMounts(),
	}
	for _, p := range m.pools {
		if a := m.activityLocked(p.Kind, p.Name); a != nil {
			e.activity[p.Kind+":"+p.Name] = a
		}
	}
	for k, v := range m.byID {
		e.byID[k] = v
	}
	for k, v := range st.files {
		e.files[k] = v
	}
	for p := range m.folders {
		e.folders[p] = true
	}
	return e
}

func (e mockStorageEnv) pool(kind, name string) (domain.Pool, bool) {
	for _, p := range e.pools {
		if p.Kind == kind && p.Name == name {
			return p, true
		}
	}
	return domain.Pool{}, false
}

func findMockBlockDev(nodes []blockDev, path string) (blockDev, bool) {
	for _, n := range nodes {
		if n.Path == path {
			return n, true
		}
		if found, ok := findMockBlockDev(n.Children, path); ok {
			return found, true
		}
	}
	return blockDev{}, false
}

func (e mockStorageEnv) Disk(path string) (blockDev, error) {
	for _, p := range e.pools {
		if p.Kind == "mdadm" && "/dev/"+p.Name == path {
			return blockDev{Path: path, Name: p.Name, Type: "raid1", Size: p.SizeBytes, FSType: "ext4", Mountpoints: []string{p.Mountpoint}}, nil
		}
		if p.Kind == "lvm" && "/dev/"+p.Name+"/data" == path {
			return blockDev{Path: path, Name: "dm-0", Type: "lvm", Size: p.SizeBytes, FSType: "ext4", Mountpoints: []string{p.Mountpoint}}, nil
		}
	}
	resolved := path
	if target, ok := e.byID[path]; ok {
		resolved = target
	}
	if n, ok := findMockBlockDev(e.tree, resolved); ok {
		n.ByID = pickByID(n.Path, e.byID)
		return n, nil
	}
	return blockDev{}, errors.New("no such device")
}

func treeContainsPath(n blockDev, path string) bool {
	if n.Path == path {
		return true
	}
	for _, c := range n.Children {
		if treeContainsPath(c, path) {
			return true
		}
	}
	return false
}

func recordTreeNames(n blockDev, pool string, out map[string]string) {
	if n.Name != "" {
		out[n.Name] = pool
	}
	for _, c := range n.Children {
		recordTreeNames(c, pool, out)
	}
}

func (e mockStorageEnv) ZFSMembers() map[string]string {
	out := map[string]string{}
	for _, p := range e.pools {
		if p.Kind != "zfs" {
			continue
		}
		for _, mem := range p.Members {
			resolved := mem.Path
			if target, ok := e.byID[mem.Path]; ok {
				resolved = target
			}
			matched := false
			for _, n := range e.tree {
				if treeContainsPath(n, resolved) || (mem.Name != "" && n.Name == mem.Name) {
					recordTreeNames(n, p.Name, out)
					matched = true
				}
			}
			if !matched {
				if mem.Name != "" {
					out[mem.Name] = p.Name
				}
				if strings.HasPrefix(resolved, "/dev/") {
					out[filepath.Base(resolved)] = p.Name
				}
			}
		}
	}
	return out
}

func (e mockStorageEnv) ZFSPool(name string) (zfsPoolInfo, bool) {
	p, ok := e.pool("zfs", name)
	if !ok {
		return zfsPoolInfo{}, false
	}
	info := zfsPoolInfo{Mountpoint: p.Mountpoint, Members: p.Members}
	if p.Layout == "mirror" || strings.HasPrefix(p.Layout, "raidz") {
		info.Vdevs = []string{p.Layout + "-0"}
	}
	return info, true
}

func (e mockStorageEnv) ZFSImportable() []string {
	var out []string
	for _, p := range e.exported {
		out = append(out, p.Name)
	}
	return out
}

func (e mockStorageEnv) MDArray(name string) (mdArrayInfo, bool) {
	p, ok := e.pool("mdadm", name)
	if !ok {
		return mdArrayInfo{}, false
	}
	a := mdArrayInfo{Dev: "/dev/" + name, Level: p.Layout, RaidDisks: len(p.Members), SyncAction: "idle", UUID: "00000000:00000000:00000000:00000000"}
	for _, mem := range p.Members {
		st := "in_sync"
		if mem.State != "online" {
			st = "faulty"
		}
		a.Members = append(a.Members, mdMember{Dev: mem.Path, State: st})
		for _, d := range e.disks {
			if (d.Path == mem.Path || d.ByID == mem.Path) && (a.ComponentSize == 0 || d.SizeBytes < a.ComponentSize) {
				a.ComponentSize = d.SizeBytes
			}
		}
	}
	return a, true
}

func (e mockStorageEnv) MDExamineUUID(string) string { return "" }

func (e mockStorageEnv) Btrfs(name string) (btrfsInfo, bool) {
	p, ok := e.pool("btrfs", name)
	if !ok {
		return btrfsInfo{}, false
	}
	info := btrfsInfo{UUID: "5f0e4c3a-2b1d-4e6f-8a7b-9c0d1e2f3a4b", Mountpoint: p.Mountpoint}
	for _, mem := range p.Members {
		info.Devices = append(info.Devices, mem.Path)
	}
	return info, true
}

func (e mockStorageEnv) VG(name string) (vgInfo, bool) {
	p, ok := e.pool("lvm", name)
	if !ok {
		return vgInfo{}, false
	}
	info := vgInfo{LVs: []lvInfo{{Name: "data", Path: "/dev/" + name + "/data"}}}
	for _, mem := range p.Members {
		info.PVs = append(info.PVs, mem.Path)
	}
	return info, true
}

func (e mockStorageEnv) MergerFS() []mergerFSMount {
	var out []mergerFSMount
	for _, p := range e.pools {
		if p.Kind != "mergerfs" {
			continue
		}
		m := mergerFSMount{Name: p.Name, Mountpoint: p.Mountpoint, Mounted: true}
		for _, mem := range p.Members {
			m.Branches = append(m.Branches, mem.Path)
		}
		out = append(out, m)
	}
	return out
}

func (e mockStorageEnv) ReadFile(path string) string { return e.files[path] }

func treeHasMount(nodes []blockDev, path string) bool {
	for _, n := range nodes {
		if slices.Contains(n.Mountpoints, path) {
			return true
		}
		if treeHasMount(n.Children, path) {
			return true
		}
	}
	return false
}

func (e mockStorageEnv) Dir(path string) dirState {
	mounted := treeHasMount(e.tree, path)
	for _, p := range e.pools {
		if p.Mountpoint == path {
			mounted = true
		}
		for _, mem := range p.Members {
			if p.Kind == "mergerfs" && mem.Path == path {
				mounted = true
			}
		}
	}
	if mounted {
		ro := slices.ContainsFunc(e.mounts, func(m procMount) bool { return m.Target == path && m.readOnly() })
		return dirState{Exists: true, IsDir: true, Mounted: true, ReadOnly: ro, UnsafeBranch: ro}
	}
	if e.folders[path] && path != snapRAIDContentDir {
		// A folder of the demo machine is empty unless it holds folders.
		empty := true
		for f := range e.folders {
			if strings.HasPrefix(f, path+"/") {
				empty = false
			}
		}
		return dirState{Exists: true, IsDir: true, Empty: empty}
	}
	if path == snapRAIDContentDir || e.folders[path] || (path == "/dev/disk/by-id" && len(e.byID) > 0) {
		return dirState{Exists: true, IsDir: true}
	}
	if strings.Contains(e.files[snapRAIDConfPath], " "+path+"\n") {
		return dirState{Exists: true, NonemptyFile: true}
	}
	return dirState{}
}

func (e mockStorageEnv) HasTool(string) bool     { return true }
func (e mockStorageEnv) Systemd() bool           { return true }
func (e mockStorageEnv) MdadmConfPath() string   { return "/etc/mdadm/mdadm.conf" }
func (e mockStorageEnv) CheckWrite(string) error { return nil }

func (e mockStorageEnv) NixOS() bool { return false }

func (e mockStorageEnv) SnapRAIDSyncReady() error {
	p, ok := e.pool("snapraid", "snapraid")
	if !ok {
		return errors.New("snapraid sync refused: no SnapRAID array is configured")
	}
	if p.State != "online" {
		return errors.New("snapraid sync refused: the array is not healthy")
	}
	return nil
}

func (m *MockHost) PlanStorageOp(_ context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	if req.Kind == "placement" {
		if err := req.Validate(); err != nil {
			return domain.StoragePlan{}, err
		}
		switch req.Action {
		case "preview":
			rule := *req.Placement.Proposed
			m.mu.Lock()
			pools, _ := m.storageEnv().placementPools(placementRuleDirs(rule), rule.ClientPath, "")
			m.mu.Unlock()
			return previewPlan(&domain.PlacementPreview{NextWrite: "blocked", Blockers: []domain.PlacementFinding{{Code: "demo_no_filesystem", Count: 1, Examples: []string{}}},
				Warnings: placementPoolWarnings(pools, false, false)}), nil
		case "activate", "drain", "detach":
			// The demo machine plans these for real, like every other plan:
			// it mounts no view, so drain and detach refuse when they look
			// for one, and an activation's verification says it cannot check.
		default:
			if err := placementPlannable(req.Action); err != nil {
				return domain.StoragePlan{}, err
			}
		}
	}
	m.mu.Lock()
	env := m.storageEnv()
	st := m.ensureStorage()
	m.mu.Unlock()
	return st.plans.make(env, req)
}

func (m *MockHost) treeIndex(path string) int {
	resolved := path
	if target, ok := m.byID[path]; ok {
		resolved = target
	}
	return slices.IndexFunc(m.tree, func(n blockDev) bool { return treeContainsPath(n, resolved) })
}

func (m *MockHost) poolIndex(kind, name string) int {
	return slices.IndexFunc(m.pools, func(p domain.Pool) bool { return p.Kind == kind && p.Name == name })
}

// useDisk updates the mock block tree for a disk joining a pool and returns it
// as a pool member.
func (m *MockHost) useDisk(path, kind, pool, mp, fs string) domain.PoolMember {
	i := m.treeIndex(path)
	if i < 0 {
		return domain.PoolMember{Name: filepath.Base(path), Path: path, State: "online"}
	}
	d := &m.tree[i]
	d.FSType = ""
	d.Label = ""
	d.Mountpoints = nil
	d.Children = nil
	if fs == "" {
		fs = "ext4"
	}
	switch kind {
	case "zfs":
		d.Children = []blockDev{
			{Name: d.Name + "1", Path: d.Path + "1", Type: "part", FSType: "zfs_member", Label: pool},
			{Name: d.Name + "9", Path: d.Path + "9", Type: "part"},
		}
		p := pickByID(d.Path, m.byID)
		if p == "" {
			p = d.Path
		}
		return domain.PoolMember{Name: d.Name, Path: p, State: "online"}
	case "btrfs":
		d.FSType = "btrfs"
		d.Label = pool
		if mp != "" {
			d.Mountpoints = []string{mp}
		}
		return domain.PoolMember{Name: d.Name, Path: d.Path, State: "online"}
	case "mdadm":
		d.FSType = "linux_raid_member"
		d.Label = pool
		child := blockDev{Name: pool, Path: "/dev/" + pool, Type: "raid1", FSType: fs}
		if mp != "" {
			child.Mountpoints = []string{mp}
		}
		d.Children = []blockDev{child}
		return domain.PoolMember{Name: d.Name, Path: d.Path, State: "online"}
	case "lvm":
		d.FSType = "LVM2_member"
		child := blockDev{Name: "dm-0", Path: "/dev/mapper/" + pool + "-data", Type: "lvm", FSType: fs}
		if mp != "" {
			child.Mountpoints = []string{mp}
		}
		d.Children = []blockDev{child}
		return domain.PoolMember{Name: d.Name, Path: d.Path, State: "online"}
	default:
		d.FSType = fs
		if mp != "" {
			d.Label = filepath.Base(mp)
			d.Mountpoints = []string{mp}
			return domain.PoolMember{Name: filepath.Base(mp), Path: mp, State: "online"}
		}
		return domain.PoolMember{Name: d.Name, Path: d.Path, State: "online"}
	}
}

func (m *MockHost) freeDisk(path string) {
	if i := m.treeIndex(path); i >= 0 {
		m.tree[i].FSType = ""
		m.tree[i].Label = ""
		m.tree[i].Mountpoints = nil
		m.tree[i].Children = nil
	}
}

func (m *MockHost) freeDiskAtMount(mp string) {
	for i := range m.tree {
		if treeHasMount([]blockDev{m.tree[i]}, mp) {
			m.tree[i].FSType = ""
			m.tree[i].Label = ""
			m.tree[i].Mountpoints = nil
			m.tree[i].Children = nil
		}
	}
}

func (m *MockHost) mountSize(mp string) int64 {
	for _, n := range m.tree {
		if treeHasMount([]blockDev{n}, mp) {
			return n.Size
		}
	}
	return 0
}

// applyStoragePlan changes the demo inventory the way the plan changes a real
// machine.
func (m *MockHost) applyStoragePlan(req domain.StorageOpRequest, plan domain.StoragePlan) {
	pi := m.poolIndex(req.Kind, req.Pool)
	fs := req.Filesystem
	if fs == "" {
		fs = "ext4"
	}
	switch req.Action {
	case "adopt_disk", "release_disk":
		m.applyAdopt(req, plan)
	case "wipe_disk":
		for _, d := range req.Devices {
			m.freeDisk(d)
		}
	case "create_pool":
		layout := req.Layout
		if layout == "" {
			if l := domain.StorageLayouts(req.Action, req.Kind); len(l) > 0 {
				layout = l[0]
			}
		}
		var mp string
		if n := len(plan.Mountpoints); n > 0 {
			mp = plan.Mountpoints[n-1]
		}
		if req.Kind == "snapraid" {
			mfs := domain.Pool{
				Kind: "mergerfs", Name: req.Pool, State: "online", Mountpoint: mp,
				Layout: fmt.Sprintf("union (%d branches)", len(req.Devices)), CanModify: true,
			}
			sr := domain.Pool{
				Kind: "snapraid", Name: "snapraid", State: "online",
				Layout:   fmt.Sprintf("%d-data / %d-parity", len(req.Devices), len(req.ParityDevices)),
				CanScrub: true, CanSync: true,
			}
			for i, d := range req.Devices {
				var dmp string
				if i < len(plan.Disks) {
					dmp = plan.Disks[i].Mountpoint
				}
				if idx := m.treeIndex(d); idx >= 0 {
					mfs.SizeBytes += m.tree[idx].Size
				}
				mem := domain.PoolMember{Name: filepath.Base(dmp), Path: dmp, State: "online"}
				if !slices.Contains(req.Keep, d) {
					mem = m.useDisk(d, "snapraid", req.Pool, dmp, fs)
				}
				mfs.Members = append(mfs.Members, mem)
				sr.Members = append(sr.Members, domain.PoolMember{Name: fmt.Sprintf("d%d", i+1), Path: dmp, State: "online"})
			}
			if !slices.ContainsFunc(plan.Steps, func(st domain.StorageStep) bool {
				return st.Op == "append" && strings.Contains(st.Text, " fuse.mergerfs ")
			}) {
				// The kept disks' own mergerfs pool joins them already.
				mfs.Name = ""
			}
			for j, d := range req.ParityDevices {
				var pmp string
				if idx := len(req.Devices) + j; idx < len(plan.Disks) {
					pmp = plan.Disks[idx].Mountpoint
				}
				m.useDisk(d, "snapraid", req.Pool, pmp, fs)
				key := "parity"
				if j > 0 {
					key = fmt.Sprintf("%d-parity", j+1)
				}
				sr.Members = append(sr.Members, domain.PoolMember{Name: key, Path: pmp + "/snapraid." + key, State: "online"})
			}
			mfs.FreeBytes = mfs.SizeBytes
			if mfs.Name != "" {
				m.pools = append(m.pools, mfs)
			}
			m.pools = append(m.pools, sr)
			return
		}
		if req.Kind == "mergerfs" {
			if mp == "" {
				mp = req.Mountpoint
			}
			pool := domain.Pool{Kind: "mergerfs", Name: req.Pool, State: "online", Mountpoint: mp, CanModify: true}
			for _, br := range req.Branches {
				pool.SizeBytes += m.mountSize(br)
				pool.Members = append(pool.Members, domain.PoolMember{Name: filepath.Base(br), Path: br, State: "online"})
			}
			pool.Layout = fmt.Sprintf("union (%d branches)", len(pool.Members))
			pool.FreeBytes = pool.SizeBytes
			m.pools = append(m.pools, pool)
			return
		}
		pool := domain.Pool{Kind: req.Kind, Name: req.Pool, State: "online", Mountpoint: mp, Layout: layout, CanScrub: req.Kind != "lvm", CanModify: true}
		for _, d := range req.Devices {
			if i := m.treeIndex(d); i >= 0 {
				pool.SizeBytes += m.tree[i].Size
			}
			pool.Members = append(pool.Members, m.useDisk(d, req.Kind, req.Pool, mp, fs))
		}
		pool.FreeBytes = pool.SizeBytes
		if req.Kind == "btrfs" {
			pool.Allocation = m.mockBtrfsAllocation(pool, 3<<29)
		}
		m.pools = append(m.pools, pool)
	case "add_disk", "attach_disk":
		if req.Kind == "snapraid" || req.Kind == "mergerfs" {
			if len(req.Devices) == 0 {
				if req.Kind == "mergerfs" && pi >= 0 {
					for _, br := range req.Branches {
						if slices.ContainsFunc(m.pools[pi].Members, func(mem domain.PoolMember) bool { return mem.Path == br }) {
							continue
						}
						addedSize := m.mountSize(br)
						m.pools[pi].Members = append(m.pools[pi].Members, domain.PoolMember{Name: filepath.Base(br), Path: br, State: "online"})
						m.pools[pi].SizeBytes += addedSize
						m.pools[pi].FreeBytes += addedSize
					}
					m.pools[pi].Layout = fmt.Sprintf("union (%d branches)", len(m.pools[pi].Members))
				}
				return
			}
			var mp string
			if len(plan.Mountpoints) > 0 {
				mp = plan.Mountpoints[0]
			}
			var addedSize int64
			if idx := m.treeIndex(req.Devices[0]); idx >= 0 {
				addedSize = m.tree[idx].Size
			}
			mem := m.useDisk(req.Devices[0], req.Kind, req.Pool, mp, fs)
			if req.Kind == "snapraid" {
				if pi >= 0 {
					m.pools[pi].Members = append(m.pools[pi].Members, domain.PoolMember{Name: filepath.Base(mp), Path: mp, State: "online"})
				}
				for i := range m.pools {
					if m.pools[i].Kind == "mergerfs" {
						m.pools[i].Members = append(m.pools[i].Members, mem)
						m.pools[i].SizeBytes += addedSize
						m.pools[i].FreeBytes += addedSize
						m.pools[i].Layout = fmt.Sprintf("union (%d branches)", len(m.pools[i].Members))
					}
				}
				return
			}
			if pi >= 0 {
				m.pools[pi].Members = append(m.pools[pi].Members, mem)
				m.pools[pi].SizeBytes += addedSize
				m.pools[pi].FreeBytes += addedSize
				m.pools[pi].Layout = fmt.Sprintf("union (%d branches)", len(m.pools[pi].Members))
			}
			return
		}
		if pi >= 0 {
			for _, d := range req.Devices {
				var addedSize int64
				if i := m.treeIndex(d); i >= 0 {
					addedSize = m.tree[i].Size
				}
				m.pools[pi].Members = append(m.pools[pi].Members, m.useDisk(d, req.Kind, req.Pool, m.pools[pi].Mountpoint, fs))
				m.pools[pi].SizeBytes += addedSize
				m.pools[pi].FreeBytes += addedSize
			}
		}
	case "replace_disk":
		if req.Kind == "snapraid" {
			n := min(len(plan.Mountpoints), len(req.Devices))
			for i := range n {
				mp := plan.Mountpoints[i]
				m.freeDiskAtMount(mp)
				m.useDisk(req.Devices[i], req.Kind, req.Pool, mp, fs)
			}
			return
		}
		if pi >= 0 && len(req.Devices) > 0 {
			for j, mem := range m.pools[pi].Members {
				if mem.Path == req.TargetMember || mem.Name == req.TargetMember {
					m.freeDisk(mem.Path)
					m.pools[pi].Members[j] = m.useDisk(req.Devices[0], req.Kind, req.Pool, m.pools[pi].Mountpoint, fs)
				}
			}
		}
	case "remove_disk":
		if pi >= 0 {
			m.pools[pi].Members = slices.DeleteFunc(m.pools[pi].Members, func(p domain.PoolMember) bool { return p.Path == req.TargetMember })
			if m.pools[pi].Kind == "mergerfs" {
				m.pools[pi].Layout = fmt.Sprintf("union (%d branches)", len(m.pools[pi].Members))
			}
		}
	case "destroy_pool", "export_pool":
		if pi < 0 {
			return
		}
		p := m.pools[pi]
		m.pools = slices.Delete(m.pools, pi, pi+1)
		if req.Action == "export_pool" {
			m.storage.exported = append(m.storage.exported, p)
			return
		}
		if p.Kind != "mergerfs" {
			for _, mem := range p.Members {
				m.freeDisk(mem.Path)
			}
		}
	case "import_pool":
		for i, p := range m.storage.exported {
			if p.Name == req.Pool {
				m.pools = append(m.pools, p)
				m.storage.exported = slices.Delete(m.storage.exported, i, i+1)
				return
			}
		}
	case "scrub_pool":
		if pi >= 0 {
			m.pools[pi].LastScrub = time.Now().UTC().Format(time.RFC3339)
		}
	case "balance_pool":
		// The demo frees half of what each disk holds in chunks beyond the
		// first gigabyte.
		if pi >= 0 && m.pools[pi].Allocation != nil {
			a := m.pools[pi].Allocation
			n := int64(max(1, len(m.pools[pi].Members)))
			held := (a.DeviceBytes - a.UnallocatedBytes) / n
			m.pools[pi].Allocation = m.mockBtrfsAllocation(m.pools[pi], max(1<<30, (held+1<<30)/2))
		}
	}
}

// mockBtrfsAllocation is a demo Btrfs pool's chunks with held bytes in
// chunks on each disk: DUP metadata on one disk, RAID1 on more, as mkfs.btrfs
// makes them, nearly empty.
func (m *MockHost) mockBtrfsAllocation(p domain.Pool, held int64) *domain.BtrfsAllocation {
	a := &domain.BtrfsAllocation{MetadataProfile: "dup", MetadataTotalBytes: 256 << 20, MetadataUsedBytes: 1 << 20, GlobalReserveBytes: 16 << 20}
	if len(p.Members) > 1 {
		a.MetadataProfile = "raid1"
	}
	var free []int64
	for _, mem := range p.Members {
		var size int64
		if i := m.treeIndex(mem.Path); i >= 0 {
			size = m.tree[i].Size
		}
		a.DeviceBytes += size
		free = append(free, max(0, size-held))
		a.UnallocatedBytes += max(0, size-held)
	}
	a.MetadataAllocatableBytes = domain.BtrfsAllocatable(a.MetadataProfile, free, 0)
	return a
}
