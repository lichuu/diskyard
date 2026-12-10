// Package model defines what a share is and which values are acceptable.
//
// Everything in a Share ends up as text in a Samba or NFS config file, so the
// validation here is the injection boundary: a value that passes Validate can
// be written into a generated file without changing that file's structure.
package model

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// State is everything diskyard stores. Revision increases on every change and
// lets a client detect that it is editing a stale copy.
type State struct {
	Revision int     `json:"revision"`
	Shares   []Share `json:"shares"`
}

type Share struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Comment string `json:"comment"`
	SMB     SMB    `json:"smb"`
	NFS     NFS    `json:"nfs"`
}

// SMB access modes, following the model Unraid users already know.
const (
	AccessPublic  = "public"  // anyone can read and write, no login
	AccessSecure  = "secure"  // anyone can read, listed users can write
	AccessPrivate = "private" // only listed users, each read-only or read-write
)

const (
	PermRW = "rw"
	PermRO = "ro"
)

type SMB struct {
	Enabled       bool              `json:"enabled"`
	Browseable    bool              `json:"browseable"`
	Access        string            `json:"access"`
	Users         map[string]string `json:"users"`
	ForceUser     string            `json:"forceUser"`
	ForceGroup    string            `json:"forceGroup"`
	CreateMask    string            `json:"createMask"`
	DirectoryMask string            `json:"directoryMask"`
	// RecycleBin moves files deleted over SMB into .recycle/<user> inside
	// the share (Samba's vfs_recycle). Nothing ever empties it.
	RecycleBin bool `json:"recycleBin"`
	// TimeMachine offers the share to Macs as a Time Machine backup
	// destination (Samba's vfs_fruit), a beta; see timemachine.go.
	// TimeMachineMaxGB caps what Time Machine may use, in GB; 0 is no
	// limit.
	TimeMachine      bool `json:"timeMachine"`
	TimeMachineMaxGB int  `json:"timeMachineMaxGB"`
	// WindowsACLs keeps Windows access lists set from Windows clients in
	// extended attributes (Samba's vfs_acl_xattr); see DESIGN.md, "Shares:
	// extra options, presets, import".
	WindowsACLs bool `json:"windowsAcls"`
	// Audit logs folders made, renames and deletions to the journal
	// (Samba's vfs_full_audit, journalctl -t smbd_audit).
	Audit bool `json:"audit"`
	// PreviousVersions shows the share's snapshots to Windows as Previous
	// Versions (Samba's vfs_shadow_copy2). Only a share whose folder is a
	// ZFS dataset or Btrfs subvolume of its own can have it.
	PreviousVersions bool `json:"previousVersions"`
	// PreviousVersionsFrom is where the snapshots are, zfs or btrfs; ""
	// while PreviousVersions is off. diskyard sets it from the share's
	// folder on every save and preview, replacing what a client sent, so
	// the files are written from the stored state alone.
	PreviousVersionsFrom string `json:"previousVersionsFrom"`
	// Extra holds smb.conf parameters beyond what diskyard models, by
	// name; only those in SMBOptions, each value checked by its kind.
	Extra map[string]string `json:"extra"`
}

const (
	SquashRoot = "root" // root on the client becomes anonymous (the NFS default)
	SquashNone = "none" // root on the client stays root
	SquashAll  = "all"  // every client user becomes anonymous
)

type NFS struct {
	Enabled bool        `json:"enabled"`
	Clients []NFSClient `json:"clients"`
	// FSID is needed only for filesystems without a stable device id, such as
	// a mergerfs pool. Zero means "not set".
	FSID int `json:"fsid"`
	// BrowseSnapshots lets NFS clients read the share's snapshots under
	// their mount (.zfs/snapshot or .snapshots), read-only whatever the
	// export allows. The folder must be a ZFS dataset or a Btrfs subvolume
	// of its own.
	BrowseSnapshots bool `json:"browseSnapshots"`
	// SnapshotsFrom is where the snapshots are, zfs or btrfs; "" while
	// BrowseSnapshots is off. diskyard sets it from the share's folder;
	// what a client sends is replaced.
	SnapshotsFrom string `json:"snapshotsFrom"`
}

