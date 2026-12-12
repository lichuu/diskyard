package domain

import (
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	AccessPublic   = "public"
	AccessReadOnly = "readonly"
	AccessSecure   = "secure"
	AccessPrivate  = "private"

	PermRW = "rw"
	PermRO = "ro"

	SquashRoot = "root"
	SquashNone = "none"
	SquashAll  = "all"
)

var (
	ShareNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	UserNameRe  = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	MaskRe      = regexp.MustCompile(`^0[0-7]{3}$`)
	HostnameRe  = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
	DevPathRe   = regexp.MustCompile(`^/dev/[A-Za-z0-9_][A-Za-z0-9._-]*(?:/[A-Za-z0-9_][A-Za-z0-9._-]*)*$`)
)

// Share represents a managed SMB and/or NFS share.
type Share struct {
	ID        string    `json:"id,omitempty"`
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Comment   string    `json:"comment,omitempty"`
	SMB       SMBConfig `json:"smb"`
	NFS       NFSConfig `json:"nfs"`
	Revision  int64     `json:"revision,omitempty"`
	UpdatedAt string    `json:"updatedAt,omitempty"`
}

// SMBConfig configures the Samba export for a share.
type SMBConfig struct {
	Enabled              bool              `json:"enabled"`
	Browseable           bool              `json:"browseable"`
	Access               string            `json:"access"` // public | readonly | secure | private
	Users                map[string]string `json:"users,omitempty"`
	ForceUser            string            `json:"forceUser,omitempty"`
	ForceGroup           string            `json:"forceGroup,omitempty"`
	CreateMask           string            `json:"createMask,omitempty"`
	DirectoryMask        string            `json:"directoryMask,omitempty"`
	RecycleBin           bool              `json:"recycleBin"`
	RecycleRetentionDays int               `json:"recycleRetentionDays,omitempty"`
	TimeMachine          bool              `json:"timeMachine"`
	TimeMachineMaxGB     int               `json:"timeMachineMaxGb,omitempty"`
	WindowsACLs          bool              `json:"windowsAcls"`
	Audit                bool              `json:"audit"`
	PreviousVersions     bool              `json:"previousVersions,omitempty"`
	// PreviousVersionsBackend says where the share's snapshots live for
	// Windows Previous Versions: "zfs" (the default) reads .zfs/snapshot,
	// "btrfs" reads .snapshots.
	PreviousVersionsBackend string            `json:"previousVersionsBackend,omitempty"`
	Extra                   map[string]string `json:"extra,omitempty"`
}

// NFSConfig configures the kernel NFS export for a share.
type NFSConfig struct {
	Enabled bool        `json:"enabled"`
	Clients []NFSClient `json:"clients,omitempty"`
	FSID    int         `json:"fsid,omitempty"`
}

// NFSClient is one host/CIDR rule in an NFS export.
type NFSClient struct {
	Host     string `json:"host"`
	ReadOnly bool   `json:"readOnly"`
	Squash   string `json:"squash"` // root | none | all
	AnonUID  *int   `json:"anonUid,omitempty"`
	AnonGID  *int   `json:"anonGid,omitempty"`
	Async    bool   `json:"async"`
}

// ShareUser is a Samba / share user account.
type ShareUser struct {
	Name        string `json:"name"`
	UID         int    `json:"uid"`
	Managed     bool   `json:"managed"`
	LinkedEmail string `json:"linkedEmail,omitempty"`
}

// FolderEntry is one directory listed under a share root.
type FolderEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Owner   string `json:"owner"`
	Group   string `json:"group"`
	Mode    string `json:"mode"`
	HasACLs bool   `json:"hasAcls"`
	IsMount bool   `json:"isMount"`
	FSType  string `json:"fsType,omitempty"`
}

// ACLEntry is one named POSIX ACL entry.
type ACLEntry struct {
	Kind string `json:"kind"` // "user" | "group"
	Name string `json:"name"`
	Perm string `json:"perm"` // "rwx", "rx", "r", "---", etc.
}

// FolderPerms describes owner, group, mode, and POSIX ACLs of a directory.
type FolderPerms struct {
	Path       string     `json:"path"`
	Owner      string     `json:"owner"`
	Group      string     `json:"group"`
	Mode       string     `json:"mode"` // e.g. "2775"
	SetGID     bool       `json:"setGid"`
	ACL        []ACLEntry `json:"acl"`
	DefaultACL []ACLEntry `json:"defaultAcl"`
	ACLSupport bool       `json:"aclSupport"`
}

