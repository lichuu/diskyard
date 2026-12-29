package driver

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"time"

	"diskyard/internal/domain"
)

type mockExtra struct {
	snaps   map[string][]domain.Snapshot
	remotes map[string]domain.CloudRemote
	mounts  map[string]bool
	bSnaps  []domain.BackupSnapshot
	clients []domain.ConnectedClient
	sources map[string]domain.SourceState
	// backupHooks: commands before/after backups and LVM snapshots.
	backupHooks *mockBackupHooks
}

func (m *MockHost) ensureExtra() *mockExtra {
	if m.extra == nil {
		now := time.Now().UTC()
		m.extra = &mockExtra{
			snaps: map[string][]domain.Snapshot{
				"media": {
					{Name: "daily-" + now.Add(-24*time.Hour).Format("20060102"), Share: "media", Backend: "zfs", Dataset: "tank/media", CreatedAt: now.Add(-24 * time.Hour).Format(time.RFC3339), UsedBytes: 64 << 20},
					{Name: "daily-" + now.Add(-48*time.Hour).Format("20060102"), Share: "media", Backend: "zfs", Dataset: "tank/media", CreatedAt: now.Add(-48 * time.Hour).Format(time.RFC3339), UsedBytes: 128 << 20},
				},
			},
			remotes: map[string]domain.CloudRemote{
				"b2-offsite": {Name: "b2-offsite", Provider: "b2", Options: map[string]string{"account": "0012ab34cd56ef7000000001"}, SecretsSet: []string{"key"}, HasSecret: true, Managed: true},
			},
			mounts: map[string]bool{},
			bSnaps: []domain.BackupSnapshot{
				{ID: "a1b2c3d4", Time: now.Add(-12 * time.Hour).Format(time.RFC3339), Hostname: "nas-dev.local", Paths: []string{"/srv/documents"}, SizeBytes: 1_820_000_000},
				{ID: "e5f60718", Time: now.Add(-36 * time.Hour).Format(time.RFC3339), Hostname: "nas-dev.local", Paths: []string{"/srv/documents"}, SizeBytes: 1_790_000_000},
			},
		}
	}
	return m.extra
}

func (m *MockHost) ListSnapshots(_ context.Context, shareName, _ string) ([]domain.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.ensureExtra()
	list := append([]domain.Snapshot(nil), ex.snaps[shareName]...)
	return list, nil
}

