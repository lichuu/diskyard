package migrate

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

const (
	DefaultV1Dir        = store.DefaultV1Dir
	DefaultV1ConfigPath = store.DefaultV1ConfigPath
	DefaultBackupDir    = "/var/lib/diskyard/migration-backup"
	ManifestFileName    = "manifest.json"
)

// Options configures V1 discovery and analysis.
type Options struct {
	V1Dir        string
	ConfigPath   string
	SambaInclude string
	NFSExports   string
	// RcloneSource is V1's rclone config (default: V1's rclone_config, or
	// root's own); RcloneTarget is V2's (default /etc/diskyard/rclone.conf).
	RcloneSource string
	RcloneTarget string
	// EnvTarget is the V2 systemd EnvironmentFile (e.g. /etc/diskyard/diskyard.env).
	// AgentPolicyTarget is the V2 root agent policy file (e.g. /etc/diskyard/agent.json).
	// Left empty, migrate --apply does not write them to /etc/diskyard.
	EnvTarget         string
	AgentPolicyTarget string
}

// ApplyOptions configures applying a V1 migration into a V2 store with rollback backup.
type ApplyOptions struct {
	Options
	Store     *store.Store
	BackupDir string
	DBPath    string
}

// MigrationReport summarizes everything discovered in a V1 installation,
// what will be migrated into V2 SQLite, which secrets can be copied vs require
// re-entry, and explicit compatibility warnings/notes.
type MigrationReport struct {
	V1Dir          string                 `json:"v1Dir"`
	StateDir       string                 `json:"stateDir"`
	Discovered     DiscoveredFiles        `json:"discovered"`
	HostConfigs    HostConfigStatus       `json:"hostConfigs"`
	Settings       SettingsReport         `json:"settings"`
	Shares         []domain.Share         `json:"shares"`
	Jobs           []JobMigration         `json:"jobs"`
	AlertRoutes    []AlertRouteMigration  `json:"alertRoutes"`
	AlertExtras    *AlertExtrasMigration  `json:"alertExtras,omitempty"`
	RemoteMounts   []RemoteMountMigration `json:"remoteMounts"`
	UserLinks      []UserLinkMigration    `json:"userLinks"`
	Credentials    []CredentialReport     `json:"credentials"`
	Warnings       []string               `json:"warnings"`
	CompatNotes    []string               `json:"compatNotes"`
	CloudRemotes   []CloudRemoteMigration `json:"cloudRemotes"`
	Ready          bool                   `json:"ready"`
	BlockingErrors []string               `json:"blockingErrors,omitempty"`

	// plan holds non-serialized secrets/runtime payload used only during Apply.
	plan *migrationPlan
}

// DiscoveredFiles records which V1 files were found on disk.
type DiscoveredFiles struct {
	ConfigPath   string `json:"configPath,omitempty"`
	StatePath    string `json:"statePath,omitempty"`
	SettingsPath string `json:"settingsPath,omitempty"`
	PeoplePath   string `json:"peoplePath,omitempty"`
	RemotesPath  string `json:"remotesPath,omitempty"`
	KeysPath     string `json:"keysPath,omitempty"`
	SecretsDir   string `json:"secretsDir,omitempty"`
}

// HostConfigStatus describes existing Samba/NFS configs on the host.
type HostConfigStatus struct {
	SambaInclude     string   `json:"sambaInclude"`
	SambaExists      bool     `json:"sambaExists"`
	SambaHasShares   bool     `json:"sambaHasShares"`
	SambaShareNames  []string `json:"sambaShareNames,omitempty"`
	NFSExports       string   `json:"nfsExports"`
	NFSExists        bool     `json:"nfsExists"`
	NFSHasExports    bool     `json:"nfsHasExports"`
	NFSExportCount   int      `json:"nfsExportCount,omitempty"`
	UnreadableReason string   `json:"unreadableReason,omitempty"`
}

// SettingsReport summarizes V1 global settings and how they map to V2.
type SettingsReport struct {
	SystemConfig   domain.SystemConfig `json:"systemConfig"`
	Listen         string              `json:"listen,omitempty"`
	TrustedProxies []string            `json:"trustedProxies,omitempty"`
	TLSCert        string              `json:"tlsCert,omitempty"`
	TLSKey         string              `json:"tlsKey,omitempty"`
	SecureCookies  *bool               `json:"secureCookies,omitempty"`
	RcloneConfig   string              `json:"rcloneConfig,omitempty"`
	OIDCConfigured bool                `json:"oidcConfigured"`
	OIDCRedirectV1 string              `json:"oidcRedirectV1,omitempty"`
}

// JobMigration describes one V1 scheduled task mapped to a V2 domain.Job.
type JobMigration struct {
	Source    string     `json:"source"` // config.json | settings.json
	V1Kind    string     `json:"v1Kind"` // backup | backup.verify | snapshot | mirror | replication | maintenance
	Job       domain.Job `json:"job"`
	HasSecret bool       `json:"hasSecret,omitempty"`
	Notes     []string   `json:"notes,omitempty"`
}

// AlertRouteMigration describes one V1 alert webhook/email/heartbeat mapped to V2.
// Endpoint is redacted so secret URLs or tokens are never leaked in report output.
type AlertRouteMigration struct {
	Source           string            `json:"source"` // config.json | settings.json
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Kind             string            `json:"kind"`
	RedactedEndpoint string            `json:"redactedEndpoint"`
	MinLevel         string            `json:"minLevel"`
	Config           map[string]string `json:"config,omitempty"`
	HasSecret        bool              `json:"hasSecret"`
	NeedsReentry     bool              `json:"needsReentry,omitempty"`
	Notes            []string          `json:"notes,omitempty"`
}

// RemoteMountMigration describes one V1 remote mount from remotes.json.
type RemoteMountMigration struct {
	Mount     domain.RemoteMount `json:"mount"`
	HasSecret bool               `json:"hasSecret,omitempty"`
}

// UserLinkMigration describes one V1 SSO user-email link from people.json.
type UserLinkMigration struct {
	ShareUser string `json:"shareUser"`
	Email     string `json:"email"`
}

// CredentialReport tracks every credential/secret discovered in V1 and whether
// it will be copied cleanly into V2 AES-256-GCM secrets or requires re-entry.
type CredentialReport struct {
	Name       string `json:"name"`
	Category   string `json:"category"` // admin_password | oidc | backup | alert | heartbeat | remote_mount | api_key
	Status     string `json:"status"`   // will_copy | reentry_required
	SourceFile string `json:"sourceFile,omitempty"`
	Reason     string `json:"reason"`
}

// ApplyResult summarizes a completed ApplyV1 run.
type ApplyResult struct {
	BackupDir           string           `json:"backupDir"`
	ManifestPath        string           `json:"manifestPath"`
	SharesMigrated      int              `json:"sharesMigrated"`
	JobsMigrated        int              `json:"jobsMigrated"`
	AlertRoutesMigrated int              `json:"alertRoutesMigrated"`
	RemoteMountsAdded   int              `json:"remoteMountsAdded"`
	UserLinksMigrated   int              `json:"userLinksMigrated"`
	SecretsCopied       int              `json:"secretsCopied"`
	CredentialsReentry  int              `json:"credentialsReentry"`
	SharesInitialized   bool             `json:"sharesInitialized"`
	CloudRemotesAdded   int              `json:"cloudRemotesAdded"`
	EnvWritten          string           `json:"envWritten,omitempty"`
	AgentPolicyWritten  string           `json:"agentPolicyWritten,omitempty"`
	AgentPolicyChanged  bool             `json:"agentPolicyChanged"` // backup commands or LVM snapshots turned on in diskyardd's policy
	Report              *MigrationReport `json:"report"`
}

// RollbackManifest records every backed-up file with SHA-256 checksums so
// Rollback can verify integrity before and after restoration.
type RollbackManifest struct {
	Version   int                 `json:"version"`
	CreatedAt string              `json:"createdAt"`
	V1Dir     string              `json:"v1Dir"`
	StateDir  string              `json:"stateDir"`
	Files     []RollbackFileEntry `json:"files"`
}

// RollbackFileEntry describes one file snapshot inside a rollback archive.
type RollbackFileEntry struct {
	Kind          string      `json:"kind"` // v1_config | v1_state | v1_secret | host_samba | host_nfs | v2_db
	OriginalPath  string      `json:"originalPath"`
	BackupRelPath string      `json:"backupRelPath,omitempty"`
	Mode          os.FileMode `json:"mode,omitempty"`
	Existed       bool        `json:"existed"`
	SHA256        string      `json:"sha256,omitempty"`
	Size          int64       `json:"size,omitempty"`
	// UID and GID are the original owner. The database belongs to the
	// unprivileged web user while migrate runs as root, so a restore must hand
	// files back to their owner rather than leave them owned by root.
	UID *int `json:"uid,omitempty"`
	GID *int `json:"gid,omitempty"`
}

// RollbackResult reports what Rollback restored and verified.
type RollbackResult struct {
	BackupDir     string   `json:"backupDir"`
	RestoredFiles []string `json:"restoredFiles"`
	RemovedFiles  []string `json:"removedFiles,omitempty"`
	Verified      bool     `json:"verified"`
}

// migrationPlan carries sensitive runtime values (never serialized to JSON reports).
type migrationPlan struct {
	sysConfig    domain.SystemConfig
	shares       []domain.Share
	jobs         []plannedJob
	alertRoutes  []plannedAlertRoute
	alertExtras  alertExtrasPlan
	remoteMounts []plannedRemoteMount
	userLinks    []UserLinkMigration
	oidcSecret   string
	// extraSecrets are stored as-is, e.g. restic:<repo> for a repository
	// that V2 can browse but has no job for.
	extraSecrets map[string]string
	validator    *jobs.Engine
	// cloud is written outside the database: rclone remotes and backup
	// storage credentials.
	cloud *plannedCloud
	// hostSettings holds diskyard.env and agent.json writes outside SQLite.
	hostSettings *plannedHostSettings
	// agentPolicy is what apply turns on in diskyardd's policy.
	agentPolicy *plannedAgentPolicy
	// usedIDs holds every job and alert route ID handed out, so two V1
	// names that slugify alike ("off site", "off-site") never share an ID
	// and silently overwrite each other on apply.
	usedIDs map[string]bool
}

// uniqueID returns base, or base-2, base-3, ... when base is taken, and
// claims it. The result is deterministic for the same V1 input, so a
// repeated apply upserts the same rows.
func (p *migrationPlan) uniqueID(base string) string {
	if p.usedIDs == nil {
		p.usedIDs = map[string]bool{}
	}
	base = strings.TrimRight(base, "-")
	id := base
	for n := 2; p.usedIDs[id]; n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	p.usedIDs[id] = true
	return id
}

type plannedJob struct {
	job        domain.Job
	secretKey  string
	secretVal  string
	resticRepo string
}

type plannedAlertRoute struct {
	route  domain.AlertRoute
	secret string
}

type plannedRemoteMount struct {
	mount    domain.RemoteMount
	password string
}

// --- V1 JSON formats (matching commit 518df70) ---

type v1Config struct {
	Listen            string                `json:"listen"`
	ShareRoots        []string              `json:"share_roots"`
	StateFile         string                `json:"state_file"`
	SambaInclude      string                `json:"samba_include"`
	SambaMain         string                `json:"samba_main"`
	NFSExports        string                `json:"nfs_exports"`
	AdminPasswordHash string                `json:"admin_password_hash"`
	SecureCookies     *bool                 `json:"secure_cookies"`
	ShareHost         string                `json:"share_host"`
	OIDC              *v1OIDCConfig         `json:"oidc"`
	Backups           []v1BackupConfig      `json:"backups"`
	Maintenance       []v1MaintenanceConfig `json:"maintenance"`
	Snapshots         []v1SnapshotConfig    `json:"snapshots"`
	Mirrors           []v1MirrorConfig      `json:"mirrors"`
	RcloneConfig      string                `json:"rclone_config"`
	Replications      []v1ReplicationConfig `json:"replications"`
	Alerts            *v1AlertConfig        `json:"alerts"`
	Heartbeat         *v1HeartbeatConfig    `json:"heartbeat"`
	MCPAllowChanges   bool                  `json:"mcp_allow_changes"`
	TrustedProxies    []string              `json:"trusted_proxies"`
	PublicURL         string                `json:"public_url"`
	TLSCert           string                `json:"tls_cert"`
	TLSKey            string                `json:"tls_key"`
}

type v1OIDCConfig struct {
	Name             string   `json:"name"`
	Issuer           string   `json:"issuer"`
	ClientID         string   `json:"client_id"`
	ClientSecretFile string   `json:"client_secret_file"`
	RedirectURL      string   `json:"redirect_url"`
	AllowedSubjects  []string `json:"allowed_subjects"`
	AllowedEmails    []string `json:"allowed_emails"`
	AllowedGroups    []string `json:"allowed_groups"`
	ViewerSubjects   []string `json:"viewer_subjects"`
	ViewerEmails     []string `json:"viewer_emails"`
	ViewerGroups     []string `json:"viewer_groups"`
	MemberSubjects   []string `json:"member_subjects"`
	MemberEmails     []string `json:"member_emails"`
	MemberGroups     []string `json:"member_groups"`
	DisablePassword  bool     `json:"disable_password"`
}

type v1State struct {
	Revision int       `json:"revision"`
	Shares   []v1Share `json:"shares"`
}

type v1Share struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Comment string `json:"comment"`
	SMB     v1SMB  `json:"smb"`
	NFS     v1NFS  `json:"nfs"`
}

type v1SMB struct {
	Enabled              bool              `json:"enabled"`
	Browseable           bool              `json:"browseable"`
	Access               string            `json:"access"`
	Users                map[string]string `json:"users"`
	ForceUser            string            `json:"forceUser"`
	ForceGroup           string            `json:"forceGroup"`
	CreateMask           string            `json:"createMask"`
	DirectoryMask        string            `json:"directoryMask"`
	RecycleBin           bool              `json:"recycleBin"`
	TimeMachine          bool              `json:"timeMachine"`
	TimeMachineMaxGB     int               `json:"timeMachineMaxGB"`
	WindowsACLs          bool              `json:"windowsAcls"`
	Audit                bool              `json:"audit"`
	PreviousVersions     bool              `json:"previousVersions"`
	PreviousVersionsFrom string            `json:"previousVersionsFrom"`
	Extra                map[string]string `json:"extra"`
}

type v1NFS struct {
	Enabled         bool          `json:"enabled"`
	Clients         []v1NFSClient `json:"clients"`
	FSID            int           `json:"fsid"`
	BrowseSnapshots bool          `json:"browseSnapshots"`
	SnapshotsFrom   string        `json:"snapshotsFrom"`
}

type v1NFSClient struct {
	Host     string `json:"host"`
	ReadOnly bool   `json:"readOnly"`
	Squash   string `json:"squash"`
	AnonUID  *int   `json:"anonUid"`
	AnonGID  *int   `json:"anonGid"`
	Async    bool   `json:"async"`
}