// SetFolderPermsRequest changes owner, group, mode, and/or POSIX ACLs.
type SetFolderPermsRequest struct {
	Path       string     `json:"path"`
	Owner      string     `json:"owner,omitempty"`
	Group      string     `json:"group,omitempty"`
	Mode       string     `json:"mode,omitempty"`
	ACL        []ACLEntry `json:"acl,omitempty"`
	DefaultACL []ACLEntry `json:"defaultAcl,omitempty"`
	Recursive  bool       `json:"recursive"`
}

// Validate checks a share against all injection and configuration invariants.
func (s *Share) Validate() error {
	if !ShareNameRe.MatchString(s.Name) {
		return fmt.Errorf("invalid share name %q: must be 1-63 letters, digits, dot, dash or underscore", s.Name)
	}
	if strings.EqualFold(s.Name, "global") || strings.EqualFold(s.Name, "homes") || strings.EqualFold(s.Name, "printers") {
		return fmt.Errorf("share name %q is reserved by Samba", s.Name)
	}
	if err := ValidateAbsPath(s.Path); err != nil {
		return fmt.Errorf("share path: %w", err)
	}
	if s.SMB.Enabled && !isSafeSambaValue(s.Path) {
		return errors.New("share path cannot contain %, quotes, backslashes, or control characters when SMB is enabled")
	}
	if !isSafeSambaValue(s.Comment) || len(s.Comment) > 200 {
		return errors.New("comment must be <= 200 chars without control characters, quotes, %, or backslashes")
	}
	if !s.SMB.Enabled && !s.NFS.Enabled {
		return errors.New("share must enable at least SMB or NFS")
	}
	if s.SMB.Enabled {
		if err := s.SMB.Validate(); err != nil {
			return fmt.Errorf("smb: %w", err)
		}
	}
	if s.NFS.Enabled {
		if err := s.NFS.Validate(); err != nil {
			return fmt.Errorf("nfs: %w", err)
		}
	}
	return nil
}

// Validate checks Samba configuration values before rendering.
func (c *SMBConfig) Validate() error {
	switch c.Access {
	case AccessPublic:
		if len(c.Users) > 0 {
			return errors.New("public share cannot list per-user permissions")
		}
	case AccessReadOnly:
		if len(c.Users) > 0 {
			return errors.New("readonly share cannot list per-user permissions")
		}
	case AccessSecure:
		if len(c.Users) == 0 {
			return errors.New("secure share requires at least one writer")
		}
		for u, perm := range c.Users {
			if !UserNameRe.MatchString(u) {
				return fmt.Errorf("invalid share user %q", u)
			}
			if perm != PermRW {
				return fmt.Errorf("secure share user %q must be rw", u)
			}
		}
	case AccessPrivate:
		if len(c.Users) == 0 {
			return errors.New("private share requires at least one user")
		}
		for u, perm := range c.Users {
			if !UserNameRe.MatchString(u) {
				return fmt.Errorf("invalid share user %q", u)
			}
			if perm != PermRW && perm != PermRO {
				return fmt.Errorf("invalid permission %q for user %q", perm, u)
			}
		}
	default:
		return fmt.Errorf("invalid access mode %q (want public, readonly, secure, or private)", c.Access)
	}
	if c.ForceUser != "" {
		if !UserNameRe.MatchString(c.ForceUser) || c.ForceUser == "root" {
			return fmt.Errorf("invalid force user %q", c.ForceUser)
		}
	}
	if c.ForceGroup != "" && !UserNameRe.MatchString(c.ForceGroup) {
		return fmt.Errorf("invalid force group %q", c.ForceGroup)
	}
	if c.CreateMask != "" && !MaskRe.MatchString(c.CreateMask) {
		return fmt.Errorf("invalid create mask %q", c.CreateMask)
	}
	if c.DirectoryMask != "" && !MaskRe.MatchString(c.DirectoryMask) {
		return fmt.Errorf("invalid directory mask %q", c.DirectoryMask)
	}
	if c.RecycleRetentionDays < 0 || c.RecycleRetentionDays > 3650 {
		return errors.New("recycle retention days must be between 0 and 3650")
	}
	if c.TimeMachine {
		if c.Access != AccessPrivate {
			return errors.New("Time Machine requires private access")
		}
		if c.RecycleBin {
			return errors.New("Time Machine cannot be combined with recycle bin")
		}
		if c.PreviousVersions {
			return errors.New("Time Machine cannot be combined with Previous Versions")
		}
	}
	switch c.PreviousVersionsBackend {
	case "", "zfs", "btrfs":
	default:
		return fmt.Errorf("invalid Previous Versions backend %q (want zfs or btrfs)", c.PreviousVersionsBackend)
	}
	if c.TimeMachineMaxGB < 0 || c.TimeMachineMaxGB > 1_000_000 {
		return errors.New("timeMachineMaxGb out of range")
	}
	for k, v := range c.Extra {
		if !isSafeSambaKey(k) || !isSafeSambaValue(v) {
			return fmt.Errorf("unsafe Samba extra option %q", k)
		}
	}
	return nil
}