func (m *MockHost) CreateSnapshot(_ context.Context, shareName, _, snapName string) (domain.Snapshot, error) {
	if !domain.SnapNameRe.MatchString(snapName) {
		return domain.Snapshot{}, fmt.Errorf("invalid snapshot name %q", snapName)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.ensureExtra()
	s := domain.Snapshot{
		Name: snapName, Share: shareName, Backend: "zfs", Dataset: "tank/" + shareName,
		CreatedAt: time.Now().UTC().Format(time.RFC3339), UsedBytes: 16 << 20,
	}
	ex.snaps[shareName] = append([]domain.Snapshot{s}, ex.snaps[shareName]...)
	return s, nil
}

func (m *MockHost) DeleteSnapshot(_ context.Context, shareName, _, snapName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.ensureExtra()
	cur := ex.snaps[shareName]
	next := make([]domain.Snapshot, 0, len(cur))
	for _, s := range cur {
		if s.Name != snapName {
			next = append(next, s)
		}
	}
	ex.snaps[shareName] = next
	return nil
}

func (m *MockHost) ListCloudRemotes(_ context.Context) ([]domain.CloudRemote, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.ensureExtra()
	out := make([]domain.CloudRemote, 0, len(ex.remotes))
	for _, r := range ex.remotes {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *MockHost) SaveCloudRemote(_ context.Context, remote domain.CloudRemote, secrets map[string]string) error {
	remote = domain.NormalizeCloudRemote(remote)
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.ensureExtra()
	old, exists := ex.remotes[remote.Name]
	var stored []string
	if exists {
		if old.Provider != remote.Provider {
			return fmt.Errorf("remote %q already exists as a %s remote; choose another name or remove it first", remote.Name, old.Provider)
		}
		stored = old.SecretsSet
	}
	if err := domain.ValidateCloudRemote(remote, secrets, stored); err != nil {
		return err
	}
	set := map[string]bool{}
	for _, k := range stored {
		set[k] = true
	}
	for k, v := range secrets {
		if v != "" {
			set[k] = true
		}
	}
	saved := domain.CloudRemote{Name: remote.Name, Provider: remote.Provider, Options: remote.Options, Managed: true}
	for _, f := range domain.CloudProviderFields[remote.Provider] {
		if f.Secret && set[f.Key] {
			saved.SecretsSet = append(saved.SecretsSet, f.Key)
		}
	}
	saved.HasSecret = len(saved.SecretsSet) > 0
	saved.Endpoint, saved.Region = saved.Options["endpoint"], saved.Options["region"]
	ex.remotes[remote.Name] = saved
	return nil
}

func (m *MockHost) DeleteCloudRemote(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.ensureExtra().remotes[name]; !ok {
		return fmt.Errorf("remote %q not found", name)
	}
	delete(m.ensureExtra().remotes, name)
	return nil
}

// TestCloudRemote cannot reach any cloud in the demo; it says so rather
// than pretending the credentials work.
func (m *MockHost) TestCloudRemote(_ context.Context, name string) (string, error) {
	m.mu.Lock()
	_, ok := m.ensureExtra().remotes[name]
	m.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("remote %q not found", name)
	}
	return "", fmt.Errorf("demo mode: %s was not contacted; on a real server this runs rclone lsd %s:", name, name)
}

// mockRootRemotes stands in for remotes made with `rclone config` as root.
var mockRootRemotes = []domain.CloudRemote{
	{Name: "gdrive", Provider: "drive", Options: map[string]string{"scope": "drive"}, SecretsSet: []string{"token"}, HasSecret: true},
	{Name: "gdrive-crypt", Provider: "crypt", Options: map[string]string{"remote": "gdrive:backup"}, SecretsSet: []string{"password"}, HasSecret: true},
}

func (m *MockHost) ListImportableRemotes(_ context.Context) ([]domain.CloudRemote, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []domain.CloudRemote{}
	for _, r := range mockRootRemotes {
		if _, ok := m.ensureExtra().remotes[r.Name]; !ok {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *MockHost) ImportCloudRemotes(_ context.Context, names []string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.ensureExtra()
	var copied []string
	var visit func(name string, requested bool) error
	visit = func(name string, requested bool) error {
		if _, ok := ex.remotes[name]; ok {
			if requested {
				return fmt.Errorf("Diskyard already has a remote named %q", name)
			}
			return nil
		}
		for _, r := range mockRootRemotes {
			if r.Name == name {
				ex.remotes[name] = r
				copied = append(copied, name)
				if ref, _, ok := strings.Cut(r.Options["remote"], ":"); ok {
					return visit(ref, false)
				}
				return nil
			}
		}
		return fmt.Errorf("remote %q is not in root's rclone config", name)
	}
	for _, n := range names {
		if err := visit(n, true); err != nil {
			return nil, err
		}
	}
	return copied, nil
}

func (m *MockHost) RunCloudMirror(_ context.Context, req domain.CloudMirrorRequest, logOut io.Writer) (string, error) {
	srcPath, remoteName, destPath, maxDelete, dryRun := req.SrcPath, req.RemoteName, req.DestPath, req.MaxDelete, req.DryRun
	mode := req.Mode
	if mode == "" {
		mode = domain.MirrorModeCopy
	}
	m.mu.Lock()
	_, ok := m.ensureExtra().remotes[remoteName]
	m.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("cloud remote %q not configured", remoteName)
	}
	if logOut != nil {
		_, _ = fmt.Fprintf(logOut, "rclone %s %s -> %s:%s (max-delete=%d, dry-run=%v)\nTransferred: 142.3 MiB, Checks: 418, Deleted: 0\n", mode, srcPath, remoteName, destPath, maxDelete, dryRun)
	}
	return fmt.Sprintf("Mirrored %s to %s:%s (142.3 MiB)", srcPath, remoteName, destPath), nil
}

// InspectSource reports every folder as a non-empty directory on / unless a
// test said otherwise with SetSourceState.
func (m *MockHost) InspectSource(_ context.Context, path string) (domain.SourceState, error) {
	if err := domain.ValidateAbsPath(path); err != nil {
		return domain.SourceState{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.ensureExtra().sources[path]; ok {
		st.Path = path
		return st, nil
	}
	return domain.SourceState{Path: path, Exists: true, IsDir: true, MountPoint: "/", FSType: "ext4", MountSource: "/dev/sda1"}, nil
}

// SetSourceState makes InspectSource report st for path, as if a disk had
// been unmounted or a folder emptied.
func (m *MockHost) SetSourceState(path string, st domain.SourceState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.ensureExtra()
	if ex.sources == nil {
		ex.sources = map[string]domain.SourceState{}
	}
	ex.sources[path] = st
}

// BackupEngines: the demo has both programs.
func (m *MockHost) BackupEngines(context.Context) ([]string, error) {
	return []string{domain.BackupEngineRestic, domain.BackupEngineRustic}, nil
}

func (m *MockHost) RunBackup(_ context.Context, req domain.BackupRequest, logOut io.Writer) (domain.BackupResult, error) {
	jobID, repo, creds, paths, keepDaily := req.JobID, req.Repo, req.Creds, req.Paths, req.KeepDaily
	if err := domain.ValidateBackupExcludes(req.Exclude); err != nil {
		return domain.BackupResult{}, err
	}
	if err := domain.ValidateRepoCredentials("restic", repo, creds.Env); err != nil {
		return domain.BackupResult{}, err
	}
	if err := domain.ValidateBackupEngine(req.Engine); err != nil {
		return domain.BackupResult{}, err
	}
	engine := domain.BackupEngineName(req.Engine)
	m.mu.Lock()
	ex := m.ensureExtra()
	tag := backupJobTag(jobID)
	id := fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	ex.bSnaps = append([]domain.BackupSnapshot{{
		ID: id, Time: time.Now().UTC().Format(time.RFC3339), Hostname: m.hostname, Paths: paths, Tags: []string{tag}, SizeBytes: 1_850_000_000,
	}}, ex.bSnaps...)
	// Enforce retention ONLY for snapshots carrying this job's tag — never touch another job's snapshots.
	if keepDaily > 0 {
		kept := make([]domain.BackupSnapshot, 0, len(ex.bSnaps))
		ownCount := 0
		for _, sn := range ex.bSnaps {
			isOwn := false
			for _, t := range sn.Tags {
				if t == tag {
					isOwn = true
					break
				}
			}
			if !isOwn {
				kept = append(kept, sn)
				continue
			}
			ownCount++
			if ownCount <= keepDaily {
				kept = append(kept, sn)
			}
		}
		ex.bSnaps = kept
	}
	m.mu.Unlock()
	if logOut != nil {
		_, _ = fmt.Fprintf(logOut, "%s backup --tag %s %v -> %s\nsnapshot %s saved\n", engine, tag, paths, domain.HideRepoLogin(repo), id)
	}
	return domain.BackupResult{
		Summary: fmt.Sprintf("Saved %s snapshot %s (tag %s)", engine, id, tag),
		Engine:  engine, Pruned: keepDaily > 0 && !req.SkipPrune, PruneChecked: engine == domain.BackupEngineRustic && (keepDaily > 0 && !req.SkipPrune || req.PruneChecked),
		AddedBytes: &mockAddedBytes,
	}, nil
}

var mockAddedBytes = int64(412_000_000)

// MeasureRepository: a repository that has grown for a month, with old
// versions where a provider keeps them.
func (m *MockHost) MeasureRepository(_ context.Context, repo string, creds domain.RepoCredentials, engine string) (domain.RepoSize, error) {
	if err := domain.ValidateRepoCredentials("restic", repo, creds.Env); err != nil {
		return domain.RepoSize{}, err
	}
	if err := domain.ValidateBackupEngine(engine); err != nil {
		return domain.RepoSize{}, err
	}
	size := domain.RepoSize{CurrentBytes: 136_400_000_000}
	old := int64(15_000_000_000)
	switch domain.RepoBackend("restic", repo) {
	case "s3":
		size.OldBytes, size.Method = &old, domain.RepoMeasuredS3Versions
	case "b2":
		size.OldBytes, size.Method = &old, domain.RepoMeasuredB2Versions
	case "local":
		old = 0
		size.OldBytes, size.Method = &old, domain.RepoMeasuredFiles
	default:
		size.Method = domain.BackupEngineName(engine)
	}
	return size, nil
}

func (m *MockHost) OwnFilesystemUsed(path string) int64 {
	if path == "/srv/media" {
		return 4_200_000_000_000
	}
	return 0
}

func (m *MockHost) ListBackupSnapshots(_ context.Context, repo string, creds domain.RepoCredentials, engine string) ([]domain.BackupSnapshot, error) {
	if err := domain.ValidateRepoCredentials("restic", repo, creds.Env); err != nil {
		return nil, err
	}
	if err := domain.ValidateBackupEngine(engine); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]domain.BackupSnapshot(nil), m.ensureExtra().bSnaps...), nil
}

func (m *MockHost) RunReplication(_ context.Context, _, sharePath, target, sshHost string, _ int, logOut io.Writer) (string, error) {
	dest := target
	if sshHost != "" {
		dest = sshHost + ":" + target
	}
	if logOut != nil {
		_, _ = fmt.Fprintf(logOut, "zfs send incremental %s -> %s\nSent 48.2 MiB in 1.1s.\n", sharePath, dest)
	}
	return fmt.Sprintf("Replicated %s -> %s (48.2 MiB)", sharePath, dest), nil
}

func (m *MockHost) MountRemote(_ context.Context, rm domain.RemoteMount, _ string) error {
	if err := rm.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureExtra().mounts[rm.Mountpoint] = true
	return nil
}

func (m *MockHost) UnmountRemote(_ context.Context, mountpoint string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.ensureExtra().mounts, mountpoint)
	return nil
}

func (m *MockHost) IsMounted(_ context.Context, mountpoint string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureExtra().mounts[mountpoint]
}

func (m *MockHost) ListClients(_ context.Context) ([]domain.ConnectedClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]domain.ConnectedClient(nil), m.mockClients()...), nil
}

