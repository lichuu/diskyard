package model

import (
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Folders from other servers (DESIGN.md, "Folders from other servers"): an
// SMB share or NFS export of another server mounted at a folder here by a
// systemd mount unit diskyard writes. Every field below reaches a unit file
// or a credentials file, so each is held to a pattern that cannot be read
// as a mount option, a second line or a systemd specifier.

// The protocols of a remote folder.
const (
	RemoteSMB = "smb"
	RemoteNFS = "nfs"
)

// Remote is one folder from another server, as diskyard keeps it in its own
// record and as the API takes it. The password is never part of it.
type Remote struct {
	Protocol string `json:"protocol"`
	// Server is the other server: a host name or an IPv4 address, or for
	// NFS also an IPv6 address.
	Server string `json:"server"`
	// Share and Subfolder are SMB's: the share's name on the server and an
	// optional folder inside it.
	Share     string `json:"share,omitempty"`
	Subfolder string `json:"subfolder,omitempty"`
	// Export is NFS's: the exported path on the server.
	Export string `json:"export,omitempty"`
	// MountPoint is the folder here, inside the share roots.
	MountPoint string `json:"mountPoint"`
	ReadOnly   bool   `json:"readOnly"`
	// AllowExec turns noexec off: programs on the other server may then
	// be run from here.
	AllowExec bool `json:"allowExec"`
	// OnDemand connects when the folder is first used (an automount
	// unit) instead of at boot.
	OnDemand bool `json:"onDemand"`
	// Version is the protocol version, "" for automatic. SMB: 3.0, 3.02 or
	// 3.1.1 (never SMB1). NFS: 4.2, 4.1, 4 or 3.
	Version string `json:"version"`
	// User and Domain sign in to an SMB server; the password is in the
	// credentials file only.
	User   string `json:"user,omitempty"`
	Domain string `json:"domain,omitempty"`
	// Owner and Group are the local user and group an SMB folder's files
	// appear to belong to here. NFS keeps the server's owners.
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
}

// RemoteVersions are the versions offered, "" (automatic) first.
var RemoteVersions = map[string][]string{
	RemoteSMB: {"", "3.1.1", "3.02", "3.0"},
	RemoteNFS: {"", "4.2", "4.1", "4", "3"},
}

var (
	// A host name: dot-separated labels of letters, digits and inner
	// dashes. No wildcard, no underscore, nothing that could start an
	// option.
	remoteHostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
	// An SMB share name: letters, digits, $ (hidden shares), dots,
	// underscores, dashes and single inner spaces.
	smbShareRe = regexp.MustCompile(`^[A-Za-z0-9$._-]([A-Za-z0-9$._ -]{0,78}[A-Za-z0-9$._-])?$`)
	// One folder name inside an SMB share.
	smbFolderRe = regexp.MustCompile(`^[A-Za-z0-9._-]([A-Za-z0-9._ -]{0,253}[A-Za-z0-9._-])?$`)
	// One folder name of an NFS export path.
	nfsComponentRe = regexp.MustCompile(`^[A-Za-z0-9._+@-]{1,255}$`)
	// A user name to sign in to an SMB server: a Windows or Samba name, or
	// an email-like Microsoft account. No %, / or \, which mount.cifs would
	// read as a password or domain.
	remoteUserRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,103}$`)
	// A domain or workgroup.
	remoteDomainRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,254}$`)
	// A mount point: plain ASCII names, so the unit name and the mount
	// table read back unambiguously.
	mountPointRe = regexp.MustCompile(`^(/[A-Za-z0-9._+@-]+( [A-Za-z0-9._+@-]+)*)+$`)
)

// maxRemotePassword is the most a password may hold. mount.cifs takes up to
// 512 bytes; half of that is ample and leaves room for escaping it never
// needs.
const maxRemotePassword = 256

