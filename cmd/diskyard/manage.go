package main

// The commands that manage shares and share users from the command line.
// They call internal/app directly, the same operations the web server uses,
// so validation, host checks, the change lock and rollback are all the same.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"os/user"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/demo"
	"diskyard/internal/history"
	"diskyard/internal/mcp"
	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
	"diskyard/internal/web"
)

// usageError is a mistake in how a command was called. It is printed with a
// pointer to the help and exits with status 2.
type usageError string

func (e usageError) Error() string { return string(e) }

func usagef(format string, a ...any) error { return usageError(fmt.Sprintf(format, a...)) }

// hostFlags are the flags of every command that works on the host.
type hostFlags struct {
	config, dev string
}

func (h *hostFlags) define(fs *flag.FlagSet) {
	fs.StringVar(&h.config, "config", defaultConfig, "path to the config file")
	fs.StringVar(&h.dev, "dev", "", "work on the fake host kept in this directory, as serve --dev does; runs no system command")
}

// open builds the App for the host the flags name.
func (c *cli) open(h hostFlags) (*app.App, error) {
	var sys *system.System
	if h.dev != "" {
		var err error
		if sys, err = system.DevHost(h.dev); err != nil {
			return nil, err
		}
		fmt.Fprintf(c.stderr, "dev mode in %s: no system command will run\n", sys.Root)
	} else {
		cfg, err := system.LoadConfig(h.config)
		if err != nil {
			return nil, err
		}
		sys = &system.System{Cfg: cfg, Runner: system.ExecRunner{}}
	}
	return app.New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)}), nil
}

// newFlags returns a flag set that reports to stderr and carries hostFlags.
func (c *cli) newFlags(name string, h *hostFlags) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	h.define(fs)
	return fs
}

// parse parses a command's flags. With wantName it also takes the one NAME
// argument, which may come first (the flag package stops at the first
// non-flag, so it is taken off before parsing) or after the flags.
func parse(fs *flag.FlagSet, args []string, wantName bool) (string, error) {
	name := ""
	if wantName && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return "", errUsage
	}
	rest := fs.Args()
	if wantName && name == "" {
		if len(rest) == 0 {
			return "", usagef("%s needs a NAME", fs.Name())
		}
		// NAME between flags: the flags after it are parsed too.
		name = rest[0]
		if err := fs.Parse(rest[1:]); err != nil {
			return "", errUsage
		}
		rest = fs.Args()
	}
	if len(rest) > 0 {
		return "", usagef("%s: unexpected argument %q", fs.Name(), rest[0])
	}
	return name, nil
}

// changeContext is cancelled by Ctrl-C or SIGTERM. That only stops a command
// still waiting for the lock: once a change starts, the app layer lets it run
// to the end, rollback included.
//
// It also carries who is acting, for the audit log.
func changeContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	return app.WithActor(ctx, app.Actor{Name: invoker(), Via: "cli"}), stop
}

// invoker names the person running the command for the audit log: the
// account's name, and under sudo as root also who ran sudo, e.g.
// "root (sudo: alice)". SUDO_USER is trusted only from root, since anyone
// can set it.
func invoker() string {
	uid := os.Getuid()
	name := fmt.Sprintf("uid %d", uid)
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
		name = u.Username
	}
	if su := os.Getenv("SUDO_USER"); uid == 0 && su != "" {
		name += " (sudo: " + su + ")"
	}
	return name
}