type NFSClient struct {
	Host     string `json:"host"`
	ReadOnly bool   `json:"readOnly"`
	Squash   string `json:"squash"`
	AnonUID  *int   `json:"anonUid"`
	AnonGID  *int   `json:"anonGid"`
	Async    bool   `json:"async"`
}

var (
	shareNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	// UserNameRe matches the account names Debian's useradd accepts by default.
	UserNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	maskRe     = regexp.MustCompile(`^0[0-7]{3}$`)
	hostNameRe = regexp.MustCompile(`^(\*\.)?([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

// userNameRule says in words what UserNameRe allows.
const userNameRule = "up to 32 lowercase letters, digits, _ or -, starting with a letter or _"

// Section names Samba gives a special meaning to.
var reservedNames = map[string]bool{"global": true, "homes": true, "printers": true}

const (
	maxPathLen    = 1024
	maxCommentLen = 200
	maxAnonID     = 4294967294
	maxFSID       = 2147483647
)

// hasControl reports whether s holds a control character. A newline in any
// value would start a new line in a generated file.
func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 {
			return true
		}
	}
	return false
}

// ValidatePath checks the text of a share path. Whether the directory exists
// and where it may live is checked separately against the filesystem.
func ValidatePath(p string) error {
	switch {
	case p == "":
		return errors.New("path is required")
	case len(p) > maxPathLen:
		return fmt.Errorf("path is longer than %d bytes", maxPathLen)
	case !strings.HasPrefix(p, "/"):
		return errors.New("path must start with /")
	case !utf8.ValidString(p):
		return errors.New("path is not valid UTF-8")
	case hasControl(p):
		return errors.New("path contains a control character")
	case strings.ContainsAny(p, "%\"\\"):
		// % is expanded by Samba, a trailing \ continues the line, and quotes
		// are stripped; none of them survive a config file unchanged.
		return errors.New(`path can't contain %, " or \`)
	case p != strings.TrimSpace(p):
		return errors.New("path can't start or end with a space")
	case strings.Contains(p, "  "):
		// Samba's parser merges a run of spaces into one, so it would serve
		// a different directory from the one stored.
		return errors.New("path can't contain two spaces in a row")
	case filepath.Clean(p) != p:
		return fmt.Errorf("write the path as %s", filepath.Clean(p))
	case p == "/":
		return errors.New("the filesystem root can't be shared")
	}
	return nil
}

