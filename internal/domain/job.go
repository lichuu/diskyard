package domain

import "encoding/json"

// SystemConfig is the single unified configuration stored in SQLite (no
// config.json vs settings.json split). If started with --declarative,
// specified sections are marked read-only in the UI.
type SystemConfig struct {
	ShareRoots   []string    `json:"shareRoots"`
	ShareHost    string      `json:"shareHost,omitempty"`
	PublicURL    string      `json:"publicUrl,omitempty"`
	SambaMain    string      `json:"sambaMain"`
	SambaInclude string      `json:"sambaInclude"`
	NFSExports   string      `json:"nfsExports"`
	OIDC         *OIDCConfig `json:"oidc,omitempty"`
	Declarative  bool        `json:"declarative"`
}

// OIDCConfig configures external OIDC SSO (delegating auth to Pocket ID,
// Authentik, Authelia, Keycloak, etc. — no custom OAuth 2.1 AS).
type OIDCConfig struct {
	Enabled     bool     `json:"enabled"`
	Name        string   `json:"name"`
	Issuer      string   `json:"issuer"`
	ClientID    string   `json:"clientId"`
	RedirectURL string   `json:"redirectUrl"`
	AdminGroups []string `json:"adminGroups,omitempty"`
	HasSecret   bool     `json:"hasSecret"`
}

// DefaultConfig returns sensible Linux defaults.
func DefaultConfig() SystemConfig {
	return SystemConfig{
		ShareRoots:   []string{"/srv", "/mnt"},
		SambaMain:    "/etc/samba/smb.conf",
		SambaInclude: "/etc/samba/diskyard.conf",
		NFSExports:   "/etc/exports.d/diskyard.exports",
	}
}

// ServiceStatus describes Samba / NFS / Agent readiness.
type ServiceStatus struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Active    bool   `json:"active"`
	// BootEnabled reports whether the unit starts at boot; nil when unknown.
	BootEnabled *bool  `json:"bootEnabled,omitempty"`
	Message     string `json:"message,omitempty"`
}

// HostStatus is returned by the privileged host agent.
type HostStatus struct {
	Hostname      string        `json:"hostname"`
	Mode          string        `json:"mode"` // "linux" | "mock"
	SMB           ServiceStatus `json:"smb"`
	NFS           ServiceStatus `json:"nfs"`
	IncludeActive bool          `json:"includeActive"`
	InSync        bool          `json:"inSync"`
	Warnings      []string      `json:"warnings"`
}

// ApplyResult is returned after applying rendered SMB/NFS configs.
type ApplyResult struct {
	Applied  bool     `json:"applied"`
	Warnings []string `json:"warnings"`
	SMBText  string   `json:"smbText,omitempty"`
	NFSText  string   `json:"nfsText,omitempty"`
}

// Job is a unified scheduled or on-demand task definition across backups,
// snapshots, scrubs, replication, cloud mirrors, recycle pruning, and restores.
type Job struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Kind      string          `json:"kind"`     // snap | backup.restic | mirror.rclone | repl.zfs | maint.scrub | recycle.prune | storage.op
	Schedule  string          `json:"schedule"` // cron expression or "" for manual only
	Enabled   bool            `json:"enabled"`
	Spec      json.RawMessage `json:"spec"`
	CreatedAt string          `json:"createdAt"`
	UpdatedAt string          `json:"updatedAt"`
	LastRun   *JobRun         `json:"lastRun,omitempty"`
}

// JobRun records one execution of a Job.
type JobRun struct {
	ID         string `json:"id"`
	JobID      string `json:"jobId"`
	JobName    string `json:"jobName,omitempty"`
	Kind       string `json:"kind"`
	Trigger    string `json:"trigger"` // manual | schedule | api
	Status     string `json:"status"`  // running | ok | failed | canceled
	Summary    string `json:"summary,omitempty"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
	DurationMs int64  `json:"durationMs"`
}

// AuditEntry is an immutable audit log row in SQLite.
type AuditEntry struct {
	ID        int64  `json:"id"`
	Timestamp string `json:"timestamp"`
	Actor     string `json:"actor"`
	Role      string `json:"role"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Outcome   string `json:"outcome"` // ok | error | denied
	Detail    string `json:"detail,omitempty"`
}

// APIKey is a scoped bearer token for scripts and MCP clients.
type APIKey struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Prefix     string   `json:"prefix"`
	Scopes     []string `json:"scopes"` // read | shares:write | users:write | storage:write | jobs:run | admin
	CreatedAt  string   `json:"createdAt"`
	LastUsedAt string   `json:"lastUsedAt,omitempty"`
}

// SessionInfo describes the authenticated user for the UI.
type SessionInfo struct {
	Authenticated bool   `json:"authenticated"`
	Actor         string `json:"actor,omitempty"`
	Role          string `json:"role,omitempty"` // admin | viewer | member
	AuthMethod    string `json:"authMethod,omitempty"`
	OIDCEnabled   bool   `json:"oidcEnabled"`
	OIDCName      string `json:"oidcName,omitempty"`
	SetupRequired bool   `json:"setupRequired"`
	Mode          string `json:"mode"` // linux | mock
	Version       string `json:"version"`
}