func (c *cli) writeJSON(v any) error {
	enc := json.NewEncoder(c.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// table writes aligned columns, one item per line.
func (c *cli) table(rows [][]string) error {
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	return tw.Flush()
}

// reportChange prints the warnings of a change and one sentence saying what
// happened.
func (c *cli) reportChange(res app.Result, format string, a ...any) {
	for _, w := range res.Warnings {
		fmt.Fprintln(c.stderr, "warning:", w)
	}
	fmt.Fprintf(c.stdout, format+" (revision %d).\n", append(a, res.Revision)...)
}

// --- status ---

func (c *cli) status(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("status", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	sum, err := a.Summary(context.Background())
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(sum)
	}
	st := sum.Status
	include := "present"
	switch {
	case st.IncludeError != "":
		include = "unknown: " + st.IncludeError
	case !st.IncludePresent && h.dev != "":
		// setup has no --dev; it would edit the real smb.conf.
		include = "missing: the stand-in " + a.Sys.Cfg.SambaMain + " in the dev directory does not include the generated file"
	case !st.IncludePresent:
		include = "missing; run \"diskyard setup\" so Samba reads the generated file"
	}
	files := "in sync"
	if !st.InSync {
		files = "drifted: " + strings.Join(st.Drift, ", ") + "; run \"diskyard apply\" to write them again"
	}
	users := fmt.Sprint("unknown: ", sum.UsersError)
	if sum.UserCount != nil {
		users = fmt.Sprint(*sum.UserCount)
	}
	if err := c.table([][]string{
		{"samba", service(st.Samba, "smb")},
		{"nfs", service(st.NFS, "nfs")},
		{"include line", include},
		{"files", files},
		{"hand-written", handWritten(st.Duplicates)},
		{"exports", exportsRow(st.ExportsProblems)},
		{"shares", fmt.Sprint(sum.ShareCount)},
		{"users", users},
		{"share roots", strings.Join(sum.ShareRoots, ", ")},
		{"revision", fmt.Sprint(sum.Revision)},
	}); err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, "\nFor disks and pools run \"diskyard storage\"; for backups, \"diskyard backups\".")
	return nil
}

func service(s system.ServiceStatus, name string) string {
	if !s.Installed {
		return "not installed"
	}
	if s.Unit == "" {
		return "installed, " + s.Active + " (no systemd unit found)"
	}
	out := fmt.Sprintf("installed, %s, %s at boot (%s)", s.Active, s.Enabled, s.Unit)
	if s.CanStart {
		out += "; \"diskyard service start " + name + "\" starts it and enables it at boot"
	}
	return out
}

// --- shares ---

func (c *cli) share(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(c.stderr, usage)
		return errUsage
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.shareList(rest)
	case "show":
		return c.shareShow(rest)
	case "add":
		return c.shareAdd(rest)
	case "set":
		return c.shareSet(rest)
	case "rm":
		return c.shareRm(rest)
	case "options":
		return c.shareOptions(rest)
	case "clients":
		return c.shareClients(rest)
	case "audit":
		return c.shareAudit(rest)
	case "time-machine":
		return c.shareTimeMachine(rest)
	case "help", "-h", "--help":
		fmt.Fprint(c.stdout, usage)
		return nil
	}
	return usagef("unknown share command %q", sub)
}

func (c *cli) shareList(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("share list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	shares, err := a.Shares()
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(shares)
	}
	if len(shares) == 0 {
		fmt.Fprintln(c.stdout, "No shares.")
		return nil
	}
	rows := [][]string{{"NAME", "PATH", "SMB", "NFS"}}
	for _, sh := range shares {
		rows = append(rows, []string{sh.Name, sh.Path, smbSummary(sh.SMB), nfsSummary(sh.NFS)})
	}
	return c.table(rows)
}

func smbSummary(s model.SMB) string {
	if !s.Enabled {
		return "off"
	}
	out := s.Access
	if !s.Browseable {
		out += ", hidden"
	}
	return out
}

func nfsSummary(n model.NFS) string {
	if !n.Enabled {
		return "off"
	}
	hosts := make([]string, 0, len(n.Clients))
	for _, cl := range n.Clients {
		hosts = append(hosts, cl.Host)
	}
	return strings.Join(hosts, ",")
}

func (c *cli) shareShow(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("share show", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	sh, err := a.Share(name)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(sh)
	}
	return c.table(shareRows(sh))
}

// shareRows describes a share one field per line; an unset field shows "-".
func shareRows(sh model.Share) [][]string {
	or := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	onOff := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	rows := [][]string{{"name", sh.Name}, {"path", sh.Path}, {"comment", or(sh.Comment)}, {"smb", onOff(sh.SMB.Enabled)}}
	if s := sh.SMB; s.Enabled {
		var users []string
		for _, u := range s.UsersOf("") {
			users = append(users, u+" "+s.Users[u])
		}
		rows = append(rows,
			[]string{"access", s.Access},
			[]string{"browseable", map[bool]string{true: "yes", false: "no"}[s.Browseable]},
			[]string{"users", or(strings.Join(users, ", "))},
			[]string{"force user", or(s.ForceUser)},
			[]string{"force group", or(s.ForceGroup)},
			[]string{"create mask", or(s.CreateMask)},
			[]string{"directory mask", or(s.DirectoryMask)},
			[]string{"recycle bin", onOff(s.RecycleBin)},
			[]string{"time machine", timeMachineText(s)},
			[]string{"windows permissions", onOff(s.WindowsACLs)},
			[]string{"audit log", onOff(s.Audit)},
			[]string{"previous versions", onOff(s.PreviousVersions)},
		)
		for _, n := range s.ExtraNames() {
			rows = append(rows, []string{"option", n + " = " + s.Extra[n]})
		}
	}
	rows = append(rows, []string{"nfs", onOff(sh.NFS.Enabled)})
	if n := sh.NFS; n.Enabled {
		for _, cl := range n.Clients {
			rows = append(rows, []string{"client", clientSummary(cl)})
		}
		fsid := "-"
		if n.FSID != 0 {
			fsid = fmt.Sprint(n.FSID)
		}
		rows = append(rows, []string{"fsid", fsid})
		rows = append(rows, []string{"browse snapshots", onOff(n.BrowseSnapshots)})
	}
	return rows
}