// ValidateRemoteServer checks a server name or address for the protocol.
func ValidateRemoteServer(protocol, s string) error {
	switch {
	case s == "":
		return errors.New("the server is required: a host name such as nas.example.com, or an address such as 192.0.2.10")
	case len(s) > 253:
		return errors.New("the server name is longer than 253 characters")
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		switch {
		case addr.Zone() != "":
			return errors.New("an address with a zone (%) cannot be used; use a host name or an address without one")
		case addr.Is4In6():
			return fmt.Errorf("write %s as %s", s, addr.Unmap())
		case addr.Is6() && protocol == RemoteSMB:
			return errors.New("an SMB server is given by host name or IPv4 address; for an IPv6-only server, use its host name")
		case addr.IsUnspecified() || addr.IsMulticast():
			return fmt.Errorf("%s is not the address of a server", s)
		}
		return nil
	}
	if strings.Count(s, ":") > 0 {
		return fmt.Errorf("%q is not a host name or address", s)
	}
	if !remoteHostRe.MatchString(s) {
		return fmt.Errorf("%q is not a host name: use letters, digits, dots and dashes, such as nas.example.com", s)
	}
	return nil
}

// ValidateMountPoint checks the folder a remote folder is mounted at, as a
// path; whether it is inside the share roots, empty and not a link is the
// host's to check.
func ValidateMountPoint(p string) error {
	if err := ValidatePath(p); err != nil {
		return fmt.Errorf("the folder here: %w", err)
	}
	if !mountPointRe.MatchString(p) {
		return fmt.Errorf("the folder here, %s, may hold only letters, digits, . _ + @ - and single spaces between them", p)
	}
	for _, c := range strings.Split(p[1:], "/") {
		if c == "." || c == ".." {
			return fmt.Errorf("the folder here, %s, may not contain . or ..", p)
		}
	}
	// A mount unit's name is at most 255 characters with ".automount".
	if len(EscapeSystemdPath(p)) > 255-len(".automount") {
		return fmt.Errorf("the folder here, %s, is too long for a systemd unit name; pick a shorter path", p)
	}
	return nil
}

// Validate checks every field of a remote folder.
func (r *Remote) Validate() error {
	if r.Protocol != RemoteSMB && r.Protocol != RemoteNFS {
		return fmt.Errorf("protocol must be smb or nfs, got %q", r.Protocol)
	}
	if err := ValidateRemoteServer(r.Protocol, r.Server); err != nil {
		return err
	}
	if err := ValidateMountPoint(r.MountPoint); err != nil {
		return err
	}
	ok := false
	for _, v := range RemoteVersions[r.Protocol] {
		ok = ok || v == r.Version
	}
	if !ok {
		offered := strings.Join(RemoteVersions[r.Protocol][1:], ", ")
		if r.Protocol == RemoteSMB {
			return fmt.Errorf("SMB version %q is not offered; leave it automatic or use %s (SMB1 is never used)", r.Version, offered)
		}
		return fmt.Errorf("NFS version %q is not offered; leave it automatic or use %s", r.Version, offered)
	}
	if r.Protocol == RemoteNFS {
		if r.Share != "" || r.Subfolder != "" || r.User != "" || r.Domain != "" || r.Owner != "" || r.Group != "" {
			return errors.New("an NFS folder takes no share name, sub-folder, user, domain, owner or group")
		}
		return validateExport(r.Export)
	}
	if r.Export != "" {
		return errors.New("an SMB folder takes a share name, not an export path")
	}
	switch {
	case r.Share == "":
		return errors.New("the share name on the server is required")
	case !smbShareRe.MatchString(r.Share) || strings.Contains(r.Share, "  "):
		return fmt.Errorf("share name %q may hold only letters, digits, $ . _ - and single spaces, at most 80", r.Share)
	}
	if r.Subfolder != "" {
		if len(r.Subfolder) > 255 {
			return errors.New("the sub-folder is longer than 255 characters")
		}
		for _, c := range strings.Split(r.Subfolder, "/") {
			if c == "." || c == ".." || !smbFolderRe.MatchString(c) || strings.Contains(c, "  ") {
				return fmt.Errorf("sub-folder %q: write it as folder/folder, each name of letters, digits, . _ - and single spaces, without / at either end", r.Subfolder)
			}
		}
	}
	switch {
	case r.User == "":
		return errors.New("the user name to sign in to the server is required")
	case !remoteUserRe.MatchString(r.User):
		return fmt.Errorf("user name %q may hold only letters, digits and . _ @ + -, starting with a letter or digit; give the domain in its own field", r.User)
	case r.Domain != "" && !remoteDomainRe.MatchString(r.Domain):
		return fmt.Errorf("domain %q may hold only letters, digits, dots and dashes", r.Domain)
	}
	switch {
	case r.Owner == "" || r.Group == "":
		return errors.New("pick the user and group the files appear to belong to here")
	case !UserNameRe.MatchString(r.Owner):
		return fmt.Errorf("owner %q is not a user name", r.Owner)
	case !UserNameRe.MatchString(r.Group):
		return fmt.Errorf("group %q is not a group name", r.Group)
	case r.Owner == "root" || r.Group == "root":
		return errors.New("the files of a folder from another server never appear to belong to root here; pick a share user and a group such as users")
	}
	return nil
}

