package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Extra Samba options are smb.conf parameters a share does not model as a
// field. smb.conf has parameters that run programs as root, read other
// files, reach outside the share or decide who may read and write, so this
// is an allowlist: a parameter not in SMBOptions is refused, whatever its
// value. Each allowed parameter has a kind and its value must pass that
// kind's check, so no free text reaches the file.
//
// Nothing on the list changes who can connect, read or write: those are the
// share's own fields (access, users, invalid users, hosts allow and deny,
// force user and group, the masks and modes), which the editor shows and the
// host check verifies. An extra written after them could otherwise undo them
// ("write ok = yes" on a read-only share).

// Option kinds.
const (
	OptBoolean  = "boolean"  // yes or no
	OptEnum     = "enum"     // one of Values
	OptInteger  = "integer"  // a decimal number from Min to Max
	OptPatterns = "patterns" // file name patterns between slashes, e.g. /desktop.ini/
)

// SMBOption is one allowed extra parameter, as GET /api/v1/smb/options lists it.
type SMBOption struct {
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	Values      []string `json:"values,omitempty"`
	Min         *int64   `json:"min,omitempty"`
	Max         *int64   `json:"max,omitempty"`
	Default     string   `json:"default"`
	Description string   `json:"description"`
	Group       string   `json:"group"`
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

// smbOptions is V1's list of share parameters (Samba 4.17 to 4.22) without
// the ones that decide access, which are fields now.
var smbOptions = []SMBOption{
	{Name: "hide files", Kind: OptPatterns, Group: "files", Description: "Files marked hidden but still openable, such as /desktop.ini/."},
	boolOpt("delete veto files", "no", "files", "Allow deleting a folder that holds blocked files. Those files are deleted too."),
	boolOpt("hide unreadable", "no", "files", "Hide files and folders the user can't read."),
	boolOpt("hide special files", "no", "files", "Hide sockets, devices and pipes."),
	enumOpt("case sensitive", "auto", "files", "Whether names that differ only in case are different files.", "auto", "yes", "no"),
	boolOpt("preserve case", "yes", "files", "Keep the case of new names."),
	boolOpt("short preserve case", "yes", "files", "Keep the case of new 8.3 names."),
	enumOpt("default case", "lower", "files", "Case for new names when case isn't preserved.", "lower", "upper"),
	intOpt("max connections", 0, 65535, "0", "access", "Most connections at once. 0 is no limit."),
	boolOpt("access based share enum", "no", "access", "Hide the share from people who can't open it."),
	boolOpt("follow symlinks", "yes", "access", "Follow symbolic links inside the share. Links outside it are never followed."),
	enumOpt("server smb encrypt", "default", "access", "Whether connections to this share must be encrypted.", "default", "off", "if_required", "desired", "required"),
	boolOpt("inherit permissions", "no", "permissions", "New files and folders take the parent folder's permissions."),
	boolOpt("inherit acls", "no", "permissions", "New files and folders take the parent folder's POSIX ACL."),
	boolOpt("nt acl support", "yes", "permissions", "Show Unix permissions to Windows as an editable access list."),
	boolOpt("acl allow execute always", "no", "permissions", "Let Windows run any file it can read, whatever its execute bit."),
	boolOpt("dos filetimes", "yes", "permissions", "Let anyone who can write a file change its times, not just the owner."),
	boolOpt("store dos attributes", "yes", "permissions", "Keep DOS attributes (hidden, system, archive, read-only) in extended attributes."),
	enumOpt("map readonly", "no", "permissions", "Where the read-only attribute comes from.", "no", "yes", "permissions"),
	boolOpt("ea support", "yes", "permissions", "Let clients store extended attributes on files."),
	boolOpt("map acl inherit", "no", "permissions", "Keep inheritance flags on Windows access lists."),
	boolOpt("oplocks", "yes", "performance", "Let clients cache open files (opportunistic locks)."),
	boolOpt("level2 oplocks", "yes", "performance", "Let several clients cache a file they only read."),
	boolOpt("kernel oplocks", "no", "performance", "Break a client's cache when the file changes on the server or over NFS."),
	boolOpt("strict sync", "yes", "performance", "Write data to disk when a client asks for a flush."),
	boolOpt("sync always", "no", "performance", "Write every change to disk before replying. Slow but safest."),
	boolOpt("strict allocate", "no", "performance", "Reserve disk space when a file is created, not as it's written."),
	enumOpt("csc policy", "manual", "performance", "Whether Windows keeps offline copies of the share's files.", "manual", "documents", "programs", "disable"),
}

// SMBOptions returns the allowed extra options, sorted by name.
func SMBOptions() []SMBOption {
	out := append([]SMBOption(nil), smbOptions...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func lookupSMBOption(name string) (SMBOption, bool) {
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

// generatedParams are written from a share's fields; the message says which.
var generatedParams = map[string]string{
	"path":                 "the share's folder",
	"comment":              "the share's comment",
	"browseable":           "the share's Browseable switch",
	"browsable":            "the share's Browseable switch",
	"guest ok":             "the share's access",
	"public":               "the share's access",
	"guest only":           "the share's access",
	"read only":            "the share's access and users",
	"writeable":            "the share's access and users",
	"writable":             "the share's access and users",
	"write ok":             "the share's access and users",
	"valid users":          "the share's users",
	"write list":           "the share's users",
	"read list":            "the share's users",
	"invalid users":        "the share's refused users",
	"hosts allow":          "the share's allowed hosts",
	"allow hosts":          "the share's allowed hosts",
	"hosts deny":           "the share's refused hosts",
	"deny hosts":           "the share's refused hosts",
	"force user":           "the share's force user",
	"force group":          "the share's force group",
	"group":                "the share's force group",
	"create mask":          "the share's create mask",
	"create mode":          "the share's create mask",
	"directory mask":       "the share's directory mask",
	"directory mode":       "the share's directory mask",
	"force create mode":    "the share's force create mode",
	"force directory mode": "the share's force directory mode",
	"veto files":           "the share's blocked files",
	"hide dot files":       "the share's dot files switch",
	"vfs objects":          "the recycle bin, Windows ACLs, audit, Previous Versions and Time Machine switches",
	"vfs object":           "the recycle bin, Windows ACLs, audit, Previous Versions and Time Machine switches",
}

var generatedPrefixes = map[string]string{
	"recycle:":       "the recycle bin switch",
	"acl_xattr:":     "the Windows ACLs switch",
	"full_audit:":    "the audit switch",
	"fruit:":         "the Time Machine switch",
	"streams_xattr:": "the Time Machine switch",
	"shadow:":        "the Previous Versions switch",
}

// accessParams change who can connect, read or write, or who owns what is
// written, and have no field.
var accessParams = map[string]bool{
	"admin users": true, "read only": true, "dos filemode": true, "inherit owner": true,
	"guest account": true, "only user": true, "username": true, "user": true, "users": true,
	"hosts equiv": true, "acl group control": true, "acl map full control": true,
	"force security mode": true, "force directory security mode": true,
	"security mask": true, "directory security mask": true,
}

// dangerousParams run programs, read other files or reach outside the share.
var dangerousParams = map[string]bool{
	"root preexec": true, "root postexec": true, "preexec": true, "exec": true, "postexec": true,
	"root preexec close": true, "preexec close": true, "magic script": true, "magic output": true,
	"panic action": true, "include": true, "copy": true, "config file": true, "wide links": true,
	"registry shares": true, "msdfs proxy": true, "msdfs root": true, "dfree command": true,
	"print command": true, "printable": true, "print ok": true, "available": true,
	"unix extensions": true, "allow insecure wide links": true, "directory": true,
}

// CanonicalSMBOptionName lowercases a parameter name and collapses its
// white space, the way Samba compares names.
func CanonicalSMBOptionName(name string) string {
	return strings.Join(strings.Fields(strings.ToLower(name)), " ")
}

func generatedBy(c string) string {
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

func dangerousSMBParam(c string) bool {
	return dangerousParams[c] || strings.Contains(c, "exec") || strings.Contains(c, "command") ||
		strings.Contains(c, "script") || strings.HasSuffix(c, " program") || strings.HasPrefix(c, "usershare")
}

func checkSMBOptionName(name string) (SMBOption, error) {
	if o, ok := lookupSMBOption(name); ok {
		return o, nil
	}
	shown := strconv.Quote(name)
	if !utf8.ValidString(name) || hasControl(name) || len(name) > 100 {
		shown = "(a name with control characters, invalid UTF-8 or over 100 bytes)"
	}
	c := CanonicalSMBOptionName(name)
	if _, ok := lookupSMBOption(c); ok && shown[0] == '"' {
		return SMBOption{}, fmt.Errorf("write the Samba option %s as %q", shown, c)
	}
	if w := generatedBy(c); w != "" {
		return SMBOption{}, fmt.Errorf("the Samba option %s comes from %s; set it there", shown, w)
	}
	if dangerousSMBParam(c) {
		return SMBOption{}, fmt.Errorf("the Samba option %s isn't allowed: it can run programs, read other files or reach outside the share", shown)
	}
	if accessParams[c] {
		return SMBOption{}, fmt.Errorf("the Samba option %s isn't allowed: it changes who can read or write, which only the share's own settings do", shown)
	}
	return SMBOption{}, fmt.Errorf("the Samba option %s isn't supported as an extra option", shown)
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 {
			return true
		}
	}
	return false
}

var intRe = regexp.MustCompile(`^(0|[1-9][0-9]{0,9})$`)

// cleanSambaText is what every value must be before its kind is checked:
// nothing Samba would read differently from what was stored.
func cleanSambaText(v string) error {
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
		return errors.New(`can't contain %, " or \`)
	case v != strings.TrimSpace(v):
		return errors.New("can't start or end with a space")
	case strings.Contains(v, "  "):
		return errors.New("can't contain two spaces in a row")
	}
	return nil
}

// ValidateSMBOption checks one extra option: its name is on the list and its
// value passes that option's kind.
func ValidateSMBOption(name, value string) error {
	o, err := checkSMBOptionName(name)
	if err != nil {
		return err
	}
	if err := cleanSambaText(value); err != nil {
		return fmt.Errorf("the value of %q %w", name, err)
	}
	switch o.Kind {
	case OptBoolean, OptEnum:
		for _, x := range o.Values {
			if value == x {
				return nil
			}
		}
		return fmt.Errorf("the value of %q must be one of %s", name, strings.Join(o.Values, ", "))
	case OptInteger:
		n, err := strconv.ParseInt(value, 10, 64)
		if !intRe.MatchString(value) || err != nil || n < *o.Min || n > *o.Max {
			return fmt.Errorf("the value of %q must be a whole number from %d to %d", name, *o.Min, *o.Max)
		}
	case OptPatterns:
		if len(value) < 3 || value[0] != '/' || value[len(value)-1] != '/' {
			return fmt.Errorf("the value of %q must be names between slashes, such as /desktop.ini/", name)
		}
		if err := ValidateFilePatterns(strings.Split(value[1:len(value)-1], "/")); err != nil {
			return fmt.Errorf("the value of %q %w", name, err)
		}
	}
	return nil
}

// ValidateFilePatterns checks Samba file name patterns (veto files, hide
// files): each a name that may hold * and ?, without a slash.
func ValidateFilePatterns(patterns []string) error {
	if len(patterns) > maxOptionEntries {
		return fmt.Errorf("lists more than %d names", maxOptionEntries)
	}
	for _, p := range patterns {
		switch {
		case p == "":
			return errors.New("has an empty name")
		case strings.Contains(p, "/"):
			return fmt.Errorf("has the name %q, which holds a slash", p)
		case p != strings.TrimSpace(p) || strings.Contains(p, "  "):
			return fmt.Errorf("has the name %q, which starts or ends with a space or has two in a row", p)
		case p == "." || p == "..":
			return fmt.Errorf("has the name %q, which isn't a file name", p)
		case len(p) > 255:
			return errors.New("has a name longer than 255 bytes")
		case !utf8.ValidString(p) || hasControl(p) || strings.ContainsAny(p, "%\"\\"):
			return fmt.Errorf("has the name %q, which holds a control character, %%, a quote or a backslash", p)
		}
	}
	return nil
}

// validateSambaHosts checks a hosts allow or hosts deny list: addresses and
// networks, with EXCEPT between two. Samba doesn't look names up by default,
// so a name would silently match nothing. ALL, for every client, is taken in a
// deny list only.
func validateSambaHosts(field string, tokens []string) error {
	if len(tokens) > maxOptionEntries {
		return fmt.Errorf("%s lists more than %d entries", field, maxOptionEntries)
	}
	for i, t := range tokens {
		if t == "EXCEPT" {
			if i == 0 || i == len(tokens)-1 || tokens[i-1] == "EXCEPT" {
				return fmt.Errorf("%s has EXCEPT that isn't between two entries", field)
			}
			continue
		}
		if t == "ALL" && field == "hosts deny" {
			continue
		}
		addr, err := netip.ParseAddr(t)
		if err != nil {
			var pfx netip.Prefix
			pfx, err = netip.ParsePrefix(t)
			addr = pfx.Addr()
		}
		if err != nil || addr.Zone() != "" {
			return fmt.Errorf("%s lists %q, which isn't an IP address or network", field, t)
		}
	}
	return nil
}

// validateUserList checks account names, or @group for a Unix group, each once.
func validateUserList(field string, entries []string) error {
	if len(entries) > maxOptionEntries {
		return fmt.Errorf("%s lists more than %d entries", field, maxOptionEntries)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if !UserNameRe.MatchString(strings.TrimPrefix(e, "@")) {
			return fmt.Errorf("%s lists %q, which isn't an account name or @group", field, e)
		}
		if seen[e] {
			return fmt.Errorf("%s lists %q twice", field, e)
		}
		seen[e] = true
	}
	return nil
}

func (c *SMBConfig) validateExtras() error {
	if len(c.Extra) > maxExtras {
		return fmt.Errorf("a share takes at most %d extra Samba options", maxExtras)
	}
	names := make([]string, 0, len(c.Extra))
	for n := range c.Extra {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ValidateSMBOption(name, c.Extra[name]); err != nil {
			return err
		}
		if c.WindowsACLs && (name == "map acl inherit" || name == "store dos attributes") {
			return fmt.Errorf("the Samba option %q is set by the Windows ACLs switch; remove it from the extra options", name)
		}
	}
	return nil
}

// ApplySMBOption sets one smb.conf parameter on c: a share field when the
// parameter has one, else an extra option. It returns an error when the
// parameter can't be kept (not allowed, or a value the field refuses), so a
// caller moving shares from elsewhere can say what it dropped.
func (c *SMBConfig) ApplySMBOption(name, value string) error {
	canon := CanonicalSMBOptionName(name)
	fields := strings.Fields(value)
	switch canon {
	case "invalid users":
		c.InvalidUsers = fields
		return validateUserList("invalid users", fields)
	case "hosts allow", "allow hosts":
		c.HostsAllow = splitHosts(value)
		return validateSambaHosts("hosts allow", c.HostsAllow)
	case "hosts deny", "deny hosts":
		c.HostsDeny = splitHosts(value)
		return validateSambaHosts("hosts deny", c.HostsDeny)
	case "veto files":
		v := strings.Trim(value, "/")
		if v == "" {
			c.VetoFiles = nil
			return nil
		}
		c.VetoFiles = strings.Split(v, "/")
		return ValidateFilePatterns(c.VetoFiles)
	case "hide dot files":
		switch strings.ToLower(value) {
		case "no", "false", "0":
			c.ShowDotFiles = true
		case "yes", "true", "1":
			c.ShowDotFiles = false
		default:
			return fmt.Errorf("hide dot files must be yes or no, not %q", value)
		}
		return nil
	case "force create mode":
		c.ForceCreateMode = value
		if !MaskRe.MatchString(value) {
			return fmt.Errorf("invalid force create mode %q", value)
		}
		return nil
	case "force directory mode":
		c.ForceDirectoryMode = value
		if !MaskRe.MatchString(value) {
			return fmt.Errorf("invalid force directory mode %q", value)
		}
		return nil
	}
	if err := ValidateSMBOption(name, value); err != nil {
		return err
	}
	if c.Extra == nil {
		c.Extra = map[string]string{}
	}
	c.Extra[name] = value
	return nil
}

// splitHosts splits a hosts list on spaces and commas, as Samba does.
func splitHosts(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' })
}

// UnmarshalJSON reads an SMBConfig and moves the access options that earlier
// versions kept as extra options (invalid users, hosts allow and deny, veto
// files, hide dot files, the force modes) into their fields. Shares saved
// before those fields existed, config bundles and older API clients keep
// working, and the restriction is kept rather than refused on the next save.
func (c *SMBConfig) UnmarshalJSON(b []byte) error {
	type plain SMBConfig
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*c = SMBConfig(p)
	c.liftLegacyExtras()
	return nil
}

// liftLegacyExtras moves each extra option that has a share field into that
// field, when the field is still empty and the value is one the field takes.
// Anything else stays an extra option, where validation names it.
func (c *SMBConfig) liftLegacyExtras() {
	if len(c.Extra) == 0 {
		return
	}
	names := make([]string, 0, len(c.Extra))
	for n := range c.Extra {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		var empty bool
		switch CanonicalSMBOptionName(name) {
		case "invalid users":
			empty = len(c.InvalidUsers) == 0
		case "hosts allow", "allow hosts":
			empty = len(c.HostsAllow) == 0
		case "hosts deny", "deny hosts":
			empty = len(c.HostsDeny) == 0
		case "veto files":
			empty = len(c.VetoFiles) == 0
		case "hide dot files":
			empty = !c.ShowDotFiles
		case "force create mode":
			empty = c.ForceCreateMode == ""
		case "force directory mode":
			empty = c.ForceDirectoryMode == ""
		default:
			continue
		}
		if !empty {
			continue
		}
		next := *c
		next.Extra = nil
		if next.ApplySMBOption(name, c.Extra[name]) != nil {
			continue
		}
		extra := c.Extra
		delete(extra, name)
		*c = next
		c.Extra = extra
		if len(c.Extra) == 0 {
			c.Extra = nil
		}
	}
}