func clientSummary(cl model.NFSClient) string {
	parts := []string{cl.Host, "rw"}
	if cl.ReadOnly {
		parts[1] = "ro"
	}
	parts = append(parts, "squash "+cl.Squash)
	if cl.Async {
		parts = append(parts, "async")
	} else {
		parts = append(parts, "sync")
	}
	if cl.AnonUID != nil {
		parts = append(parts, fmt.Sprintf("anonuid %d", *cl.AnonUID))
	}
	if cl.AnonGID != nil {
		parts = append(parts, fmt.Sprintf("anongid %d", *cl.AnonGID))
	}
	return strings.Join(parts, ", ")
}

// listFlag collects a repeated flag.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// nfsFlag collects --nfs CLIENT[,ro][,squash=all|root|none][,async]. The host
// itself is checked by the same validation as everything else, later.
type nfsFlag []model.NFSClient

func (n *nfsFlag) String() string { return "" }
func (n *nfsFlag) Set(v string) error {
	cl, err := parseClient(v)
	if err != nil {
		return err
	}
	*n = append(*n, cl)
	return nil
}

func parseClient(v string) (model.NFSClient, error) {
	parts := strings.Split(v, ",")
	cl := model.NFSClient{Host: parts[0], Squash: model.SquashRoot}
	if cl.Host == "" {
		return cl, errors.New("the client comes first, e.g. 192.0.2.0/24,ro")
	}
	for _, opt := range parts[1:] {
		switch opt {
		case "ro":
			cl.ReadOnly = true
		case "async":
			cl.Async = true
		case "squash=" + model.SquashAll, "squash=" + model.SquashRoot, "squash=" + model.SquashNone:
			cl.Squash = strings.TrimPrefix(opt, "squash=")
		default:
			return cl, fmt.Errorf("unknown option %q; use ro, squash=all, squash=root, squash=none or async", opt)
		}
	}
	return cl, nil
}

// shareFlags are the flags of share add and share set.
type shareFlags struct {
	path, comment, forceUser, forceGroup, createMask, directoryMask string
	rw, ro                                                          listFlag
	nfs                                                             nfsFlag
	public, private, hidden, noSMB, noNFS, dryRun                   bool
	recycleBin, windowsACLs, audit, disconnect, previousVersions    bool
	timeMachine                                                     bool
	timeMachineMaxGB                                                int
	nfsSnapshots                                                    bool
	options, noOptions                                              listFlag
	fromJSON                                                        string
	// given records which flags were on the command line, so set changes
	// only those.
	given map[string]bool
}

// smbFields are the flags that describe the SMB side of a share.
var smbFields = []string{"rw", "ro", "public", "private", "hidden", "force-user", "force-group", "create-mask", "directory-mask",
	"recycle-bin", "windows-acls", "audit", "previous-versions", "option", "no-option", "time-machine", "time-machine-max-gb"}

// fieldFlags are the flags --from-json cannot be combined with.
var fieldFlags = append([]string{"path", "comment", "no-smb", "nfs", "no-nfs", "nfs-snapshots"}, smbFields...)