func validateExport(p string) error {
	switch {
	case p == "":
		return errors.New("the export path on the server is required, such as /export/media")
	case len(p) > 1024:
		return errors.New("the export path is longer than 1024 characters")
	case !strings.HasPrefix(p, "/"):
		return fmt.Errorf("the export path %q must start with /", p)
	case p == "/":
		return nil
	case filepath.Clean(p) != p:
		return fmt.Errorf("write the export path as %s", filepath.Clean(p))
	}
	for _, c := range strings.Split(p[1:], "/") {
		if c == "." || c == ".." || !nfsComponentRe.MatchString(c) {
			return fmt.Errorf("export path %q may hold only letters, digits and . _ + @ - between the slashes", p)
		}
	}
	return nil
}

// ValidateRemotePassword checks a password for an SMB server: one line of
// at most 256 bytes, written into the credentials file as it is.
func ValidateRemotePassword(p string) error {
	switch {
	case p == "":
		return errors.New("the password is empty")
	case len(p) > maxRemotePassword:
		return fmt.Errorf("the password is longer than %d bytes", maxRemotePassword)
	case !utf8.ValidString(p):
		return errors.New("the password is not valid UTF-8")
	case hasControl(p):
		return errors.New("the password must be one line, without control characters")
	}
	return nil
}

// Source is what the mount table shows as the source of the folder:
// //server/share[/sub] for SMB, server:/export (with [] around an IPv6
// address) for NFS.
func (r *Remote) Source() string {
	if r.Protocol == RemoteSMB {
		s := "//" + r.Server + "/" + r.Share
		if r.Subfolder != "" {
			s += "/" + r.Subfolder
		}
		return s
	}
	host := r.Server
	if a, err := netip.ParseAddr(host); err == nil && a.Is6() {
		host = "[" + host + "]"
	}
	return host + ":" + r.Export
}

// UnitName is the stem of the folder's units: systemd's escaping of the
// mount point, as systemd-escape --path prints it.
func (r *Remote) UnitName() string { return EscapeSystemdPath(r.MountPoint) }

// EscapeSystemdPath is "systemd-escape --path": the path simplified (runs
// of / and . components dropped), / alone as "-", otherwise the leading
// and trailing / removed, each / turned into -, and every byte that is not
// an ASCII letter or digit, ':', '_' or '.' written as \xNN in lower-case
// hex; a leading '.' is escaped too. A path with a .. component is not
// normalised and has no escaping: "" is returned for it, and for a path
// that is not absolute.
func EscapeSystemdPath(p string) string {
	if !strings.HasPrefix(p, "/") {
		return ""
	}
	var comps []string
	for _, c := range strings.Split(p, "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			return ""
		}
		comps = append(comps, c)
	}
	if len(comps) == 0 {
		return "-"
	}
	s := strings.Join(comps, "/")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '/':
			b.WriteByte('-')
		case c == '.' && i == 0:
			fmt.Fprintf(&b, `\x%02x`, c)
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == ':', c == '_', c == '.':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String()
}