type v1SettingsDoc struct {
	Version       int                   `json:"version"`
	Alerts        *v1AlertConfig        `json:"alerts"`
	Heartbeat     *v1HeartbeatConfig    `json:"heartbeat"`
	Backups       []v1BackupConfig      `json:"backups"`
	Snapshots     []v1SnapshotConfig    `json:"snapshots"`
	Mirrors       []v1MirrorConfig      `json:"mirrors"`
	MirrorRemotes []json.RawMessage     `json:"mirror_remotes"`
	Replications  []v1ReplicationConfig `json:"replications"`
}

type v1BackupConfig struct {
	Name        string       `json:"name"`
	Kind        string       `json:"kind"`
	Repository  string       `json:"repository"`
	EnvFile     string       `json:"env_file"`
	MaxAgeHours int          `json:"max_age_hours"`
	Namespace   string       `json:"namespace"`
	Host        string       `json:"host"`
	BackupID    string       `json:"backup_id"`
	Job         *v1BackupJob `json:"job"`
}

type v1BackupJob struct {
	Schedule       v1JobSchedule   `json:"schedule"`
	Host           string          `json:"host"`
	Tags           []string        `json:"tags"`
	Sources        []v1JobSource   `json:"sources"`
	ExcludeFile    string          `json:"exclude_file"`
	Excludes       []string        `json:"excludes"`
	LimitUploadKiB int             `json:"limit_upload_kib"`
	Retention      *v1JobRetention `json:"retention"`
	Verify         *v1JobVerify    `json:"verify"`
	Heartbeat      *v1JobHeartbeat `json:"heartbeat"`
	Before         [][]string      `json:"before"`
	After          [][]string      `json:"after"`
}

type v1JobSchedule struct {
	At         string   `json:"at"`
	Days       []string `json:"days"`
	DayOfMonth int      `json:"day_of_month"`
}

type v1JobSource struct {
	Path           string `json:"path"`
	LVMSnapshot    string `json:"lvm_snapshot"`
	Mount          string `json:"mount"`
	MountOptions   string `json:"mount_options"`
	Pull           string `json:"pull"`
	Pick           string `json:"pick"`
	Into           string `json:"into"`
	RequireContent bool   `json:"require_content"`
}

type v1JobRetention struct {
	KeepLast    int    `json:"keep_last"`
	KeepDaily   int    `json:"keep_daily"`
	KeepWeekly  int    `json:"keep_weekly"`
	KeepMonthly int    `json:"keep_monthly"`
	KeepYearly  int    `json:"keep_yearly"`
	PruneOn     string `json:"prune_on"`
	MaxUnused   string `json:"max_unused"`
}

type v1JobVerify struct {
	Schedule       v1JobSchedule `json:"schedule"`
	ReadDataSubset string        `json:"read_data_subset"`
	RestoreSample  bool          `json:"restore_sample"`
	SampleUnder    []string      `json:"sample_under"`
}

type v1JobHeartbeat struct {
	Kind           string `json:"kind"`
	URLEnv         string `json:"url_env"`
	TokenEnv       string `json:"token_env"`
	Endpoint       string `json:"endpoint"`
	VerifyEndpoint string `json:"verify_endpoint"`
	VerifyURLEnv   string `json:"verify_url_env"`
}

type v1SnapshotConfig struct {
	Share      string         `json:"share"`
	Keep       v1SnapshotKeep `json:"keep"`
	At         string         `json:"at"`
	Weekday    string         `json:"weekday"`
	DayOfMonth int            `json:"day_of_month"`
}

type v1SnapshotKeep struct {
	Frequent int `json:"frequent"`
	Hourly   int `json:"hourly"`
	Daily    int `json:"daily"`
	Weekly   int `json:"weekly"`
	Monthly  int `json:"monthly"`
}

type v1MirrorConfig struct {
	Name           string          `json:"name"`
	Source         string          `json:"source"`
	Destination    string          `json:"destination"`
	Mode           string          `json:"mode"`
	Schedule       v1JobSchedule   `json:"schedule"`
	MaxDelete      *int            `json:"max_delete"`
	LimitUploadKiB int             `json:"limit_upload_kib"`
	Excludes       []string        `json:"excludes"`
	EnvFile        string          `json:"env_file"`
	Heartbeat      *v1JobHeartbeat `json:"heartbeat"`
}

type v1ReplicationConfig struct {
	Share    string              `json:"share"`
	Target   v1ReplicationTarget `json:"target"`
	Schedule *v1JobSchedule      `json:"schedule"`
	LimitKiB int                 `json:"limit_kib"`
	Keep     *v1SnapshotKeep     `json:"keep"`
}

type v1ReplicationTarget struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user"`
	Dataset string `json:"dataset"`
	Path    string `json:"path"`
}

type v1MaintenanceConfig struct {
	Pool               string        `json:"pool"`
	Operation          string        `json:"operation"`
	Schedule           v1JobSchedule `json:"schedule"`
	ScrubPercent       *int          `json:"scrub_percent"`
	ScrubOlderThanDays *int          `json:"scrub_older_than_days"`
	MaxDeleted         *int          `json:"max_deleted"`
	MaxUpdated         *int          `json:"max_updated"`
}

type v1AlertConfig struct {
	Webhooks    []v1AlertWebhook `json:"webhooks"`
	Email       *v1AlertEmail    `json:"email"`
	RemindHours *int             `json:"remind_hours"`
}

type v1AlertWebhook struct {
	Name      string `json:"name"`
	URLFile   string `json:"url_file"`
	Format    string `json:"format"`
	TokenFile string `json:"token_file"`
	UserFile  string `json:"user_file"`
	ChatID    string `json:"chat_id"`
	Key       string `json:"key"`
	Tag       string `json:"tag"`
}

type v1AlertEmail struct {
	Host         string   `json:"host"`
	Port         int      `json:"port"`
	From         string   `json:"from"`
	To           []string `json:"to"`
	Username     string   `json:"username"`
	PasswordFile string   `json:"password_file"`
	TLS          string   `json:"tls"`
}

type v1HeartbeatConfig struct {
	Kind            string `json:"kind"`
	URLFile         string `json:"url_file"`
	TokenFile       string `json:"token_file"`
	Endpoint        string `json:"endpoint"`
	IntervalMinutes int    `json:"interval_minutes"`
	FailOnDegraded  bool   `json:"fail_on_degraded"`
}

type v1PeopleDoc struct {
	People []v1PersonLink `json:"people"`
}

type v1PersonLink struct {
	User  string `json:"user"`
	Email string `json:"email"`
}

type v1RemotesDoc struct {
	Version int              `json:"version"`
	Remotes []v1StoredRemote `json:"remotes"`
}

type v1StoredRemote struct {
	Protocol    string `json:"protocol"`
	Server      string `json:"server"`
	Share       string `json:"share"`
	Subfolder   string `json:"subfolder"`
	Export      string `json:"export"`
	MountPoint  string `json:"mountPoint"`
	ReadOnly    bool   `json:"readOnly"`
	AllowExec   bool   `json:"allowExec"`
	OnDemand    bool   `json:"onDemand"`
	Version     string `json:"version"`
	User        string `json:"user"`
	Domain      string `json:"domain"`
	Owner       string `json:"owner"`
	Group       string `json:"group"`
	Credentials string `json:"credentials"`
}

type v1KeysDoc struct {
	Keys []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Role   string `json:"role"`
		Prefix string `json:"prefix"`
	} `json:"keys"`
}

// AnalyzeV1 inspects a V1 directory (and optional host Samba/NFS config files:
// hostFiles[0] = sambaInclude, hostFiles[1] = nfsExports, hostFiles[2] = configPath)
// and builds a complete MigrationReport without modifying any files or DB.
func AnalyzeV1(v1Dir string, hostFiles ...string) (*MigrationReport, error) {
	opts := Options{V1Dir: v1Dir}
	if len(hostFiles) > 0 && hostFiles[0] != "" {
		opts.SambaInclude = hostFiles[0]
	}
	if len(hostFiles) > 1 && hostFiles[1] != "" {
		opts.NFSExports = hostFiles[1]
	}
	if len(hostFiles) > 2 && hostFiles[2] != "" {
		opts.ConfigPath = hostFiles[2]
	}
	return AnalyzeV1WithOptions(opts)
}

