package adopt

import (
	"fmt"
	"math/big"
	"net"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"diskyard/internal/model"
)

// Item statuses.
const (
	// StatusReady: everything maps onto diskyard.
	StatusReady = "ready"
	// StatusPartial: it can be imported, but the parameters in Dropped
	// would be lost; importing it needs that said explicitly.
	StatusPartial = "partial"
	// StatusBlocked: it cannot be imported as it is; Problems say why.
	StatusBlocked = "blocked"
)

// Candidate is what diskyard can make of one hand-written share: a Samba
// section, an export, or both when they name the same folder.
type Candidate struct {
	Share model.Share
	// Section is the Samba section's name, "" for an export alone.
	Section string
	// Export is the export's line, nil for a Samba section alone.
	Export *Export
	// Replaced are settings diskyard writes its own way instead (the
	// recycle bin's, a vfs module's options, an NFS option it always
	// sets), as "name = value".
	Replaced []string
	// Dropped would be lost: options that change no one's access, such
	// as a vfs module diskyard does not offer.
	Dropped []string
	// Problems say why it cannot be imported as it is.
	Problems []string
	// Notes are facts worth knowing that block nothing.
	Notes []string
}

// Status is ready, partial or blocked.
func (c *Candidate) Status() string {
	switch {
	case len(c.Problems) > 0:
		return StatusBlocked
	case len(c.Dropped) > 0:
		return StatusPartial
	}
	return StatusReady
}

func (c *Candidate) problem(format string, a ...any) {
	c.Problems = append(c.Problems, fmt.Sprintf(format, a...))
}

// Special sections are never imported.
var specialSections = map[string]string{
	"global":   "holds Samba's global settings, not a share",
	"homes":    "is Samba's home directories section, which diskyard does not manage",
	"printers": "shares printers, which diskyard does not manage",
	"print$":   "holds printer drivers, which diskyard does not manage",
}

// Special says why a section is never imported, or "" when it may be.
func Special(sec Section) string {
	if why, ok := specialSections[strings.ToLower(sec.Name)]; ok {
		return why
	}
	if v, ok := sec.Get("printable"); ok && parseBool(v, false) {
		return "shares a printer, which diskyard does not manage"
	}
	return ""
}

func parseBool(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "yes", "true", "1", "on":
		return true
	case "no", "false", "0", "off":
		return false
	}
	return def
}

func isBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "yes", "true", "1", "on", "no", "false", "0", "off":
		return true
	}
	return false
}

// listValue splits a Samba list (testparm prints entries separated by a
// comma and a space, or by spaces).
func listValue(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}

// The vfs modules diskyard has a switch for.
var switchModules = map[string]string{"recycle": "recycle bin", "acl_xattr": "Windows permissions", "full_audit": "audit log"}

// droppableModules change how files look or perform, never who may reach
// them; a share that loads one can be imported without it.
var droppableModules = map[string]bool{
	"fruit": true, "streams_xattr": true, "catia": true, "shadow_copy2": true, "shadow_copy": true,
	"btrfs": true, "snapper": true, "readahead": true, "preopen": true, "aio_pthread": true,
	"io_uring": true, "audit": true, "extd_audit": true, "dirsort": true, "offline": true,
	"time_audit": true, "commit": true, "fileid": true,
}

// droppableParams change performance or how names look, never access.
var droppableParams = map[string]bool{
	"fstype": true, "volume": true, "aio read size": true, "aio write size": true,
	"strict locking": true, "posix locking": true, "durable handles": true, "blocking locks": true,
	"mangled names": true, "mangling char": true, "mangling method": true, "spotlight": true,
	"acl map full control": true, "delete readonly": true, "strict rename": true,
	"hide unwriteable files": true, "write cache size": true, "oplock contention limit": true,
	"fake oplocks": true, "use sendfile": true, "smbd async dosmode": true, "dmapi support": true,
	"fake directory create times": true, "directory name cache size": true, "block size": true,
	"min print space": true, "max print jobs": true,
}

// presetValues are the parameters diskyard's switches write, with the value
// written.
var presetValues = map[string]string{"map acl inherit": "yes", "store dos attributes": "yes"}

// handled are the parameters FromSamba maps onto a share's own fields.
var handled = map[string]bool{
	"path": true, "comment": true, "browseable": true, "guest ok": true, "read only": true,
	"valid users": true, "write list": true, "read list": true, "force user": true,
	"force group": true, "create mask": true, "directory mask": true, "vfs objects": true,
	"guest only": true, "printable": true,
}

