package driver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/render"
)

// MockHost is a compact, stateful in-memory implementation of driver.Host
// for dev mode, demo mode, and unit tests. Replaces ~6,000 LOC of fake
// /proc, /sys, and smartctl-*.json simulation from v1.
type MockHost struct {
	mu           sync.Mutex
	hostname     string
	users        map[string]domain.ShareUser
	folders      map[string]domain.FolderPerms
	disks        []domain.Disk
	pools        []domain.Pool
	plans        map[string]domain.StoragePlan
	lastSMB      string
	lastNFS      string
	includeAdded bool
	extra        *mockExtra
}

// NewMock creates a realistic pre-seeded in-memory Linux file server.
func NewMock() *MockHost {
	temp34, temp37, temp41 := 34, 37, 41
	hrs12k, hrs18k, hrs4k := 12450, 18210, 4120
	return &MockHost{
		hostname:     "nas-dev.local",
		includeAdded: true,
		users: map[string]domain.ShareUser{
			"alice":   {Name: "alice", UID: 1001, Managed: true},
			"bob":     {Name: "bob", UID: 1002, Managed: true},
			"scanner": {Name: "scanner", UID: 1003, Managed: true},
		},
		folders: map[string]domain.FolderPerms{
			"/srv/media": {
				Path: "/srv/media", Owner: "root", Group: "users", Mode: "2775", SetGID: true, ACLSupport: true,
				ACL:        []domain.ACLEntry{{Kind: "user", Name: "alice", Perm: "rwx"}, {Kind: "user", Name: "bob", Perm: "rx"}},
				DefaultACL: []domain.ACLEntry{{Kind: "group", Name: "users", Perm: "rwx"}},
			},
			"/srv/documents": {
				Path: "/srv/documents", Owner: "alice", Group: "users", Mode: "2770", SetGID: true, ACLSupport: true,
				ACL:        []domain.ACLEntry{{Kind: "user", Name: "alice", Perm: "rwx"}},
				DefaultACL: []domain.ACLEntry{},
			},
			"/srv/backups": {
				Path: "/srv/backups", Owner: "root", Group: "root", Mode: "0750", SetGID: false, ACLSupport: true,
				ACL:        []domain.ACLEntry{},
				DefaultACL: []domain.ACLEntry{},
			},
			"/mnt/tank": {
				Path: "/mnt/tank", Owner: "root", Group: "users", Mode: "0755", SetGID: false, ACLSupport: true,
				ACL:        []domain.ACLEntry{},
				DefaultACL: []domain.ACLEntry{},
			},
		},
		disks: []domain.Disk{
			{Name: "nvme0n1", Path: "/dev/nvme0n1", ByID: "/dev/disk/by-id/nvme-Samsung_990_PRO_2TB_S6Z2001", Model: "Samsung 990 PRO 2TB", Serial: "S6Z2001", Transport: "nvme", SizeBytes: 2_000_398_934_016, Rotational: false, TempC: &temp41, PowerHours: &hrs4k, Health: "ok", InUseBy: "zfs:fast", Available: false},
			{Name: "sda", Path: "/dev/sda", ByID: "/dev/disk/by-id/ata-WDC_WD80EFBX_VDG101", Model: "WD Red Plus 8TB", Serial: "VDG101", Transport: "sata", SizeBytes: 8_001_563_222_016, Rotational: true, TempC: &temp34, PowerHours: &hrs12k, Health: "ok", InUseBy: "zfs:tank", Available: false},
			{Name: "sdb", Path: "/dev/sdb", ByID: "/dev/disk/by-id/ata-WDC_WD80EFBX_VDG102", Model: "WD Red Plus 8TB", Serial: "VDG102", Transport: "sata", SizeBytes: 8_001_563_222_016, Rotational: true, TempC: &temp37, PowerHours: &hrs18k, Health: "ok", InUseBy: "zfs:tank", Available: false},
			{Name: "sdc", Path: "/dev/sdc", ByID: "/dev/disk/by-id/ata-Seagate_IronWolf_8TB_ST8003", Model: "Seagate IronWolf 8TB", Serial: "ST8003", Transport: "sata", SizeBytes: 8_001_563_222_016, Rotational: true, TempC: &temp34, PowerHours: &hrs4k, Health: "ok", InUseBy: "", Available: true},
			{Name: "sdd", Path: "/dev/sdd", ByID: "/dev/disk/by-id/ata-Seagate_IronWolf_8TB_ST8004", Model: "Seagate IronWolf 8TB", Serial: "ST8004", Transport: "sata", SizeBytes: 8_001_563_222_016, Rotational: true, TempC: &temp34, PowerHours: &hrs4k, Health: "ok", InUseBy: "", Available: true},
		},
		pools: []domain.Pool{
			{
				Kind: "zfs", Name: "tank", State: "online", Mountpoint: "/mnt/tank",
				SizeBytes: 7_995_000_000_000, UsedBytes: 3_120_000_000_000, FreeBytes: 4_875_000_000_000,
				Layout: "mirror", LastScrub: time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339),
				CanScrub: true, CanModify: true,
				Members: []domain.PoolMember{
					{Name: "sda", Path: "/dev/disk/by-id/ata-WDC_WD80EFBX_VDG101", State: "online"},
					{Name: "sdb", Path: "/dev/disk/by-id/ata-WDC_WD80EFBX_VDG102", State: "online"},
				},
			},
			{
				Kind: "mergerfs", Name: "storage", State: "online", Mountpoint: "/srv/storage",
				SizeBytes: 16_000_000_000_000, UsedBytes: 6_400_000_000_000, FreeBytes: 9_600_000_000_000,
				Layout: "union (2 branches)",
				Members: []domain.PoolMember{
					{Name: "disk1", Path: "/mnt/disk1", State: "online"},
					{Name: "disk2", Path: "/mnt/disk2", State: "online"},
				},
			},
			{
				Kind: "snapraid", Name: "snapraid", State: "online",
				Layout: "2-data / 1-parity", LastScrub: "The oldest block was scrubbed 5 days ago",
				CanScrub: true, CanSync: true,
				Members: []domain.PoolMember{
					{Name: "parity", Path: "/mnt/parity1/snapraid.parity", State: "online"},
					{Name: "d1", Path: "/mnt/disk1", State: "online"},
					{Name: "d2", Path: "/mnt/disk2", State: "online"},
				},
			},
		},
		plans: make(map[string]domain.StoragePlan),
	}
}