// AnalyzeV1WithOptions inspects a V1 installation using explicit options.
func AnalyzeV1WithOptions(opts Options) (*MigrationReport, error) {
	if opts.V1Dir == "" {
		opts.V1Dir = DefaultV1Dir
	}
	v1Dir := filepath.Clean(opts.V1Dir)

	rep := &MigrationReport{
		V1Dir:        v1Dir,
		Shares:       []domain.Share{},
		Jobs:         []JobMigration{},
		AlertRoutes:  []AlertRouteMigration{},
		RemoteMounts: []RemoteMountMigration{},
		UserLinks:    []UserLinkMigration{},
		Credentials:  []CredentialReport{},
		Warnings:     []string{},
		CompatNotes:  []string{},
		Ready:        true,
	}
	plan := &migrationPlan{
		sysConfig:    domain.DefaultConfig(),
		extraSecrets: map[string]string{},
		usedIDs:      map[string]bool{},
		// The engine is used only to validate: its drivers' Validate never
		// touch the store or host.
		validator:   jobs.NewEngine(nil, nil, nil),
		agentPolicy: &plannedAgentPolicy{target: opts.AgentPolicyTarget},
	}
	if plan.agentPolicy.target == "" {
		plan.agentPolicy.target = defaultAgentPolicyPath
	}
	rep.plan = plan

	// 1. Discover config.json
	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		candidate := filepath.Join(v1Dir, "config.json")
		if fileExists(candidate) {
			cfgPath = candidate
		} else if v1Dir == DefaultV1Dir && fileExists(DefaultV1ConfigPath) {
			cfgPath = DefaultV1ConfigPath
		}
	}

	var cfg v1Config
	hasConfig := false
	if cfgPath != "" && fileExists(cfgPath) {
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			return nil, fmt.Errorf("read V1 config %s: %w", cfgPath, err)
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("parse V1 config %s: %w", cfgPath, err)
		}
		hasConfig = true
		rep.Discovered.ConfigPath = cfgPath
	}

	// 2. Discover state.json and stateDir
	statePath := filepath.Join(v1Dir, "state.json")
	if !fileExists(statePath) {
		if cfg.StateFile != "" && fileExists(cfg.StateFile) {
			statePath = cfg.StateFile
		} else if v1Dir == filepath.Dir(DefaultV1ConfigPath) && fileExists(filepath.Join(DefaultV1Dir, "state.json")) {
			statePath = filepath.Join(DefaultV1Dir, "state.json")
		} else {
			statePath = ""
		}
	}
	stateDir := v1Dir
	if statePath != "" {
		rep.Discovered.StatePath = statePath
		stateDir = filepath.Dir(statePath)
	} else if cfg.StateFile != "" && dirExists(filepath.Dir(cfg.StateFile)) && v1Dir == filepath.Dir(DefaultV1ConfigPath) {
		stateDir = filepath.Dir(cfg.StateFile)
	}
	rep.StateDir = stateDir

	findStateFile := func(name string) string {
		if p := filepath.Join(stateDir, name); fileExists(p) {
			return p
		}
		if stateDir != v1Dir {
			if p := filepath.Join(v1Dir, name); fileExists(p) {
				return p
			}
		}
		return ""
	}

	rep.Discovered.SettingsPath = findStateFile("settings.json")
	rep.Discovered.PeoplePath = findStateFile("people.json")
	rep.Discovered.RemotesPath = findStateFile("remotes.json")
	rep.Discovered.KeysPath = findStateFile("keys.json")
	if sd := filepath.Join(stateDir, "secrets"); dirExists(sd) {
		rep.Discovered.SecretsDir = sd
	}

	// 3. Map global settings from config.json
	sysCfg := domain.DefaultConfig()
	if hasConfig {
		if len(cfg.ShareRoots) > 0 {
			sysCfg.ShareRoots = append([]string(nil), cfg.ShareRoots...)
		}
		if cfg.ShareHost != "" {
			sysCfg.ShareHost = cfg.ShareHost
		}
		if cfg.PublicURL != "" {
			sysCfg.PublicURL = cfg.PublicURL
		}
		if cfg.SambaMain != "" {
			sysCfg.SambaMain = cfg.SambaMain
		}
		if cfg.SambaInclude != "" {
			sysCfg.SambaInclude = cfg.SambaInclude
		}
		if cfg.NFSExports != "" {
			sysCfg.NFSExports = cfg.NFSExports
		}
	}
	if opts.SambaInclude != "" {
		sysCfg.SambaInclude = opts.SambaInclude
	}
	if opts.NFSExports != "" {
		sysCfg.NFSExports = opts.NFSExports
	}

	// 4. Inspect host Samba/NFS files
	rep.HostConfigs = inspectHostConfigs(sysCfg.SambaInclude, sysCfg.NFSExports)

	// 5. Inspect V1 admin password, proxies, TLS, listen, OIDC
	if hasConfig {
		rep.Settings.Listen = cfg.Listen
		rep.Settings.TrustedProxies = append([]string(nil), cfg.TrustedProxies...)
		rep.Settings.TLSCert = cfg.TLSCert
		rep.Settings.TLSKey = cfg.TLSKey
		rep.Settings.SecureCookies = cfg.SecureCookies
		rep.Settings.RcloneConfig = cfg.RcloneConfig

		if cfg.AdminPasswordHash != "" {
			rep.Credentials = append(rep.Credentials, CredentialReport{
				Name:       "admin_password",
				Category:   "admin_password",
				Status:     "reentry_required",
				SourceFile: cfgPath,
				Reason:     "V1 uses PBKDF2-SHA256 admin password hashes; V2 requires Argon2id. Run 'diskyard passwd' or set a new admin password on first login.",
			})
			rep.Warnings = append(rep.Warnings, "Admin password cannot be imported from V1 (PBKDF2-SHA256 -> Argon2id); run 'diskyard passwd' after migration.")
		}
		planHostSettings(rep, plan, opts, cfg, sysCfg)
		if cfg.MCPAllowChanges {
			rep.CompatNotes = append(rep.CompatNotes, "V1 mcp_allow_changes=true maps to scoped API keys (scopes: shares:write, storage:write, jobs:run, admin) in V2.")
		}
		if cfg.OIDC != nil {
			rep.Settings.OIDCConfigured = true
			rep.Settings.OIDCRedirectV1 = cfg.OIDC.RedirectURL
			redirectURL := cfg.OIDC.RedirectURL
			if strings.HasSuffix(redirectURL, "/api/oidc/callback") {
				redirectURL = strings.TrimSuffix(redirectURL, "/api/oidc/callback") + "/api/v1/auth/oidc/callback"
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("OIDC callback URL changed from %s to %s; update the redirect URI in your identity provider.", cfg.OIDC.RedirectURL, redirectURL))
			}
			oidcName := cfg.OIDC.Name
			if oidcName == "" {
				oidcName = "SSO"
			}
			// Every V1 rule is carried: V1 admitted only accounts on these lists,
			// and V2 does the same (deny by default, email only when verified).
			o := cfg.OIDC
			sysCfg.OIDC = &domain.OIDCConfig{
				Enabled:         true,
				Name:            oidcName,
				Issuer:          o.Issuer,
				ClientID:        o.ClientID,
				RedirectURL:     redirectURL,
				AdminGroups:     slices.Clone(o.AllowedGroups),
				AdminEmails:     slices.Clone(o.AllowedEmails),
				AdminSubjects:   slices.Clone(o.AllowedSubjects),
				ViewerGroups:    slices.Clone(o.ViewerGroups),
				ViewerEmails:    slices.Clone(o.ViewerEmails),
				ViewerSubjects:  slices.Clone(o.ViewerSubjects),
				MemberGroups:    slices.Clone(o.MemberGroups),
				MemberEmails:    slices.Clone(o.MemberEmails),
				MemberSubjects:  slices.Clone(o.MemberSubjects),
				DisablePassword: o.DisablePassword,
			}
			// The V1 admin password cannot be carried (see admin_password), so
			// after the upgrade only an admin rule can let an admin in.
			if err := sysCfg.OIDC.Validate(false); err != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Single sign-on: %v. diskyard-web refuses to start like this: set a local admin password with 'sudo diskyard passwd' before starting it, or add an admin rule.", err))
			}
			if cfg.OIDC.ClientSecretFile != "" {
				sec, err := readSecretFile(cfg.OIDC.ClientSecretFile)
				if err != nil {
					rep.Credentials = append(rep.Credentials, CredentialReport{
						Name:       "oidc_client_secret",
						Category:   "oidc",
						Status:     "reentry_required",
						SourceFile: cfg.OIDC.ClientSecretFile,
						Reason:     fmt.Sprintf("could not read V1 OIDC client secret file: %v", err),
					})
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("OIDC client secret file %s could not be read; re-enter it in System -> OIDC after migration.", cfg.OIDC.ClientSecretFile))
				} else {
					plan.oidcSecret = sec
					sysCfg.OIDC.HasSecret = true
					rep.Credentials = append(rep.Credentials, CredentialReport{
						Name:       "oidc_client_secret",
						Category:   "oidc",
						Status:     "will_copy",
						SourceFile: cfg.OIDC.ClientSecretFile,
						Reason:     "OIDC client secret will be encrypted into V2 SQLite secrets (oidc_client_secret).",
					})
				}
			}
		}
	}
	plan.sysConfig = sysCfg
	rep.Settings.SystemConfig = sysCfg

	// 6. Parse V1 state.json shares
	sharesByPath := make(map[string]string)
	if statePath != "" {
		raw, err := os.ReadFile(statePath)
		if err != nil {
			return nil, fmt.Errorf("read V1 state %s: %w", statePath, err)
		}
		var st v1State
		if err := json.Unmarshal(raw, &st); err != nil {
			return nil, fmt.Errorf("parse V1 state %s: %w", statePath, err)
		}
		for _, v1sh := range st.Shares {
			converted, notes, err := convertV1Share(v1sh)
			rep.Warnings = append(rep.Warnings, notes...)
			if err != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Skipping invalid V1 share %q: %v", v1sh.Name, err))
				continue
			}
			if !insideRoots(sysCfg.ShareRoots, converted.Path) {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Share %q path %s is outside the share roots (%s); V2 will refuse to serve it until the path or the share roots are changed.", converted.Name, converted.Path, strings.Join(sysCfg.ShareRoots, ", ")))
			}
			rep.Shares = append(rep.Shares, converted)
			plan.shares = append(plan.shares, converted)
			sharesByPath[filepath.Clean(converted.Path)] = converted.Name
		}
	} else if rep.HostConfigs.SambaHasShares || rep.HostConfigs.NFSHasExports {
		rep.Warnings = append(rep.Warnings, "No V1 state.json found, but existing host Samba/NFS share configs were detected; review or use 'diskyard share import' after migration.")
	}

	// 7. Parse V1 settings.json (page-managed backups, snapshots, mirrors, replications, alerts, heartbeat)
	var settings v1SettingsDoc
	if rep.Discovered.SettingsPath != "" {
		raw, err := os.ReadFile(rep.Discovered.SettingsPath)
		if err != nil {
			return nil, fmt.Errorf("read V1 settings %s: %w", rep.Discovered.SettingsPath, err)
		}
		if err := json.Unmarshal(raw, &settings); err != nil {
			return nil, fmt.Errorf("parse V1 settings %s: %w", rep.Discovered.SettingsPath, err)
		}
	}

	// 8. Merge & migrate scheduled jobs (config.json wins by name over settings.json)
	migrateBackups(rep, plan, cfg.Backups, settings.Backups)
	migrateSnapshots(rep, plan, cfg.Snapshots, settings.Snapshots)
	migrateMirrors(rep, plan, cfg.Mirrors, settings.Mirrors, sharesByPath)
	migrateReplications(rep, plan, cfg.Replications, settings.Replications)
	migrateMaintenance(rep, plan, cfg.Maintenance)
	migrateCloudRemotes(rep, plan, opts, cfg, settings)

	// 9. Merge & migrate alert routes & heartbeat (config.json wins whole block)
	if cfg.Alerts != nil {
		migrateAlerts(rep, plan, cfg.Alerts, "config.json")
		if settings.Alerts != nil {
			rep.CompatNotes = append(rep.CompatNotes, "V1 config.json alerts block takes precedence over settings.json alerts (matching V1 behavior).")
		}
	} else if settings.Alerts != nil {
		migrateAlerts(rep, plan, settings.Alerts, "settings.json")
	}
	if cfg.Alerts != nil {
		migrateAlertExtras(rep, plan, cfg.Alerts)
	} else {
		migrateAlertExtras(rep, plan, settings.Alerts)
	}

	if cfg.Heartbeat != nil {
		migrateHeartbeat(rep, plan, cfg.Heartbeat, "config.json")
	} else if settings.Heartbeat != nil {
		migrateHeartbeat(rep, plan, settings.Heartbeat, "settings.json")
	}

	// 10. Parse V1 people.json (SSO user links)
	if rep.Discovered.PeoplePath != "" {
		raw, err := os.ReadFile(rep.Discovered.PeoplePath)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Could not read V1 people.json (%s): %v", rep.Discovered.PeoplePath, err))
		} else {
			var doc v1PeopleDoc
			if err := json.Unmarshal(raw, &doc); err != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Could not parse V1 people.json (%s): %v", rep.Discovered.PeoplePath, err))
			} else {
				for _, link := range doc.People {
					if strings.TrimSpace(link.User) == "" || strings.TrimSpace(link.Email) == "" {
						continue
					}
					ul := UserLinkMigration{ShareUser: strings.TrimSpace(link.User), Email: strings.TrimSpace(link.Email)}
					rep.UserLinks = append(rep.UserLinks, ul)
					plan.userLinks = append(plan.userLinks, ul)
				}
			}
		}
	}

	// 11. Parse V1 remotes.json (remote SMB/NFS mounts)
	if rep.Discovered.RemotesPath != "" {
		migrateRemoteMounts(rep, plan, rep.Discovered.RemotesPath)
	}

	// 12. Check V1 keys.json (API keys require regeneration)
	if rep.Discovered.KeysPath != "" {
		raw, err := os.ReadFile(rep.Discovered.KeysPath)
		if err == nil {
			var kd v1KeysDoc
			if json.Unmarshal(raw, &kd) == nil && len(kd.Keys) > 0 {
				for _, k := range kd.Keys {
					rep.Credentials = append(rep.Credentials, CredentialReport{
						Name:       "api_key:" + k.Name,
						Category:   "api_key",
						Status:     "reentry_required",
						SourceFile: rep.Discovered.KeysPath,
						Reason:     fmt.Sprintf("V1 API key %q (role=%s, prefix=%s) uses V1 dy_ tokens; generate a replacement scoped dky_ key in V2.", k.Name, k.Role, k.Prefix),
					})
				}
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("%d V1 API key(s) in keys.json cannot be imported and must be recreated in V2.", len(kd.Keys)))
			}
		}
	}
	noteAgentPolicy(rep, plan.agentPolicy)

	return rep, nil
}

// ApplyV1 creates a timestamped rollback archive under backupDir containing
// copies of all discovered V1 files, existing host Samba/NFS configs, and the
// V2 SQLite DB (when present), then writes the migrated config, shares, jobs,
// alert routes, remote mounts, user links, and secrets into st and marks
// shares_initialized = "1".
func ApplyV1(ctx context.Context, v1Dir string, st *store.Store, backupDir string) (*ApplyResult, error) {
	return ApplyV1WithOptions(ctx, ApplyOptions{
		Options:   Options{V1Dir: v1Dir},
		Store:     st,
		BackupDir: backupDir,
	})
}

// ApplyV1WithOptions performs V1-to-V2 migration with explicit paths and rollback backup.
func ApplyV1WithOptions(ctx context.Context, opts ApplyOptions) (*ApplyResult, error) {
	if opts.Store == nil {
		return nil, errors.New("store is required for ApplyV1")
	}
	if opts.BackupDir == "" {
		opts.BackupDir = DefaultBackupDir
	}

	report, err := AnalyzeV1WithOptions(opts.Options)
	if err != nil {
		return nil, err
	}
	if !report.Ready {
		return nil, fmt.Errorf("migration blocked: %s", strings.Join(report.BlockingErrors, "; "))
	}

	// 1. Create timestamped rollback archive BEFORE modifying SQLite or host configs.
	archiveDir, manifestPath, err := createRollbackArchive(ctx, report, opts)
	if err != nil {
		return nil, fmt.Errorf("create rollback backup: %w", err)
	}

	res := &ApplyResult{
		BackupDir:    archiveDir,
		ManifestPath: manifestPath,
		Report:       report,
	}

	if err := applyPlan(ctx, opts.Store, report, res); err != nil {
		return nil, fmt.Errorf("%w (V2 database may be partly migrated; undo with: diskyard migrate --rollback %s)", err, archiveDir)
	}

	_ = opts.Store.AppendAudit(ctx, domain.AuditEntry{
		Actor:   "cli:migrate",
		Role:    "admin",
		Action:  "migrate.v1.apply",
		Target:  report.V1Dir,
		Outcome: "ok",
		Detail:  fmt.Sprintf("shares=%d jobs=%d alerts=%d backup=%s", res.SharesMigrated, res.JobsMigrated, res.AlertRoutesMigrated, archiveDir),
	})

	return res, nil
}

// applyPlan writes the analyzed V1 installation into the V2 store.
func applyPlan(ctx context.Context, st *store.Store, report *MigrationReport, res *ApplyResult) error {
	plan := report.plan
	existing, err := st.ListShares(ctx)
	if err != nil {
		return fmt.Errorf("list V2 shares: %w", err)
	}
	for _, sh := range plan.shares {
		for _, e := range existing {
			if strings.EqualFold(e.Name, sh.Name) {
				report.Warnings = append(report.Warnings, fmt.Sprintf("V2 share %q already existed and was replaced by the V1 share of that name.", e.Name))
			}
		}
	}

	// 2. Save unified V2 system config & OIDC secret
	if err := st.SaveConfig(ctx, plan.sysConfig); err != nil {
		return fmt.Errorf("save V2 config: %w", err)
	}
	if plan.oidcSecret != "" {
		if err := st.PutSecret(ctx, auth.OIDCSecretName, []byte(plan.oidcSecret)); err != nil {
			return fmt.Errorf("store OIDC client secret: %w", err)
		}
		res.SecretsCopied++
	}

	// 3. Upsert shares directly into V2 SQLite (also marks shares_initialized = "1")
	for _, sh := range plan.shares {
		if _, err := st.UpsertShareDirect(ctx, sh); err != nil {
			return fmt.Errorf("migrate share %q: %w", sh.Name, err)
		}
		res.SharesMigrated++
	}

	extraNames := make([]string, 0, len(plan.extraSecrets))
	for name := range plan.extraSecrets {
		extraNames = append(extraNames, name)
	}
	sort.Strings(extraNames)
	for _, name := range extraNames {
		if err := st.PutSecret(ctx, name, []byte(plan.extraSecrets[name])); err != nil {
			return fmt.Errorf("store secret %q: %w", name, err)
		}
		res.SecretsCopied++
	}

	// 4. Upsert scheduled jobs & job secrets
	for _, pj := range plan.jobs {
		if err := st.UpsertJob(ctx, pj.job); err != nil {
			return fmt.Errorf("migrate job %q: %w", pj.job.Name, err)
		}
		if pj.secretKey != "" && pj.secretVal != "" {
			if err := st.PutSecret(ctx, pj.secretKey, []byte(pj.secretVal)); err != nil {
				return fmt.Errorf("store secret for job %q: %w", pj.job.Name, err)
			}
			if pj.resticRepo != "" {
				if err := st.PutSecret(ctx, "restic:"+pj.resticRepo, []byte(pj.secretVal)); err != nil {
					return fmt.Errorf("store repository secret for job %q: %w", pj.job.Name, err)
				}
			}
			res.SecretsCopied++
		}
		res.JobsMigrated++
	}

	// 5. Upsert alert routes & secrets
	for _, pa := range plan.alertRoutes {
		if err := st.UpsertAlertRoute(ctx, pa.route, pa.secret); err != nil {
			return fmt.Errorf("migrate alert route %q: %w", pa.route.Name, err)
		}
		if pa.secret != "" {
			res.SecretsCopied++
		}
		res.AlertRoutesMigrated++
	}
	if err := applyAlertExtras(ctx, st, plan); err != nil {
		return err
	}

	// 6. Upsert remote mounts & secrets
	for _, pm := range plan.remoteMounts {
		if err := st.UpsertRemoteMount(ctx, pm.mount); err != nil {
			return fmt.Errorf("migrate remote mount %q: %w", pm.mount.Name, err)
		}
		if pm.password != "" {
			if err := st.PutSecret(ctx, "remote_mount:"+pm.mount.ID, []byte(pm.password)); err != nil {
				return fmt.Errorf("store secret for remote mount %q: %w", pm.mount.Name, err)
			}
			res.SecretsCopied++
		}
		res.RemoteMountsAdded++
	}

	// 7. Upsert SSO user-email links
	for _, ul := range plan.userLinks {
		if err := st.SetUserLink(ctx, ul.ShareUser, ul.Email); err != nil {
			return fmt.Errorf("migrate user link %q -> %q: %w", ul.ShareUser, ul.Email, err)
		}
		res.UserLinksMigrated++
	}

	// 8. rclone remotes V1 jobs use, and backup storage credentials
	if err := applyCloud(ctx, st, plan.cloud, res); err != nil {
		return err
	}

	// 8b. Write migrated diskyard.env and agent.json when needed
	if err := applyHostSettings(plan, res); err != nil {
		return err
	}
	// After the share roots: this turns flags on in the same file.
	if err := applyAgentPolicy(plan.agentPolicy, res); err != nil {
		return err
	}

	// 9. Ensure shares_initialized = "1" even if V1 had 0 shares
	if err := st.MarkSharesInitialized(ctx); err != nil {
		return fmt.Errorf("mark shares initialized: %w", err)
	}
	res.SharesInitialized = true

	for _, c := range report.Credentials {
		if c.Status == "reentry_required" {
			res.CredentialsReentry++
		}
	}

	return nil
}

