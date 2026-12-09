package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"diskyard/internal/app"
	"diskyard/internal/model"
)

// --- remote: folders from other servers ---

const remoteUsage = `usage: diskyard remote list [--json] [--refresh]  every folder from another server: where it
                                                   comes from, where it is here, connected or not
       diskyard remote add FOLDER (flags below)    connect a folder from another server at FOLDER,
                                                   a new or empty folder inside a share root; an
                                                   SMB password is read as one line from stdin
       diskyard remote set FOLDER (flags below)    change only the given settings; the password is
                                                   kept unless --password is given or the server
                                                   changes
       diskyard remote rm FOLDER                   disconnect it and remove its units; refused while
                                                   a share, a backup or a client uses it
       diskyard remote check [FOLDER] [--json]     look at each one now; exits 1 if any is down
       diskyard remote connect FOLDER              try to connect one again now
       diskyard remote do ID                       what diskyard-remote@ID.service runs

flags of add and set:
  --smb //SERVER/SHARE[/SUBFOLDER]  (add) a Windows or Samba share
  --nfs SERVER:/EXPORT              (add) an NFS export
  --server S, --share S, --subfolder P, --export P
                                    (set) change where it comes from
  --user U                          the SMB user name
  --domain D                        the SMB domain or workgroup, if the server needs one
  --password                        (set) read a new SMB password from stdin
  --owner U, --group G              who the SMB folder's files appear to belong to here
                                    (a share user or nobody; a group that exists)
  --version V                       SMB: 3.1.1, 3.02 or 3.0; NFS: 4.2, 4.1, 4 or 3;
                                    auto (the default) lets the two servers agree
  --read-only                       mount it read-only (--read-only=false: read-write)
  --allow-exec                      allow running programs stored on it (off by default)
  --on-demand                       connect when first used instead of at start-up`

func (c *cli) remote(args []string) error {
	if len(args) == 0 {
		return usagef("%s", remoteUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.remoteList(rest, false)
	case "check":
		return c.remoteList(rest, true)
	case "add":
		return c.remoteAdd(rest)
	case "set":
		return c.remoteSet(rest)
	case "rm":
		return c.remoteRemove(rest)
	case "connect":
		return c.remoteConnect(rest)
	case "do":
		return c.remoteDo(rest)
	case "help", "-h", "--help":
		fmt.Fprintln(c.stdout, remoteUsage)
		return nil
	}
	return usagef("unknown remote command %q\n%s", sub, remoteUsage)
}

// needRootRemote refuses a remote command not run as root, except on the
// fake host: the record and the passwords are root's, and the units and
// mounts are changed as root.
func needRootRemote(h hostFlags, what string) error {
	if h.dev == "" && geteuid() != 0 {
		return fmt.Errorf("diskyard %s must run as root (the folders' record and passwords are root's, and mounts are changed as root); run it with sudo", what)
	}
	return nil
}

// remoteFlags are the settings add and set take.
type remoteFlags struct {
	smb, nfs                         string
	server, share, subfolder, export string
	user, domain, owner, group, vers string
	readOnly, allowExec, onDemand    bool
	password                         bool
}

func (f *remoteFlags) define(fs *flag.FlagSet, set bool) {
	if set {
		fs.StringVar(&f.server, "server", "", "the other server")
		fs.StringVar(&f.share, "share", "", "the SMB share name")
		fs.StringVar(&f.subfolder, "subfolder", "", "a folder inside the SMB share")
		fs.StringVar(&f.export, "export", "", "the NFS export path")
		fs.BoolVar(&f.password, "password", false, "read a new SMB password from stdin")
	} else {
		fs.StringVar(&f.smb, "smb", "", "//SERVER/SHARE[/SUBFOLDER]")
		fs.StringVar(&f.nfs, "nfs", "", "SERVER:/EXPORT")
	}
	fs.StringVar(&f.user, "user", "", "the SMB user name")
	fs.StringVar(&f.domain, "domain", "", "the SMB domain or workgroup")
	fs.StringVar(&f.owner, "owner", "", "who the SMB folder's files appear to belong to here")
	fs.StringVar(&f.group, "group", "", "the group they appear to belong to here")
	fs.StringVar(&f.vers, "version", "auto", "the protocol version, or auto")
	fs.BoolVar(&f.readOnly, "read-only", false, "mount it read-only")
	fs.BoolVar(&f.allowExec, "allow-exec", false, "allow running programs stored on it")
	fs.BoolVar(&f.onDemand, "on-demand", false, "connect when first used")
}

// parseSMBSource splits //SERVER/SHARE[/SUBFOLDER]; model validation
// checks each part.
func parseSMBSource(s string) (server, share, sub string, err error) {
	rest, ok := strings.CutPrefix(s, "//")
	if !ok {
		return "", "", "", usagef("--smb must look like //SERVER/SHARE or //SERVER/SHARE/FOLDER")
	}
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", usagef("--smb must look like //SERVER/SHARE or //SERVER/SHARE/FOLDER")
	}
	if len(parts) == 3 {
		sub = parts[2]
	}
	return parts[0], parts[1], sub, nil
}

