package model

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Extra Samba options: smb.conf parameters beyond what a share models, so
// people need not leave diskyard to set "veto files" or "hosts allow".
//
// smb.conf has parameters that run programs as root (root preexec, magic
// script, print command, every "* command"), read other files (include,
// copy) or reach outside the share (wide links, path), so this is an
// allowlist: a parameter not in SMBOptions is refused, whatever its value.
// Each allowed parameter has a kind, and its value must pass that kind's
// check, so no free text ever reaches the file: no newline or other control
// character, no backslash (a trailing one continues the line), no quote, and
// no % (Samba expands %U, %m and the like; no allowed parameter accepts a
// substitution). A value never starts a line, so ; and # cannot start a
// comment.

// Option kinds.
const (
	OptBoolean  = "boolean"  // yes or no
	OptEnum     = "enum"     // one of Values
	OptInteger  = "integer"  // a decimal number from Min to Max
	OptMode     = "mode"     // four octal digits starting with 0, e.g. 0664
	OptHosts    = "hosts"    // addresses, networks or host names, as for NFS clients, and EXCEPT
	OptPatterns = "patterns" // file name patterns between slashes, e.g. /*.tmp/Thumbs.db/
	OptUsers    = "users"    // account names, or @group
)

// SMBOption is one allowed parameter, as GET /api/smb/options lists it.
type SMBOption struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Values are the allowed values of a boolean or enum.
	Values []string `json:"values"`
	// Min and Max bound an integer; null for every other kind.
	Min *int64 `json:"min"`
	Max *int64 `json:"max"`
	// Default is Samba's value when the option is not set.
	Default     string `json:"default"`
	Description string `json:"description"`
	// Group sorts the options for a picker: files, access, permissions,
	// performance.
	Group string `json:"group"`
}

func boolOpt(name, def, group, desc string) SMBOption {
	return SMBOption{Name: name, Kind: OptBoolean, Values: []string{"yes", "no"}, Default: def, Group: group, Description: desc}
}

func enumOpt(name, def, group, desc string, values ...string) SMBOption {
	return SMBOption{Name: name, Kind: OptEnum, Values: values, Default: def, Group: group, Description: desc}
}

func intOpt(name string, min, max int64, def, group, desc string) SMBOption {
	return SMBOption{Name: name, Kind: OptInteger, Min: &min, Max: &max, Default: def, Group: group, Description: desc}
}

func kindOpt(name, kind, def, group, desc string) SMBOption {
	return SMBOption{Name: name, Kind: kind, Default: def, Group: group, Description: desc}
}