func (m *MockHost) Status(_ context.Context, _ domain.SystemConfig, shares []domain.Share) (domain.HostStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	smb := render.Samba(shares)
	nfs := render.Exports(shares)
	inSync := (m.lastSMB == "" && m.lastNFS == "") || (m.lastSMB == smb && m.lastNFS == nfs)
	return domain.HostStatus{
		Hostname:      m.hostname,
		Mode:          "mock",
		SMB:           domain.ServiceStatus{Name: "smbd", Installed: true, Active: true},
		NFS:           domain.ServiceStatus{Name: "nfs-server", Installed: true, Active: true},
		IncludeActive: m.includeAdded,
		InSync:        inSync,
		Warnings:      []string{},
	}, nil
}

func (m *MockHost) ApplyShares(_ context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sh := range shares {
		if err := sh.Validate(); err != nil {
			return domain.ApplyResult{}, err
		}
		if !inRoots(cfg.ShareRoots, sh.Path) {
			return domain.ApplyResult{}, fmt.Errorf("%s is outside allowed share roots", sh.Path)
		}
		if _, ok := m.folders[sh.Path]; !ok {
			return domain.ApplyResult{}, fmt.Errorf("folder %s does not exist", sh.Path)
		}
		if sh.SMB.Enabled {
			for u := range sh.SMB.Users {
				if _, ok := m.users[u]; !ok {
					return domain.ApplyResult{}, fmt.Errorf("share user %q does not exist", u)
				}
			}
		}
	}
	smb := render.Samba(shares)
	nfs := render.Exports(shares)
	m.lastSMB = smb
	m.lastNFS = nfs
	return domain.ApplyResult{Applied: true, Warnings: []string{}, SMBText: smb, NFSText: nfs}, nil
}

func (m *MockHost) SetupSambaInclude(_ context.Context, _ domain.SystemConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.includeAdded = true
	return nil
}

func (m *MockHost) ListUsers(_ context.Context) ([]domain.ShareUser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.ShareUser, 0, len(m.users))
	for _, u := range m.users {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *MockHost) CreateUser(_ context.Context, name, password string) error {
	if !domain.UserNameRe.MatchString(name) {
		return fmt.Errorf("invalid username %q", name)
	}
	if err := domain.ValidatePassword(password); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.users[name]; exists {
		return fmt.Errorf("user %q already exists", name)
	}
	uid := 1001 + len(m.users)
	m.users[name] = domain.ShareUser{Name: name, UID: uid, Managed: true}
	return nil
}