// Rollback restores all V1 state files, host Samba/NFS configs, and V2 DB
// snapshot recorded in backupDir/manifest.json, verifying SHA-256 checksums
// both before and after writing.
func Rollback(backupDir string) (*RollbackResult, error) {
	if strings.TrimSpace(backupDir) == "" {
		return nil, errors.New("rollback backup directory is required")
	}
	manifestPath := filepath.Join(backupDir, ManifestFileName)
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read rollback manifest %s: %w", manifestPath, err)
	}
	var manifest RollbackManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("parse rollback manifest %s: %w", manifestPath, err)
	}
	if manifest.Version != 1 {
		return nil, fmt.Errorf("unsupported rollback manifest version %d", manifest.Version)
	}

	// Phase 1: Verify every backed-up artifact in the archive BEFORE touching live files.
	// Rollback runs as root and writes or deletes every OriginalPath, so an
	// entry must name a clean absolute path, read its copy from inside the
	// archive, and carry the checksum Apply always records.
	payloads := make(map[string][]byte, len(manifest.Files))
	for _, entry := range manifest.Files {
		if !filepath.IsAbs(entry.OriginalPath) || filepath.Clean(entry.OriginalPath) != entry.OriginalPath {
			return nil, fmt.Errorf("manifest entry has invalid original path %q", entry.OriginalPath)
		}
		if !entry.Existed {
			continue
		}
		if entry.BackupRelPath == "" {
			return nil, fmt.Errorf("manifest entry for %s missing backupRelPath", entry.OriginalPath)
		}
		if !filepath.IsLocal(filepath.FromSlash(entry.BackupRelPath)) {
			return nil, fmt.Errorf("manifest entry for %s has backupRelPath %q outside the archive", entry.OriginalPath, entry.BackupRelPath)
		}
		if entry.SHA256 == "" {
			return nil, fmt.Errorf("manifest entry for %s has no checksum", entry.OriginalPath)
		}
		src := filepath.Join(backupDir, filepath.FromSlash(entry.BackupRelPath))
		data, err := os.ReadFile(src)
		if err != nil {
			return nil, fmt.Errorf("read backup file %s: %w", src, err)
		}
		sum := sha256Hex(data)
		if entry.SHA256 != "" && sum != entry.SHA256 {
			return nil, fmt.Errorf("checksum mismatch for %s in backup archive (want %s, got %s)", entry.OriginalPath, entry.SHA256, sum)
		}
		payloads[entry.OriginalPath] = data
	}

	// Phase 2: Restore every file atomically and verify checksum on disk.
	res := &RollbackResult{
		BackupDir:     backupDir,
		RestoredFiles: []string{},
		RemovedFiles:  []string{},
	}
	for _, entry := range manifest.Files {
		if !entry.Existed {
			if fileExists(entry.OriginalPath) {
				if err := os.Remove(entry.OriginalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf("remove post-migration file %s: %w", entry.OriginalPath, err)
				}
				res.RemovedFiles = append(res.RemovedFiles, entry.OriginalPath)
			}
			if entry.Kind == "v2_db" {
				_ = os.Remove(entry.OriginalPath + "-wal")
				_ = os.Remove(entry.OriginalPath + "-shm")
			}
			continue
		}
		mode := entry.Mode
		if mode == 0 {
			mode = 0o600
		}
		if entry.Kind == "v2_db" {
			// Remove WAL/SHM sidecars so SQLite does not replay post-migration frames.
			_ = os.Remove(entry.OriginalPath + "-wal")
			_ = os.Remove(entry.OriginalPath + "-shm")
		}
		data := payloads[entry.OriginalPath]
		if err := writeAtomic(entry.OriginalPath, data, mode); err != nil {
			return nil, fmt.Errorf("restore %s: %w", entry.OriginalPath, err)
		}
		// Only root can give a file away; anyone else restores their own files.
		if entry.UID != nil && entry.GID != nil {
			if err := os.Chown(entry.OriginalPath, *entry.UID, *entry.GID); err != nil && os.Geteuid() == 0 {
				return nil, fmt.Errorf("restore owner of %s: %w", entry.OriginalPath, err)
			}
		}
		// Verify restored bytes on disk.
		got, err := os.ReadFile(entry.OriginalPath)
		if err != nil {
			return nil, fmt.Errorf("verify restored file %s: %w", entry.OriginalPath, err)
		}
		if entry.SHA256 != "" && sha256Hex(got) != entry.SHA256 {
			return nil, fmt.Errorf("verification failed after restoring %s", entry.OriginalPath)
		}
		res.RestoredFiles = append(res.RestoredFiles, entry.OriginalPath)
	}
	res.Verified = true
	return res, nil
}

func createRollbackArchive(ctx context.Context, rep *MigrationReport, opts ApplyOptions) (string, string, error) {
	if err := os.MkdirAll(opts.BackupDir, 0o700); err != nil {
		return "", "", fmt.Errorf("create backup root %s: %w", opts.BackupDir, err)
	}
	stamp := time.Now().UTC().Format("20060102-150405.000")
	archiveDir := filepath.Join(opts.BackupDir, "v1-backup-"+stamp)
	filesDir := filepath.Join(archiveDir, "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return "", "", fmt.Errorf("create archive dir %s: %w", archiveDir, err)
	}

	manifest := RollbackManifest{
		Version:   1,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		V1Dir:     rep.V1Dir,
		StateDir:  rep.StateDir,
		Files:     []RollbackFileEntry{},
	}
	seen := make(map[string]bool)
	seq := 0

	addFile := func(kind, origPath string, recordIfMissing bool) error {
		if origPath == "" {
			return nil
		}
		clean := filepath.Clean(origPath)
		if seen[clean] {
			return nil
		}
		seen[clean] = true

		fi, err := os.Stat(clean)
		if errors.Is(err, os.ErrNotExist) {
			if recordIfMissing {
				manifest.Files = append(manifest.Files, RollbackFileEntry{
					Kind:         kind,
					OriginalPath: clean,
					Existed:      false,
				})
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("stat %s: %w", clean, err)
		}
		if fi.IsDir() {
			return nil
		}
		data, err := os.ReadFile(clean)
		if err != nil {
			return fmt.Errorf("read %s for backup: %w", clean, err)
		}
		seq++
		rel := filepath.ToSlash(filepath.Join("files", fmt.Sprintf("%03d_%s", seq, filepath.Base(clean))))
		dst := filepath.Join(archiveDir, filepath.FromSlash(rel))
		if err := writeAtomic(dst, data, 0o600); err != nil {
			return fmt.Errorf("write backup copy %s: %w", dst, err)
		}
		uid, gid := fileOwner(fi)
		manifest.Files = append(manifest.Files, RollbackFileEntry{
			Kind:          kind,
			OriginalPath:  clean,
			BackupRelPath: rel,
			Mode:          fi.Mode().Perm(),
			Existed:       true,
			SHA256:        sha256Hex(data),
			Size:          int64(len(data)),
			UID:           uid,
			GID:           gid,
		})
		return nil
	}

	// Backup all discovered V1 files
	if err := addFile("v1_config", rep.Discovered.ConfigPath, false); err != nil {
		return "", "", err
	}
	if err := addFile("v1_state", rep.Discovered.StatePath, false); err != nil {
		return "", "", err
	}
	if err := addFile("v1_state", rep.Discovered.SettingsPath, false); err != nil {
		return "", "", err
	}
	if err := addFile("v1_state", rep.Discovered.PeoplePath, false); err != nil {
		return "", "", err
	}
	if err := addFile("v1_state", rep.Discovered.RemotesPath, false); err != nil {
		return "", "", err
	}
	if err := addFile("v1_state", rep.Discovered.KeysPath, false); err != nil {
		return "", "", err
	}

	// Backup V1 secrets directory if present
	if rep.Discovered.SecretsDir != "" {
		entries, err := os.ReadDir(rep.Discovered.SecretsDir)
		if err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				if err := addFile("v1_secret", filepath.Join(rep.Discovered.SecretsDir, e.Name()), false); err != nil {
					return "", "", err
				}
			}
		}
	}

	// Backup host managed Samba & NFS configs (record even if absent so rollback removes newly created files)
	if err := addFile("host_samba", rep.HostConfigs.SambaInclude, true); err != nil {
		return "", "", err
	}
	if err := addFile("host_nfs", rep.HostConfigs.NFSExports, true); err != nil {
		return "", "", err
	}
	if pc := rep.plan.cloud; pc.writesRclone() {
		if err := addFile("host_rclone", pc.target, true); err != nil {
			return "", "", err
		}
	}
	policySaved := false
	if ps := rep.plan.hostSettings; ps.writesEnv() {
		if err := addFile("host_env", ps.envTarget, true); err != nil {
			return "", "", err
		}
	}
	if ps := rep.plan.hostSettings; ps.writesAgentPolicy() {
		policySaved = true
		if err := addFile("host_agent_policy", ps.agentPolicyTarget, true); err != nil {
			return "", "", err
		}
	}
	if ap := rep.plan.agentPolicy; ap.writes() && !policySaved {
		if err := addFile("host_agent_policy", ap.target, true); err != nil {
			return "", "", err
		}
	}

	// Backup V2 SQLite DB if path is known and on disk
	if opts.DBPath != "" && opts.DBPath != ":memory:" {
		cleanDB := filepath.Clean(opts.DBPath)
		if fileExists(cleanDB) {
			seq++
			rel := filepath.ToSlash(filepath.Join("files", fmt.Sprintf("%03d_%s", seq, filepath.Base(cleanDB))))
			dst := filepath.Join(archiveDir, filepath.FromSlash(rel))
			if err := opts.Store.BackupTo(ctx, dst); err != nil {
				// Fallback to direct file copy if VACUUM INTO fails.
				if err := addFile("v2_db", cleanDB, true); err != nil {
					return "", "", err
				}
			} else {
				data, err := os.ReadFile(dst)
				if err != nil {
					return "", "", err
				}
				mode := os.FileMode(0o600)
				var uid, gid *int
				if fi, err := os.Stat(cleanDB); err == nil {
					mode = fi.Mode().Perm()
					uid, gid = fileOwner(fi)
				}
				manifest.Files = append(manifest.Files, RollbackFileEntry{
					Kind:          "v2_db",
					OriginalPath:  cleanDB,
					BackupRelPath: rel,
					Mode:          mode,
					Existed:       true,
					SHA256:        sha256Hex(data),
					Size:          int64(len(data)),
					UID:           uid,
					GID:           gid,
				})
			}
		} else {
			manifest.Files = append(manifest.Files, RollbackFileEntry{
				Kind:         "v2_db",
				OriginalPath: cleanDB,
				Existed:      false,
			})
		}
	}

	manifestPath := filepath.Join(archiveDir, ManifestFileName)
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := writeAtomic(manifestPath, append(raw, '\n'), 0o600); err != nil {
		return "", "", fmt.Errorf("write rollback manifest: %w", err)
	}
	return archiveDir, manifestPath, nil
}

// --- Conversion helpers ---

func inspectHostConfigs(sambaInclude, nfsExports string) HostConfigStatus {
	st := HostConfigStatus{
		SambaInclude: sambaInclude,
		NFSExports:   nfsExports,
	}
	if sambaInclude != "" {
		if raw, err := os.ReadFile(sambaInclude); err == nil {
			st.SambaExists = true
			st.SambaShareNames = store.ParseSambaShareNames(string(raw))
			st.SambaHasShares = len(st.SambaShareNames) > 0
		} else if !errors.Is(err, os.ErrNotExist) {
			st.SambaExists = true
			st.UnreadableReason = err.Error()
		}
	}
	if nfsExports != "" {
		if raw, err := os.ReadFile(nfsExports); err == nil {
			st.NFSExists = true
			st.NFSExportCount = store.CountNFSExportLines(string(raw))
			st.NFSHasExports = st.NFSExportCount > 0
		} else if !errors.Is(err, os.ErrNotExist) {
			st.NFSExists = true
			if st.UnreadableReason == "" {
				st.UnreadableReason = err.Error()
			}
		}
	}
	return st
}

func convertV1Share(v1 v1Share) (domain.Share, []string, error) {
	var notes []string
	sh := domain.Share{
		Name:    v1.Name,
		Path:    filepath.Clean(v1.Path),
		Comment: v1.Comment,
		SMB: domain.SMBConfig{
			Enabled:          v1.SMB.Enabled,
			Browseable:       v1.SMB.Browseable,
			Access:           v1.SMB.Access,
			Users:            v1.SMB.Users,
			ForceUser:        v1.SMB.ForceUser,
			ForceGroup:       v1.SMB.ForceGroup,
			CreateMask:       v1.SMB.CreateMask,
			DirectoryMask:    v1.SMB.DirectoryMask,
			RecycleBin:       v1.SMB.RecycleBin,
			TimeMachine:      v1.SMB.TimeMachine,
			TimeMachineMaxGB: v1.SMB.TimeMachineMaxGB,
			WindowsACLs:      v1.SMB.WindowsACLs,
			Audit:            v1.SMB.Audit,
		},
		NFS: domain.NFSConfig{
			Enabled: v1.NFS.Enabled,
			FSID:    v1.NFS.FSID,
		},
	}
	// V1's extra options: the ones that decide who gets in (invalid users,
	// hosts allow and deny, veto files, the force modes) are share fields in
	// V2, the rest stay extra options. A restriction that can't be carried
	// over stops the share's migration rather than letting someone back in.
	extraNames := make([]string, 0, len(v1.SMB.Extra))
	for k := range v1.SMB.Extra {
		extraNames = append(extraNames, k)
	}
	sort.Strings(extraNames)
	for _, k := range extraNames {
		if err := sh.SMB.ApplySMBOption(k, v1.SMB.Extra[k]); err != nil {
			switch domain.CanonicalSMBOptionName(k) {
			case "invalid users", "hosts allow", "hosts deny", "veto files":
				return domain.Share{}, notes, fmt.Errorf("share %q: its Samba option %q can't be carried over: %w", v1.Name, k, err)
			}
			notes = append(notes, fmt.Sprintf("Share %q: dropped Samba extra option %q (%v).", v1.Name, k, err))
		}
	}
	if v1.SMB.PreviousVersions {
		sh.SMB.PreviousVersions = true
		sh.SMB.PreviousVersionsBackend = v1.SMB.PreviousVersionsFrom
		notes = append(notes, fmt.Sprintf("Share %q keeps Windows Previous Versions. V1 snapshot names use a different date format and will not appear in Windows. Existing snapshots are left in place.", v1.Name))
	}
	if v1.NFS.BrowseSnapshots {
		notes = append(notes, fmt.Sprintf("Share %q had V1 NFS browseSnapshots (%s) enabled; verify snapshot visibility over NFS after upgrade.", v1.Name, v1.NFS.SnapshotsFrom))
	}
	for _, c := range v1.NFS.Clients {
		squash := c.Squash
		if squash == "" {
			squash = domain.SquashRoot
		}
		sh.NFS.Clients = append(sh.NFS.Clients, domain.NFSClient{
			Host:     c.Host,
			ReadOnly: c.ReadOnly,
			Squash:   squash,
			AnonUID:  c.AnonUID,
			AnonGID:  c.AnonGID,
			Async:    c.Async,
		})
	}
	// If any extra Samba key fails V2 validation, drop only the offending keys with a warning.
	if err := sh.Validate(); err != nil && len(sh.SMB.Extra) > 0 {
		validExtra := make(map[string]string)
		for k, val := range sh.SMB.Extra {
			testShare := sh
			testShare.SMB.Extra = map[string]string{k: val}
			if testShare.Validate() == nil {
				validExtra[k] = val
			} else {
				notes = append(notes, fmt.Sprintf("Share %q: dropped incompatible Samba extra option %q during migration.", v1.Name, k))
			}
		}
		sh.SMB.Extra = validExtra
	}
	if err := sh.Validate(); err != nil {
		return domain.Share{}, notes, err
	}
	return sh, notes, nil
}

