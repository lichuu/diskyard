package domain

import (
	"errors"
	"fmt"
	"regexp"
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

// BackupRestoreRequest restores files from a backup snapshot into a side-by-side target path (never overwriting live files).
type BackupRestoreRequest struct {
	Repo       string `json:"repo"`
	SnapshotID string `json:"snapshotId"`
	Include    string `json:"include,omitempty"`
	TargetDir  string `json:"targetDir"`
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
}

// ImportableShare is a hand-written share discovered in smb.conf or /etc/exports.
type ImportableShare struct {
	Share    Share    `json:"share"`
	Source   string   `json:"source"` // smb.conf | /etc/exports
	Warnings []string `json:"warnings,omitempty"`
}

func (m *RemoteMount) Validate() error {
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
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("alert route name required")
	}
	switch r.Kind {
	case "ntfy", "discord", "slack", "gotify", "telegram", "webhook", "smtp", "pushover", "apprise", "heartbeat":
	default:
		return fmt.Errorf("unsupported alert route kind %q", r.Kind)
	}
	if strings.TrimSpace(r.Endpoint) == "" {
		return errors.New("endpoint required")
	}
	if r.MinLevel == "" {
		r.MinLevel = "warning"
	}
	if r.MinLevel != "warning" && r.MinLevel != "critical" {
		return fmt.Errorf("invalid minLevel %q", r.MinLevel)
	}
	return nil
}