// Validate checks NFS export clients and options.
func (c *NFSConfig) Validate() error {
	if len(c.Clients) == 0 {
		return errors.New("NFS export requires at least one client")
	}
	seen := make(map[string]bool, len(c.Clients))
	for _, cl := range c.Clients {
		if err := ValidateNFSHost(cl.Host); err != nil {
			return err
		}
		key := strings.ToLower(cl.Host)
		if seen[key] {
			return fmt.Errorf("duplicate NFS client %q", cl.Host)
		}
		seen[key] = true
		switch cl.Squash {
		case SquashRoot, SquashNone, SquashAll:
		default:
			return fmt.Errorf("invalid squash %q for %q", cl.Squash, cl.Host)
		}
		if cl.AnonUID != nil && (*cl.AnonUID < 0 || *cl.AnonUID > 65534) {
			return fmt.Errorf("invalid anonUid for %q", cl.Host)
		}
		if cl.AnonGID != nil && (*cl.AnonGID < 0 || *cl.AnonGID > 65534) {
			return fmt.Errorf("invalid anonGid for %q", cl.Host)
		}
	}
	if c.FSID < 0 {
		return errors.New("fsid must be non-negative")
	}
	return nil
}

// ValidateAbsPath ensures a path is clean, absolute, and contains no control characters.
func ValidateAbsPath(p string) error {
	if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("must be a clean absolute path, got %q", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\n' || r == '\r' {
			return errors.New("path contains control characters")
		}
	}
	return nil
}

// ValidateNFSHost validates "*", IP, CIDR, or hostname/wildcard hostname.
func ValidateNFSHost(h string) error {
	if h == "*" {
		return nil
	}
	if addr, err := netip.ParseAddr(h); err == nil && addr.Zone() == "" {
		return nil
	}
	if pfx, err := netip.ParsePrefix(h); err == nil && pfx.Addr().Zone() == "" {
		return nil
	}
	if len(h) <= 253 && HostnameRe.MatchString(h) {
		return nil
	}
	return fmt.Errorf("invalid NFS host %q", h)
}

// ValidatePassword checks share user password constraints.
func ValidatePassword(pw string) error {
	if len(pw) < 8 || len(pw) > 256 {
		return errors.New("password must be 8-256 bytes")
	}
	for _, r := range pw {
		if r < 0x20 || r == 0x7f {
			return errors.New("password cannot contain control characters")
		}
	}
	return nil
}

func isSafeSambaValue(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '%' || r == '"' || r == '\\' || r == '\n' || r == '\r' {
			return false
		}
	}
	return true
}

var blockedSambaExtraKeys = map[string]bool{
	"include":        true,
	"config file":    true,
	"panic action":   true,
	"magic output":   true,
	"passwd program": true,
	"admin users":    true,
	"path":           true,
	"directory":      true,
	"copy":           true,
	"guest ok":       true,
	"public":         true,
	"read only":      true,
	"writeable":      true,
	"writable":       true,
	"valid users":    true,
	"invalid users":  true,
	"write list":     true,
	"read list":      true,
	"force user":     true,
	"force group":    true,
	"vfs objects":    true,
	"vfs object":     true,
}

func isSafeSambaKey(s string) bool {
	if s == "" || len(s) > 64 || strings.TrimSpace(s) != s {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	prevSpace := false
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == ' ' || r == '_' || r == ':' || r == '-') {
			return false
		}
		if r == ' ' {
			if prevSpace {
				return false
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
	}
	norm := strings.Join(strings.Fields(s), " ")
	if blockedSambaExtraKeys[norm] {
		return false
	}
	if strings.Contains(norm, "exec") || strings.Contains(norm, "command") || strings.Contains(norm, "script") {
		return false
	}
	return true
}