func (m *MockHost) SetUserPassword(_ context.Context, name, password string) error {
	if err := domain.ValidatePassword(password); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.users[name]; !ok {
		return fmt.Errorf("user %q not found", name)
	}
	return nil
}

func (m *MockHost) DeleteUser(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.users[name]; !ok {
		return fmt.Errorf("user %q not found", name)
	}
	delete(m.users, name)
	return nil
}

func (m *MockHost) ListFolders(_ context.Context, roots []string, path string) ([]domain.FolderEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.FolderEntry, 0)
	for p, fp := range m.folders {
		if !inRoots(roots, p) {
			continue
		}
		if path != "" && filepath.Dir(p) != filepath.Clean(path) {
			continue
		}
		out = append(out, domain.FolderEntry{
			Name:    filepath.Base(p),
			Path:    p,
			Owner:   fp.Owner,
			Group:   fp.Group,
			Mode:    fp.Mode,
			HasACLs: len(fp.ACL) > 0 || len(fp.DefaultACL) > 0,
			FSType:  "zfs",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (m *MockHost) CreateFolder(_ context.Context, roots []string, path, owner, group, mode string) error {
	if err := domain.ValidateAbsPath(path); err != nil {
		return err
	}
	if !inRoots(roots, path) {
		return fmt.Errorf("%s is outside allowed share roots", path)
	}
	if owner == "" {
		owner = "root"
	}
	if group == "" {
		group = "users"
	}
	if mode == "" {
		mode = "2775"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.folders[path]; exists {
		return fmt.Errorf("folder %s already exists", path)
	}
	m.folders[path] = domain.FolderPerms{
		Path: path, Owner: owner, Group: group, Mode: mode,
		SetGID: strings.HasPrefix(mode, "2"), ACLSupport: true,
		ACL: []domain.ACLEntry{}, DefaultACL: []domain.ACLEntry{},
	}
	return nil
}

func (m *MockHost) GetFolderPerms(_ context.Context, roots []string, path string) (domain.FolderPerms, error) {
	if !inRoots(roots, path) {
		return domain.FolderPerms{}, fmt.Errorf("%s is outside allowed share roots", path)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	fp, ok := m.folders[path]
	if !ok {
		return domain.FolderPerms{}, fmt.Errorf("folder %s not found", path)
	}
	return fp, nil
}

func (m *MockHost) SetFolderPerms(_ context.Context, roots []string, req domain.SetFolderPermsRequest) error {
	if !inRoots(roots, req.Path) {
		return fmt.Errorf("%s is outside allowed share roots", req.Path)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	fp, ok := m.folders[req.Path]
	if !ok {
		return fmt.Errorf("folder %s not found", req.Path)
	}
	if req.Owner != "" {
		fp.Owner = req.Owner
	}
	if req.Group != "" {
		fp.Group = req.Group
	}
	if req.Mode != "" {
		fp.Mode = req.Mode
		fp.SetGID = strings.HasPrefix(req.Mode, "2")
	}
	if req.ACL != nil {
		fp.ACL = req.ACL
	}
	if req.DefaultACL != nil {
		fp.DefaultACL = req.DefaultACL
	}
	m.folders[req.Path] = fp
	return nil
}

func (m *MockHost) InspectStorage(_ context.Context) (domain.StorageReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return domain.StorageReport{
		Disks:     append([]domain.Disk(nil), m.disks...),
		Pools:     append([]domain.Pool(nil), m.pools...),
		Problems:  []string{},
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (m *MockHost) PlanStorageOp(_ context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	if err := req.Validate(); err != nil {
		return domain.StoragePlan{}, err
	}
	plan, err := BuildStoragePlan(req)
	if err != nil {
		return domain.StoragePlan{}, err
	}
	m.mu.Lock()
	m.plans[plan.PlanID] = plan
	m.mu.Unlock()
	return plan, nil
}

func (m *MockHost) ExecuteStoragePlan(_ context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error {
	m.mu.Lock()
	plan, ok := m.plans[req.PlanID]
	if !ok {
		m.mu.Unlock()
		return errors.New("storage plan not found or expired")
	}
	if req.ConfirmPhrase != plan.ConfirmPhrase {
		m.mu.Unlock()
		return fmt.Errorf("confirmation phrase mismatch: type %q to proceed", plan.ConfirmPhrase)
	}
	delete(m.plans, req.PlanID)

	for _, step := range plan.Steps {
		if logOut != nil {
			_, _ = fmt.Fprintf(logOut, "→ %s\n  $ %s %s\n", step.Description, step.Program, strings.Join(step.Args, " "))
		}
	}

	// Reflect state change in mock inventory
	switch plan.Action {
	case "create_pool":
		if len(plan.Steps) > 0 {
			name := req.ConfirmPhrase
			name = strings.TrimPrefix(name, "create ")
			var members []domain.PoolMember
			var total int64
			for i := range m.disks {
				for _, step := range plan.Steps {
					for _, a := range step.Args {
						if a == m.disks[i].Path || a == m.disks[i].ByID {
							m.disks[i].Available = false
							m.disks[i].InUseBy = plan.Kind + ":" + name
							members = append(members, domain.PoolMember{Name: m.disks[i].Name, Path: m.disks[i].Path, State: "online"})
							total += m.disks[i].SizeBytes
						}
					}
				}
			}
			m.pools = append(m.pools, domain.Pool{
				Kind: plan.Kind, Name: name, State: "online", Mountpoint: "/mnt/" + name,
				SizeBytes: total, FreeBytes: total, Layout: "mirror",
				CanScrub: true, CanModify: true, Members: members,
			})
			m.folders["/mnt/"+name] = domain.FolderPerms{
				Path: "/mnt/" + name, Owner: "root", Group: "users", Mode: "0755", ACLSupport: true,
				ACL: []domain.ACLEntry{}, DefaultACL: []domain.ACLEntry{},
			}
		}
	case "scrub_pool":
		now := time.Now().UTC().Format(time.RFC3339)
		for i := range m.pools {
			if "scrub "+m.pools[i].Name == plan.ConfirmPhrase {
				m.pools[i].LastScrub = now
			}
		}
	}
	m.mu.Unlock()
	if logOut != nil {
		_, _ = fmt.Fprintln(logOut, "✓ Storage plan completed successfully.")
	}
	return nil
}

func (m *MockHost) PruneRecycleBin(_ context.Context, roots []string, sharePath string, _ int) (int, error) {
	if !inRoots(roots, sharePath) {
		return 0, fmt.Errorf("%s is outside allowed share roots", sharePath)
	}
	return 3, nil
}

func (m *MockHost) EnsureShareDataset(_ context.Context, roots []string, path, backend string, quotaGB int) error {
	if err := domain.ValidateAbsPath(path); err != nil {
		return err
	}
	if !inRoots(roots, path) {
		return fmt.Errorf("%s is outside allowed share roots", path)
	}
	if quotaGB < 0 || quotaGB > 1_000_000 {
		return errors.New("quotaGb must be between 0 and 1000000")
	}
	switch backend {
	case "", "zfs", "btrfs":
	default:
		return fmt.Errorf("unsupported dataset backend %q (want zfs or btrfs)", backend)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.folders[path]; !exists {
		m.folders[path] = domain.FolderPerms{
			Path: path, Owner: "root", Group: "users", Mode: "2775",
			SetGID: true, ACLSupport: true,
			ACL: []domain.ACLEntry{}, DefaultACL: []domain.ACLEntry{},
		}
	}
	return nil
}

func (m *MockHost) ListSnapshotFiles(_ context.Context, roots []string, sharePath, snapName, relPath string) ([]domain.SnapshotFile, error) {
	if err := domain.ValidateAbsPath(sharePath); err != nil {
		return nil, err
	}
	if !inRoots(roots, sharePath) {
		return nil, fmt.Errorf("%s is outside allowed share roots", sharePath)
	}
	if !domain.SnapNameRe.MatchString(snapName) {
		return nil, fmt.Errorf("invalid snapshot name %q", snapName)
	}
	cleanRel, err := validateSnapshotRelPath(relPath, false)
	if err != nil {
		return nil, err
	}
	now := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	switch cleanRel {
	case "":
		return []domain.SnapshotFile{
			{Name: "Photos", Path: "Photos", IsDir: true, SizeBytes: 0, ModTime: now},
			{Name: "notes.txt", Path: "notes.txt", IsDir: false, SizeBytes: 2048, ModTime: now},
		}, nil
	case "Photos":
		return []domain.SnapshotFile{
			{Name: "vacation.jpg", Path: "Photos/vacation.jpg", IsDir: false, SizeBytes: 4_194_304, ModTime: now},
		}, nil
	default:
		return []domain.SnapshotFile{}, nil
	}
}

func (m *MockHost) RestoreSnapshotFile(_ context.Context, roots []string, sharePath, snapName, relPath, destDir string) (string, error) {
	if err := domain.ValidateAbsPath(sharePath); err != nil {
		return "", err
	}
	if !inRoots(roots, sharePath) {
		return "", fmt.Errorf("%s is outside allowed share roots", sharePath)
	}
	if !domain.SnapNameRe.MatchString(snapName) {
		return "", fmt.Errorf("invalid snapshot name %q", snapName)
	}
	cleanRel, err := validateSnapshotRelPath(relPath, true)
	if err != nil {
		return "", err
	}
	if destDir == "" {
		destDir = sharePath
	}
	if err := domain.ValidateAbsPath(destDir); err != nil {
		return "", err
	}
	if !inRoots(roots, destDir) {
		return "", fmt.Errorf("%s is outside allowed share roots", destDir)
	}
	safeDir := filepath.Join(destDir, "diskyard-snap-restore-"+time.Now().UTC().Format(domain.SnapTimeLayout))
	return filepath.Join(safeDir, filepath.Base(cleanRel)), nil
}

func (m *MockHost) CheckSharePermConflicts(_ context.Context, roots []string, sh domain.Share) ([]domain.PermissionWarning, error) {
	if err := domain.ValidateAbsPath(sh.Path); err != nil {
		return nil, err
	}
	if !inRoots(roots, sh.Path) {
		return nil, fmt.Errorf("%s is outside allowed share roots", sh.Path)
	}
	m.mu.Lock()
	fp, ok := m.folders[sh.Path]
	m.mu.Unlock()
	if !ok {
		return []domain.PermissionWarning{{
			Share:    sh.Name,
			Path:     sh.Path,
			Severity: "error",
			Message:  fmt.Sprintf("Share directory %s does not exist on disk", sh.Path),
		}}, nil
	}
	mockGroups := map[string]map[string]bool{
		"alice":   {"users": true},
		"bob":     {"users": true},
		"scanner": {"users": true},
	}
	return evaluateSharePermConflicts(sh, fp, mockGroups), nil
}

// BuildStoragePlan constructs a validated, deterministic Plan-Preview-Execute
// sequence for ZFS, Btrfs, mdadm, LVM, and disk wipe operations.
func BuildStoragePlan(req domain.StorageOpRequest) (domain.StoragePlan, error) {
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	plan := domain.StoragePlan{
		PlanID:   hex.EncodeToString(idBytes),
		Action:   req.Action,
		Kind:     req.Kind,
		Warnings: []string{},
	}

	switch req.Action {
	case "wipe_disk":
		dev := req.Devices[0]
		plan.Destructive = true
		plan.Summary = fmt.Sprintf("Wipe all filesystem and partition signatures on %s", dev)
		plan.ConfirmPhrase = "wipe " + filepath.Base(dev)
		plan.Warnings = append(plan.Warnings, "All existing data and partition tables on "+dev+" will be permanently destroyed.")
		plan.Steps = []domain.StorageStep{
			{Description: "Erase filesystem and partition signatures", Program: "wipefs", Args: []string{"-a", dev}},
		}
	case "scrub_pool":
		plan.Destructive = false
		plan.Summary = fmt.Sprintf("Start data integrity scrub on %s pool %s", req.Kind, req.Pool)
		plan.ConfirmPhrase = "scrub " + req.Pool
		switch req.Kind {
		case "zfs":
			plan.Steps = []domain.StorageStep{{Description: "Start ZFS scrub", Program: "zpool", Args: []string{"scrub", req.Pool}}}
		case "btrfs":
			mp := req.Mountpoint
			if mp == "" {
				mp = "/mnt/" + req.Pool
			}
			plan.Steps = []domain.StorageStep{{Description: "Start Btrfs scrub", Program: "btrfs", Args: []string{"scrub", "start", "-B", mp}}}
		case "mdadm":
			plan.Steps = []domain.StorageStep{{Description: "Trigger mdadm array check", Program: "mdadm", Args: []string{"--action=check", "/dev/" + req.Pool}}}
		case "snapraid":
			plan.Steps = []domain.StorageStep{{Description: "Scrub 10% of oldest SnapRAID blocks", Program: "snapraid", Args: []string{"scrub", "-p", "10", "-o", "10"}}}
		default:
			return domain.StoragePlan{}, fmt.Errorf("scrub not supported for %s", req.Kind)
		}
	case "sync_array":
		plan.Destructive = false
		plan.Summary = fmt.Sprintf("Sync SnapRAID parity for %s", req.Pool)
		plan.ConfirmPhrase = "sync " + req.Pool
		plan.Steps = []domain.StorageStep{{Description: "Synchronize SnapRAID parity with data disks", Program: "snapraid", Args: []string{"sync"}}}
	case "create_pool":
		plan.Destructive = true
		plan.ConfirmPhrase = "create " + req.Pool
		layout := req.Layout
		if layout == "" {
			layout = "mirror"
		}
		plan.Summary = fmt.Sprintf("Create %s pool %q (%s) across %d disk(s)", req.Kind, req.Pool, layout, len(req.Devices))
		plan.Warnings = append(plan.Warnings, "Target disks will be formatted and all existing data on them erased.")
		switch req.Kind {
		case "zfs":
			mp := req.Mountpoint
			if mp == "" {
				mp = "/mnt/" + req.Pool
			}
			args := []string{"create", "-o", "ashift=12", "-O", "compression=lz4", "-O", "acltype=posixacl", "-O", "xattr=sa", "-m", mp, req.Pool}
			if layout != "single" {
				args = append(args, layout)
			}
			args = append(args, req.Devices...)
			plan.Steps = []domain.StorageStep{{Description: "Create ZFS pool with ashift=12, lz4, posixacl", Program: "zpool", Args: args}}
		case "btrfs":
			args := []string{"-f", "-L", req.Pool, "-d", layout, "-m", layout}
			args = append(args, req.Devices...)
			plan.Steps = []domain.StorageStep{{Description: "Format Btrfs filesystem", Program: "mkfs.btrfs", Args: args}}
		case "mdadm":
			level := "1"
			if layout == "raid5" || layout == "raidz1" {
				level = "5"
			} else if layout == "raid6" || layout == "raidz2" {
				level = "6"
			}
			// mdadm asks two questions on a terminal-less run and aborts; the user
			// already confirmed the plan, so answer both here.
			args := []string{"--create", "/dev/" + req.Pool, "--run", "--bitmap=internal", "--level=" + level, fmt.Sprintf("--raid-devices=%d", len(req.Devices))}
			args = append(args, req.Devices...)
			plan.Steps = []domain.StorageStep{{Description: "Create mdadm RAID array", Program: "mdadm", Args: args}}
		case "lvm":
			for _, dev := range req.Devices {
				plan.Steps = append(plan.Steps, domain.StorageStep{Description: "Initialize LVM PV on " + dev, Program: "pvcreate", Args: []string{"-ff", "-y", dev}})
			}
			args := append([]string{req.Pool}, req.Devices...)
			plan.Steps = append(plan.Steps, domain.StorageStep{Description: "Create LVM volume group", Program: "vgcreate", Args: args})
		default:
			return domain.StoragePlan{}, fmt.Errorf("create_pool unsupported for %s", req.Kind)
		}
	case "add_disk":
		if len(req.Devices) == 0 {
			return domain.StoragePlan{}, errors.New("add_disk requires at least one device")
		}
		plan.Destructive = true
		plan.ConfirmPhrase = "add to " + req.Pool
		plan.Summary = fmt.Sprintf("Add %d disk(s) to %s pool %s", len(req.Devices), req.Kind, req.Pool)
		plan.Warnings = append(plan.Warnings, "Added disk(s) will be formatted and joined into "+req.Pool+".")
		switch req.Kind {
		case "zfs":
			args := []string{"add", req.Pool}
			if req.Layout != "" && req.Layout != "single" {
				args = append(args, req.Layout)
			}
			args = append(args, req.Devices...)
			plan.Steps = []domain.StorageStep{{Description: "Add vdev/disk to ZFS pool", Program: "zpool", Args: args}}
		case "btrfs":
			mp := req.Mountpoint
			if mp == "" {
				mp = "/mnt/" + req.Pool
			}
			args := append([]string{"device", "add", "-f"}, req.Devices...)
			args = append(args, mp)
			plan.Steps = []domain.StorageStep{{Description: "Add device to Btrfs filesystem", Program: "btrfs", Args: args}}
		case "lvm":
			for _, dev := range req.Devices {
				plan.Steps = append(plan.Steps, domain.StorageStep{Description: "Initialize LVM PV on " + dev, Program: "pvcreate", Args: []string{"-ff", "-y", dev}})
			}
			args := append([]string{req.Pool}, req.Devices...)
			plan.Steps = append(plan.Steps, domain.StorageStep{Description: "Extend LVM volume group", Program: "vgextend", Args: args})
		default:
			return domain.StoragePlan{}, fmt.Errorf("add_disk unsupported for %s", req.Kind)
		}
	case "replace_disk":
		if req.TargetMember == "" || len(req.Devices) != 1 {
			return domain.StoragePlan{}, errors.New("replace_disk requires targetMember and 1 replacement device")
		}
		plan.Destructive = true
		plan.ConfirmPhrase = "replace " + req.TargetMember
		plan.Summary = fmt.Sprintf("Replace member %s in %s pool %s with %s", req.TargetMember, req.Kind, req.Pool, req.Devices[0])
		plan.Warnings = append(plan.Warnings, "Replacement disk "+req.Devices[0]+" will be overwritten with resilvered data.")
		switch req.Kind {
		case "zfs":
			plan.Steps = []domain.StorageStep{{Description: "Replace ZFS pool member", Program: "zpool", Args: []string{"replace", "-f", req.Pool, req.TargetMember, req.Devices[0]}}}
		case "btrfs":
			// btrfs replace takes the source as a device path or, for a
			// device that is gone, its numeric devid.
			if !strings.HasPrefix(req.TargetMember, "/dev/") && !btrfsDevidNumRe.MatchString(req.TargetMember) {
				return domain.StoragePlan{}, fmt.Errorf("btrfs replace needs the old device path or its devid, not %q", req.TargetMember)
			}
			mp := req.Mountpoint
			if mp == "" {
				mp = "/mnt/" + req.Pool
			}
			plan.Steps = []domain.StorageStep{{Description: "Replace Btrfs device", Program: "btrfs", Args: []string{"replace", "start", "-B", "-f", req.TargetMember, req.Devices[0], mp}}}
		case "mdadm":
			if !strings.HasPrefix(req.TargetMember, "/dev/") {
				return domain.StoragePlan{}, fmt.Errorf("mdadm replace needs the old member's /dev path, not %q", req.TargetMember)
			}
			arr := "/dev/" + req.Pool
			plan.Steps = []domain.StorageStep{
				{Description: "Fail old member in mdadm array", Program: "mdadm", Args: []string{arr, "--fail", req.TargetMember}},
				{Description: "Remove old member from mdadm array", Program: "mdadm", Args: []string{arr, "--remove", req.TargetMember}},
				{Description: "Add replacement disk to mdadm array", Program: "mdadm", Args: []string{arr, "--add", req.Devices[0]}},
			}
		default:
			return domain.StoragePlan{}, fmt.Errorf("replace_disk unsupported for %s", req.Kind)
		}
	default:
		return domain.StoragePlan{}, fmt.Errorf("unsupported storage plan action %q", req.Action)
	}
	return plan, nil
}

var btrfsDevidNumRe = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

func inRoots(roots []string, p string) bool {
	clean := filepath.Clean(p)
	for _, r := range roots {
		rc := filepath.Clean(r)
		if clean != rc && strings.HasPrefix(clean, rc+"/") {
			return true
		}
	}
	return false
}

// VerifyResticBackup simulates a clean `restic check` plus a random-file
// test restore from the newest in-memory backup snapshot.
func (m *MockHost) VerifyResticBackup(_ context.Context, repo string, creds domain.RepoCredentials, readDataSubset string, verifyRandomFile bool, maxSampleMB int, logOut io.Writer) (string, error) {
	if strings.TrimSpace(repo) == "" || strings.HasPrefix(repo, "-") {
		return "", errors.New("repository must be non-empty and cannot start with '-'")
	}
	if err := domain.ValidateRepoCredentials("restic", repo, creds.Env); err != nil {
		return "", err
	}
	if maxSampleMB < 0 {
		return "", errors.New("maxSampleMB cannot be negative")
	}
	if logOut == nil {
		logOut = io.Discard
	}
	m.mu.Lock()
	snaps := m.ensureExtra().bSnaps
	samplePath := "/srv/documents/report.pdf"
	if len(snaps) > 0 && len(snaps[0].Paths) > 0 {
		samplePath = snaps[0].Paths[0] + "/report.pdf"
	}
	m.mu.Unlock()
	_, _ = fmt.Fprintf(logOut, "using temporary cache in /tmp/restic-check-cache-mock\nload indexes\ncheck all packs\ncheck snapshots, trees and blobs\n")
	if readDataSubset != "" {
		_, _ = fmt.Fprintf(logOut, "read %s of data packs\n", readDataSubset)
	}
	_, _ = fmt.Fprintln(logOut, "no errors were found")
	if !verifyRandomFile {
		if readDataSubset != "" {
			return fmt.Sprintf("Verified repo integrity (subset %s)", readDataSubset), nil
		}
		return "Verified repo integrity", nil
	}
	const sampleSize = 182_044
	_, _ = fmt.Fprintf(logOut, "Test-restoring sample file %s (%d bytes) from latest snapshot\nrestoring <Snapshot of [%s]> to /tmp/diskyard-verify-mock\nverifying files in /tmp/diskyard-verify-mock\nfinished verifying 1 files\n", samplePath, sampleSize, filepath.Dir(samplePath))
	return fmt.Sprintf("Verified repo integrity + test-restored %s (%d bytes, sha256:9f2c4e61ab07)", samplePath, sampleSize), nil
}

// WatchExternalBackup returns snapshot listings shaped exactly like each
// tool's JSON output, with a recent newest snapshot.
func (m *MockHost) WatchExternalBackup(_ context.Context, tool, repo string, creds domain.RepoCredentials, namespace string) (string, error) {
	if strings.TrimSpace(repo) == "" || strings.HasPrefix(repo, "-") {
		return "", errors.New("repository must be non-empty and cannot start with '-'")
	}
	if namespace != "" && (tool != "pbs" || !domain.PBSNamespaceRe.MatchString(namespace)) {
		return "", fmt.Errorf("invalid namespace %q", namespace)
	}
	if err := domain.ValidateRepoCredentials(tool, repo, creds.Env); err != nil {
		return "", err
	}
	now := time.Now().UTC()
	newest, older := now.Add(-6*time.Hour), now.Add(-30*time.Hour)
	var doc any
	switch tool {
	case "restic":
		m.mu.Lock()
		snaps := append([]domain.BackupSnapshot(nil), m.ensureExtra().bSnaps...)
		host := m.hostname
		m.mu.Unlock()
		list := make([]map[string]any, 0, len(snaps))
		for _, sn := range snaps {
			list = append(list, map[string]any{"id": sn.ID + "00000000", "short_id": sn.ID, "time": sn.Time, "hostname": host, "paths": sn.Paths, "tags": sn.Tags})
		}
		doc = list
	case "borg":
		doc = map[string]any{
			"repository": map[string]any{"location": repo},
			"archives": []map[string]any{
				{"name": "nas-" + older.Format("2006-01-02T15:04"), "time": older.Format("2006-01-02T15:04:05.000000"), "start": older.Format("2006-01-02T15:04:05.000000")},
				{"name": "nas-" + newest.Format("2006-01-02T15:04"), "time": newest.Format("2006-01-02T15:04:05.000000"), "start": newest.Format("2006-01-02T15:04:05.000000")},
			},
		}
	case "kopia":
		doc = []map[string]any{
			{"id": "k7a1e3", "source": map[string]any{"host": m.hostname, "userName": "root", "path": "/srv/documents"}, "startTime": older.Format(time.RFC3339Nano), "endTime": older.Add(3 * time.Minute).Format(time.RFC3339Nano)},
			{"id": "k9b2f4", "source": map[string]any{"host": m.hostname, "userName": "root", "path": "/srv/documents"}, "startTime": newest.Format(time.RFC3339Nano), "endTime": newest.Add(2 * time.Minute).Format(time.RFC3339Nano)},
		}
	case "pbs":
		doc = []map[string]any{
			{"backup-type": "host", "backup-id": "nas-dev", "backup-time": older.Unix(), "size": 1_790_000_000},
			{"backup-type": "host", "backup-id": "nas-dev", "backup-time": newest.Unix(), "size": 1_820_000_000},
		}
	default:
		return "", fmt.Errorf("unsupported backup watch tool %q (want restic, borg, kopia, or pbs)", tool)
	}
	b, err := json.Marshal(doc)
	return string(b), err
}