func (f *shareFlags) define(fs *flag.FlagSet, set bool) {
	fs.StringVar(&f.path, "path", "", "the directory to share")
	fs.StringVar(&f.comment, "comment", "", "a description clients see")
	fs.Var(&f.rw, "rw", "a share user with read-write access (repeat for more)")
	fs.Var(&f.ro, "ro", "a share user with read-only access (repeat for more)")
	fs.BoolVar(&f.public, "public", false, "anyone on the network may read and write without signing in")
	fs.BoolVar(&f.hidden, "hidden", false, "keep the share out of network browsing")
	fs.StringVar(&f.forceUser, "force-user", "", "the account every file operation runs as")
	fs.StringVar(&f.forceGroup, "force-group", "", "the group every file operation runs as")
	fs.StringVar(&f.createMask, "create-mask", "", "permissions for new files, four octal digits such as 0664")
	fs.StringVar(&f.directoryMask, "directory-mask", "", "permissions for new directories, four octal digits such as 0775")
	fs.BoolVar(&f.recycleBin, "recycle-bin", false, "move files deleted over SMB to .recycle/<user> in the share; nothing empties it")
	fs.BoolVar(&f.timeMachine, "time-machine", false, "let Macs back up to the share with Time Machine (beta, not yet tried with a real Mac; please report how it goes); needs private access, not with --recycle-bin")
	fs.IntVar(&f.timeMachineMaxGB, "time-machine-max-gb", 0, "the most Time Machine may use, in GB; 0 is no limit; a size limit on the folder itself also applies, and the smaller wins")
	fs.BoolVar(&f.windowsACLs, "windows-acls", false, "let Windows clients see and edit file permissions (needs xattrs and POSIX ACLs)")
	fs.BoolVar(&f.audit, "audit", false, "log who makes folders, renames and deletes what over SMB (not files written) to the journal (journalctl -t smbd_audit)")
	fs.BoolVar(&f.previousVersions, "previous-versions", false, "show the share's snapshots in Windows as Previous Versions (the folder must be a ZFS dataset or Btrfs subvolume of its own)")
	fs.Var(&f.options, "option", "an extra Samba option as NAME=VALUE, from \"diskyard share options\" (repeat for more)")
	fs.BoolVar(&f.noSMB, "no-smb", false, "do not share over SMB")
	fs.Var(&f.nfs, "nfs", "export over NFS to CLIENT[,ro][,squash=all|root|none][,async] (repeat for more)")
	fs.BoolVar(&f.nfsSnapshots, "nfs-snapshots", false, "let NFS clients browse the share's snapshots, read-only, under the mount (the folder must be a ZFS dataset or Btrfs subvolume of its own)")
	fs.StringVar(&f.fromJSON, "from-json", "", "read the whole share as the JSON the HTTP API takes from this file; - reads stdin")
	fs.BoolVar(&f.dryRun, "dry-run", false, "print the files that would be generated and change nothing")
	if set {
		fs.BoolVar(&f.private, "private", false, "only the listed users may connect (undoes --public)")
		fs.BoolVar(&f.noNFS, "no-nfs", false, "stop exporting over NFS")
		fs.Var(&f.noOptions, "no-option", "remove an extra Samba option by NAME (repeat for more)")
		fs.BoolVar(&f.disconnect, "disconnect", false, "close every SMB connection to the share once the change is saved")
	}
}

func (f *shareFlags) any(names []string) string {
	for _, n := range names {
		if f.given[n] {
			return n
		}
	}
	return ""
}

// check refuses flags that contradict each other.
func (f *shareFlags) check() error {
	if f.fromJSON != "" {
		if n := f.any(fieldFlags); n != "" {
			return usagef("--from-json gives the whole share; it cannot be combined with --%s", n)
		}
		return nil
	}
	if f.given["public"] && f.given["private"] {
		return usagef("give --public or --private, not both")
	}
	if f.public && (f.given["rw"] || f.given["ro"]) {
		return usagef("a public share lets everyone read and write; it cannot be combined with --rw or --ro")
	}
	if f.noSMB {
		if n := f.any(smbFields); n != "" {
			return usagef("--no-smb turns SMB off; it cannot be combined with --%s", n)
		}
	}
	if f.noNFS && f.given["nfs"] {
		return usagef("give --nfs or --no-nfs, not both")
	}
	if f.disconnect && f.dryRun {
		return usagef("--dry-run changes nothing, so there is nothing to --disconnect")
	}
	for _, o := range f.options {
		name, _, ok := strings.Cut(o, "=")
		if !ok || strings.TrimSpace(name) == "" {
			return usagef("--option takes NAME=VALUE, such as --option \"hide dot files=no\"")
		}
		for _, n := range f.noOptions {
			if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(n)) {
				return usagef("%q is given with both --option and --no-option", n)
			}
		}
	}
	for _, u := range f.rw {
		for _, v := range f.ro {
			if u == v {
				return usagef("%q is given with both --rw and --ro", u)
			}
		}
	}
	return nil
}

// blankShare is a new share as the web UI starts one: SMB on, browseable,
// private, no NFS.
func blankShare(name string) model.Share {
	return model.Share{
		Name: name,
		SMB:  model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate, Users: map[string]string{}},
		NFS:  model.NFS{Clients: []model.NFSClient{}},
	}
}