func migrateBackups(rep *MigrationReport, plan *migrationPlan, cfgList, pageList []v1BackupConfig) {
	type sourced struct {
		cfg    v1BackupConfig
		source string
	}
	seen := make(map[string]bool)
	var merged []sourced
	for _, b := range cfgList {
		key := strings.ToLower(b.Name)
		if seen[key] {
			continue
		}
		seen[key] = true
		merged = append(merged, sourced{cfg: b, source: "config.json"})
	}
	for _, b := range pageList {
		key := strings.ToLower(b.Name)
		if seen[key] {
			rep.CompatNotes = append(rep.CompatNotes, fmt.Sprintf("Backup %q exists in both config.json and settings.json; config.json entry wins.", b.Name))
			continue
		}
		seen[key] = true
		merged = append(merged, sourced{cfg: b, source: "settings.json"})
	}

	for _, item := range merged {
		b := item.cfg
		envKey := map[string]string{
			"restic": "RESTIC_PASSWORD",
			"borg":   "BORG_PASSPHRASE",
			"kopia":  "KOPIA_PASSWORD",
			"pbs":    "PBS_PASSWORD",
		}[b.Kind]
		credName := "backup:" + b.Name
		password := ""
		passwordMissing := false
		if b.EnvFile != "" && envKey != "" {
			pw, err := envPassword(b.EnvFile, envKey)
			switch {
			case err != nil:
				passwordMissing = true
				rep.Credentials = append(rep.Credentials, CredentialReport{
					Name: credName, Category: "backup", Status: "reentry_required", SourceFile: b.EnvFile,
					Reason: fmt.Sprintf("could not read %s from env_file: %v", envKey, err),
				})
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: %s could not be read from %s; re-enter the repository password in V2.", b.Name, envKey, b.EnvFile))
			case pw == "":
				passwordMissing = true
				rep.Credentials = append(rep.Credentials, CredentialReport{
					Name: credName, Category: "backup", Status: "reentry_required", SourceFile: b.EnvFile,
					Reason: fmt.Sprintf("%s (or %s_FILE) was not found in env_file; re-enter the repository password in V2.", envKey, envKey),
				})
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: %s (or %s_FILE) was not found in %s; re-enter the repository password in V2.", b.Name, envKey, envKey, b.EnvFile))
			default:
				password = pw
			}
			migrateBackupCredentials(rep, plan, b, envKey)
		}

		if b.Kind == "restic" && b.Job != nil {
			if b.Job.Verify != nil {
				migrateVerify(rep, plan, item.source, b, password, envKey, passwordMissing)
			}
			if h := b.Job.Heartbeat; h != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 per-run %s heartbeat is not sent by V2 backup.restic; a failed or overdue run raises a V2 alert instead, so point the monitor at V2's heartbeat route.", b.Name, h.Kind))
			}
			jobID := plan.uniqueID("v1-backup-" + slugify(b.Name))
			var paths []string
			var notes []string
			var reviewReasons []string
			var droppedPulls []string
			var lvmSources []domain.LVMSnapshotSource
			var requireContentPaths []string
			var invalidSources []string
			for idx, src := range b.Job.Sources {
				rawPath := strings.TrimSpace(src.Path)
				rawLVM := strings.TrimSpace(src.LVMSnapshot)
				rawPull := strings.TrimSpace(src.Pull)
				kinds := 0
				if rawPath != "" {
					kinds++
				}
				if rawLVM != "" {
					kinds++
				}
				if rawPull != "" {
					kinds++
				}
				switch {
				case kinds == 0:
					invalidSources = append(invalidSources, fmt.Sprintf("sources[%d] (empty source)", idx))
					notes = append(notes, fmt.Sprintf("V1 source entry #%d has no path, lvm_snapshot, or pull target and was skipped.", idx+1))
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 source entry #%d is empty (missing path, lvm_snapshot, or pull) and was skipped.", b.Name, idx+1))
				case kinds > 1:
					invalidSources = append(invalidSources, fmt.Sprintf("sources[%d] (ambiguous source)", idx))
					notes = append(notes, fmt.Sprintf("V1 source entry #%d specifies multiple source kinds (path/lvm_snapshot/pull) and was skipped.", idx+1))
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 source entry #%d specifies multiple source kinds and was skipped.", b.Name, idx+1))
				case rawPath != "":
					clean := filepath.Clean(rawPath)
					if err := domain.ValidateAbsPath(clean); err != nil {
						invalidSources = append(invalidSources, fmt.Sprintf("%q (%v)", rawPath, err))
						notes = append(notes, fmt.Sprintf("V1 path source %q is not a valid absolute path (%v) and was skipped.", rawPath, err))
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 path source %q is not a valid absolute path (%v) and was skipped.", b.Name, rawPath, err))
						continue
					}
					paths = append(paths, clean)
					if src.RequireContent {
						requireContentPaths = append(requireContentPaths, clean)
					}
				case rawLVM != "":
					ls := v1LVMSource(src)
					if err := domain.ValidateLVMSnapshotSources([]domain.LVMSnapshotSource{ls}, nil); err != nil {
						invalidSources = append(invalidSources, fmt.Sprintf("%q (%v)", rawLVM, err))
						notes = append(notes, fmt.Sprintf("V1 LVM snapshot source %q cannot be taken over (%v) and was skipped.", rawLVM, err))
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 LVM snapshot source %q cannot be taken over (%v) and was skipped.", b.Name, rawLVM, err))
						continue
					}
					lvmSources = append(lvmSources, ls)
					if ls.Mount == "" {
						notes = append(notes, fmt.Sprintf("The snapshot of %s is now mounted on %s, a folder only root can change, instead of V1's folder below its state directory; the first V2 run reads the volume in full (nothing already in the repository is uploaded again).", rawLVM, domain.LVMSnapshotMountDir(jobID, ls)))
					}
					if src.RequireContent {
						requireContentPaths = append(requireContentPaths, rawLVM)
					}
				case rawPull != "":
					droppedPulls = append(droppedPulls, rawPull)
					notes = append(notes, fmt.Sprintf("V1 SSH pull source %q is not run before V2 backup.restic.", rawPull))
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 SSH pull source %q is not migrated; create a V2 SSH pull backup job (backup.pull.ssh) into a folder under the share roots and add that folder to this backup.", b.Name, rawPull))
				}
			}
			if len(lvmSources) > 0 {
				if err := domain.ValidateLVMSnapshotSources(lvmSources, paths); err != nil {
					reason := fmt.Sprintf("V1 LVM snapshot sources cannot be taken over together (%v) and were omitted; fix them before enabling.", err)
					reviewReasons = append(reviewReasons, reason)
					notes = append(notes, "Left disabled: "+reason)
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because %s", b.Name, reason))
					lvmSources = nil
				}
			}
			if len(paths) == 0 && len(lvmSources) == 0 {
				if len(b.Job.Before) > 0 || len(b.Job.After) > 0 {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 before/after hooks are not automatically migrated into V2 jobs.", b.Name))
				}
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q has no runnable host path or LVM sources; skipping backup.restic job creation.", b.Name))
				continue
			}

			if len(droppedPulls) > 0 {
				reason := fmt.Sprintf("V1 SSH pull source(s) %s were omitted because V2 backup.restic does not run SSH pulls; create a V2 backup.pull.ssh job into a share folder and add that folder to this backup.", strings.Join(droppedPulls, ", "))
				reviewReasons = append(reviewReasons, reason)
				notes = append(notes, "Left disabled: "+reason)
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because %s", b.Name, reason))
			}
			if len(invalidSources) > 0 {
				reason := fmt.Sprintf("V1 source(s) %s could not be migrated and were omitted; verify the backup paths before enabling.", strings.Join(invalidSources, ", "))
				reviewReasons = append(reviewReasons, reason)
				notes = append(notes, "Left disabled: "+reason)
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because %s", b.Name, reason))
			}
			if len(requireContentPaths) > 0 {
				reason := fmt.Sprintf("V1 require_content on %s is not unconditionally enforced on V2's first run (V2's source guard refuses an empty folder only after a successful V2 run has seen data in it); verify each source is mounted and non-empty before enabling.", strings.Join(requireContentPaths, ", "))
				reviewReasons = append(reviewReasons, reason)
				notes = append(notes, "Left disabled: "+reason)
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because %s", b.Name, reason))
			}
			var before, after [][]string
			if len(b.Job.Before) > 0 || len(b.Job.After) > 0 {
				if err := domain.ValidateBackupHooks(b.Job.Before, b.Job.After); err != nil {
					reason := fmt.Sprintf("V1 before/after commands cannot be taken over (%v) and were omitted; set them again before enabling.", err)
					reviewReasons = append(reviewReasons, reason)
					notes = append(notes, "Left disabled: "+reason)
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because %s", b.Name, reason))
				} else {
					before, after = v1Hooks(b.Name, b.Job.Before), v1Hooks(b.Name, b.Job.After)
					notes = append(notes, fmt.Sprintf("Commands before and after the backup run as root as in V1, each started through /usr/bin/env with DISKYARD_BACKUP=%s.", b.Name))
				}
			}
			if b.Job.ExcludeFile != "" || len(b.Job.Excludes) > 0 {
				reason := "V1 backup exclude patterns/exclude_file are not applied by V2 backup.restic; running it as-is would back up excluded files."
				reviewReasons = append(reviewReasons, reason)
				notes = append(notes, "Left disabled: V1 backup exclude patterns/exclude_file are not applied by V2 backup.restic; review before enabling.")
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because V1 exclude patterns/exclude_file are not applied by V2 backup.restic; running it as-is would back up excluded files. Review before enabling.", b.Name))
			}

			specMap := map[string]any{
				"repo": b.Repository,
			}
			if len(paths) > 0 {
				specMap["paths"] = paths
			}
			if len(lvmSources) > 0 {
				specMap["lvmSnapshots"] = lvmSources
			}
			if len(before) > 0 {
				specMap["before"] = before
			}
			if len(after) > 0 {
				specMap["after"] = after
			}
			if r := b.Job.Retention; r != nil {
				if r.KeepDaily > 0 {
					specMap["keepDaily"] = r.KeepDaily
				}
				if r.KeepWeekly > 0 {
					specMap["keepWeekly"] = r.KeepWeekly
				}
				if r.KeepLast > 0 || r.KeepMonthly > 0 || r.KeepYearly > 0 {
					reason := "V2 backup.restic keeps only daily and weekly snapshots; V1 keep_last/keep_monthly/keep_yearly were dropped and pruning could delete snapshots."
					reviewReasons = append(reviewReasons, reason)
					notes = append(notes, "Left disabled: V2 backup.restic keeps only daily and weekly snapshots; V1 keep_last/keep_monthly/keep_yearly were dropped. Review retention before enabling.")
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because V2 keeps only daily and weekly restic snapshots (V1 keep_last/keep_monthly/keep_yearly were dropped and pruning could delete snapshots); review retention before enabling.", b.Name))
				}
				pruneOn := strings.TrimSpace(r.PruneOn)
				maxUnused := strings.TrimSpace(r.MaxUnused)
				if r.KeepDaily > 0 || r.KeepWeekly > 0 {
					// V1 forgot snapshots after every backup and only reclaimed
					// space on prune_on. V2 reclaims space on every run. The same
					// snapshots survive either way, so the job stays enabled.
					if !strings.EqualFold(pruneOn, "daily") || maxUnused != "" {
						notes = append(notes, "V2 frees repository space after every backup; V1's prune_on and max_unused are not used. The same snapshots are kept.")
					}
				} else if r.KeepLast == 0 && r.KeepMonthly == 0 && r.KeepYearly == 0 {
					reason := "V1 retention block has no keep counts; review retention settings before enabling."
					reviewReasons = append(reviewReasons, reason)
					notes = append(notes, "Left disabled: "+reason)
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because %s", b.Name, reason))
				}
			}
			if passwordMissing {
				reason := fmt.Sprintf("V1 repository password (%s) could not be read from env_file %s; re-enter the repository password in V2 before enabling.", envKey, b.EnvFile)
				reviewReasons = append(reviewReasons, reason)
				notes = append(notes, "Left disabled: "+reason)
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because %s", b.Name, reason))
			}

			secretKey := ""
			if password != "" {
				secretKey = "job:" + jobID + ":secret"
				specMap["secretName"] = secretKey
			}
			enabled := len(reviewReasons) == 0
			if !enabled {
				specMap["migrationReview"] = strings.Join(reviewReasons, " ")
			}
			specRaw, _ := json.Marshal(specMap)
			j := domain.Job{
				ID:       jobID,
				Name:     fmt.Sprintf("Backup %s (restic)", b.Name),
				Kind:     "backup.restic",
				Schedule: v1ScheduleToCron(b.Job.Schedule),
				Enabled:  enabled,
				Spec:     specRaw,
			}
			kept := addJob(rep, plan,
				JobMigration{Source: item.source, V1Kind: "backup", Job: j, HasSecret: password != "", Notes: notes},
				plannedJob{job: j, secretKey: secretKey, secretVal: password, resticRepo: b.Repository},
			)
			if kept && password != "" {
				recordSecretCopy(rep, credName, "backup", b.EnvFile, envKey+" will be encrypted into V2 SQLite secrets.")
			}
			if kept && len(before)+len(after) > 0 {
				plan.agentPolicy.hooks = true
				plan.agentPolicy.hookJobs = append(plan.agentPolicy.hookJobs, j.Name)
			}
			if kept && len(lvmSources) > 0 {
				plan.agentPolicy.lvm = true
				plan.agentPolicy.lvmJobs = append(plan.agentPolicy.lvmJobs, j.Name)
			}
			continue
		}

		if envKey == "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q uses unsupported kind %q; not migrated.", b.Name, b.Kind))
			continue
		}

		// Watched backup (restic, borg, kopia, pbs): V1 only checked that the
		// newest snapshot is fresh, which is what V2 backup.watch does.
		jobID := plan.uniqueID("v1-watch-" + slugify(b.Name))
		maxAge := b.MaxAgeHours
		if maxAge <= 0 {
			maxAge = 36
		}
		specMap := map[string]any{
			"tool":        b.Kind,
			"repo":        b.Repository,
			"maxAgeHours": maxAge,
		}
		if b.Host != "" {
			specMap["host"] = b.Host
		}
		if b.Namespace != "" {
			specMap["namespace"] = b.Namespace
		}
		if b.BackupID != "" {
			specMap["backupId"] = b.BackupID
		}
		var watchNotes []string
		watchEnabled := true
		if passwordMissing {
			watchEnabled = false
			reason := fmt.Sprintf("V1 repository password (%s) could not be read from env_file %s; re-enter the repository password in V2 before enabling.", envKey, b.EnvFile)
			specMap["migrationReview"] = reason
			watchNotes = append(watchNotes, "Left disabled: "+reason)
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: left disabled because %s", b.Name, reason))
		}
		secretKey := ""
		if password != "" {
			secretKey = "job:" + jobID + ":secret"
			specMap["secretName"] = secretKey
		}
		specRaw, _ := json.Marshal(specMap)
		j := domain.Job{
			ID:       jobID,
			Name:     fmt.Sprintf("Watch %s (%s)", b.Name, b.Kind),
			Kind:     "backup.watch",
			Schedule: "0 */6 * * *",
			Enabled:  watchEnabled,
			Spec:     specRaw,
		}
		resticRepo := ""
		if b.Kind == "restic" {
			// Also stored as restic:<repo> so V2 Backups can browse it.
			resticRepo = b.Repository
		}
		if addJob(rep, plan,
			JobMigration{Source: item.source, V1Kind: "backup", Job: j, HasSecret: password != "", Notes: watchNotes},
			plannedJob{job: j, secretKey: secretKey, secretVal: password, resticRepo: resticRepo},
		) && password != "" {
			recordSecretCopy(rep, credName, "backup", b.EnvFile, envKey+" will be encrypted into V2 SQLite secrets.")
		}
	}
}