func validateComment(c string) error {
	switch {
	case len(c) > maxCommentLen:
		return fmt.Errorf("comment is longer than %d bytes", maxCommentLen)
	case !utf8.ValidString(c):
		return errors.New("comment is not valid UTF-8")
	case hasControl(c):
		return errors.New("comment contains a control character")
	case strings.ContainsAny(c, "%\"\\"):
		// Same reasons as for a path; DESIGN.md promises no quote reaches Samba.
		return errors.New(`comment can't contain %, " or \`)
	case c != strings.TrimSpace(c):
		return errors.New("comment can't start or end with a space")
	case strings.Contains(c, "  "):
		return errors.New("comment can't contain two spaces in a row")
	}
	return nil
}

// ValidateHost accepts what exports(5) accepts as a client, minus netgroups:
// "*", an IP address, a network in CIDR form, or a host name with an optional
// leading "*." wildcard.
func ValidateHost(h string) error {
	if h == "" {
		return errors.New("client is required")
	}
	if h == "*" {
		return nil
	}
	if net.ParseIP(h) != nil {
		return nil
	}
	if strings.Contains(h, "/") {
		if _, _, err := net.ParseCIDR(h); err != nil {
			return fmt.Errorf("client %q must be a network in CIDR form, such as 192.0.2.0/24", h)
		}
		return nil
	}
	if len(h) > 253 || !hostNameRe.MatchString(h) {
		return fmt.Errorf("client %q isn't an IP address, network or host name", h)
	}
	return nil
}

// ValidateShareHost checks the host people type before a share's name, such
// as "nas" or "files.example.com": no spaces, no slashes, at most 253
// characters. It is shown as it was typed, so nothing here rewrites it.
func ValidateShareHost(h string) error {
	switch {
	case h == "":
		return errors.New("host is required")
	case len(h) > 253:
		return fmt.Errorf("host is longer than 253 characters")
	case hasControl(h):
		return errors.New("host contains a control character")
	case strings.ContainsAny(h, " /"):
		return errors.New("host can't contain a space or /")
	}
	return nil
}

func (s *SMB) validate() error {
	// Extra options are checked even while SMB is off: nothing else stops
	// them reaching the file the moment it is turned on.
	if err := s.validateExtras(); err != nil {
		return err
	}
	switch {
	case s.PreviousVersions && s.PreviousVersionsFrom != VersionsZFS && s.PreviousVersionsFrom != VersionsBtrfs:
		return errors.New("previous versions need a folder that is its own ZFS dataset or Btrfs subvolume")
	case !s.PreviousVersions && s.PreviousVersionsFrom != "":
		return errors.New("previousVersionsFrom is set only while previous versions are on")
	}
	if err := s.validateTimeMachineSize(); err != nil {
		return err
	}
	if !s.Enabled {
		return nil
	}
	switch s.Access {
	case AccessPublic:
		if len(s.Users) > 0 {
			return errors.New("a public share can't list users; remove them or choose secure or private access")
		}
	case AccessSecure:
		for _, u := range s.UsersOf("") {
			if perm := s.Users[u]; perm != PermRW {
				return fmt.Errorf("on a secure share, user %q must be read-write because everyone can already read", u)
			}
		}
	case AccessPrivate:
		if len(s.Users) == 0 {
			return errors.New("a private share needs at least one user")
		}
		for _, u := range s.UsersOf("") {
			if perm := s.Users[u]; perm != PermRW && perm != PermRO {
				return fmt.Errorf("user %q has unknown permission %q", u, perm)
			}
		}
	default:
		return fmt.Errorf("unknown SMB access mode %q", s.Access)
	}
	// Ordered checks, so the same input always gives the same message.
	for _, u := range s.UsersOf("") {
		if !UserNameRe.MatchString(u) {
			return fmt.Errorf("user name %q must be "+userNameRule, u)
		}
	}
	for _, f := range [][2]string{{"force user", s.ForceUser}, {"force group", s.ForceGroup}} {
		if f[1] != "" && !UserNameRe.MatchString(f[1]) {
			return fmt.Errorf("%s %q must be "+userNameRule, f[0], f[1])
		}
	}
	for _, f := range [][2]string{{"create mask", s.CreateMask}, {"directory mask", s.DirectoryMask}} {
		if f[1] != "" && !maskRe.MatchString(f[1]) {
			return fmt.Errorf("%s %q must be four octal digits starting with 0, such as 0664", f[0], f[1])
		}
	}
	return s.validateTimeMachine()
}

// VFSModules lists the Samba vfs modules a share loads, in the order Samba
// stacks them (the first is nearest the client), or nil for none.
// full_audit comes first so it records each request as the client made it,
// with the outcome the client got (a delete, not the recycle bin's rename);
// recycle comes last, nearest the filesystem, so the access check of
// acl_xattr above it has already passed when it moves a file away.
// shadow_copy2 comes right after full_audit: it turns a path holding an
// @GMT token into the path inside the snapshot, so acl_xattr reads the ACL
// of the file as it was then and recycle never sees a snapshot path (a
// snapshot is read-only anyway). fruit streams_xattr (Time Machine) come
// next, in the order vfs_fruit documents, so the Apple streams are dealt
// with before the access list and the recycle bin see a file.
func (s *SMB) VFSModules() []string {
	var mods []string
	if s.Audit {
		mods = append(mods, "full_audit")
	}
	if s.PreviousVersions {
		mods = append(mods, "shadow_copy2")
	}
	if s.TimeMachine {
		mods = append(mods, TimeMachineModules...)
	}
	if s.WindowsACLs {
		mods = append(mods, "acl_xattr")
	}
	if s.RecycleBin {
		mods = append(mods, "recycle")
	}
	return mods
}

func (n *NFS) validate() error {
	switch {
	case n.BrowseSnapshots && n.SnapshotsFrom != VersionsZFS && n.SnapshotsFrom != VersionsBtrfs:
		return errors.New("browsing snapshots over NFS needs a folder that is its own ZFS dataset or Btrfs subvolume")
	case !n.BrowseSnapshots && n.SnapshotsFrom != "":
		return errors.New("snapshotsFrom is set only while browseSnapshots is on")
	}
	if !n.Enabled {
		return nil
	}
	if len(n.Clients) == 0 {
		return errors.New("an NFS export needs at least one client")
	}
	if n.FSID < 0 || n.FSID > maxFSID {
		return fmt.Errorf("fsid must be between 1 and %d, or 0 for none", maxFSID)
	}
	seen := map[string]bool{}
	for _, c := range n.Clients {
		if err := ValidateHost(c.Host); err != nil {
			return err
		}
		key := strings.ToLower(c.Host)
		if seen[key] {
			return fmt.Errorf("client %q is listed twice", c.Host)
		}
		seen[key] = true
		switch c.Squash {
		case SquashRoot, SquashNone, SquashAll:
		default:
			return fmt.Errorf("client %q: squash must be root, none or all, not %q", c.Host, c.Squash)
		}
		for _, f := range []struct {
			label string
			id    *int
		}{{"anonuid", c.AnonUID}, {"anongid", c.AnonGID}} {
			// int64 so the bound still compiles where int is 32 bits.
			if f.id != nil && (*f.id < 0 || int64(*f.id) > maxAnonID) {
				return fmt.Errorf("client %q: %s must be between 0 and %d", c.Host, f.label, int64(maxAnonID))
			}
		}
	}
	return nil
}

// ValidName reports whether name follows the share name rule: 1-63
// characters, letters, digits, dot, dash or underscore, starting with a
// letter or digit. API keys are named by the same rule.
func ValidName(name string) bool { return shareNameRe.MatchString(name) }

// Validate checks one share on its own.
func (s *Share) Validate() error {
	if !shareNameRe.MatchString(s.Name) {
		return errors.New("share name must be 1-63 letters, digits, dots, dashes or underscores, starting with a letter or digit")
	}
	if reservedNames[strings.ToLower(s.Name)] {
		return fmt.Errorf("share name %q is reserved by Samba", s.Name)
	}
	if err := ValidatePath(s.Path); err != nil {
		return err
	}
	if err := validateComment(s.Comment); err != nil {
		return err
	}
	if err := s.SMB.validate(); err != nil {
		return err
	}
	return s.NFS.validate()
}

// Validate checks every share and the rules that span shares.
func (st *State) Validate() error {
	names := map[string]bool{}
	nfsPaths := map[string]string{}
	fsids := map[int]string{}
	for i := range st.Shares {
		s := &st.Shares[i]
		if err := s.Validate(); err != nil {
			return fmt.Errorf("share %q: %w", s.Name, err)
		}
		key := strings.ToLower(s.Name)
		if names[key] {
			return fmt.Errorf("share name %q is used twice (names ignore case)", s.Name)
		}
		names[key] = true
		if s.NFS.Enabled {
			if other, dup := nfsPaths[s.Path]; dup {
				return fmt.Errorf("shares %q and %q both export %s over NFS; a folder can be exported only once", other, s.Name, s.Path)
			}
			nfsPaths[s.Path] = s.Name
			if s.NFS.FSID != 0 {
				if other, dup := fsids[s.NFS.FSID]; dup {
					return fmt.Errorf("shares %q and %q use the same fsid %d", other, s.Name, s.NFS.FSID)
				}
				fsids[s.NFS.FSID] = s.Name
			}
		}
	}
	return nil
}

// Find returns the index of the share with this name (case-insensitive), or -1.
func (st *State) Find(name string) int {
	for i := range st.Shares {
		if strings.EqualFold(st.Shares[i].Name, name) {
			return i
		}
	}
	return -1
}

// Sorted returns the shares ordered by name, ignoring case.
func (st *State) Sorted() []Share {
	// Never nil, so an empty list encodes as [] rather than null.
	out := append(make([]Share, 0, len(st.Shares)), st.Shares...)
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// UsersOf returns the names of the users a share refers to, sorted.
func (s *SMB) UsersOf(perm string) []string {
	var out []string
	for u, p := range s.Users {
		if perm == "" || p == perm {
			out = append(out, u)
		}
	}
	sort.Strings(out)
	return out
}

// SharesUsing lists the shares whose SMB access list names this user.
func (st *State) SharesUsing(user string) []string {
	var out []string
	for _, s := range st.Sorted() {
		if _, ok := s.SMB.Users[user]; ok {
			out = append(out, s.Name)
		}
	}
	return out
}