// apply changes the fields of sh that were given on the command line and
// nothing else.
func (f *shareFlags) apply(sh *model.Share) {
	g := f.given
	if g["path"] {
		sh.Path = f.path
	}
	if g["comment"] {
		sh.Comment = f.comment
	}
	s := &sh.SMB
	switch {
	case g["no-smb"]:
		s.Enabled = !f.noSMB
	case f.any(smbFields) != "":
		// Saying how SMB should behave means it should be on.
		s.Enabled = true
	}
	if s.Enabled && s.Access == "" {
		s.Access = model.AccessPrivate
	}
	if g["public"] {
		s.Access = map[bool]string{true: model.AccessPublic, false: model.AccessPrivate}[f.public]
		if f.public {
			// A public share cannot list users; they would mean nothing.
			s.Users = map[string]string{}
		}
	}
	if g["private"] {
		s.Access = map[bool]string{true: model.AccessPrivate, false: model.AccessPublic}[f.private]
	}
	if g["hidden"] {
		s.Browseable = !f.hidden
	}
	if g["rw"] || g["ro"] {
		s.Users = map[string]string{}
		for _, u := range f.rw {
			s.Users[u] = model.PermRW
		}
		for _, u := range f.ro {
			s.Users[u] = model.PermRO
		}
	}
	for _, x := range []struct {
		flag string
		dst  *string
		val  string
	}{
		{"force-user", &s.ForceUser, f.forceUser},
		{"force-group", &s.ForceGroup, f.forceGroup},
		{"create-mask", &s.CreateMask, f.createMask},
		{"directory-mask", &s.DirectoryMask, f.directoryMask},
	} {
		if g[x.flag] {
			*x.dst = x.val
		}
	}
	if g["recycle-bin"] {
		s.RecycleBin = f.recycleBin
	}
	if g["time-machine"] {
		s.TimeMachine = f.timeMachine
		if !f.timeMachine && !g["time-machine-max-gb"] {
			// Turning Time Machine off drops its limit with it.
			s.TimeMachineMaxGB = 0
		}
	}
	if g["time-machine-max-gb"] {
		s.TimeMachineMaxGB = f.timeMachineMaxGB
	}
	if g["windows-acls"] {
		s.WindowsACLs = f.windowsACLs
	}
	if g["audit"] {
		s.Audit = f.audit
	}
	if g["previous-versions"] {
		s.PreviousVersions = f.previousVersions
	}
	if len(f.options) > 0 || len(f.noOptions) > 0 {
		extra := map[string]string{}
		for k, v := range s.Extra {
			extra[k] = v
		}
		for _, n := range f.noOptions {
			delete(extra, n)
		}
		// The name is taken as given: validation refuses anything but the
		// canonical lower-case name, and says which that is.
		for _, o := range f.options {
			name, value, _ := strings.Cut(o, "=")
			extra[name] = value
		}
		s.Extra = extra
		if len(extra) == 0 {
			s.Extra = nil
		}
	}
	if g["nfs"] {
		sh.NFS.Enabled = true
		sh.NFS.Clients = append([]model.NFSClient{}, f.nfs...)
	}
	if g["nfs-snapshots"] {
		sh.NFS.BrowseSnapshots = f.nfsSnapshots
	}
	if f.noNFS {
		// The fsid is kept: it describes the filesystem, not the clients.
		sh.NFS.Enabled = false
		sh.NFS.Clients = []model.NFSClient{}
	}
}

// parseShareFlags parses share add or share set.
func (c *cli) parseShareFlags(cmd string, args []string) (string, hostFlags, *shareFlags, error) {
	var h hostFlags
	f := &shareFlags{given: map[string]bool{}}
	fs := c.newFlags(cmd, &h)
	f.define(fs, cmd == "share set")
	name, err := parse(fs, args, true)
	if err != nil {
		return "", h, nil, err
	}
	fs.Visit(func(fl *flag.Flag) { f.given[fl.Name] = true })
	return name, h, f, f.check()
}

// maxShareJSON matches the HTTP API's body limit.
const maxShareJSON = 64 << 10