// smbOptions is the allowlist, by name. Every entry is a share-level
// parameter of Samba 4.19 to 4.25 (Debian, Ubuntu, Arch); the integration
// test feeds each one, with a sample value, through the real testparm.
var smbOptions = []SMBOption{
	// File names
	kindOpt("veto files", OptPatterns, "", "files", "Names that cannot be seen or opened at all, e.g. /*.tmp/Thumbs.db/."),
	boolOpt("delete veto files", "no", "files", "Let a folder be deleted even when it holds vetoed files, which are deleted with it."),
	kindOpt("hide files", OptPatterns, "", "files", "Names that are marked hidden but can still be opened, e.g. /desktop.ini/."),
	boolOpt("hide dot files", "yes", "files", "Mark names starting with a dot as hidden."),
	boolOpt("hide unreadable", "no", "files", "Leave out files and folders the signed-in user cannot read."),
	boolOpt("hide special files", "no", "files", "Leave out sockets, devices and pipes."),
	enumOpt("case sensitive", "auto", "files", "Whether names differing only in case are different files.", "auto", "yes", "no"),
	boolOpt("preserve case", "yes", "files", "Keep the case a new name was given in."),
	boolOpt("short preserve case", "yes", "files", "Keep the case of new names that fit in 8.3 characters."),
	enumOpt("default case", "lower", "files", "The case new names are given in when case is not preserved.", "lower", "upper"),
	// Access
	kindOpt("hosts allow", OptHosts, "", "access", "Only these addresses or networks may connect, e.g. 192.0.2.0/24 EXCEPT 192.0.2.9. Host names match only when Samba looks them up (hostname lookups = yes in [global])."),
	kindOpt("hosts deny", OptHosts, "", "access", "These addresses or networks may not connect. Host names match only when Samba looks them up (hostname lookups = yes in [global])."),
	kindOpt("invalid users", OptUsers, "", "access", "Accounts (or @groups) that may never connect, even if listed as users."),
	intOpt("max connections", 0, 65535, "0", "access", "How many connections the share takes at once; 0 is no limit."),
	boolOpt("access based share enum", "no", "access", "Hide the share from people who may not open it when they browse the server."),
	boolOpt("follow symlinks", "yes", "access", "Follow symbolic links that stay inside the share; links leading outside it are never followed."),
	enumOpt("server smb encrypt", "default", "access", "Whether connections to this share must be encrypted (smb encrypt).", "default", "off", "if_required", "desired", "required"),
	// Permissions
	boolOpt("inherit permissions", "no", "permissions", "New files and folders take the permissions of the folder they are made in."),
	boolOpt("inherit acls", "no", "permissions", "New files and folders take the POSIX ACL of the folder they are made in."),
	enumOpt("inherit owner", "no", "permissions", "New files and folders take the owner of the folder they are made in.", "no", "windows and unix", "unix only"),
	kindOpt("force create mode", OptMode, "0000", "permissions", "Permission bits always set on new files, e.g. 0660."),
	kindOpt("force directory mode", OptMode, "0000", "permissions", "Permission bits always set on new folders, e.g. 0770."),
	boolOpt("nt acl support", "yes", "permissions", "Show Unix permissions to Windows as an access list it can view and change."),
	boolOpt("acl allow execute always", "no", "permissions", "Let Windows run any file it can read, whatever its execute bit."),
	boolOpt("dos filemode", "no", "permissions", "Let anyone who may write a file change its permissions, not only its owner."),
	boolOpt("dos filetimes", "yes", "permissions", "Let anyone who may write a file change its times, not only its owner."),
	boolOpt("store dos attributes", "yes", "permissions", "Keep the DOS attributes (hidden, system, archive, read-only) in extended attributes."),
	enumOpt("map readonly", "no", "permissions", "Where the read-only attribute comes from: no (extended attributes), yes (the owner's write bit) or permissions (whether the user may write).", "no", "yes", "permissions"),
	boolOpt("ea support", "yes", "permissions", "Let clients store their own extended attributes on files."),
	boolOpt("map acl inherit", "no", "permissions", "Keep the inheritance flags of Windows access lists."),
	// Performance and safety
	boolOpt("oplocks", "yes", "performance", "Let clients cache files they have open (opportunistic locks)."),
	boolOpt("level2 oplocks", "yes", "performance", "Let several clients cache a file they only read."),
	boolOpt("kernel oplocks", "no", "performance", "Break a client's cached copy when the file changes on the server or over NFS."),
	boolOpt("strict sync", "yes", "performance", "Write data to disk when a client asks for it to be flushed."),
	boolOpt("sync always", "no", "performance", "Write every change to disk before answering; slow, and safest."),
	boolOpt("strict allocate", "no", "performance", "Reserve disk space for a file when it is made, not as it is written."),
	enumOpt("csc policy", "manual", "performance", "Whether Windows keeps offline copies of the share's files.", "manual", "documents", "programs", "disable"),
}

