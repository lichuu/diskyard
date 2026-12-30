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
	// NoBackup marks a share that needs no backup: it is never reported as
	// not backed up.
	NoBackup bool `json:"noBackup,omitempty"`
}

// SMBConfig configures the Samba export for a share.
type SMBConfig struct {
	Enabled       bool              `json:"enabled"`
	Browseable    bool              `json:"browseable"`
	Access        string            `json:"access"` // public | readonly | secure | private
	Users         map[string]string `json:"users,omitempty"`
	ForceUser     string            `json:"forceUser,omitempty"`
	ForceGroup    string            `json:"forceGroup,omitempty"`
	CreateMask    string            `json:"createMask,omitempty"`
	DirectoryMask string            `json:"directoryMask,omitempty"`
	// ForceCreateMode and ForceDirectoryMode are permission bits Samba
	// always sets on new files and folders (0000 to 0777).
	ForceCreateMode    string `json:"forceCreateMode,omitempty"`
	ForceDirectoryMode string `json:"forceDirectoryMode,omitempty"`
	// InvalidUsers are accounts, or @groups, that can never connect, even
	// when the share's access would let them in.
	InvalidUsers []string `json:"invalidUsers,omitempty"`
	// HostsAllow and HostsDeny limit which addresses or networks may
	// connect: entries as for NFS clients, with EXCEPT between two.
	HostsAllow []string `json:"hostsAllow,omitempty"`
	HostsDeny  []string `json:"hostsDeny,omitempty"`
	// VetoFiles are file name patterns (* and ? allowed) that can't be seen
	// or opened over SMB, such as .DS_Store.
	VetoFiles []string `json:"vetoFiles,omitempty"`
	// ShowDotFiles shows names starting with a dot as ordinary files;
	// Samba marks them hidden by default.
	ShowDotFiles         bool `json:"showDotFiles,omitempty"`
	RecycleBin           bool `json:"recycleBin"`
	RecycleRetentionDays int  `json:"recycleRetentionDays,omitempty"`
	TimeMachine          bool `json:"timeMachine"`
	TimeMachineMaxGB     int  `json:"timeMachineMaxGb,omitempty"`
	WindowsACLs          bool `json:"windowsAcls"`
	Audit                bool `json:"audit"`
	PreviousVersions     bool `json:"previousVersions,omitempty"`
	// PreviousVersionsBackend says where the share's snapshots live for
	// Windows Previous Versions: "zfs" reads .zfs/snapshot, "btrfs" reads
	// .snapshots. Saving a share sets it from the share's folder, whatever
	// a client sent (see store.SaveShare).
	PreviousVersionsBackend string            `json:"previousVersionsBackend,omitempty"`
	Extra                   map[string]string `json:"extra,omitempty"`
}

// NFSConfig configures the kernel NFS export for a share.
type NFSConfig struct {
	Enabled bool        `json:"enabled"`
	Clients []NFSClient `json:"clients,omitempty"`
	// FSID names the exported filesystem to clients; needed only where the
	// filesystem has no stable device id, such as a mergerfs pool. 0 is
	// none. Two exports never share one.
	FSID int `json:"fsid,omitempty"`
}

const (
	// MaxAnonID is the largest uid or gid NFS can map anonymous users to
	// (2^32-2; 2^32-1 is the kernel's "no id").
	MaxAnonID = 4294967294
	// MaxFSID is the largest fsid exports(5) accepts as a number.
	MaxFSID = 2147483647
)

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
	Path  string `json:"path"`
	Owner string `json:"owner"` // a name, or the number when the id has no name
	Group string `json:"group"`
	// Mode is e.g. "2775". Its group digit is the owning group's own
	// permission, also when the folder has an ACL: then the mode bits on
	// disk hold the ACL mask, which is Mask here.
	Mode   string `json:"mode"`
	SetGID bool   `json:"setGid"`
	// Mask limits the named entries and the owning group ("rwx", "r-x"…);
	// "" when the folder has no named ACL entries.
	Mask       string     `json:"mask,omitempty"`
	ACL        []ACLEntry `json:"acl"`
	DefaultACL []ACLEntry `json:"defaultAcl"`
	ACLSupport bool       `json:"aclSupport"`
}