// readShareJSON reads one share as the HTTP API takes it: no unknown fields,
// nothing after the value.
func (c *cli) readShareJSON(file string) (model.Share, error) {
	var r io.Reader = c.stdin
	label := "stdin"
	if file != "-" {
		fh, err := os.Open(file)
		if err != nil {
			return model.Share{}, err
		}
		defer func() { _ = fh.Close() }()
		r, label = fh, file
	}
	data, err := io.ReadAll(io.LimitReader(r, maxShareJSON+1))
	if err != nil {
		return model.Share{}, fmt.Errorf("cannot read the share JSON from %s: %w", label, err)
	}
	if len(data) > maxShareJSON {
		return model.Share{}, fmt.Errorf("the share JSON in %s is larger than 64 KiB", label)
	}
	var sh model.Share
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	err = dec.Decode(&sh)
	if err == nil {
		if _, terr := dec.Token(); terr != io.EOF {
			err = errors.New("unexpected data after the JSON value")
		}
	}
	if err != nil {
		return model.Share{}, fmt.Errorf("the share JSON in %s is not valid: %w", label, err)
	}
	return sh, nil
}

// printPreview prints the files a change would generate, as render does.
func (c *cli) printPreview(r app.Rendered) {
	fmt.Fprintf(c.stdout, "### %s\n%s\n### %s\n%s", r.Samba.Path, r.Samba.Content, r.NFS.Path, r.NFS.Content)
	for _, w := range r.Warnings {
		fmt.Fprintln(c.stderr, "warning:", w)
	}
	fmt.Fprintln(c.stderr, "dry run: nothing was changed")
}