// FromSamba maps one (non-special) section of testparm's output onto a
// share. Host checks (the folder, the users) are the caller's.
func FromSamba(sec Section) *Candidate {
	c := &Candidate{Section: sec.Name}
	sh := model.Share{Name: sec.Name,
		SMB: model.SMB{Enabled: true, Browseable: true, Users: map[string]string{}},
		NFS: model.NFS{Clients: []model.NFSClient{}}}
	get := func(n string) (string, bool) { return sec.Get(n) }

	if p, ok := get("path"); ok && p != "" {
		sh.Path = path.Clean(p)
		if sh.Path != p && sh.Path+"/" != p {
			c.Notes = append(c.Notes, fmt.Sprintf("Its path %s is written as %s.", p, sh.Path))
		}
	} else {
		c.problem("It has no path, so there is no folder to share.")
	}
	if v, ok := get("comment"); ok {
		sh.Comment = v
	}
	if v, ok := get("browseable"); ok {
		sh.SMB.Browseable = parseBool(v, true)
	}
	if v, ok := get("guest only"); ok && parseBool(v, false) {
		c.problem("It sets guest only = yes, which makes everyone a guest; diskyard's public access lets anyone in without that.")
	}
	mapAccess(c, &sh, get)
	if v, ok := get("force user"); ok {
		sh.SMB.ForceUser = v
	}
	if v, ok := get("force group"); ok {
		sh.SMB.ForceGroup = strings.TrimPrefix(v, "+")
	}
	if v, ok := get("create mask"); ok {
		sh.SMB.CreateMask = octal4(v)
	}
	if v, ok := get("directory mask"); ok {
		sh.SMB.DirectoryMask = octal4(v)
	}
	// A share Macs back up to keeps being one: fruit loaded with
	// fruit:time machine = yes becomes diskyard's Time Machine switch.
	tm := false
	if v, ok := get("vfs objects"); ok && slices.Contains(listValue(v), "fruit") {
		if t, ok := get("fruit:time machine"); ok && parseBool(t, false) {
			tm = true
			sh.SMB.TimeMachine = true
		}
	}
	if v, ok := get("vfs objects"); ok {
		for _, m := range listValue(v) {
			switch {
			case tm && (m == "fruit" || m == "streams_xattr"):
				// Written again by the Time Machine switch.
			case m == "recycle":
				sh.SMB.RecycleBin = true
			case m == "acl_xattr":
				sh.SMB.WindowsACLs = true
			case m == "full_audit":
				sh.SMB.Audit = true
			case droppableModules[m]:
				c.Dropped = append(c.Dropped, "vfs module "+m)
			default:
				c.problem("It loads the vfs module %s, which diskyard does not offer and which may change who can reach the files.", m)
			}
		}
	}

	extra := map[string]string{}
	for _, p := range sec.Params {
		name := p.Name
		if handled[name] {
			continue
		}
		shown := name + " = " + p.Value
		if mod, _, ok := strings.Cut(name, ":"); ok {
			switch {
			case tm && name == "fruit:time machine":
			case tm && name == "fruit:time machine max size":
				if gb, ok := sizeGB(p.Value); ok {
					sh.SMB.TimeMachineMaxGB = gb
				} else {
					c.problem("It sets %s, which diskyard cannot keep: it takes a Time Machine limit in whole GB, from 1 to %d.", shown, model.MaxTimeMachineGB)
				}
			case tm && (mod == "fruit" || mod == "streams_xattr"):
				c.Replaced = append(c.Replaced, shown+" (diskyard's Time Machine settings are used)")
			case switchModules[mod] != "" && moduleOn(sh.SMB, mod):
				c.Replaced = append(c.Replaced, shown+" (diskyard's "+switchModules[mod]+" settings are used)")
			case droppableModules[mod]:
				c.Dropped = append(c.Dropped, shown)
			case switchModules[mod] != "":
				c.Notes = append(c.Notes, fmt.Sprintf("%s is ignored: the %s module is not loaded.", shown, mod))
			default:
				c.problem("It sets %s, a module option diskyard cannot keep.", shown)
			}
			continue
		}
		if want, ok := presetValues[name]; ok && sh.SMB.WindowsACLs {
			if !strings.EqualFold(normalBool(p.Value), want) {
				c.Replaced = append(c.Replaced, shown+" (Windows permissions set it to "+want+")")
			}
			continue
		}
		if opt, ok := model.LookupSMBOption(name); ok {
			v := normalise(opt, p.Value)
			if err := model.ValidateOption(name, v); err != nil {
				c.problem("It sets %s, and diskyard cannot keep that value: %s.", shown, strings.TrimPrefix(err.Error(), "the value of "))
				continue
			}
			extra[name] = v
			continue
		}
		if droppableParams[name] {
			c.Dropped = append(c.Dropped, shown)
			continue
		}
		if model.Dangerous(name) {
			c.problem("It sets %s, which diskyard never writes: it can run programs, read other files or reach outside the share.", shown)
			continue
		}
		c.problem("It sets %s, which diskyard cannot represent.", shown)
	}
	if len(extra) > 0 {
		sh.SMB.Extra = extra
	}
	sort.Strings(c.Replaced)
	sort.Strings(c.Dropped)
	c.Share = sh
	return c
}

