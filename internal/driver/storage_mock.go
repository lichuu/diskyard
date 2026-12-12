package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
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
}

func (m *MockHost) ensureStorage() *mockStorage {
	if m.storage == nil {
		m.storage = &mockStorage{
			plans: newStoragePlans(),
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
	disks    []domain.Disk
	pools    []domain.Pool
	files    map[string]string
	folders  map[string]bool
	exported []domain.Pool
}

func (m *MockHost) storageEnv() mockStorageEnv {
	st := m.ensureStorage()
	e := mockStorageEnv{
		disks:    slices.Clone(m.disks),
		pools:    slices.Clone(m.pools),
		files:    map[string]string{},
		folders:  map[string]bool{},
		exported: slices.Clone(st.exported),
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

func (e mockStorageEnv) Disk(path string) (blockDevice, error) {
	for _, p := range e.pools {
		if p.Kind == "mdadm" && "/dev/"+p.Name == path {
			return blockDevice{Path: path, Name: p.Name, Type: "raid1", Size: p.SizeBytes, FSType: "ext4", Mountpoints: []string{p.Mountpoint}}, nil
		}
		if p.Kind == "lvm" && "/dev/"+p.Name+"/data" == path {
			return blockDevice{Path: path, Name: "dm-0", Type: "lvm", Size: p.SizeBytes, FSType: "ext4", Mountpoints: []string{p.Mountpoint}}, nil
		}
	}
	for _, d := range e.disks {
		if d.Path != path && d.ByID != path {
			continue
		}
		bd := blockDevice{Path: d.Path, Name: d.Name, Type: "disk", Size: d.SizeBytes, Serial: d.Serial, ByID: d.ByID}
		kind, pool, _ := strings.Cut(d.InUseBy, ":")
		switch kind {
		case "":
		case "zfs":
			bd.Children = []blockDevice{{Path: d.Path + "1", Name: d.Name + "1", Type: "part", FSType: "zfs_member"}}
		case "btrfs":
			bd.FSType = "btrfs"
			if p, ok := e.pool(kind, pool); ok {
				bd.Mountpoints = []string{p.Mountpoint}
			}
		case "mdadm":
			bd.FSType = "linux_raid_member"
			bd.Children = []blockDevice{{Path: "/dev/" + pool, Name: pool, Type: "raid1"}}
		case "lvm":
			bd.FSType = "LVM2_member"
			bd.Children = []blockDevice{{Path: "/dev/mapper/" + pool + "-data", Name: "dm-0", Type: "lvm"}}
		default:
			mp := "/mnt/" + pool
			for _, p := range e.pools {
				for _, mem := range p.Members {
					if mem.Name == pool && strings.HasPrefix(mem.Path, "/") {
						mp = mem.Path
					}
				}
			}
			bd.FSType = "ext4"
			bd.Mountpoints = []string{mp}
		}
		return bd, nil
	}
	return blockDevice{}, errors.New("no such device")
}

func (e mockStorageEnv) ZFSMembers() map[string]string {
	out := map[string]string{}
	for _, d := range e.disks {
		if pool, ok := strings.CutPrefix(d.InUseBy, "zfs:"); ok {
			out[d.Name] = pool
			out[d.Name+"1"] = pool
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
			if d.Path == mem.Path && (a.ComponentSize == 0 || d.SizeBytes < a.ComponentSize) {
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

func (e mockStorageEnv) Dir(path string) dirState {
	mounted := false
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
		return dirState{Exists: true, IsDir: true, Mounted: true}
	}
	if path == snapRAIDContentDir || e.folders[path] {
		return dirState{Exists: true, IsDir: true}
	}
	if path == snapRAIDContentDir+"/snapraid.content" {
		return dirState{Exists: strings.Contains(e.files[snapRAIDConfPath], "content "+path)}
	}
	return dirState{}
}

func (e mockStorageEnv) HasTool(string) bool    { return true }
func (e mockStorageEnv) Systemd() bool          { return true }
func (e mockStorageEnv) MdadmConfPath() string  { return "/etc/mdadm/mdadm.conf" }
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
	m.mu.Lock()
	env := m.storageEnv()
	st := m.ensureStorage()
	m.mu.Unlock()
	return st.plans.make(env, req)
}

func (m *MockHost) ExecuteStoragePlan(_ context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.ensureStorage()
	sp, err := st.plans.takeStored(m.storageEnv(), req)
	if err != nil {
		return err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	for _, step := range sp.plan.Steps {
		if step.Op == "" {
			_, _ = fmt.Fprintf(logOut, "→ %s\n  $ %s %s\n", step.Description, step.Program, strings.Join(step.Args, " "))
			continue
		}
		_, _ = fmt.Fprintf(logOut, "→ %s\n", step.Description)
		switch step.Op {
		case "append", "remove", "replace":
			text, err := editText(st.files[step.File], step)
			if err != nil {
				return err
			}
			st.files[step.File] = text
		case "mkdir":
			m.folders[step.File] = domain.FolderPerms{Path: step.File, Owner: "root", Group: "root", Mode: "0755", ACLSupport: true, ACL: []domain.ACLEntry{}, DefaultACL: []domain.ACLEntry{}}
		case "await", "result":
			_, _ = fmt.Fprintln(logOut, "Result: no errors found")
		}
	}
	m.applyStoragePlan(sp.req, sp.plan)
	_, _ = fmt.Fprintln(logOut, "✓ Storage plan completed successfully.")
	return nil
}

func (m *MockHost) diskIndex(path string) int {
	return slices.IndexFunc(m.disks, func(d domain.Disk) bool { return d.Path == path || d.ByID == path })
}

func (m *MockHost) poolIndex(kind, name string) int {
	return slices.IndexFunc(m.pools, func(p domain.Pool) bool { return p.Kind == kind && p.Name == name })
}

// useDisk marks a disk part of a pool and returns it as a member.
func (m *MockHost) useDisk(path, kind, pool string) domain.PoolMember {
	i := m.diskIndex(path)
	if i < 0 {
		return domain.PoolMember{Name: filepath.Base(path), Path: path, State: "online"}
	}
	m.disks[i].Available = false
	m.disks[i].InUseBy = kind + ":" + pool
	p := m.disks[i].Path
	if kind == "zfs" && m.disks[i].ByID != "" {
		p = m.disks[i].ByID
	}
	return domain.PoolMember{Name: m.disks[i].Name, Path: p, State: "online"}
}

func (m *MockHost) freeDisk(path string) {
	if i := m.diskIndex(path); i >= 0 {
		m.disks[i].Available = true
		m.disks[i].InUseBy = ""
	}
}

// applyStoragePlan changes the demo inventory the way the plan changes a real
// machine.
func (m *MockHost) applyStoragePlan(req domain.StorageOpRequest, plan domain.StoragePlan) {
	pi := m.poolIndex(req.Kind, req.Pool)
	switch req.Action {
	case "wipe_disk":
		m.freeDisk(req.Devices[0])
	case "create_pool":
		layout := req.Layout
		if layout == "" {
			layout = domain.StorageLayouts(req.Action, req.Kind)[0]
		}
		var mp string
		if n := len(plan.Mountpoints); n > 0 {
			mp = plan.Mountpoints[n-1]
		}
		pool := domain.Pool{Kind: req.Kind, Name: req.Pool, State: "online", Mountpoint: mp, Layout: layout, CanScrub: req.Kind != "lvm", CanModify: true}
		if req.Kind == "snapraid" {
			pool.Kind, pool.Layout, pool.CanScrub = "mergerfs", fmt.Sprintf("union (%d branches)", len(req.Devices)), false
		}
		for _, d := range req.Devices {
			if i := m.diskIndex(d); i >= 0 {
				pool.SizeBytes += m.disks[i].SizeBytes
			}
			pool.Members = append(pool.Members, m.useDisk(d, req.Kind, req.Pool))
		}
		for _, d := range req.ParityDevices {
			m.useDisk(d, req.Kind, req.Pool)
		}
		pool.FreeBytes = pool.SizeBytes
		m.pools = append(m.pools, pool)
	case "add_disk", "attach_disk":
		if pi >= 0 {
			for _, d := range req.Devices {
				m.pools[pi].Members = append(m.pools[pi].Members, m.useDisk(d, req.Kind, req.Pool))
				if i := m.diskIndex(d); i >= 0 {
					m.pools[pi].SizeBytes += m.disks[i].SizeBytes
					m.pools[pi].FreeBytes += m.disks[i].SizeBytes
				}
			}
		}
	case "replace_disk":
		if pi >= 0 {
			for j, mem := range m.pools[pi].Members {
				if mem.Path == req.TargetMember || mem.Name == req.TargetMember {
					m.freeDisk(mem.Path)
					m.pools[pi].Members[j] = m.useDisk(req.Devices[0], req.Kind, req.Pool)
				}
			}
		}
	case "remove_disk":
		if pi >= 0 {
			m.pools[pi].Members = slices.DeleteFunc(m.pools[pi].Members, func(p domain.PoolMember) bool { return p.Path == req.TargetMember })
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
		for _, mem := range p.Members {
			m.freeDisk(mem.Path)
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
	}
}