// SetFolderPermsRequest changes owner, group, mode, and/or POSIX ACLs.
//
// On the folder itself the mode is applied as given. With Recursive, every
// folder inside gets the same mode, and every file gets its read and write
// bits with execute kept only where the file already had it, and never a
// set-ID or sticky bit. Symbolic links, devices, other filesystems,
// snapshot folders and (unless IncludeHardLinks) files with more than one
// name are left alone.
type SetFolderPermsRequest struct {
	Path  string `json:"path"`
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
	Mode  string `json:"mode,omitempty"`
	// Mask sets the ACL mask; empty keeps it while the group and named
	// entries stay the same, and otherwise recomputes it as setfacl does.
	Mask       string     `json:"mask,omitempty"`
	ACL        []ACLEntry `json:"acl,omitzero" required:"false"`
	DefaultACL []ACLEntry `json:"defaultAcl,omitzero" required:"false"`
	Recursive  bool       `json:"recursive"`
	// IncludeHardLinks also changes files that have another name, which
	// may be outside the folder: a change to one name is a change to all.
	IncludeHardLinks bool `json:"includeHardLinks,omitempty"`
	// DryRun works out and reports the change without making it.
	DryRun bool `json:"dryRun,omitempty"`
}

// FolderPermsLimit is the most entries a recursive change looks at; a
// bigger tree is refused (use chown -R, chmod -R and setfacl -R there).
const FolderPermsLimit = 20000

// FolderPermsReport says what a permission change did, or would do.
type FolderPermsReport struct {
	Path    string `json:"path"`
	DryRun  bool   `json:"dryRun"`
	Folders int    `json:"folders"` // folders looked at, the folder itself included
	Files   int    `json:"files"`
	// ChangedFolders and ChangedFiles change (or would) in owner, group,
	// mode or ACL.
	ChangedFolders int `json:"changedFolders"`
	ChangedFiles   int `json:"changedFiles"`
	Skipped        int `json:"skipped"`
	HardLinks      int `json:"hardLinks"` // files left alone because they have more than one name
	Failed         int `json:"failed"`
	// Changes, SkippedPaths and Failures name the first 20 of each.
	Changes      []FolderPermsChange `json:"changes"`
	SkippedPaths []FolderPermsNote   `json:"skippedPaths"`
	Failures     []FolderPermsNote   `json:"failures"`
}