// sizeGB reads a Samba size (a number with an optional K, M, G, T or P
// suffix, each 1024 times the one before, as Samba reads them) as whole
// G of 1024^3 bytes, the unit diskyard writes the limit in.
func sizeGB(v string) (int, bool) {
	v = strings.ToUpper(strings.TrimSpace(v))
	shift := map[byte]uint{'K': 10, 'M': 20, 'G': 30, 'T': 40, 'P': 50}
	var s uint
	if v != "" {
		if n, ok := shift[v[len(v)-1]]; ok {
			s, v = n, v[:len(v)-1]
		}
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	b := new(big.Int).Lsh(new(big.Int).SetUint64(n), s)
	q, r := new(big.Int).QuoRem(b, new(big.Int).Lsh(big.NewInt(1), 30), new(big.Int))
	if r.Sign() != 0 || !q.IsInt64() || q.Int64() < 1 || q.Int64() > model.MaxTimeMachineGB {
		return 0, false
	}
	return int(q.Int64()), true
}

func moduleOn(s model.SMB, mod string) bool {
	switch mod {
	case "recycle":
		return s.RecycleBin
	case "acl_xattr":
		return s.WindowsACLs
	case "full_audit":
		return s.Audit
	}
	return false
}

// octal4 writes a mask testparm printed (0744, or 744) as four digits.
func octal4(v string) string {
	if len(v) == 3 {
		return "0" + v
	}
	return v
}

func normalBool(v string) string {
	if !isBool(v) {
		return v
	}
	if parseBool(v, false) {
		return "yes"
	}
	return "no"
}

// enumSynonyms are the other names Samba takes for an enum's values; testparm
// prints the first name of the value, which is not always the one diskyard
// stores (server smb encrypt = off prints as "No").
var enumSynonyms = map[string]map[string]string{
	"server smb encrypt": {
		"no": "off", "false": "off", "disabled": "off",
		"yes": "if_required", "true": "if_required", "on": "if_required", "enabled": "if_required", "auto": "if_required",
		"mandatory": "required", "force": "required",
	},
	"inherit owner": {"yes": "windows and unix", "true": "windows and unix", "false": "no"},
	"map readonly":  {"false": "no", "true": "yes", "perms": "permissions"},
}

// normalise turns a value as testparm prints it into the form diskyard
// stores: booleans as yes or no, enums in lower case, lists one space
// apart.
func normalise(o model.SMBOption, v string) string {
	switch o.Kind {
	case model.OptBoolean:
		return normalBool(v)
	case model.OptEnum:
		l := strings.ToLower(v)
		if syn, ok := enumSynonyms[o.Name][l]; ok {
			return syn
		}
		switch l {
		case "true", "on":
			l = "yes"
		case "false", "off":
			l = "no"
		}
		return l
	case model.OptHosts, model.OptUsers:
		return strings.Join(listValue(v), " ")
	case model.OptMode:
		return octal4(v)
	}
	return v
}

// plainUsers refuses entries that are not single accounts: @group,
// +group, &group, a quoted name or a substitution.
func plainUsers(c *Candidate, param string, list []string) bool {
	for _, u := range list {
		if strings.ContainsAny(u, "@+&%\"\\") {
			c.problem("Its %s names %s, a group or a pattern; diskyard lists users one by one.", param, u)
			return false
		}
	}
	return true
}

// mapAccess turns guest ok, read only, valid users, write list and read
// list into one of diskyard's access modes and its user list.
func mapAccess(c *Candidate, sh *model.Share, get func(string) (string, bool)) {
	val := func(n string, def bool) bool {
		if v, ok := get(n); ok {
			return parseBool(v, def)
		}
		return def
	}
	list := func(n string) []string {
		v, _ := get(n)
		return listValue(v)
	}
	guest, readOnly := val("guest ok", false), val("read only", true)
	valid, write, read := list("valid users"), list("write list"), list("read list")
	if !plainUsers(c, "valid users", valid) || !plainUsers(c, "write list", write) || !plainUsers(c, "read list", read) {
		return
	}
	in := func(l []string, u string) bool {
		for _, x := range l {
			if x == u {
				return true
			}
		}
		return false
	}
	s := &sh.SMB
	switch {
	case guest && len(valid) > 0:
		c.problem("It lets guests in (guest ok = yes) but also lists valid users; diskyard cannot represent that mix.")
	case guest && !readOnly:
		if len(read) > 0 {
			c.problem("It lets anyone write (guest ok = yes, read only = no) but limits some users with read list; diskyard cannot represent that.")
			return
		}
		s.Access = model.AccessPublic
	case guest:
		s.Access = model.AccessSecure
		for _, u := range write {
			s.Users[u] = model.PermRW
		}
	case len(valid) == 0:
		c.problem("Anyone with a Samba password may connect (there is no valid users list); a private share in diskyard lists its users. Add a valid users line first, or import it and then choose its users.")
	default:
		s.Access = model.AccessPrivate
		for _, u := range valid {
			perm := model.PermRO
			if !readOnly {
				perm = model.PermRW
			}
			if in(read, u) {
				perm = model.PermRO
			}
			if in(write, u) {
				perm = model.PermRW
			}
			s.Users[u] = perm
		}
		var outside []string
		for _, u := range append(append([]string{}, write...), read...) {
			if !in(valid, u) {
				outside = append(outside, u)
			}
		}
		if len(outside) > 0 {
			c.Notes = append(c.Notes, fmt.Sprintf("%s %s in write list or read list but not in valid users, so cannot connect; left out.",
				strings.Join(outside, ", "), map[bool]string{true: "is", false: "are"}[len(outside) == 1]))
		}
	}
}

// --- NFS ---

// optionValue splits "anonuid=1000".
func optionValue(o string) (string, string) {
	k, v, _ := strings.Cut(o, "=")
	return strings.ToLower(k), v
}

// droppableNFS are export options that never widen access: dropping one can
// only make the export stricter or slower.
var droppableNFS = map[string]string{
	"subtree_check":  "diskyard always sets no_subtree_check",
	"insecure":       "clients using a port above 1024 will be refused",
	"no_wdelay":      "writes may be grouped as usual",
	"nohide":         "file systems mounted below it are not shown",
	"crossmnt":       "file systems mounted below it are not shown",
	"no_acl":         "",
	"insecure_locks": "locks need the usual checks",
	"no_auth_nlm":    "locks need the usual checks",
	"mountpoint":     "",
	"mp":             "",
	"pnfs":           "",
	"no_pnfs":        "",
	"security_label": "",
}

// harmlessNFS are options diskyard writes the same way already.
var harmlessNFS = map[string]bool{"no_subtree_check": true, "secure": true, "wdelay": true, "hide": true,
	"acl": true, "sec": true}

var dottedMask = regexp.MustCompile(`^([0-9.]+)/([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+)$`)

// exportHost turns an exports(5) host into one diskyard takes, or says why
// it cannot.
func exportHost(h string) (string, error) {
	switch {
	case h == "" || h == "*":
		return "*", nil
	case strings.HasPrefix(h, "@"):
		return "", fmt.Errorf("the client %s is a netgroup, which diskyard does not offer", h)
	case strings.HasPrefix(h, "gss/"), h == "krb5", h == "krb5i", h == "krb5p":
		return "", fmt.Errorf("the client %s is a Kerberos mechanism, which diskyard does not offer", h)
	}
	if m := dottedMask.FindStringSubmatch(h); m != nil {
		ip, mask := net.ParseIP(m[1]).To4(), net.ParseIP(m[2]).To4()
		if ip != nil && mask != nil {
			ones, bits := net.IPMask(mask).Size()
			if bits == 32 {
				h = fmt.Sprintf("%s/%d", m[1], ones)
			}
		}
	}
	if err := model.ValidateHost(h); err != nil {
		return "", fmt.Errorf("the client %s is not an address, network or host name diskyard takes", h)
	}
	return h, nil
}

// FromExport maps one export line's clients and options. The share it
// returns has only its path and NFS side set.
func FromExport(e Export, file string) *Candidate {
	c := &Candidate{Export: &e}
	sh := model.Share{Path: path.Clean(e.Path),
		SMB: model.SMB{Browseable: true, Access: model.AccessPrivate, Users: map[string]string{}},
		NFS: model.NFS{Enabled: true, Clients: []model.NFSClient{}}}
	if e.Err != "" {
		c.problem("Line %s of %s could not be read: %s.", lineRange(e.Line, e.LastLine), file, e.Err)
		c.Share = sh
		return c
	}
	fsids := map[string]bool{}
	dropped := map[string]bool{}
	for _, cl := range e.Clients {
		host, err := exportHost(cl.Host)
		if err != nil {
			c.problem("%s.", upperFirst(err.Error()))
			continue
		}
		if cl.Host == "" {
			c.Notes = append(c.Notes, "A client given only as (options) is everyone; it is imported as *.")
		}
		nc := model.NFSClient{Host: host, ReadOnly: true, Squash: model.SquashRoot}
		allSquash, rootSquash := false, true
		for _, o := range append(append([]string{}, e.Defaults...), cl.Options...) {
			k, v := optionValue(o)
			switch {
			case k == "rw":
				nc.ReadOnly = false
			case k == "ro":
				nc.ReadOnly = true
			case k == "sync":
				nc.Async = false
			case k == "async":
				nc.Async = true
			case k == "root_squash":
				rootSquash = true
			case k == "no_root_squash":
				rootSquash = false
			case k == "all_squash":
				allSquash = true
			case k == "no_all_squash":
				allSquash = false
			case k == "anonuid" || k == "anongid":
				n, err := strconv.Atoi(v)
				if err != nil || n < 0 || n > 4294967294 {
					c.problem("The option %s is not a number diskyard takes.", o)
					continue
				}
				if k == "anonuid" {
					nc.AnonUID = &n
				} else {
					nc.AnonGID = &n
				}
			case k == "fsid":
				fsids[v] = true
			case k == "sec" && v != "sys":
				c.problem("The option %s asks for Kerberos security, which diskyard does not offer.", o)
			case harmlessNFS[k]:
			case droppableNFS[k] != "" || isDroppableNFS(k):
				if !dropped[k] {
					dropped[k] = true
					what := k
					if why := droppableNFS[k]; why != "" {
						what += " (" + why + ")"
					}
					c.Dropped = append(c.Dropped, what)
				}
			default:
				c.problem("The option %s is one diskyard cannot represent.", o)
			}
		}
		// root_squash and all_squash are separate switches: all_squash
		// squashes everyone whatever no_root_squash says.
		switch {
		case allSquash:
			nc.Squash = model.SquashAll
		case !rootSquash:
			nc.Squash = model.SquashNone
		}
		sh.NFS.Clients = append(sh.NFS.Clients, nc)
	}
	switch len(fsids) {
	case 0:
	case 1:
		for v := range fsids {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 2147483647 {
				c.problem("Its fsid=%s is not a number from 1 to 2147483647; diskyard does not offer fsid=0, root or a UUID.", v)
			} else {
				sh.NFS.FSID = n
			}
		}
	default:
		c.problem("Its clients have different fsid values; diskyard gives a share one.")
	}
	sort.Strings(c.Dropped)
	c.Share = sh
	return c
}

func isDroppableNFS(k string) bool {
	_, ok := droppableNFS[k]
	return ok
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

var nameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// ExportName proposes a share name for an export on its own: the folder's
// name with anything a share name cannot hold turned into dashes, made
// unique against taken (lower case).
func ExportName(p string, taken map[string]bool) string {
	base := strings.Trim(nameUnsafe.ReplaceAllString(path.Base(p), "-"), "-._")
	if base == "" {
		base = "export"
	}
	if len(base) > 58 {
		base = base[:58]
	}
	name := base
	for i := 2; taken[strings.ToLower(name)]; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

// AddExport merges an export's NFS side into a Samba candidate for the same
// folder.
func (c *Candidate) AddExport(n *Candidate) {
	c.Export = n.Export
	c.Share.NFS = n.Share.NFS
	c.Dropped = append(c.Dropped, n.Dropped...)
	c.Problems = append(c.Problems, n.Problems...)
	c.Notes = append(c.Notes, n.Notes...)
	sort.Strings(c.Dropped)
}