// parseNFSSource splits SERVER:/EXPORT, with [IPv6]:/EXPORT.
func parseNFSSource(s string) (server, export string, err error) {
	bad := usagef("--nfs must look like SERVER:/EXPORT (an IPv6 address in brackets: [2001:db8::1]:/EXPORT)")
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]:")
		if end < 0 {
			return "", "", bad
		}
		server, export = s[1:end], s[end+2:]
	} else {
		var ok bool
		if server, export, ok = strings.Cut(s, ":"); !ok {
			return "", "", bad
		}
	}
	if server == "" || !strings.HasPrefix(export, "/") {
		return "", "", bad
	}
	return server, export, nil
}

func versionFlag(v string) string {
	if v == "auto" {
		return ""
	}
	return v
}

// remoteNotFound names a folder by where it is, not by its unit name.
func remoteNotFound(err error, folder string) error {
	var ae *app.Error
	if errors.As(err, &ae) && ae.Code == app.CodeNotFound {
		return fmt.Errorf("no folder from another server is connected at %s; \"diskyard remote list\" shows them", folder)
	}
	return err
}

func (c *cli) remoteAdd(args []string) error {
	var h hostFlags
	var f remoteFlags
	fs := c.newFlags("remote add", &h)
	f.define(fs, false)
	folder, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRootRemote(h, "remote add"); err != nil {
		return err
	}
	in := app.RemoteInput{Remote: model.Remote{MountPoint: folder, ReadOnly: f.readOnly, AllowExec: f.allowExec,
		OnDemand: f.onDemand, Version: versionFlag(f.vers)}}
	switch {
	case (f.smb == "") == (f.nfs == ""):
		return usagef("remote add needs exactly one of --smb //SERVER/SHARE and --nfs SERVER:/EXPORT")
	case f.smb != "":
		in.Protocol = model.RemoteSMB
		if in.Server, in.Share, in.Subfolder, err = parseSMBSource(f.smb); err != nil {
			return err
		}
		in.User, in.Domain, in.Owner, in.Group = f.user, f.domain, f.owner, f.group
	default:
		in.Protocol = model.RemoteNFS
		if in.Server, in.Export, err = parseNFSSource(f.nfs); err != nil {
			return err
		}
		if f.user != "" || f.domain != "" || f.owner != "" || f.group != "" {
			return usagef("--user, --domain, --owner and --group are for SMB folders only")
		}
	}
	// Checked before the password is asked for, so a typo costs nothing.
	if err := in.Validate(); err != nil {
		return fmt.Errorf("%s", err)
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	if in.Protocol == model.RemoteSMB {
		pw, err := c.readPassword(fmt.Sprintf("Password for %s on %s (it will be visible as you type): ", in.User, in.Server))
		if err != nil {
			return err
		}
		in.Password = &pw
	}
	ctx, stop := changeContext()
	defer stop()
	v, err := a.AddRemote(ctx, in)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Connected %s at %s.\n", v.Source, v.MountPoint)
	return nil
}

func (c *cli) remoteSet(args []string) error {
	var h hostFlags
	var f remoteFlags
	fs := c.newFlags("remote set", &h)
	f.define(fs, true)
	folder, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRootRemote(h, "remote set"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	id := app.RemoteID(folder)
	r, err := a.RemoteSettings(id)
	if err != nil {
		return remoteNotFound(err, folder)
	}
	smbOnly := map[string]bool{"share": true, "subfolder": true, "user": true, "domain": true, "owner": true, "group": true, "password": true}
	var wrong string
	fs.Visit(func(fl *flag.Flag) {
		if r.Protocol == model.RemoteNFS && smbOnly[fl.Name] || r.Protocol == model.RemoteSMB && fl.Name == "export" {
			wrong = fl.Name
		}
		switch fl.Name {
		case "server":
			r.Server = f.server
		case "share":
			r.Share = f.share
		case "subfolder":
			r.Subfolder = f.subfolder
		case "export":
			r.Export = f.export
		case "user":
			r.User = f.user
		case "domain":
			r.Domain = f.domain
		case "owner":
			r.Owner = f.owner
		case "group":
			r.Group = f.group
		case "version":
			r.Version = versionFlag(f.vers)
		case "read-only":
			r.ReadOnly = f.readOnly
		case "allow-exec":
			r.AllowExec = f.allowExec
		case "on-demand":
			r.OnDemand = f.onDemand
		}
	})
	if wrong != "" {
		return usagef("--%s does not apply to an %s folder", wrong, strings.ToUpper(r.Protocol))
	}
	if err := r.Validate(); err != nil {
		return fmt.Errorf("%s", err)
	}
	in := app.RemoteInput{Remote: r}
	if f.password {
		pw, err := c.readPassword(fmt.Sprintf("New password for %s on %s (it will be visible as you type): ", r.User, r.Server))
		if err != nil {
			return err
		}
		in.Password = &pw
	}
	ctx, stop := changeContext()
	defer stop()
	v, err := a.SetRemote(ctx, id, in)
	if err != nil {
		return remoteNotFound(err, folder)
	}
	fmt.Fprintf(c.stdout, "Changed %s; it is %s.\n", v.MountPoint, stateText(v.State))
	return nil
}

func (c *cli) remoteRemove(args []string) error {
	var h hostFlags
	fs := c.newFlags("remote rm", &h)
	folder, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRootRemote(h, "remote rm"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if err := a.RemoveRemote(ctx, app.RemoteID(folder)); err != nil {
		return remoteNotFound(err, folder)
	}
	fmt.Fprintf(c.stdout, "Disconnected %s and removed its units. The files on the other server are untouched.\n", folder)
	return nil
}

func (c *cli) remoteConnect(args []string) error {
	var h hostFlags
	fs := c.newFlags("remote connect", &h)
	folder, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRootRemote(h, "remote connect"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	v, err := a.ConnectRemote(ctx, app.RemoteID(folder))
	if err != nil {
		return remoteNotFound(err, folder)
	}
	fmt.Fprintf(c.stdout, "%s is %s.\n", v.MountPoint, stateText(v.State))
	return nil
}

func (c *cli) remoteDo(args []string) error {
	var h hostFlags
	fs := c.newFlags("remote do", &h)
	id, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("remote do does not run on the fake host")
	}
	if err := needRootRemote(h, "remote do"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	return a.RemoteHelperRun(context.Background(), id)
}

// stateText says a state in words.
func stateText(s string) string {
	switch s {
	case "connected":
		return "connected"
	case "waiting":
		return "waiting to connect when first used"
	case "not-answering":
		return "mounted but not answering"
	case "other":
		return "covered by something else mounted there"
	}
	return "not connected"
}

// errRemoteDown makes "remote check" exit 1 after printing.
var errRemoteDown = errors.New("a folder from another server is not connected")

// remoteList prints every remote folder; check looks again now and exits
// 1 when one is down.
func (c *cli) remoteList(args []string, check bool) error {
	var h hostFlags
	var asJSON, refresh bool
	name := "remote list"
	if check {
		name = "remote check"
	}
	fs := c.newFlags(name, &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/remotes returns it")
	if !check {
		fs.BoolVar(&refresh, "refresh", false, "look again now")
	}
	folder, err := parse(fs, args, check && len(args) > 0 && !strings.HasPrefix(args[0], "-"))
	if err != nil {
		return err
	}
	if err := needRootRemote(h, name); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	v, err := a.Remotes(context.Background(), refresh || check)
	if err != nil {
		return err
	}
	if v.Error != "" {
		return errors.New(v.Error)
	}
	if folder != "" {
		id := app.RemoteID(folder)
		var only []app.RemoteView
		for _, r := range v.Remotes {
			if r.ID == id {
				only = append(only, r)
			}
		}
		if len(only) == 0 {
			return remoteNotFound(&app.Error{Code: app.CodeNotFound}, folder)
		}
		v.Remotes = only
	}
	down := false
	for _, r := range v.Remotes {
		if r.State != "connected" && r.State != "waiting" {
			down = true
		}
	}
	if asJSON {
		if err := c.writeJSON(v); err != nil {
			return err
		}
	} else if err := c.printRemotes(v); err != nil {
		return err
	}
	if check && down {
		return errRemoteDown
	}
	return nil
}

func (c *cli) printRemotes(v app.RemotesView) error {
	if len(v.Remotes) == 0 {
		fmt.Fprintln(c.stdout, "No folders from other servers. Add one with \"diskyard remote add\".")
	} else {
		rows := [][]string{{"HERE", "FROM", "STATE", "USED", "FREE", "SHARES"}}
		for _, r := range v.Remotes {
			shares := "-"
			if len(r.Shares) > 0 {
				shares = strings.Join(r.Shares, ", ")
			}
			rows = append(rows, []string{r.MountPoint, r.Source, stateText(r.State), bytesText(r.UsedBytes), bytesText(r.FreeBytes), shares})
		}
		if err := c.table(rows); err != nil {
			return err
		}
		for _, r := range v.Remotes {
			if r.Problem != "" {
				fmt.Fprintf(c.stdout, "\n%s: %s\n", r.MountPoint, r.Problem)
			}
		}
	}
	for _, p := range []string{model.RemoteSMB, model.RemoteNFS} {
		if t, ok := v.Tools[p]; ok && !t.Installed {
			how := t.Install
			if how == "" {
				how = "install it with this system's package manager"
			}
			fmt.Fprintf(c.stdout, "\n%s folders need %s: %s\n", strings.ToUpper(p), t.Package, how)
		}
	}
	if len(v.Outside) > 0 {
		fmt.Fprintln(c.stdout, "\nSet outside diskyard (shown only):")
		rows := [][]string{{"HERE", "FROM", "TYPE"}}
		for _, o := range v.Outside {
			rows = append(rows, []string{o.MountPoint, o.Source, o.FSType})
		}
		if err := c.table(rows); err != nil {
			return err
		}
	}
	if v.OutsideError != "" {
		fmt.Fprintf(c.stdout, "\nThe mounts set outside diskyard could not be read: %s\n", v.OutsideError)
	}
	return nil
}
