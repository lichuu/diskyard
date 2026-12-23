package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/render"
	"diskyard/internal/unraid"
)

// MockHost is a compact, stateful in-memory implementation of driver.Host
// for dev mode, demo mode, and unit tests. Replaces ~6,000 LOC of fake
// /proc, /sys, and smartctl-*.json simulation from v1.
type MockHost struct {
	mu       sync.Mutex
	hostname string
	users    map[string]domain.ShareUser
	// accounts are the Unix accounts that are not share users, by name.
	accounts     map[string]int
	groups       map[string]int
	folders      map[string]domain.FolderPerms
	tree         []blockDev
	byID         map[string]string
	smart        map[string]mockSMART
	pools        []domain.Pool
	lastSMB      string
	lastNFS      string
	includeAdded bool
	extra        *mockExtra
	storage      *mockStorage
}

// NewMock creates a realistic pre-seeded in-memory Linux file server.
func NewMock() *MockHost {
	tree, byID, smart := mockBlockTree()
	return &MockHost{
		hostname:     "nas-dev.local",
		includeAdded: true,
		accounts:     map[string]int{"root": 0, "nobody": 65534},
		groups:       map[string]int{"root": 0, "users": 100, "nogroup": 65534},
		users: map[string]domain.ShareUser{
			"alice":   {Name: "alice", UID: 1001, Managed: true},
			"bob":     {Name: "bob", UID: 1002, Managed: true},
			"scanner": {Name: "scanner", UID: 1003, Managed: true},
		},
		folders: map[string]domain.FolderPerms{
			"/srv/media": {
				Path: "/srv/media", Owner: "root", Group: "users", Mode: "2775", SetGID: true, ACLSupport: true, Mask: "rwx",
				ACL:        []domain.ACLEntry{{Kind: "user", Name: "alice", Perm: "rwx"}, {Kind: "user", Name: "bob", Perm: "rx"}},
				DefaultACL: []domain.ACLEntry{{Kind: "group", Name: "users", Perm: "rwx"}},
			},
			"/srv/documents": {
				Path: "/srv/documents", Owner: "alice", Group: "users", Mode: "2770", SetGID: true, ACLSupport: true, Mask: "rwx",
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
		tree:  tree,
		byID:  byID,
		smart: smart,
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
				SizeBytes: 7_870_000_000_000, UsedBytes: 3_150_000_000_000, FreeBytes: 4_720_000_000_000,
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
	}
}

func (m *MockHost) Status(_ context.Context, _ domain.SystemConfig, shares []domain.Share) (domain.HostStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	smb := render.Samba(shares)
	nfs := render.Exports(shares)
	inSync := (m.lastSMB == "" && m.lastNFS == "") || (m.lastSMB == smb && m.lastNFS == nfs)
	bootEnabled := true
	return domain.HostStatus{
		Hostname:      m.hostname,
		Mode:          "mock",
		SMB:           domain.ServiceStatus{Name: "smbd", Installed: true, Active: true, BootEnabled: &bootEnabled},
		NFS:           domain.ServiceStatus{Name: "nfs-server", Installed: true, Active: true, BootEnabled: &bootEnabled},
		IncludeActive: m.includeAdded,
		InSync:        inSync,
		Warnings:      []string{},
	}, nil
}

func (m *MockHost) ApplyShares(_ context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := checkSharesOnHost(shares, m.shareFacts(cfg.ShareRoots)); err != nil {
		return domain.ApplyResult{}, err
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
	if _, system := m.accounts[name]; system {
		return fmt.Errorf("%s cannot be a share user", name)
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

// InspectUnraidShares reads a real config folder and maps it, like the
// Linux host; tests point it at a testdata folder.
func (m *MockHost) InspectUnraidShares(_ context.Context, dir, root string) (domain.UnraidImport, error) {
	imp, err := inspectUnraidShares(dir, root)
	if err != nil {
		return imp, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	imp.Ownership = m.unraidOwnershipLocked()
	return imp, nil
}

func (m *MockHost) unraidOwnershipLocked() domain.UnraidOwnership {
	uids, gids := m.idMaps()
	shareUsers := map[string]bool{}
	for name := range m.users {
		shareUsers[name] = true
	}
	return unraidOwnership(uids, gids, shareUsers)
}

// CreateUnraidOwner adds the account for user 99 as the Linux host would.
func (m *MockHost) CreateUnraidOwner(_ context.Context) (domain.UnraidOwnership, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	own := m.unraidOwnershipLocked()
	if own.Problem != "" {
		return own, errors.New(own.Problem)
	}
	if !own.UserExists {
		m.accounts[own.User] = own.UID
		own.UserExists = true
	}
	return own, nil
}

// SetAccount adds a Unix account that is not a share user (tests).
func (m *MockHost) SetAccount(name string, uid int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accounts[name] = uid
}

// ImportUserHash records the hash the Linux host would import and adds the
// user, so tests can check through ListUsers who was created.
func (m *MockHost) ImportUserHash(_ context.Context, file, name string, uid int) (bool, error) {
	if !domain.UserNameRe.MatchString(name) {
		return false, fmt.Errorf("invalid username %q", name)
	}
	entry, err := findSMBPasswdEntry(file, name)
	if err != nil {
		return false, err
	}
	if entry == nil || !unraid.ValidNTHash(entry.NTHash) {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.users[name]; !exists {
		m.users[name] = domain.ShareUser{Name: name, UID: uid, Managed: true}
	}
	return true, nil
}

func (m *MockHost) ListFolders(_ context.Context, roots []string, path string) ([]domain.FolderEntry, error) {
	// Like the Linux host: one level only (the roots' children without a
	// path, the path's children with one) and an error outside the roots.
	if path != "" {
		if err := ensureInsideOrEqualRoots(roots, path); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.FolderEntry, 0)
	for p, fp := range m.folders {
		if !inRoots(roots, p) {
			continue
		}
		if path == "" && !slicesContainsClean(roots, filepath.Dir(p)) {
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
	m.mu.Lock()
	defer m.mu.Unlock()
	uids, gids := m.idMaps()
	if _, _, _, err := resolveNewFolder(uids, gids, owner, group, mode); err != nil {
		return err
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
	if _, exists := m.folders[path]; exists {
		return fmt.Errorf("folder %s already exists", path)
	}
	if _, parent := m.folders[filepath.Dir(path)]; !parent && !slicesContainsClean(roots, filepath.Dir(path)) {
		return fmt.Errorf("folder %s does not exist", filepath.Dir(path))
	}
	m.folders[path] = domain.FolderPerms{
		Path: path, Owner: owner, Group: group, Mode: mode,
		SetGID: len(mode) == 4 && (mode[0]-'0')&2 != 0, ACLSupport: true,
		ACL: []domain.ACLEntry{}, DefaultACL: []domain.ACLEntry{},
	}
	return nil
}

func slicesContainsClean(list []string, p string) bool {
	for _, r := range list {
		if filepath.Clean(r) == filepath.Clean(p) {
			return true
		}
	}
	return false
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

func (m *MockHost) InspectStorage(_ context.Context) (domain.StorageReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	disks, problems := mockDisks(m.tree, m.byID, m.smart, m.pools)
	assignDiskFilesystems(disks, m.tree, m.mockMounts(), m.ensureStorage().files[fstabPath])
	return domain.StorageReport{
		Disks:     disks,
		Pools:     m.poolsLocked(),
		Problems:  append([]string{}, problems...),
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}, nil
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

// VerifyBackup simulates a clean `restic check` plus a random-file
// test restore from the newest in-memory backup snapshot.
func (m *MockHost) VerifyBackup(_ context.Context, repo string, creds domain.RepoCredentials, engine, readDataSubset string, verifyRandomFile bool, maxSampleMB int, logOut io.Writer) (string, error) {
	if strings.TrimSpace(repo) == "" || strings.HasPrefix(repo, "-") {
		return "", errors.New("repository must be non-empty and cannot start with '-'")
	}
	if err := domain.ValidateRepoCredentials("restic", repo, creds.Env); err != nil {
		return "", err
	}
	if err := domain.ValidateBackupEngine(engine); err != nil {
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

// WatchExternalBackup returns snapshot listings shaped exactly like the
// real host's: Diskyard's own for restic, each other tool's JSON output,
// with a recent newest snapshot.
func (m *MockHost) WatchExternalBackup(_ context.Context, tool, repo string, creds domain.RepoCredentials, namespace, engine string) (string, error) {
	if strings.TrimSpace(repo) == "" || strings.HasPrefix(repo, "-") {
		return "", errors.New("repository must be non-empty and cannot start with '-'")
	}
	if namespace != "" && (tool != "pbs" || !domain.PBSNamespaceRe.MatchString(namespace)) {
		return "", fmt.Errorf("invalid namespace %q", namespace)
	}
	if err := domain.ValidateRepoCredentials(tool, repo, creds.Env); err != nil {
		return "", err
	}
	if err := domain.ValidateBackupEngine(engine); err != nil || engine != "" && tool != "restic" {
		return "", errors.Join(err, fmt.Errorf("a %s repository is read with %s only", tool, tool))
	}
	now := time.Now().UTC()
	newest, older := now.Add(-6*time.Hour), now.Add(-30*time.Hour)
	var doc any
	switch tool {
	case "restic":
		m.mu.Lock()
		snaps := append([]domain.BackupSnapshot{}, m.ensureExtra().bSnaps...)
		host := m.hostname
		m.mu.Unlock()
		// A restic repository is listed by the backup engine: the listing
		// is Diskyard's own.
		for i := range snaps {
			snaps[i].Hostname = host
		}
		doc = snaps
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
