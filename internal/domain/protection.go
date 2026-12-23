package domain

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	SnapNameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,95}$`)
	RemoteNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
)

// SnapTimeLayout is the time, in UTC, at the end of the name of every snapshot
// a job takes.
const SnapTimeLayout = "20060102-150405"

// Windows Previous Versions (Samba's vfs_shadow_copy2) lists the snapshots
// named <label>_<UTC time in SnapTimeLayout>, such as
// auto-3f9a1c2b4d5e6f70_20261211-020000 or manual_20261211-020000. Samba
// cuts a name at its first SnapDelimiter, matches what comes before against
// ShadowSnapPrefix (a POSIX basic regular expression: regcomp with no flags)
// and reads the rest, the delimiter included, with strptime and
// ShadowFormat. A name with no label, or a SnapDelimiter in its label, is
// not listed.
const (
	SnapDelimiter    = "_"
	ShadowSnapPrefix = `^[A-Za-z0-9][A-Za-z0-9.:-]*$`
	ShadowFormat     = SnapDelimiter + "%Y%m%d-%H%M%S"
)

var shadowSnapPrefixRe = regexp.MustCompile(ShadowSnapPrefix)

// VersionsLabel turns s into a label Previous Versions can list a snapshot
// under: every SnapDelimiter in it becomes '-'.
func VersionsLabel(s string) string {
	return strings.ReplaceAll(s, SnapDelimiter, "-")
}

// InPreviousVersions reports whether Samba, configured with ShadowSnapPrefix,
// SnapDelimiter and ShadowFormat, lists the snapshot name as a Previous
// Version.
func InPreviousVersions(name string) bool {
	label, rest, ok := strings.Cut(name, SnapDelimiter)
	if !ok || !shadowSnapPrefixRe.MatchString(label) || len(rest) < len(SnapTimeLayout) {
		return false
	}
	_, err := time.Parse(SnapTimeLayout, rest[:len(SnapTimeLayout)])
	return err == nil
}

// OwnsSnapshot reports whether name is stem followed by a time in
// SnapTimeLayout and nothing more. A job owns the snapshots named with its
// own stem, which carries its id, and removes no others.
func OwnsSnapshot(stem, name string) bool {
	stamp, ok := strings.CutPrefix(name, stem)
	if !ok {
		return false
	}
	_, err := time.Parse(SnapTimeLayout, stamp)
	return err == nil
}

// Snapshot represents one ZFS or Btrfs snapshot of a share folder.
type Snapshot struct {
	Name      string `json:"name"`
	Share     string `json:"share"`
	Backend   string `json:"backend"` // zfs | btrfs
	CreatedAt string `json:"createdAt"`
	UsedBytes int64  `json:"usedBytes"`
	Dataset   string `json:"dataset,omitempty"`
}

// CloudRemote is an rclone remote managed directly through diskyard (fixing v1's SSH-only rclone.conf limitation).
type CloudRemote struct {
	Name      string            `json:"name"`
	Provider  string            `json:"provider"` // s3 | b2 | sftp | webdav | gdrive | onedrive | backblaze
	Endpoint  string            `json:"endpoint,omitempty"`
	Bucket    string            `json:"bucket,omitempty"`
	Region    string            `json:"region,omitempty"`
	HasSecret bool              `json:"hasSecret,omitempty"`
	Options   map[string]string `json:"options,omitempty"`
	// SecretsSet names the stored secret fields (never their values).
	SecretsSet []string `json:"secretsSet,omitempty"`
	// Managed is true for the remote types the page can edit; others came
	// from `rclone config` and can only be tested, used and removed.
	Managed bool `json:"managed,omitempty"`
}

// RemoteMount is an SMB share or NFS export from another server mounted locally.
type RemoteMount struct {
	ID         string `json:"id,omitempty"`
	Name       string `json:"name"`
	Protocol   string `json:"protocol"` // smb | nfs
	Source     string `json:"source"`   // //host/share or host:/export
	Mountpoint string `json:"mountpoint"`
	Username   string `json:"username,omitempty"`
	Options    string `json:"options,omitempty"`
	Mounted    bool   `json:"mounted,omitempty"`
	Status     string `json:"status,omitempty"`
	UpdatedAt  string `json:"updatedAt,omitempty"`
}

// BackupSnapshot represents one snapshot inside a restic/Borg/Kopia/PBS repository.
type BackupSnapshot struct {
	ID        string   `json:"id"`
	Time      string   `json:"time"`
	Hostname  string   `json:"hostname,omitempty"`
	Paths     []string `json:"paths"`
	Tags      []string `json:"tags,omitempty"`
	SizeBytes int64    `json:"sizeBytes,omitempty"`
}

// BackupRestoreRequest is one restore a driver runs (see ResolveBackupRestore).
// Without InPlace, a new folder is created inside TargetDir and Path (or
// the whole snapshot) is restored into it, so nothing there is overwritten.
// With InPlace, TargetDir is Path's own folder and the backup's copy is
// written over the original.
type BackupRestoreRequest struct {
	Repo       string `json:"repo"`
	SnapshotID string `json:"snapshotId"`
	Path       string `json:"path,omitempty"`
	TargetDir  string `json:"targetDir"`
	InPlace    bool   `json:"inPlace,omitempty"`
	// Engine reads the repository: "" or "restic", or "rustic".
	Engine string `json:"engine,omitempty"`
}

// AlertRoute is a configured notification channel (ntfy, discord, slack, gotify, telegram, webhook, smtp, pushover, apprise, heartbeat).
type AlertRoute struct {
	ID        string            `json:"id,omitempty"`
	Name      string            `json:"name"`
	Kind      string            `json:"kind"` // ntfy | discord | slack | gotify | telegram | webhook | smtp | pushover | apprise | heartbeat
	Enabled   bool              `json:"enabled"`
	Endpoint  string            `json:"endpoint"`
	MinLevel  string            `json:"minLevel,omitempty"` // warning | critical
	Config    map[string]string `json:"config,omitempty"`
	HasSecret bool              `json:"hasSecret,omitempty"`
	UpdatedAt string            `json:"updatedAt,omitempty"`

	// Delivery status, filled in by the server and ignored on save.
	// SecretFields names the fields that are stored but never returned
	// ("endpoint" or a config key); a blank value on save keeps them.
	SecretFields []string `json:"secretFields,omitempty"`
	LastOKAt     string   `json:"lastOkAt,omitempty"`
	LastError    string   `json:"lastError,omitempty"`
	LastErrorAt  string   `json:"lastErrorAt,omitempty"`
	Queued       int      `json:"queued,omitempty"`
}

// ActiveAlert is a currently firing or recently resolved system alert.
type ActiveAlert struct {
	Key        string `json:"key"`
	Source     string `json:"source"` // storage | jobs | services
	Level      string `json:"level"`  // warning | critical
	Message    string `json:"message"`
	FirstSeen  string `json:"firstSeen"`
	LastSeen   string `json:"lastSeen"`
	ResolvedAt string `json:"resolvedAt,omitempty"`
}

// MetricPoint is a single downsampled time-series data point from SQLite.
type MetricPoint struct {
	TS   int64   `json:"ts"`
	Mean float64 `json:"mean"`
	Max  float64 `json:"max"`
}

// MetricsHistory bundles series for the Overview performance charts.
type MetricsHistory struct {
	Range  string                   `json:"range"` // 1h | 24h | 7d | 30d | 90d | 1y | 2y
	Series map[string][]MetricPoint `json:"series"`
}

// ConnectedClient represents an active SMB or NFS client connection.
type ConnectedClient struct {
	Protocol  string `json:"protocol"` // smb | nfs
	Username  string `json:"username,omitempty"`
	Address   string `json:"address"`
	Share     string `json:"share,omitempty"`
	OpenFiles int    `json:"openFiles,omitempty"`
	// Error, when set, says this entry is not a client: the clients of
	// Protocol could not be listed, so whether any are connected is unknown.
	Error string `json:"error,omitempty"`
}

// ImportableShare is a hand-written share discovered in smb.conf (and the
// files it includes), /etc/exports or /etc/exports.d, mapped to a diskyard
// share that is never more open than the original.
type ImportableShare struct {
	Share Share `json:"share"`
	// Source names the files the share was read from.
	Source string `json:"source"`
	// Warnings list settings that were changed or not carried over in a way
	// that leaves the share no more open than before (someone may lose
	// access, a convenience setting is gone).
	Warnings []string `json:"warnings,omitempty"`
	// Restrictions list access limits of the original that the imported
	// share would not enforce. Such a share is imported only when the
	// request acknowledges it by name.
	Restrictions []string `json:"restrictions,omitempty"`
	// Unsupported, when set, says why the share cannot be imported at all.
	Unsupported string `json:"unsupported,omitempty"`
	// RemoveFrom lists the hand-written definitions to delete once the share
	// is imported, so that it is not defined twice.
	RemoveFrom []string `json:"removeFrom,omitempty"`
}

// ImportUnraidRequest selects the shares of an Unraid config folder to
// import. As with hand-written shares, importing is never the default:
// callers preview instead.
type ImportUnraidRequest struct {
	// Dir is the Unraid config folder.
	Dir string `json:"dir"`
	// Root is the parent of the imported share folders; empty means
	// /mnt/user. Shares that lived only on the fast pool keep /mnt/<pool>,
	// because that is where their files are.
	Root string `json:"root,omitempty"`
	// Names selects shares by name. Empty with All selects nothing.
	Names []string `json:"names,omitempty"`
	// All imports every importable share.
	All bool `json:"all,omitempty"`
	// Acknowledge names shares whose Restrictions the caller accepts
	// losing; "*" acknowledges every selected share.
	Acknowledge []string `json:"acknowledge,omitempty"`
	// PasswordsFile is an smbpasswd-format file; each imported user's NT
	// hash is taken from it, so their password keeps working.
	PasswordsFile string `json:"passwordsFile,omitempty"`
	// KeepOwnership writes new files over SMB as Unraid did: owned by user
	// 99 and group 100, files 0666 and folders 0777, whoever connects.
	// Existing files are not changed.
	KeepOwnership bool `json:"keepOwnership,omitempty"`
	// CreateOwner confirms creating the account for user 99 when no account
	// has that ID (see UnraidOwnership). Without it such an import is
	// refused.
	CreateOwner bool `json:"createOwner,omitempty"`
}

// ImportUnraidResult reports an Unraid import.
type ImportUnraidResult struct {
	// Imported lists the shares imported, in the order they were imported.
	Imported []string `json:"imported"`
	// Skipped lists shares an "all" import left out, with the reason.
	Skipped []string `json:"skipped,omitempty"`
	// Warnings repeat each imported share's warnings, prefixed by its name.
	Warnings []string `json:"warnings,omitempty"`
	// Created lists the share users created with a password from
	// PasswordsFile.
	Created []string `json:"created,omitempty"`
	// NeedsPassword lists share users diskyard could not create because no
	// password was known for them: set one with diskyard user add NAME.
	NeedsPassword []string `json:"needsPassword,omitempty"`
	// CreatedOwner names the account created for user 99, when the import
	// created one.
	CreatedOwner string `json:"createdOwner,omitempty"`
}

// UnraidUser is a share user read from an Unraid config folder.
type UnraidUser struct {
	Name string `json:"name"`
	UID  int    `json:"uid"`
	// HasPassword says the config folder's smbpasswd holds a password (NT
	// hash) for this user, so it can keep working.
	HasPassword bool `json:"hasPassword"`
	// Exists says diskyard already knows this user.
	Exists bool `json:"exists,omitempty"`
}

// UnraidImport is one inspection of an Unraid config folder: the shares it
// defines, ready to import; its share users; and notes about the folder
// itself that apply to every share.
type UnraidImport struct {
	Shares []ImportableShare `json:"shares"`
	Users  []UnraidUser      `json:"users"`
	Notes  []string          `json:"notes,omitempty"`
	// Ownership is who new files would belong to on this server if the
	// import kept Unraid's ownership.
	Ownership UnraidOwnership `json:"ownership"`
	// AccountsProblem says why the missing share users cannot be created on
	// this machine: an import that would create them is refused.
	AccountsProblem string `json:"accountsProblem,omitempty"`
}

// Unraid writes share files as user 99 ("nobody" there) and group 100
// ("users"), readable and writable by everyone; containers expect it.
const (
	UnraidOwnerUID = 99
	UnraidOwnerGID = 100
	// UnraidOwnerName is the account diskyard creates for user 99 when the
	// server has none: Debian's nobody is 65534.
	UnraidOwnerName     = "unraid-nobody"
	UnraidFileMode      = "0666"
	UnraidDirectoryMode = "0777"
)

// UnraidOwnership is how an Unraid import that keeps Unraid's ownership
// writes new files over SMB, as resolved on this server.
type UnraidOwnership struct {
	UID int `json:"uid"`
	GID int `json:"gid"`
	// User is the account with UID, or the one the import would create.
	User string `json:"user"`
	// UserExists says User already has UID; otherwise creating it needs
	// the admin's confirmation (ImportUnraidRequest.CreateOwner).
	UserExists bool `json:"userExists"`
	// Group is the group with GID; empty when there is none.
	Group         string `json:"group,omitempty"`
	FileMode      string `json:"fileMode"`
	DirectoryMode string `json:"directoryMode"`
	// Problem, when set, says why ownership cannot be kept on this server
	// (the ID or the name belongs to another account).
	Problem string `json:"problem,omitempty"`
	// Unwritable lists share folders that user UID and group GID cannot
	// write into: new files there would fail until the folder is changed.
	Unwritable []string `json:"unwritable,omitempty"`
}

// KeepUnraidOwnership makes a share's SMB export write new files as own
// says, whoever connects. Who may connect, read or write is unchanged.
func KeepUnraidOwnership(sh *Share, own UnraidOwnership) {
	if !sh.SMB.Enabled {
		return
	}
	sh.SMB.ForceUser, sh.SMB.ForceGroup = own.User, own.Group
	sh.SMB.CreateMask, sh.SMB.ForceCreateMode = own.FileMode, own.FileMode
	sh.SMB.DirectoryMask, sh.SMB.ForceDirectoryMode = own.DirectoryMode, own.DirectoryMode
}

// ImportSharesRequest selects hand-written shares to import. With no Names
// and no All nothing is imported: callers preview instead.
type ImportSharesRequest struct {
	Names []string `json:"names,omitempty"`
	All   bool     `json:"all,omitempty"`
	// Acknowledge names shares whose Restrictions the caller accepts losing;
	// "*" acknowledges every selected share.
	Acknowledge []string `json:"acknowledge,omitempty"`
}

// ImportSharesResult reports an import.
type ImportSharesResult struct {
	Imported []string `json:"imported"`
	// Skipped lists shares an "all" import left out, with the reason.
	Skipped []string `json:"skipped,omitempty"`
	// Warnings repeat each imported share's warnings, prefixed by its name.
	Warnings []string `json:"warnings,omitempty"`
	// RemoveFrom lists the hand-written definitions now duplicated by the
	// imported shares; delete them and reload Samba and NFS.
	RemoveFrom []string `json:"removeFrom,omitempty"`
}

// remoteMountIDRe matches a remote mount's ID: one generated here or a name
// from a declarative file. The agent names the mount's credentials file after
// it, so it holds nothing that means something in a path or a mount option.
var remoteMountIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func (m *RemoteMount) Validate() error {
	if !remoteMountIDRe.MatchString(m.ID) {
		return fmt.Errorf("invalid remote mount ID %q: use up to 64 letters, digits, - and _", m.ID)
	}
	if !RemoteNameRe.MatchString(m.Name) {
		return fmt.Errorf("invalid remote mount name %q", m.Name)
	}
	if m.Protocol != "smb" && m.Protocol != "nfs" {
		return fmt.Errorf("protocol must be smb or nfs, got %q", m.Protocol)
	}
	if strings.TrimSpace(m.Source) == "" {
		return errors.New("source cannot be empty")
	}
	if err := ValidateAbsPath(m.Mountpoint); err != nil {
		return fmt.Errorf("mountpoint: %w", err)
	}
	return nil
}

func (r *AlertRoute) Validate() error {
	return r.validate(false)
}

// ValidateForRestore also accepts a deliberately omitted secret endpoint.
// All other settings must pass the same checks as a normal edit.
func (r *AlertRoute) ValidateForRestore() error {
	return r.validate(endpointIsSecret(r.Kind) && r.Endpoint == "" && slices.Contains(r.SecretFields, "endpoint"))
}

func (r *AlertRoute) validate(redactedEndpoint bool) error {
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("alert route name required")
	}
	switch r.Kind {
	case "ntfy", "discord", "slack", "gotify", "telegram", "webhook", "smtp", "pushover", "apprise", "heartbeat":
	default:
		return fmt.Errorf("unsupported alert route kind %q", r.Kind)
	}
	if !redactedEndpoint && strings.TrimSpace(r.Endpoint) == "" {
		return errors.New("endpoint required")
	}
	if err := r.validateKindFields(); err != nil {
		return err
	}
	if r.MinLevel == "" {
		r.MinLevel = "warning"
	}
	if r.MinLevel != "warning" && r.MinLevel != "critical" {
		return fmt.Errorf("invalid minLevel %q", r.MinLevel)
	}
	return nil
}

// validateKindFields checks what each route kind needs to deliver at all, so
// a destination saved through the API or a config import cannot be accepted
// and then fail on every alert.
func (r *AlertRoute) validateKindFields() error {
	endpoint := strings.TrimSpace(r.Endpoint)
	switch r.Kind {
	case "smtp":
		if host, port, err := net.SplitHostPort(endpoint); err != nil || host == "" || port == "" {
			return errors.New("smtp endpoint must be host:port")
		}
		if err := validateSMTPConfig(r.Config); err != nil {
			return err
		}
	case "pushover":
		// The endpoint is the user key, or the API URL with config.user.
		if strings.Contains(endpoint, "://") {
			if err := validateHTTPURL("pushover endpoint", endpoint); err != nil {
				return err
			}
			if strings.TrimSpace(r.Config["user"]) == "" {
				return errors.New("pushover route with an API URL endpoint requires config.user")
			}
		}
	default:
		if endpoint != "" {
			if err := validateHTTPURL(r.Kind+" endpoint", endpoint); err != nil {
				return err
			}
		}
	}
	if r.Kind == "heartbeat" {
		if err := validateHeartbeatConfig(r.Config); err != nil {
			return err
		}
	}
	if r.Kind == "telegram" && strings.TrimSpace(r.Config["chatId"]) == "" {
		return errors.New("telegram route requires config.chatId")
	}
	for _, key := range []string{"failEndpoint", "apiUrl"} {
		if v := strings.TrimSpace(r.Config[key]); v != "" {
			if err := validateHTTPURL("config."+key, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateHTTPURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s must be an http(s) URL", field)
	}
	return nil
}