func (c *cli) shareAdd(args []string) error {
	name, h, f, err := c.parseShareFlags("share add", args)
	if err != nil {
		return err
	}
	sh := blankShare(name)
	if f.fromJSON != "" {
		if sh, err = c.readShareJSON(f.fromJSON); err != nil {
			return err
		}
		if sh.Name == "" {
			sh.Name = name
		} else if sh.Name != name {
			return usagef("the share in the JSON is named %q, not %q", sh.Name, name)
		}
	} else {
		if !f.given["path"] {
			return usagef("share add needs --path")
		}
		f.apply(&sh)
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if f.dryRun {
		r, err := a.Preview(ctx, sh, "")
		if err != nil {
			return err
		}
		c.printPreview(r)
		return nil
	}
	res, err := a.CreateShareLatest(ctx, sh)
	if err != nil {
		return err
	}
	c.reportChange(res, "Added share %q", sh.Name)
	return nil
}

func (c *cli) shareSet(args []string) error {
	name, h, f, err := c.parseShareFlags("share set", args)
	if err != nil {
		return err
	}
	var replacement *model.Share
	if f.fromJSON != "" {
		sh, err := c.readShareJSON(f.fromJSON)
		if err != nil {
			return err
		}
		if sh.Name == "" {
			sh.Name = name
		}
		replacement = &sh
	} else if f.any(fieldFlags) == "" {
		return usagef("share set needs at least one change, such as --comment or --nfs")
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if f.dryRun {
		sh := replacement
		if sh == nil {
			cur, err := a.Share(name)
			if err != nil {
				return err
			}
			f.apply(&cur)
			sh = &cur
		}
		r, err := a.Preview(ctx, *sh, name)
		if err != nil {
			return err
		}
		c.printPreview(r)
		return nil
	}
	var res app.Result
	newName := name
	if replacement != nil {
		newName = replacement.Name
		res, err = a.UpdateShareLatest(ctx, name, *replacement, app.ChangeOptions{Disconnect: f.disconnect})
	} else {
		res, err = a.EditShare(ctx, name, func(cur model.Share) (model.Share, error) {
			f.apply(&cur)
			newName = cur.Name
			return cur, nil
		}, app.ChangeOptions{Disconnect: f.disconnect})
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(newName, name) {
		c.reportChange(res, "Changed share %q, now named %q", name, newName)
	} else {
		c.reportChange(res, "Changed share %q", newName)
	}
	c.reportDisconnect(res)
	return nil
}

// reportDisconnect says what happened to the connections closed with
// --disconnect.
func (c *cli) reportDisconnect(res app.Result) {
	if d := res.Disconnect; d != nil {
		fmt.Fprintln(c.stdout, d.Message)
	}
}

func (c *cli) shareRm(args []string) error {
	var h hostFlags
	var disconnect bool
	fs := c.newFlags("share rm", &h)
	fs.BoolVar(&disconnect, "disconnect", false, "close every SMB connection to the share once it is removed")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	res, err := a.DeleteShareLatest(ctx, name, app.ChangeOptions{Disconnect: disconnect})
	if err != nil {
		return err
	}
	c.reportChange(res, "Removed share %q", name)
	c.reportDisconnect(res)
	return nil
}

// --- users ---

func (c *cli) user(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(c.stderr, usage)
		return errUsage
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.userList(rest)
	case "add":
		return c.userChange("user add", rest, true, func(ctx context.Context, a *app.App, name, pw string) (string, error) {
			return fmt.Sprintf("Added share user %q.", name), a.AddUser(ctx, name, pw)
		})
	case "passwd":
		return c.userChange("user passwd", rest, true, func(ctx context.Context, a *app.App, name, pw string) (string, error) {
			return fmt.Sprintf("Changed the password of share user %q.", name), a.SetPassword(ctx, name, pw)
		})
	case "rm":
		return c.userChange("user rm", rest, false, func(ctx context.Context, a *app.App, name, _ string) (string, error) {
			return fmt.Sprintf("Removed share user %q.", name), a.DeleteUser(ctx, name)
		})
	case "link":
		return c.userLink(rest)
	case "unlink":
		return c.userChange("user unlink", rest, false, func(ctx context.Context, a *app.App, name, _ string) (string, error) {
			return fmt.Sprintf("No longer linking share user %q to anyone. The account and its password are unchanged.", name), a.UnlinkUser(ctx, name)
		})
	case "help", "-h", "--help":
		fmt.Fprint(c.stdout, usage)
		return nil
	}
	return usagef("unknown user command %q", sub)
}

func (c *cli) userList(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("user list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	users, err := a.Users(context.Background())
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(users)
	}
	if len(users) == 0 {
		fmt.Fprintln(c.stdout, "No share users.")
		return nil
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Name < users[j].Name })
	rows := [][]string{{"NAME", "UID", "ACCOUNT", "PERSON", "SIGNED IN"}}
	for _, u := range users {
		account := "existing account"
		switch {
		case u.Unsupported:
			account = "name diskyard does not manage; left alone"
		case u.Managed:
			account = "created by diskyard"
		}
		email, seen := "-", "-"
		if u.Person != nil {
			email, seen = u.Person.Email, "never"
			if u.Person.LastSeen != "" {
				seen = u.Person.LastSeen
			}
		}
		rows = append(rows, []string{u.Name, fmt.Sprint(u.UID), account, email, seen})
	}
	return c.table(rows)
}

// userLink links a share user to the address someone signs in with, so that
// person can set its password: "diskyard user link NAME EMAIL".
func (c *cli) userLink(args []string) error {
	var h hostFlags
	fs := c.newFlags("user link", &h)
	name, email := "", ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		email, args = args[0], args[1:]
	}
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if name == "" || email == "" {
		return usagef("user link needs a NAME and an EMAIL")
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if err := a.LinkUser(ctx, name, email); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Linked share user %q to %s: whoever signs in from that address can set its password.\n", name, email)
	return nil
}

// userChange runs one user operation. The password, when needed, is read
// before the lock is taken, so a person typing it does not hold up the web
// server.
func (c *cli) userChange(cmd string, args []string, needPassword bool, do func(ctx context.Context, a *app.App, name, pw string) (string, error)) error {
	var h hostFlags
	fs := c.newFlags(cmd, &h)
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	pw := ""
	if needPassword {
		if pw, err = c.readPassword(fmt.Sprintf("Password for share user %q (it will be visible as you type): ", name)); err != nil {
			return err
		}
	}
	ctx, stop := changeContext()
	defer stop()
	msg, err := do(ctx, a, name, pw)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, msg)
	return nil
}

// readPassword reads one line from stdin, prompting on stderr only when stdin
// is a terminal. Passwords never come from a flag or the environment, where
// they would show in the process list or the shell history.
func (c *cli) readPassword(prompt string) (string, error) {
	if f, ok := c.stdin.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			// The standard library cannot turn off terminal echo.
			fmt.Fprint(c.stderr, prompt)
		}
	}
	return readLine(c.stdin)
}

// --- mcp ---

// mcp serves the Model Context Protocol on stdin and stdout. Stdout carries
// protocol messages only, so everything else, the dev mode note included,
// goes to stderr.
func (c *cli) mcp(args []string) error {
	var h hostFlags
	var allow bool
	fs := c.newFlags("mcp", &h)
	fs.BoolVar(&allow, "allow-changes", false, "offer the tools that create, change and delete shares; without it the server only reads")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	logger := log.New(c.stderr, "", log.LstdFlags)
	mode := "read-only"
	if allow {
		mode = "changes allowed"
	}
	logger.Printf("diskyard %s MCP server on stdin and stdout (%s)", version, mode)
	ctx, stop := changeContext()
	defer stop()
	ctx = app.WithActor(ctx, app.Actor{Name: invoker(), Via: "mcp"})
	a.Log = logger
	srv := &mcp.Server{App: a, AllowChanges: allow, Version: version, Log: logger}
	return mcp.Serve(ctx, c.stdin, c.stdout, srv, logger)
}