// FolderPermsChange is one entry's before and after, as "owner:group mode ACL".
type FolderPermsChange struct {
	Path   string `json:"path"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// FolderPermsNote is an entry left alone or that failed, and why.
type FolderPermsNote struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ShareFolder is what the host says about a share's folder.
type ShareFolder struct {
	Path   string `json:"path"`
	FSType string `json:"fsType"` // zfs, btrfs, ext4, …
	// OwnDataset is set when the folder is the root of a ZFS dataset or a
	// Btrfs subvolume, where its snapshots are.
	OwnDataset bool `json:"ownDataset"`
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
	if s.SMB.Enabled && strings.TrimSpace(s.Path) != s.Path {
		// Samba trims it, and would share another folder.
		return errors.New("an SMB share's folder cannot start or end with a space")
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
	} else if err := s.SMB.validateExtras(); err != nil {
		// Checked while SMB is off too: nothing else stops them reaching
		// the file the moment it is turned on.
		return fmt.Errorf("smb: %w", err)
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
	if c.ForceGroup != "" && (!UserNameRe.MatchString(c.ForceGroup) || c.ForceGroup == "root") {
		return fmt.Errorf("invalid force group %q", c.ForceGroup)
	}
	for _, f := range [][2]string{
		{"create mask", c.CreateMask}, {"directory mask", c.DirectoryMask},
		{"force create mode", c.ForceCreateMode}, {"force directory mode", c.ForceDirectoryMode},
	} {
		if f[1] != "" && !MaskRe.MatchString(f[1]) {
			return fmt.Errorf("invalid %s %q: four octal digits starting with 0, such as 0664", f[0], f[1])
		}
	}
	if err := validateUserList("invalid users", c.InvalidUsers); err != nil {
		return err
	}
	for _, u := range c.InvalidUsers {
		if _, listed := c.Users[u]; listed {
			return fmt.Errorf("%q is both a share user and a refused user", u)
		}
		if u == c.ForceUser {
			return fmt.Errorf("%q is both the force user and a refused user", u)
		}
	}
	if err := validateSambaHosts("hosts allow", c.HostsAllow); err != nil {
		return err
	}
	if err := validateSambaHosts("hosts deny", c.HostsDeny); err != nil {
		return err
	}
	if err := ValidateFilePatterns(c.VetoFiles); err != nil {
		return fmt.Errorf("blocked files %w", err)
	}
	if c.RecycleRetentionDays < 0 || c.RecycleRetentionDays > 3650 {
		return errors.New("recycle retention days must be between 0 and 3650")
	}
	if c.TimeMachine {
		if c.Access != AccessPrivate {
			return errors.New("Time Machine requires private access")
		}
		hasWriter := false
		for _, perm := range c.Users {
			hasWriter = hasWriter || perm == PermRW
		}
		if !hasWriter {
			return errors.New("Time Machine needs at least one user with read and write access")
		}
		if c.RecycleBin {
			return errors.New("Time Machine cannot be combined with recycle bin")
		}
		if c.PreviousVersions {
			return errors.New("Time Machine cannot be combined with Previous Versions")
		}
		if c.Extra["ea support"] == "no" {
			return errors.New(`Time Machine needs extended attributes; remove the extra option "ea support = no"`)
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
	return c.validateExtras()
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
		// int64 so the bound still compiles where int is 32 bits.
		if cl.AnonUID != nil && (*cl.AnonUID < 0 || int64(*cl.AnonUID) > MaxAnonID) {
			return fmt.Errorf("anonUid for %q must be between 0 and %d", cl.Host, int64(MaxAnonID))
		}
		if cl.AnonGID != nil && (*cl.AnonGID < 0 || int64(*cl.AnonGID) > MaxAnonID) {
			return fmt.Errorf("anonGid for %q must be between 0 and %d", cl.Host, int64(MaxAnonID))
		}
	}
	if c.FSID < 0 || c.FSID > MaxFSID {
		return fmt.Errorf("fsid must be between 1 and %d, or 0 for none", MaxFSID)
	}
	return nil
}

// ValidateShares checks every share and the rules that span shares: a name
// is used once (names ignore case, as Samba's do), a folder is exported over
// NFS by one share only (exportfs keeps one line per folder and drops the
// other's clients), and two exports never share an fsid (clients would mix
// up the two filesystems). V1 refused the same.
func ValidateShares(shares []Share) error {
	names := map[string]string{}
	nfsPaths := map[string]string{}
	fsids := map[int]string{}
	for i := range shares {
		sh := &shares[i]
		if err := sh.Validate(); err != nil {
			return fmt.Errorf("share %q: %w", sh.Name, err)
		}
		key := strings.ToLower(sh.Name)
		if other, dup := names[key]; dup {
			return fmt.Errorf("shares %q and %q have the same name (names ignore case)", other, sh.Name)
		}
		names[key] = sh.Name
		if !sh.NFS.Enabled {
			continue
		}
		if other, dup := nfsPaths[sh.Path]; dup {
			return fmt.Errorf("shares %q and %q both export %s over NFS; a folder can be exported by one share only, so add the clients to one of them", other, sh.Name, sh.Path)
		}
		nfsPaths[sh.Path] = sh.Name
		if sh.NFS.FSID != 0 {
			if other, dup := fsids[sh.NFS.FSID]; dup {
				return fmt.Errorf("shares %q and %q use the same NFS fsid %d; give each export its own", other, sh.Name, sh.NFS.FSID)
			}
			fsids[sh.NFS.FSID] = sh.Name
		}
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