// addJob records a V1 task as a V2 job only if V2 would accept it: a known
// kind, a spec its driver validates, and a schedule cron parses. Anything else
// becomes a warning, so apply never stores a job that fails on every run.
// It reports whether the job was kept.
//
// The real job is pj.job; jm.Job is what the report shows, which may hold a
// redacted spec (a secret ping URL).
func addJob(rep *MigrationReport, plan *migrationPlan, jm JobMigration, pj plannedJob) bool {
	if err := plan.validator.ValidateJob(pj.job); err != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 %s task %q cannot run in V2 (%v); not migrated, recreate it in V2.", jm.V1Kind, pj.job.Name, err))
		return false
	}
	for _, other := range plan.jobs {
		if other.job.ID == pj.job.ID {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 %s task %q maps to V2 job ID %s, which another V1 task already uses; not migrated, recreate it in V2.", jm.V1Kind, pj.job.Name, pj.job.ID))
			return false
		}
	}
	if !jm.Job.Enabled || !pj.job.Enabled {
		jm.Job.Enabled = false
		pj.job.Enabled = false
	}
	rep.Jobs = append(rep.Jobs, jm)
	plan.jobs = append(plan.jobs, pj)
	return true
}

// migrateVerify maps a V1 restic job's scheduled verify (restic check, an
// optional --read-data-subset and a test restore of a random file) onto a
// V2 backup.verify job for the same repository.
func migrateVerify(rep *MigrationReport, plan *migrationPlan, source string, b v1BackupConfig, password, envKey string, passwordMissing bool) {
	v := b.Job.Verify
	jobID := plan.uniqueID("v1-verify-" + slugify(b.Name))
	restore := v.RestoreSample
	specMap := map[string]any{
		"repo":             b.Repository,
		"verifyRandomFile": restore,
	}
	reportSpec := map[string]any{}
	var notes []string
	enabled := true
	if passwordMissing {
		enabled = false
		reason := fmt.Sprintf("V1 repository password (%s) could not be read from env_file %s; re-enter the repository password in V2 before enabling.", envKey, b.EnvFile)
		specMap["migrationReview"] = reason
		notes = append(notes, "Left disabled: "+reason)
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q verify: left disabled because %s", b.Name, reason))
	}
	if subset := strings.TrimSpace(v.ReadDataSubset); subset != "" {
		probe, _ := json.Marshal(map[string]any{"repo": "probe", "readDataSubset": subset})
		if err := plan.validator.ValidateJob(domain.Job{Kind: "backup.verify", Spec: probe}); err != nil {
			notes = append(notes, fmt.Sprintf("V1 read_data_subset %q is not accepted by V2 and was dropped; the check reads no pack data.", subset))
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 verify read_data_subset %q is not valid in V2; the V2 verify runs a plain restic check.", b.Name, subset))
		} else {
			specMap["readDataSubset"] = subset
		}
	}
	if restore && len(v.SampleUnder) > 0 {
		notes = append(notes, "V2 picks the sample file from the whole latest snapshot; V1 sample_under was dropped.")
	}
	if h := b.Job.Heartbeat; h != nil && h.VerifyURLEnv != "" {
		if h.Kind == "healthchecks" && b.EnvFile != "" {
			// V2 posts to pingUrl and to pingUrl/fail, which is the
			// Healthchecks.io protocol V1 used for this kind.
			vars, err := parseEnvFile(b.EnvFile)
			if u := vars[h.VerifyURLEnv]; err == nil && u != "" {
				specMap["pingUrl"] = u
				reportSpec["pingUrl"] = redactURL(u)
				recordSecretCopy(rep, "backup:"+b.Name+":verify-heartbeat", "heartbeat", b.EnvFile, h.VerifyURLEnv+" will be stored as the V2 verify job's ping URL.")
			} else {
				recordSecretReentry(rep, "backup:"+b.Name+":verify-heartbeat", "heartbeat", b.EnvFile, fmt.Errorf("%s is not set in env_file", h.VerifyURLEnv))
			}
		} else {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Backup %q: V1 %s verify heartbeat is not migrated; V2 backup.verify pings only Healthchecks-style URLs (set pingUrl on the verify job).", b.Name, h.Kind))
		}
	}
	secretKey := ""
	if password != "" {
		secretKey = "job:" + jobID + ":secret"
		specMap["secretName"] = secretKey
	}
	specRaw, _ := json.Marshal(specMap)
	j := domain.Job{
		ID:       jobID,
		Name:     fmt.Sprintf("Verify %s (restic)", b.Name),
		Kind:     "backup.verify",
		Schedule: v1ScheduleToCron(v.Schedule),
		Enabled:  enabled,
		Spec:     specRaw,
	}
	shown := j
	if len(reportSpec) > 0 {
		redacted := map[string]any{}
		for k, val := range specMap {
			redacted[k] = val
		}
		for k, val := range reportSpec {
			redacted[k] = val
		}
		shown.Spec, _ = json.Marshal(redacted)
	}
	if addJob(rep, plan,
		JobMigration{Source: source, V1Kind: "backup.verify", Job: shown, HasSecret: password != "", Notes: notes},
		plannedJob{job: j, secretKey: secretKey, secretVal: password},
	) && password != "" {
		recordSecretCopy(rep, "backup:"+b.Name+":verify", "backup", b.EnvFile, envKey+" will be encrypted into V2 SQLite secrets for the verify job.")
	}
}

// envPassword reads key from a V1 env_file, following key_FILE (as restic's
// RESTIC_PASSWORD_FILE) when key itself is absent. It returns "" without an
// error when neither is set.
func envPassword(envFile, key string) (string, error) {
	vars, err := parseEnvFile(envFile)
	if err != nil {
		return "", err
	}
	if v := vars[key]; v != "" {
		return v, nil
	}
	if f := vars[key+"_FILE"]; f != "" {
		return readSecretFile(f)
	}
	return "", nil
}

func migrateSnapshots(rep *MigrationReport, plan *migrationPlan, cfgList, pageList []v1SnapshotConfig) {
	type sourced struct {
		cfg    v1SnapshotConfig
		source string
	}
	seen := make(map[string]bool)
	var merged []sourced
	for _, s := range cfgList {
		k := strings.ToLower(s.Share)
		if seen[k] {
			continue
		}
		seen[k] = true
		merged = append(merged, sourced{cfg: s, source: "config.json"})
	}
	for _, s := range pageList {
		k := strings.ToLower(s.Share)
		if seen[k] {
			continue
		}
		seen[k] = true
		merged = append(merged, sourced{cfg: s, source: "settings.json"})
	}

	for _, item := range merged {
		sc := item.cfg
		hh, mm := parseAt(sc.At)
		weekday := weekdayCron(sc.Weekday)
		if weekday == "" {
			weekday = "0"
		}
		dom := sc.DayOfMonth
		if dom <= 0 {
			dom = 1
		}

		periods := []struct {
			name  string
			keep  int
			sched string
		}{
			{"frequent", sc.Keep.Frequent, "*/15 * * * *"},
			{"hourly", sc.Keep.Hourly, "0 * * * *"},
			{"daily", sc.Keep.Daily, fmt.Sprintf("%d %d * * *", mm, hh)},
			{"weekly", sc.Keep.Weekly, fmt.Sprintf("%d %d * * %s", mm, hh, weekday)},
			{"monthly", sc.Keep.Monthly, fmt.Sprintf("%d %d %d * *", mm, hh, dom)},
		}

		for _, p := range periods {
			if p.keep <= 0 {
				continue
			}
			jobID := fmt.Sprintf("v1-snap-%s-%s", slugify(sc.Share), p.name)
			specRaw, _ := json.Marshal(map[string]any{
				"shareName": sc.Share,
				"prefix":    p.name,
				"keepCount": p.keep,
			})
			j := domain.Job{
				ID:       jobID,
				Name:     fmt.Sprintf("Snapshot %s (%s)", sc.Share, p.name),
				Kind:     "snap.create",
				Schedule: p.sched,
				Enabled:  true,
				Spec:     specRaw,
			}
			addJob(rep, plan, JobMigration{
				Source: item.source,
				V1Kind: "snapshot",
				Job:    j,
			}, plannedJob{job: j})
		}
	}
}

func migrateMirrors(rep *MigrationReport, plan *migrationPlan, cfgList, pageList []v1MirrorConfig, sharesByPath map[string]string) {
	type sourced struct {
		cfg    v1MirrorConfig
		source string
	}
	seen := make(map[string]bool)
	var merged []sourced
	for _, m := range cfgList {
		k := strings.ToLower(m.Name)
		if seen[k] {
			continue
		}
		seen[k] = true
		merged = append(merged, sourced{cfg: m, source: "config.json"})
	}
	for _, m := range pageList {
		k := strings.ToLower(m.Name)
		if seen[k] {
			continue
		}
		seen[k] = true
		merged = append(merged, sourced{cfg: m, source: "settings.json"})
	}

	for _, item := range merged {
		m := item.cfg
		if m.Heartbeat != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Mirror %q: V1 per-run %s heartbeat is not sent by V2 mirror.rclone; a failed or overdue run raises a V2 alert instead.", m.Name, m.Heartbeat.Kind))
		}
		remoteName, destPath, ok := strings.Cut(m.Destination, ":")
		if !ok || remoteName == "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Mirror %q: invalid destination %q (expected REMOTE:path); skipped.", m.Name, m.Destination))
			continue
		}
		cleanSrc := filepath.Clean(m.Source)
		shareName := sharesByPath[cleanSrc]
		if strings.TrimSpace(m.Source) == "" || shareName == "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Mirror %q: source %q does not match any V1 share path; skipped rather than guessing a share by basename. Create a V2 share for that path and recreate the mirror in V2.", m.Name, m.Source))
			continue
		}
		var notes []string
		// V1 copy (its default) never deleted at the destination: V2 copy
		// mode runs the same rclone copy. V1 mirror mode is a V2 sync with
		// V1's delete limit, 1,000 when none was set.
		mode, maxDelete := domain.MirrorModeCopy, 0
		if m.Mode == "mirror" {
			mode = domain.MirrorModeSync
			if m.MaxDelete != nil {
				maxDelete = *m.MaxDelete
			} else {
				maxDelete = 1000
			}
		}
		enabled := true
		if len(m.Excludes) > 0 {
			enabled = false
			notes = append(notes, fmt.Sprintf("Left disabled: V1 mirror exclude patterns (%s) are not supported by V2 mirror.rclone; review before enabling.", strings.Join(m.Excludes, ", ")))
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Mirror %q: left disabled because V1 exclude patterns (%s) are not supported by V2 mirror.rclone; running it as-is would upload excluded files. Review before enabling.", m.Name, strings.Join(m.Excludes, ", ")))
		}
		if m.LimitUploadKiB > 0 {
			notes = append(notes, fmt.Sprintf("V1 mirror upload bandwidth limit (%d KiB/s) is not set on V2 mirror.rclone specs; review after upgrade.", m.LimitUploadKiB))
		}
		spec := map[string]any{
			"shareName":  shareName,
			"remoteName": remoteName,
			"destPath":   strings.TrimPrefix(destPath, "/"),
			"mode":       mode,
			"maxDelete":  maxDelete,
		}
		if !enabled {
			spec["migrationReview"] = "Running this mirror would include files excluded in V1."
		}
		specRaw, _ := json.Marshal(spec)
		j := domain.Job{
			ID:       plan.uniqueID("v1-mirror-" + slugify(m.Name)),
			Name:     fmt.Sprintf("Cloud Mirror %s", m.Name),
			Kind:     "mirror.rclone",
			Schedule: v1ScheduleToCron(m.Schedule),
			Enabled:  enabled,
			Spec:     specRaw,
		}
		addJob(rep, plan, JobMigration{
			Source: item.source,
			V1Kind: "mirror",
			Job:    j,
			Notes:  notes,
		}, plannedJob{job: j})
	}
}