// --- demo ---

// geteuid is replaceable so a test can pretend to be root.
var geteuid = os.Geteuid

// demo serves a pretend server with sample data, meant to be put on the
// internet behind a TLS proxy. Everything lives in a private temporary
// directory that is removed on exit, and the fake host runs no command.
func (c *cli) demo(args []string) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	listen := fs.String("listen", "127.0.0.1:8480", "address to listen on")
	every := fs.Duration("reset", 30*time.Minute, "how often to go back to the sample data; 0 for never")
	secure := fs.Bool("secure-cookies", false, "mark the session cookie Secure; required when the demo is served over HTTPS")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if *every < 0 {
		return usagef("--reset must be a duration such as 30m, or 0 for never")
	}
	if geteuid() == 0 {
		return errors.New("diskyard demo refuses to run as root: a demo changes nothing on the host and serves strangers, so it has no reason to be root; run it as an ordinary user")
	}
	dir, err := os.MkdirTemp("", "diskyard-demo-") // created 0700
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	logger := log.New(c.stderr, "", log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Resets, the first one included, are logged as the demo itself.
	resetCtx := app.WithActor(ctx, app.Actor{Name: "demo", Via: "demo-reset"})
	a, err := demo.Open(resetCtx, dir)
	if err != nil {
		return err
	}
	a.Log = logger
	ws := web.New(a, "", *secure, version, logger)
	ws.Demo = true
	ws.DemoResetMinutes = resetMinutes(*every)
	if err := a.RunBackups(ctx); err != nil {
		return err
	}
	go a.RunMonitor(ctx)
	go a.RunSnapshots(ctx)
	go a.RunReplications(ctx)
	go demo.RunResets(resetCtx, a, *every, logger)
	go demo.RunRefresh(ctx, a, logger)
	// Two years of made-up history, then the pretend server's counters.
	histDone := runHistory(ctx, a, &app.HistoryFake{Model: history.DemoModel(), SeedDays: 730}, logger)
	logger.Printf("demo mode in %s: sample data, anyone may sign in, no system command will run; %s", dir, resetText(*every))
	err = listenAndServe(ctx, ws.HTTPServer(*listen), logger)
	stop()
	<-histDone
	return err
}

// resetMinutes is the interval shown to visitors, rounded up so a short
// interval does not read as "never".
func resetMinutes(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int((d + time.Minute - 1) / time.Minute)
}

func resetText(d time.Duration) string {
	if d <= 0 {
		return "the sample data is never put back"
	}
	return "the sample data is put back every " + d.String()
}

// --- log ---

// log prints the newest audit entries, oldest first. --json prints what
// GET /api/audit returns: {"entries": [...]}, newest first.
func (c *cli) log(args []string) error {
	var h hostFlags
	var asJSON bool
	var n int
	fs := c.newFlags("log", &h)
	fs.IntVar(&n, "n", 50, fmt.Sprintf("how many entries to show, at most %d", app.MaxAuditEntries))
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if n < 1 || n > app.MaxAuditEntries {
		return usagef("-n must be between 1 and %d", app.MaxAuditEntries)
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	entries, err := a.AuditEntries(n)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(map[string]any{"entries": entries})
	}
	if len(entries) == 0 {
		fmt.Fprintln(c.stdout, "No changes have been logged.")
		return nil
	}
	rows := [][]string{{"TIME", "ACTOR", "VIA", "ACTION", "TARGET", "OUTCOME", "REVISION"}}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		rev := "-"
		if e.Revision != nil {
			rev = strconv.Itoa(*e.Revision)
		}
		target := "-"
		if e.Target != "" {
			target = oneLine(e.Target)
		}
		rows = append(rows, []string{e.Time, oneLine(e.Actor), e.Via, e.Action, target, e.Outcome, rev})
	}
	return c.table(rows)
}

// oneLine shows a value from the log as is, or quoted with escapes when it
// holds anything that could break the line or the columns.
func oneLine(v string) string {
	if q := strconv.Quote(v); q[1:len(q)-1] != v || strings.ContainsAny(v, "\t") {
		return q
	}
	return v
}