// mockClients returns the connected clients, seeding the demo ones the first
// time, so disconnecting one share's clients leaves the others listed.
func (m *MockHost) mockClients() []domain.ConnectedClient {
	ex := m.ensureExtra()
	if ex.clients == nil {
		ex.clients = []domain.ConnectedClient{
			{Protocol: "smb", Username: "alice", Address: "192.0.2.42", Share: "media", OpenFiles: 2},
			{Protocol: "nfs", Address: "192.0.2.15", Share: "media"},
		}
	}
	return ex.clients
}

func (m *MockHost) DisconnectShareClients(_ context.Context, shareName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ex := m.ensureExtra()
	next := make([]domain.ConnectedClient, 0)
	for _, c := range m.mockClients() {
		if c.Share != shareName {
			next = append(next, c)
		}
	}
	ex.clients = next
	return nil
}

// mockSMBConf and mockExports are the demo's hand-written shares. They go
// through the same import mapping as a real host's files.
const mockSMBConf = `[global]
   workgroup = WORKGROUP
   map to guest = bad user

[homes]
   browseable = no
   read only = no

[legacy-archive]
   comment = Imported from hand-written smb.conf
   path = /srv/backups
   valid users = alice
   read only = no
   force group = users
   create mask = 664

[scans]
   path = /srv/backups
   guest ok = yes
   read only = no
   hosts allow = 192.168.1.
`

const mockExports = `# hand-written: no options means read-only (exports(5))
/srv/backups 192.168.1.0/24
`

func (m *MockHost) InspectImportableShares(ctx context.Context, _ domain.SystemConfig, existing []domain.Share) ([]domain.ImportableShare, error) {
	users, _ := m.ListUsers(ctx)
	names := make([]string, 0, len(users))
	for _, u := range users {
		names = append(names, u.Name)
	}
	files := map[string]string{"/etc/samba/smb.conf": mockSMBConf, "/etc/exports": mockExports}
	read := func(p string) ([]byte, error) {
		if t, ok := files[p]; ok {
			return []byte(t), nil
		}
		return nil, fs.ErrNotExist
	}
	noGlob := func(string) ([]string, error) { return nil, nil }
	cfg := domain.SystemConfig{SambaMain: "/etc/samba/smb.conf"}
	return buildImportableShares(readImportSources(cfg, read, noGlob, names), existing), nil
}