// SMBOptions returns the allowed extra options, sorted by name.
func SMBOptions() []SMBOption {
	out := append([]SMBOption(nil), smbOptions...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// LookupSMBOption returns the allowed option called name.
func LookupSMBOption(name string) (SMBOption, bool) {
	for _, o := range smbOptions {
		if o.Name == name {
			return o, true
		}
	}
	return SMBOption{}, false
}

const (
	maxExtras        = 64
	maxOptionValue   = 1024
	maxOptionEntries = 64
)

// generatedParams are the parameters diskyard writes from a share's own
// fields, with where to set them instead.
var generatedParams = map[string]string{
	"path":           "the share's folder",
	"comment":        "the share's comment",
	"browseable":     "the share's hidden switch",
	"browsable":      "the share's hidden switch",
	"guest ok":       "the share's access",
	"public":         "the share's access",
	"guest only":     "the share's access",
	"read only":      "the share's access and users",
	"writeable":      "the share's access and users",
	"writable":       "the share's access and users",
	"write ok":       "the share's access and users",
	"valid users":    "the share's users",
	"write list":     "the share's users",
	"read list":      "the share's users",
	"force user":     "the share's force user",
	"force group":    "the share's force group",
	"group":          "the share's force group",
	"create mask":    "the share's create mask",
	"create mode":    "the share's create mask",
	"directory mask": "the share's directory mask",
	"directory mode": "the share's directory mask",
	"vfs objects":    "the recycle bin, Windows permissions, audit log, Previous Versions and Time Machine switches",
	"vfs object":     "the recycle bin, Windows permissions, audit log, Previous Versions and Time Machine switches",
}

// generatedPrefixes are the module settings diskyard writes for a switch.
var generatedPrefixes = map[string]string{
	"recycle:":       "the recycle bin switch",
	"acl_xattr:":     "the Windows permissions switch",
	"full_audit:":    "the audit log switch",
	"fruit:":         "the Time Machine switch",
	"streams_xattr:": "the Time Machine switch",
}

// dangerousParams run programs, read other files or reach outside the
// share. They are refused like any parameter not on the list; the message
// only says why.
var dangerousParams = map[string]bool{
	"root preexec": true, "root postexec": true, "preexec": true, "exec": true, "postexec": true,
	"root preexec close": true, "preexec close": true, "magic script": true, "magic output": true,
	"panic action": true, "include": true, "copy": true, "config file": true, "wide links": true,
	"admin users": true, "registry shares": true, "msdfs proxy": true, "msdfs root": true,
	"usershare path": true, "usershare allow guests": true, "usershare max shares": true,
	"usershare owner only": true, "usershare prefix allow list": true, "usershare prefix deny list": true,
	"usershare template share": true, "dfree command": true, "print command": true, "printable": true,
	"print ok": true, "available": true, "unix extensions": true, "allow insecure wide links": true,
}

// CanonicalOptionName lowercases a parameter name and collapses its white
// space, the way Samba compares names.
func CanonicalOptionName(name string) string {
	return strings.Join(strings.Fields(strings.ToLower(name)), " ")
}

// GeneratedBy says where a parameter diskyard generates is set instead,
// or "" when diskyard does not generate it.
func GeneratedBy(name string) string {
	c := CanonicalOptionName(name)
	if w, ok := generatedParams[c]; ok {
		return w
	}
	for p, w := range generatedPrefixes {
		if strings.HasPrefix(c, p) {
			return w
		}
	}
	return ""
}

// Dangerous reports whether a parameter can run programs, read other files
// or reach outside the share.
func Dangerous(name string) bool {
	c := CanonicalOptionName(name)
	return dangerousParams[c] || strings.HasSuffix(c, " command") || strings.HasSuffix(c, " script") ||
		strings.HasSuffix(c, " program") || strings.HasPrefix(c, "usershare ")
}

// checkOptionName refuses a name that is not on the list, saying why.
func checkOptionName(name string) (SMBOption, error) {
	if o, ok := LookupSMBOption(name); ok {
		return o, nil
	}
	printable := utf8.ValidString(name) && !hasControl(name) && len(name) <= 100
	shown := strconv.Quote(name)
	if !printable {
		shown = "(a name with control characters, invalid UTF-8 or over 100 bytes)"
	}
	c := CanonicalOptionName(name)
	if _, ok := LookupSMBOption(c); ok && printable {
		return SMBOption{}, fmt.Errorf("write the Samba option %s as %q", shown, c)
	}
	if w := GeneratedBy(c); w != "" {
		return SMBOption{}, fmt.Errorf("the Samba option %s is written by diskyard; set it with %s instead", shown, w)
	}
	if Dangerous(c) {
		return SMBOption{}, fmt.Errorf("the Samba option %s is not allowed: it can run programs, read other files or reach outside the share", shown)
	}
	return SMBOption{}, fmt.Errorf("the Samba option %s is not one diskyard allows; the allowed options are listed by \"diskyard share options\"", shown)
}

var (
	intRe     = regexp.MustCompile(`^(0|[1-9][0-9]{0,9})$`)
	optModeRe = regexp.MustCompile(`^0[0-7]{3}$`)
)

// cleanText is what every value must be before its kind is checked: UTF-8,
// no control character, at most maxOptionValue bytes, nothing Samba would
// read differently from what was stored.
func cleanText(v string) error {
	switch {
	case v == "":
		return errors.New("is empty; remove the option instead")
	case len(v) > maxOptionValue:
		return fmt.Errorf("is longer than %d bytes", maxOptionValue)
	case !utf8.ValidString(v):
		return errors.New("is not valid UTF-8")
	case hasControl(v):
		return errors.New("contains a control character")
	case strings.ContainsAny(v, "%\"\\"):
		return errors.New(`may not contain %, " or \`)
	case v != strings.TrimSpace(v):
		return errors.New("may not start or end with a space")
	case strings.Contains(v, "  "):
		return errors.New("may not contain two spaces in a row")
	}
	return nil
}

// ValidateOption checks one extra option: its name is on the list and its
// value passes that option's kind.
func ValidateOption(name, value string) error {
	o, err := checkOptionName(name)
	if err != nil {
		return err
	}
	if err := cleanText(value); err != nil {
		return fmt.Errorf("the value of %q %w", name, err)
	}
	if err := o.checkValue(value); err != nil {
		return fmt.Errorf("the value of %q %w", name, err)
	}
	return nil
}

func (o SMBOption) checkValue(v string) error {
	switch o.Kind {
	case OptBoolean, OptEnum:
		for _, x := range o.Values {
			if v == x {
				return nil
			}
		}
		return fmt.Errorf("must be one of %s", strings.Join(o.Values, ", "))
	case OptInteger:
		n, err := strconv.ParseInt(v, 10, 64)
		if !intRe.MatchString(v) || err != nil || n < *o.Min || n > *o.Max {
			return fmt.Errorf("must be a whole number from %d to %d", *o.Min, *o.Max)
		}
	case OptMode:
		if !optModeRe.MatchString(v) {
			return errors.New("must be four octal digits starting with 0, e.g. 0660")
		}
	case OptHosts:
		return checkHosts(v)
	case OptPatterns:
		return checkPatterns(v)
	case OptUsers:
		return checkUserList(v)
	default:
		return errors.New("has an unknown kind")
	}
	return nil
}

// checkHosts accepts space-separated clients as NFS takes them (an IP
// address, a network in CIDR form, a host name with an optional leading
// "*.", or "*"), with EXCEPT between two of them.
func checkHosts(v string) error {
	tokens := strings.Split(v, " ")
	if len(tokens) > maxOptionEntries {
		return fmt.Errorf("lists more than %d entries", maxOptionEntries)
	}
	for i, t := range tokens {
		if t == "EXCEPT" {
			if i == 0 || i == len(tokens)-1 || tokens[i-1] == "EXCEPT" {
				return errors.New("has EXCEPT where it does not stand between two entries")
			}
			continue
		}
		if err := ValidateHost(t); err != nil {
			return fmt.Errorf("lists %q, which is not an IP address, network or host name (separate entries with one space)", t)
		}
	}
	return nil
}

// checkPatterns accepts Samba's /pattern/pattern/ list: each pattern is a
// file name that may hold * and ?, without a slash.
func checkPatterns(v string) error {
	if len(v) < 3 || v[0] != '/' || v[len(v)-1] != '/' {
		return errors.New("must be names between slashes, e.g. /*.tmp/Thumbs.db/")
	}
	parts := strings.Split(v[1:len(v)-1], "/")
	if len(parts) > maxOptionEntries {
		return fmt.Errorf("lists more than %d names", maxOptionEntries)
	}
	for _, p := range parts {
		switch {
		case p == "":
			return errors.New("has an empty name (two slashes in a row)")
		case p != strings.TrimSpace(p):
			return fmt.Errorf("has the name %q, which starts or ends with a space", p)
		case p == "." || p == "..":
			return fmt.Errorf("has the name %q, which is not a file name", p)
		case len(p) > 255:
			return errors.New("has a name longer than 255 bytes")
		}
	}
	return nil
}

// checkUserList accepts space-separated account names, and @group for the
// members of a Unix group, each once.
func checkUserList(v string) error {
	seen := map[string]bool{}
	entries := strings.Split(v, " ")
	if len(entries) > maxOptionEntries {
		return fmt.Errorf("lists more than %d entries", maxOptionEntries)
	}
	for _, e := range entries {
		if !UserNameRe.MatchString(strings.TrimPrefix(e, "@")) {
			return fmt.Errorf("lists %q, which is not an account name or @group (separate entries with one space)", e)
		}
		if seen[e] {
			return fmt.Errorf("lists %q twice", e)
		}
		seen[e] = true
	}
	return nil
}

// OptionUsers returns the accounts and groups (without @) an extra option
// of kind users names, for the host check.
func OptionUsers(value string) (users, groups []string) {
	for _, e := range strings.Split(value, " ") {
		if g, ok := strings.CutPrefix(e, "@"); ok {
			groups = append(groups, g)
		} else if e != "" {
			users = append(users, e)
		}
	}
	return users, groups
}

// presetParams are the parameters a switch writes, so an extra option may
// not set them while the switch is on.
func (s *SMB) presetParams() map[string]string {
	m := map[string]string{}
	if s.WindowsACLs {
		for _, p := range windowsACLParams {
			m[p[0]] = "the Windows permissions switch"
		}
	}
	return m
}

func (s *SMB) validateExtras() error {
	if len(s.Extra) > maxExtras {
		return fmt.Errorf("a share takes at most %d extra Samba options", maxExtras)
	}
	preset := s.presetParams()
	for _, name := range s.ExtraNames() {
		if err := ValidateOption(name, s.Extra[name]); err != nil {
			return err
		}
		if w, ok := preset[name]; ok {
			return fmt.Errorf("the Samba option %q is written by %s; remove it from the extra options", name, w)
		}
	}
	return nil
}

// ExtraNames returns the names of the extra options, sorted.
func (s *SMB) ExtraNames() []string {
	names := make([]string, 0, len(s.Extra))
	for n := range s.Extra {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// The fixed settings the two presets write besides their vfs module.
var (
	// windowsACLParams: Samba's wiki, "Setting up a Share Using Windows
	// ACLs". acl_xattr keeps the access list in the security.NTACL
	// extended attribute; map acl inherit keeps its inheritance flags;
	// store dos attributes is the default since 4.9 and is written so a
	// global "no" cannot turn it off for this share.
	windowsACLParams = [][2]string{
		{"map acl inherit", "yes"},
		{"store dos attributes", "yes"},
	}
	// AuditOperations are the operations the audit log records when they
	// succeed: folders made, renames and deletions. The *at names are
	// those of Samba 4.14 and later (4.19 to 4.25 on the supported
	// systems).
	AuditOperations = []string{"mkdirat", "renameat", "unlinkat"}
	// auditParams: vfs_full_audit to syslog, which journald keeps under
	// the identifier smbd_audit. The prefix is user|address|share.
	auditParams = [][2]string{
		{"full_audit:prefix", "%u|%I|%S"},
		{"full_audit:success", strings.Join(AuditOperations, " ")},
		{"full_audit:failure", "none"},
		{"full_audit:facility", "LOCAL5"},
		{"full_audit:priority", "NOTICE"},
	}
)

// PresetParams returns the parameters the share's switches write, besides
// vfs objects and the recycle bin's, in the order they are written.
func (s *SMB) PresetParams() [][2]string {
	var out [][2]string
	if s.WindowsACLs {
		out = append(out, windowsACLParams...)
	}
	if s.Audit {
		out = append(out, auditParams...)
	}
	return out
}