func migrateReplications(rep *MigrationReport, plan *migrationPlan, cfgList, pageList []v1ReplicationConfig) {
	type sourced struct {
		cfg    v1ReplicationConfig
		source string
	}
	seen := make(map[string]bool)
	var merged []sourced
	for _, r := range cfgList {
		k := strings.ToLower(r.Share)
		if seen[k] {
			continue
		}
		seen[k] = true
		merged = append(merged, sourced{cfg: r, source: "config.json"})
	}
	for _, r := range pageList {
		k := strings.ToLower(r.Share)
		if seen[k] {
			continue
		}
		seen[k] = true
		merged = append(merged, sourced{cfg: r, source: "settings.json"})
	}

	for _, item := range merged {
		r := item.cfg
		target := r.Target.Dataset
		if target == "" {
			target = r.Target.Path
		}
		if target == "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Replication for share %q has no target dataset/path; skipped.", r.Share))
			continue
		}
		specMap := map[string]any{
			"shareName": r.Share,
			"target":    target,
		}
		var notes []string
		if r.Target.Host != "" {
			sshHost := r.Target.Host
			if r.Target.User != "" {
				sshHost = r.Target.User + "@" + sshHost
			}
			specMap["sshHost"] = sshHost
			if r.Target.Port != 0 && r.Target.Port != 22 {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Replication for share %q used custom SSH port %d; configure SSH port in ~/.ssh/config for %s.", r.Share, r.Target.Port, sshHost))
			}
		}
		// V1 kept every snapshot it sent on the copy, or as many per tier as
		// keep said. V2 keeps a flat count of the job's newest snapshots there
		// and prunes older ones, so leave the converted schedule disabled until
		// the admin reviews keepOnCopy before pruning starts.
		n := 0
		if k := r.Keep; k != nil {
			n = k.Frequent + k.Hourly + k.Daily + k.Weekly + k.Monthly
		}
		policy := "tiered retention"
		if n < 1 {
			policy = "keep all snapshots"
			n = domain.DefaultReplicationKeepOnCopy
		}
		n = min(n, domain.MaxReplicationKeepOnCopy)
		specMap["keepOnCopy"] = n
		review := fmt.Sprintf("V1 used %s. V2 would prune the copy to the newest %d snapshots (keepOnCopy=%d).", policy, n, n)
		specMap["migrationReview"] = review
		notes = append(notes, review)
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("Replication for share %q: left disabled. %s", r.Share, review))
		sched := "0 3 * * *"
		if r.Schedule != nil {
			sched = v1ScheduleToCron(*r.Schedule)
		} else {
			notes = append(notes, "V1 replication ran after snapshots; scheduled daily at 03:00 in V2.")
		}
		specRaw, _ := json.Marshal(specMap)
		j := domain.Job{
			ID:       plan.uniqueID("v1-repl-" + slugify(r.Share)),
			Name:     fmt.Sprintf("Replicate %s", r.Share),
			Kind:     "repl.send",
			Schedule: sched,
			Enabled:  false,
			Spec:     specRaw,
		}
		addJob(rep, plan, JobMigration{
			Source: item.source,
			V1Kind: "replication",
			Job:    j,
			Notes:  notes,
		}, plannedJob{job: j})
	}
}

func migrateMaintenance(rep *MigrationReport, plan *migrationPlan, list []v1MaintenanceConfig) {
	for _, m := range list {
		sched := v1ScheduleToCron(m.Schedule)
		if strings.EqualFold(m.Pool, "snapraid") && m.Operation == "sync" {
			j := domain.Job{
				ID:       "v1-maint-snapraid-sync",
				Name:     "SnapRAID Parity Sync",
				Kind:     "maint.snapraid.sync",
				Schedule: sched,
				Enabled:  true,
				Spec:     json.RawMessage(`{}`),
			}
			addJob(rep, plan, JobMigration{
				Source: "config.json",
				V1Kind: "maintenance",
				Job:    j,
			}, plannedJob{job: j})
			continue
		}
		poolKind := "zfs"
		if strings.EqualFold(m.Pool, "snapraid") {
			poolKind = "snapraid"
		} else if m.Operation == "check" || strings.HasPrefix(strings.ToLower(m.Pool), "md") {
			poolKind = "mdadm"
		}
		specRaw, _ := json.Marshal(map[string]any{
			"kind": poolKind,
			"pool": m.Pool,
		})
		j := domain.Job{
			ID:       fmt.Sprintf("v1-maint-%s-%s", slugify(m.Pool), slugify(m.Operation)),
			Name:     fmt.Sprintf("Maintenance %s (%s)", m.Pool, m.Operation),
			Kind:     "maint.scrub",
			Schedule: sched,
			Enabled:  true,
			Spec:     specRaw,
		}
		addJob(rep, plan, JobMigration{
			Source: "config.json",
			V1Kind: "maintenance",
			Job:    j,
		}, plannedJob{job: j})
	}
}

func migrateAlerts(rep *MigrationReport, plan *migrationPlan, ac *v1AlertConfig, source string) {
	for _, w := range ac.Webhooks {
		routeID := plan.uniqueID("v1-alert-" + slugify(w.Name))
		kind := w.Format
		if kind == "json" {
			kind = "webhook"
		}
		route := domain.AlertRoute{
			ID:       routeID,
			Name:     w.Name,
			Kind:     kind,
			Enabled:  true,
			MinLevel: "warning",
			Config:   map[string]string{},
		}
		var secret string
		var redactedEndpoint string
		needsReentry := false

		switch kind {
		case "ntfy", "discord", "slack", "webhook":
			val, err := readSecretFile(w.URLFile)
			if err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:"+w.Name+":url", "alert", w.URLFile, err)
			} else {
				route.Endpoint = val
				redactedEndpoint = redactURL(val)
				recordSecretCopy(rep, "alert:"+w.Name+":url", "alert", w.URLFile, "Webhook URL will be migrated into V2 alert route.")
			}
			// V2 sends the route secret as a bearer token for ntfy and webhooks.
			if w.TokenFile != "" && (kind == "ntfy" || kind == "webhook") {
				tok, err := readSecretFile(w.TokenFile)
				if err != nil {
					needsReentry = true
					recordSecretReentry(rep, "alert:"+w.Name+":token", "alert", w.TokenFile, err)
				} else {
					secret = tok
					recordSecretCopy(rep, "alert:"+w.Name+":token", "alert", w.TokenFile, "Bearer token will be encrypted into V2 SQLite secrets.")
				}
			}

		case "gotify":
			val, err := readSecretFile(w.URLFile)
			if err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:"+w.Name+":url", "alert", w.URLFile, err)
			} else if ep, err := appendURLPath(val, "message"); err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:"+w.Name+":url", "alert", w.URLFile, errors.New("the Gotify URL is not a valid URL"))
			} else {
				// V1 posted to <server>/message; V2 posts to the endpoint as is.
				route.Endpoint = ep
				redactedEndpoint = redactURL(ep)
				recordSecretCopy(rep, "alert:"+w.Name+":url", "alert", w.URLFile, "Gotify URL will be migrated into V2 alert route.")
			}
			if w.TokenFile != "" {
				tok, err := readSecretFile(w.TokenFile)
				if err != nil {
					needsReentry = true
					recordSecretReentry(rep, "alert:"+w.Name+":token", "alert", w.TokenFile, err)
				} else {
					secret = tok
					recordSecretCopy(rep, "alert:"+w.Name+":token", "alert", w.TokenFile, "Gotify token will be encrypted into V2 SQLite secrets.")
				}
			}

		case "telegram":
			route.Config["chatId"] = w.ChatID
			tok, err := readSecretFile(w.TokenFile)
			if err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:"+w.Name+":token", "alert", w.TokenFile, err)
			} else {
				route.Endpoint = "https://api.telegram.org/bot" + tok + "/sendMessage"
				secret = tok
				redactedEndpoint = "https://api.telegram.org/bot<redacted>/sendMessage"
				recordSecretCopy(rep, "alert:"+w.Name+":token", "alert", w.TokenFile, "Telegram bot token will be migrated into V2 alert route.")
			}

		case "pushover":
			// V1 posted to Pushover's fixed API with token_file as the
			// application token and user_file as the user or group key.
			route.Endpoint = pushoverAPIURL
			redactedEndpoint = pushoverAPIURL
			tok, err := readSecretFile(w.TokenFile)
			if err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:"+w.Name+":token", "alert", w.TokenFile, err)
			} else {
				secret = tok
				recordSecretCopy(rep, "alert:"+w.Name+":token", "alert", w.TokenFile, "Pushover API token will be encrypted into V2 SQLite secrets.")
			}
			user, err := readSecretFile(w.UserFile)
			if err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:"+w.Name+":user", "alert", w.UserFile, err)
			} else {
				route.Config["user"] = user
				recordSecretCopy(rep, "alert:"+w.Name+":user", "alert", w.UserFile, "Pushover user key will be migrated into V2 alert route.")
			}
			if secret == "" || route.Config["user"] == "" {
				// V2 cannot deliver without both; leave it for re-entry.
				route.Endpoint = ""
			}

		case "apprise":
			// V1 posted to <url>/notify/<key>, or <url>/notify without a key.
			val, err := readSecretFile(w.URLFile)
			if err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:"+w.Name+":url", "alert", w.URLFile, err)
				break
			}
			elems := []string{"notify"}
			if w.Key != "" {
				elems = append(elems, w.Key)
			}
			ep, err := appendURLPath(val, elems...)
			if err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:"+w.Name+":url", "alert", w.URLFile, errors.New("the Apprise URL is not a valid URL"))
				break
			}
			route.Endpoint = ep
			redactedEndpoint = redactURL(ep)
			if w.Tag != "" {
				route.Config["tag"] = w.Tag
			}
			recordSecretCopy(rep, "alert:"+w.Name+":url", "alert", w.URLFile, "Apprise API URL will be migrated into V2 alert route.")

		default:
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Alert webhook %q uses unsupported format %q; skipped.", w.Name, w.Format))
			continue
		}

		if redactedEndpoint == "" {
			redactedEndpoint = "<missing>"
		}
		rep.AlertRoutes = append(rep.AlertRoutes, AlertRouteMigration{
			Source:           source,
			ID:               route.ID,
			Name:             route.Name,
			Kind:             route.Kind,
			RedactedEndpoint: redactedEndpoint,
			MinLevel:         route.MinLevel,
			Config:           redactAlertConfig(route.Config),
			HasSecret:        secret != "",
			NeedsReentry:     needsReentry,
		})
		if route.Endpoint == "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Alert route %q (%s) could not be populated because its secret/URL file is unreadable; reconfigure in V2.", w.Name, kind))
		} else if err := route.Validate(); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Alert route %q (%s) is not valid in V2 (%v); not migrated.", w.Name, kind, err))
		} else {
			plan.alertRoutes = append(plan.alertRoutes, plannedAlertRoute{route: route, secret: secret})
		}
	}

	if e := ac.Email; e != nil {
		port := e.Port
		if port == 0 {
			switch e.TLS {
			case "tls":
				port = 465
			case "none":
				port = 25
			default:
				port = 587
			}
		}
		route := domain.AlertRoute{
			ID:       plan.uniqueID("v1-alert-smtp"),
			Name:     "Email (SMTP)",
			Kind:     "smtp",
			Enabled:  true,
			Endpoint: fmt.Sprintf("%s:%d", e.Host, port),
			MinLevel: "warning",
			Config: map[string]string{
				"from":     e.From,
				"to":       strings.Join(e.To, ","),
				"username": e.Username,
				"tls":      e.TLS,
			},
		}
		var secret string
		needsReentry := false
		if e.PasswordFile != "" {
			pw, err := readSecretFile(e.PasswordFile)
			if err != nil {
				needsReentry = true
				recordSecretReentry(rep, "alert:smtp:password", "alert", e.PasswordFile, err)
			} else {
				secret = pw
				recordSecretCopy(rep, "alert:smtp:password", "alert", e.PasswordFile, "SMTP password will be encrypted into V2 SQLite secrets.")
			}
		}
		rep.AlertRoutes = append(rep.AlertRoutes, AlertRouteMigration{
			Source:           source,
			ID:               route.ID,
			Name:             route.Name,
			Kind:             route.Kind,
			RedactedEndpoint: route.Endpoint,
			MinLevel:         route.MinLevel,
			Config:           route.Config,
			HasSecret:        secret != "",
			NeedsReentry:     needsReentry,
		})
		if e.Host == "" || len(e.To) == 0 {
			rep.Warnings = append(rep.Warnings, "V1 email alerts have no SMTP host or recipient; not migrated.")
		} else if err := route.Validate(); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 email alerts are not valid in V2 (%v); not migrated.", err))
		} else {
			plan.alertRoutes = append(plan.alertRoutes, plannedAlertRoute{route: route, secret: secret})
		}
	}
}

// migrateHeartbeat maps V1's own health heartbeat onto a V2 heartbeat alert
// route. V2 pings it after every alert evaluation (each minute): the healthy
// endpoint while no critical alert is active, otherwise the fail endpoint, or
// nothing, so the monitor's missed-heartbeat timer fires.
func migrateHeartbeat(rep *MigrationReport, plan *migrationPlan, hb *v1HeartbeatConfig, source string) {
	route := domain.AlertRoute{
		ID:       plan.uniqueID("v1-heartbeat"),
		Name:     fmt.Sprintf("Heartbeat (%s)", hb.Kind),
		Kind:     "heartbeat",
		Enabled:  true,
		MinLevel: "warning",
		Config:   map[string]string{"provider": hb.Kind},
	}
	var notes []string
	var secret string
	needsReentry := false
	switch hb.Kind {
	case "gatus", "healthchecks", "uptime-kuma":
	default:
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 %s heartbeat (%s) uses an unknown kind; not migrated, add a heartbeat alert route in V2.", hb.Kind, source))
		return
	}

	raw, err := readSecretFile(hb.URLFile)
	var base *url.URL
	if err == nil {
		base, err = url.Parse(raw)
		if err == nil && ((base.Scheme != "http" && base.Scheme != "https") || base.Host == "") {
			err = errors.New("the heartbeat URL must be an http or https URL")
		}
	}
	if err != nil {
		needsReentry = true
		recordSecretReentry(rep, "heartbeat:url", "heartbeat", hb.URLFile, err)
	} else {
		switch hb.Kind {
		case "gatus":
			// V1 posted to <base>/api/v1/endpoints/<key>/external?success=...
			// with the token as a bearer.
			if !gatusEndpointRe.MatchString(hb.Endpoint) {
				needsReentry = true
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 gatus heartbeat endpoint key %q is not valid; set it on the V2 heartbeat route.", hb.Endpoint))
				break
			}
			ext := *base
			ext.Path = strings.TrimSuffix(base.Path, "/") + "/api/v1/endpoints/" + hb.Endpoint + "/external"
			ext.RawPath = ""
			okURL, failURL := ext, ext
			okURL.RawQuery = url.Values{"success": {"true"}}.Encode()
			failURL.RawQuery = url.Values{"success": {"false"}, "error": {"diskyard has a critical alert"}}.Encode()
			route.Endpoint = okURL.String()
			route.Config["method"] = "POST"
			route.Config["failEndpoint"] = failURL.String()
			tok, terr := readSecretFile(hb.TokenFile)
			if terr != nil {
				needsReentry = true
				recordSecretReentry(rep, "heartbeat:token", "heartbeat", hb.TokenFile, terr)
			} else {
				secret = tok
				recordSecretCopy(rep, "heartbeat:token", "heartbeat", hb.TokenFile, "Gatus endpoint token will be encrypted into V2 SQLite secrets.")
			}
		case "healthchecks":
			// V1 posted to the ping URL, and to <url>/fail on failure.
			route.Endpoint = strings.TrimSuffix(raw, "/")
			route.Config["method"] = "POST"
		case "uptime-kuma":
			// V1 replaced the push URL's query with status/msg/ping.
			push := *base
			push.RawQuery = url.Values{"status": {"up"}, "msg": {"OK"}}.Encode()
			route.Endpoint = push.String()
			notes = append(notes, "V2 reports a problem to Uptime Kuma by withholding the push, so the monitor goes down after its heartbeat interval.")
		}
		if route.Endpoint != "" {
			recordSecretCopy(rep, "heartbeat:url", "heartbeat", hb.URLFile, "Heartbeat URL will be migrated into a V2 heartbeat alert route.")
		}
	}
	// V1 reported every interval_minutes (default 5); fail_on_degraded also
	// reported warnings as down.
	interval := hb.IntervalMinutes
	if interval <= 0 {
		interval = 5
	}
	route.Config["intervalMinutes"] = strconv.Itoa(min(interval, 1440))
	if hb.FailOnDegraded {
		route.Config["failOnWarning"] = "true"
	}
	redacted := "<missing>"
	if route.Endpoint != "" {
		redacted = redactURL(route.Endpoint)
	}
	rep.AlertRoutes = append(rep.AlertRoutes, AlertRouteMigration{
		Source:           source,
		ID:               route.ID,
		Name:             route.Name,
		Kind:             route.Kind,
		RedactedEndpoint: redacted,
		MinLevel:         route.MinLevel,
		Config:           redactAlertConfig(route.Config),
		HasSecret:        secret != "",
		NeedsReentry:     needsReentry,
		Notes:            notes,
	})
	switch {
	case route.Endpoint == "" || (hb.Kind == "gatus" && secret == ""):
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 %s heartbeat (%s) could not be migrated because its URL or token file is unreadable; add a heartbeat alert route in V2.", hb.Kind, source))
	default:
		if err := route.Validate(); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("V1 %s heartbeat (%s) is not valid in V2 (%v); not migrated.", hb.Kind, source, err))
			return
		}
		plan.alertRoutes = append(plan.alertRoutes, plannedAlertRoute{route: route, secret: secret})
	}
}

// appendURLPath returns raw with elems added to its path, keeping its query
// (V1's withPath). A path that already ends in elems is left as it is.
func appendURLPath(raw string, elems ...string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("not an http or https URL")
	}
	suffix := "/" + strings.Join(elems, "/")
	if strings.HasSuffix(strings.TrimRight(u.Path, "/"), suffix) {
		return raw, nil
	}
	u.Path = strings.TrimRight(u.Path, "/") + suffix
	u.RawPath = ""
	return u.String(), nil
}

func migrateRemoteMounts(rep *MigrationReport, plan *migrationPlan, path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("Could not read V1 remotes.json (%s): %v", path, err))
		return
	}
	var doc v1RemotesDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("Could not parse V1 remotes.json (%s): %v", path, err))
		return
	}
	usedNames := make(map[string]bool)
	for i, r := range doc.Remotes {
		var src string
		switch r.Protocol {
		case "smb":
			src = "//" + r.Server + "/" + r.Share
			if r.Subfolder != "" {
				src += "/" + strings.TrimPrefix(r.Subfolder, "/")
			}
		case "nfs":
			src = r.Server + ":" + r.Export
		default:
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Remote mount at %s has unknown protocol %q; skipped.", r.MountPoint, r.Protocol))
			continue
		}
		name := slugify(filepath.Base(r.MountPoint))
		if name == "" {
			name = fmt.Sprintf("remote-%d", i+1)
		}
		if usedNames[name] {
			name = fmt.Sprintf("%s-%d", name, i+1)
		}
		usedNames[name] = true

		var optParts []string
		if r.ReadOnly {
			optParts = append(optParts, "ro")
		}
		if r.Version != "" {
			optParts = append(optParts, "vers="+r.Version)
		}
		if r.Domain != "" {
			optParts = append(optParts, "domain="+r.Domain)
		}
		if r.Owner != "" {
			optParts = append(optParts, "uid="+r.Owner)
		}
		if r.Group != "" {
			optParts = append(optParts, "gid="+r.Group)
		}

		// V2 mounts only with options on its allowlist (uid/gid must be
		// numeric, for one); keep the ones it accepts.
		var opts []string
		for _, o := range optParts {
			if _, err := driver.ValidateMountOptions(r.Protocol, o); err != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("Remote mount %s: dropped mount option %q that V2 does not accept (%v).", r.MountPoint, o, err))
				continue
			}
			opts = append(opts, o)
		}
		m := domain.RemoteMount{
			ID:         "v1-remote-" + name,
			Name:       name,
			Protocol:   r.Protocol,
			Source:     src,
			Mountpoint: filepath.Clean(r.MountPoint),
			Username:   r.User,
			Options:    strings.Join(opts, ","),
		}
		if err := m.Validate(); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("Skipping invalid V1 remote mount %q: %v", r.MountPoint, err))
			continue
		}
		var pw string
		if r.Credentials != "" {
			kv, err := parseEnvFile(r.Credentials)
			if err != nil {
				recordSecretReentry(rep, "remote_mount:"+m.Name, "remote_mount", r.Credentials, err)
			} else if p := kv["password"]; p != "" {
				pw = p
				recordSecretCopy(rep, "remote_mount:"+m.Name, "remote_mount", r.Credentials, "Remote mount SMB password will be encrypted into V2 SQLite secrets.")
			}
		}
		rep.RemoteMounts = append(rep.RemoteMounts, RemoteMountMigration{
			Mount:     m,
			HasSecret: pw != "",
		})
		plan.remoteMounts = append(plan.remoteMounts, plannedRemoteMount{mount: m, password: pw})
	}
}

// FormatReport renders a clean, human-readable compatibility report for CLI dry-run output.
func FormatReport(r *MigrationReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Diskyard V1 -> V2 Migration Compatibility Report\n")
	fmt.Fprintf(&b, "================================================\n")
	fmt.Fprintf(&b, "Source directory: %s (state dir: %s)\n", r.V1Dir, r.StateDir)
	fmt.Fprintf(&b, "\nDiscovered V1 files:\n")
	if r.Discovered.ConfigPath != "" {
		fmt.Fprintf(&b, "  - config.json:   %s\n", r.Discovered.ConfigPath)
	}
	if r.Discovered.StatePath != "" {
		fmt.Fprintf(&b, "  - state.json:    %s\n", r.Discovered.StatePath)
	}
	if r.Discovered.SettingsPath != "" {
		fmt.Fprintf(&b, "  - settings.json: %s\n", r.Discovered.SettingsPath)
	}
	if r.Discovered.PeoplePath != "" {
		fmt.Fprintf(&b, "  - people.json:   %s\n", r.Discovered.PeoplePath)
	}
	if r.Discovered.RemotesPath != "" {
		fmt.Fprintf(&b, "  - remotes.json:  %s\n", r.Discovered.RemotesPath)
	}
	if r.Discovered.KeysPath != "" {
		fmt.Fprintf(&b, "  - keys.json:     %s\n", r.Discovered.KeysPath)
	}

	fmt.Fprintf(&b, "\nHost share configs:\n")
	fmt.Fprintf(&b, "  - Samba include: %s (exists=%v, shares=%d)\n", r.HostConfigs.SambaInclude, r.HostConfigs.SambaExists, len(r.HostConfigs.SambaShareNames))
	fmt.Fprintf(&b, "  - NFS exports:   %s (exists=%v, exports=%d)\n", r.HostConfigs.NFSExports, r.HostConfigs.NFSExists, r.HostConfigs.NFSExportCount)

	fmt.Fprintf(&b, "\nSettings:\n")
	fmt.Fprintf(&b, "  - Share roots:   %s\n", strings.Join(r.Settings.SystemConfig.ShareRoots, ", "))
	if r.Settings.SystemConfig.ShareHost != "" {
		fmt.Fprintf(&b, "  - Share host:    %s\n", r.Settings.SystemConfig.ShareHost)
	}
	if r.Settings.SystemConfig.PublicURL != "" {
		fmt.Fprintf(&b, "  - Public URL:    %s\n", r.Settings.SystemConfig.PublicURL)
	}
	if r.Settings.OIDCConfigured && r.Settings.SystemConfig.OIDC != nil {
		fmt.Fprintf(&b, "  - OIDC:          %s (issuer=%s, redirect=%s)\n", r.Settings.SystemConfig.OIDC.Name, r.Settings.SystemConfig.OIDC.Issuer, r.Settings.SystemConfig.OIDC.RedirectURL)
	}
	if len(r.Settings.TrustedProxies) > 0 {
		fmt.Fprintf(&b, "  - Trusted proxy: %s\n", strings.Join(r.Settings.TrustedProxies, ", "))
	}

	fmt.Fprintf(&b, "\nShares (%d):\n", len(r.Shares))
	for _, sh := range r.Shares {
		var protos []string
		if sh.SMB.Enabled {
			protos = append(protos, "SMB:"+sh.SMB.Access)
		}
		if sh.NFS.Enabled {
			protos = append(protos, fmt.Sprintf("NFS:%d client(s)", len(sh.NFS.Clients)))
		}
		fmt.Fprintf(&b, "  - %-16s %s  [%s]\n", sh.Name, sh.Path, strings.Join(protos, ", "))
	}

	fmt.Fprintf(&b, "\nScheduled jobs (%d):\n", len(r.Jobs))
	for _, j := range r.Jobs {
		status := ""
		if !j.Job.Enabled {
			status = " [disabled - review required]"
		}
		fmt.Fprintf(&b, "  - %-28s kind=%-18s schedule=%q (from %s)%s\n", j.Job.Name, j.Job.Kind, j.Job.Schedule, j.Source, status)
		for _, note := range j.Notes {
			fmt.Fprintf(&b, "      note: %s\n", note)
		}
	}

	if len(r.AlertRoutes) > 0 {
		fmt.Fprintf(&b, "\nAlert routes & heartbeat (%d):\n", len(r.AlertRoutes))
		for _, a := range r.AlertRoutes {
			status := "ok"
			if a.NeedsReentry {
				status = "needs secret re-entry"
			}
			fmt.Fprintf(&b, "  - %-20s kind=%-10s endpoint=%s [%s]\n", a.Name, a.Kind, a.RedactedEndpoint, status)
		}
	}

	if len(r.UserLinks) > 0 {
		fmt.Fprintf(&b, "\nSSO user links (%d):\n", len(r.UserLinks))
		for _, ul := range r.UserLinks {
			fmt.Fprintf(&b, "  - %s <-> %s\n", ul.ShareUser, ul.Email)
		}
	}

	if len(r.RemoteMounts) > 0 {
		fmt.Fprintf(&b, "\nRemote mounts (%d):\n", len(r.RemoteMounts))
		for _, rm := range r.RemoteMounts {
			fmt.Fprintf(&b, "  - %s (%s): %s -> %s\n", rm.Mount.Name, rm.Mount.Protocol, rm.Mount.Source, rm.Mount.Mountpoint)
		}
	}

	if len(r.Credentials) > 0 {
		fmt.Fprintf(&b, "\nCredentials & secrets (%d):\n", len(r.Credentials))
		for _, c := range r.Credentials {
			fmt.Fprintf(&b, "  - [%s] %s: %s\n", c.Status, c.Name, c.Reason)
		}
	}

	if len(r.Warnings) > 0 {
		fmt.Fprintf(&b, "\nWarnings (%d):\n", len(r.Warnings))
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "  ! %s\n", w)
		}
	}

	if len(r.CompatNotes) > 0 {
		fmt.Fprintf(&b, "\nCompatibility notes (%d):\n", len(r.CompatNotes))
		for _, n := range r.CompatNotes {
			fmt.Fprintf(&b, "  * %s\n", n)
		}
	}

	return b.String()
}

// --- Low-level helpers ---

func v1ScheduleToCron(s v1JobSchedule) string {
	hh, mm := parseAt(s.At)
	if s.DayOfMonth >= 1 && s.DayOfMonth <= 28 {
		return fmt.Sprintf("%d %d %d * *", mm, hh, s.DayOfMonth)
	}
	if len(s.Days) > 0 && len(s.Days) < 7 {
		var nums []string
		for _, d := range s.Days {
			if n := weekdayCron(d); n != "" {
				nums = append(nums, n)
			}
		}
		if len(nums) > 0 {
			return fmt.Sprintf("%d %d * * %s", mm, hh, strings.Join(nums, ","))
		}
	}
	return fmt.Sprintf("%d %d * * *", mm, hh)
}

func parseAt(at string) (int, int) {
	if at == "" {
		return 0, 0
	}
	hStr, mStr, ok := strings.Cut(at, ":")
	if !ok {
		return 0, 0
	}
	hh, err1 := strconv.Atoi(hStr)
	mm, err2 := strconv.Atoi(mStr)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0
	}
	return hh, mm
}

func weekdayCron(day string) string {
	switch strings.ToLower(strings.TrimSpace(day)) {
	case "sun":
		return "0"
	case "mon":
		return "1"
	case "tue":
		return "2"
	case "wed":
		return "3"
	case "thu":
		return "4"
	case "fri":
		return "5"
	case "sat":
		return "6"
	default:
		return ""
	}
}

func readSecretFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("path is empty")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return "", errors.New("secret file is empty")
	}
	return val, nil
}

func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := make(map[string]string)
	sc := bufio.NewScanner(io.LimitReader(f, 64*1024))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out, sc.Err()
}

// gatusEndpointRe is V1's rule for a Gatus external endpoint key.
var gatusEndpointRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// pushoverAPIURL is Pushover's message API, where V1 always posted.
const pushoverAPIURL = "https://api.pushover.net/1/messages.json"

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<redacted>"
	}
	return u.Scheme + "://" + u.Host + "/<redacted>"
}

func redactAlertConfig(cfg map[string]string) map[string]string {
	if len(cfg) == 0 {
		return nil
	}
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		switch k {
		case "user", "token", "urls":
			out[k] = "<redacted>"
		case "failEndpoint", "apiUrl":
			out[k] = redactURL(v)
		default:
			out[k] = v
		}
	}
	return out
}

func recordSecretCopy(rep *MigrationReport, name, cat, src, reason string) {
	rep.Credentials = append(rep.Credentials, CredentialReport{
		Name:       name,
		Category:   cat,
		Status:     "will_copy",
		SourceFile: src,
		Reason:     reason,
	})
}

func recordSecretReentry(rep *MigrationReport, name, cat, src string, err error) {
	rep.Credentials = append(rep.Credentials, CredentialReport{
		Name:       name,
		Category:   cat,
		Status:     "reentry_required",
		SourceFile: src,
		Reason:     fmt.Sprintf("could not read secret file: %v", err),
	})
}

var nonSlugRe = regexp.MustCompile(`[^a-z0-9._-]+`)

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonSlugRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-._")
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func dirExists(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// fileOwner returns the numeric owner of fi, or nils where the platform has none.
func fileOwner(fi os.FileInfo) (*int, *int) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, nil
	}
	uid, gid := int(st.Uid), int(st.Gid)
	return &uid, &gid
}

// insideRoots reports whether path is one of roots or below one.
func insideRoots(roots []string, path string) bool {
	for _, r := range roots {
		rel, err := filepath.Rel(filepath.Clean(r), filepath.Clean(path))
		if err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".diskyard-migrate-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
