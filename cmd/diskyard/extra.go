package main

import (
	"errors"
	"fmt"
	"strings"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

// handWritten sums up the shares a file a person wrote also defines.
func handWritten(d []system.Duplicate) string {
	if len(d) == 0 {
		return "no share is also defined by hand"
	}
	var parts []string
	for _, x := range d {
		parts = append(parts, fmt.Sprintf("%s (%s, %s lines %s)", x.Share, x.Protocol, x.File, x.Lines))
	}
	return "still defined by hand: " + strings.Join(parts, "; ") + "; remove those lines, then run \"diskyard apply\""
}

// exportsRow is the status row for what exportfs refuses in exports files
// a person wrote.
func exportsRow(ps []system.ExportsProblem) string {
	if len(ps) == 0 {
		return "no problem in hand-written exports files"
	}
	msgs := make([]string, 0, len(ps))
	for _, p := range ps {
		msgs = append(msgs, p.Message)
	}
	return strings.Join(msgs, " ")
}

// --- share options, clients, audit ---

func (c *cli) shareOptions(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("share options", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/smb/options")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	v := a.SMBOptions()
	if asJSON {
		return c.writeJSON(v)
	}
	rows := [][]string{{"OPTION", "VALUES", "DEFAULT", "WHAT IT DOES"}}
	for _, o := range v.Options {
		rows = append(rows, []string{o.Name, optionValues(o), orDash(o.Default), o.Description})
	}
	if err := c.table(rows); err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, "\nSet one with: diskyard share set NAME --option \"OPTION=VALUE\"; remove it with --no-option \"OPTION\".")
	return nil
}

func optionValues(o model.SMBOption) string {
	switch o.Kind {
	case "enum":
		return strings.Join(o.Values, "|")
	case "boolean":
		return "yes|no"
	case "integer":
		if o.Min != nil && o.Max != nil {
			return fmt.Sprintf("%d-%d", *o.Min, *o.Max)
		}
	case "mode":
		return "octal, e.g. 0664"
	case "hosts":
		return "hosts or networks"
	case "patterns":
		return "/name/name/"
	case "users":
		return "users or @groups"
	}
	return o.Kind
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (c *cli) shareClients(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("share clients", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/shares/NAME/clients")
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
	v, err := a.ShareClients(ctx, name)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	switch {
	case !v.SMBAvailable:
		fmt.Fprintf(c.stdout, "Who is connected over SMB is not known: %s\n", v.SMBError)
	case v.Sessions == 0:
		fmt.Fprintf(c.stdout, "No one has %s open over SMB.\n", v.Share)
	default:
		rows := [][]string{{"USER", "ADDRESS", "SINCE"}}
		for _, s := range v.SMB {
			since := "-"
			for _, sh := range s.Shares {
				if strings.EqualFold(sh.Name, v.Share) {
					since = sh.Since
				}
			}
			rows = append(rows, []string{orDash(s.User), s.Address, since})
		}
		if err := c.table(rows); err != nil {
			return err
		}
	}
	if v.NFS != "" {
		fmt.Fprintln(c.stdout, v.NFS)
	}
	return nil
}

func (c *cli) shareAudit(args []string) error {
	var h hostFlags
	var asJSON bool
	var n int
	fs := c.newFlags("share audit", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/shares/NAME/audit")
	fs.IntVar(&n, "n", 50, "how many lines, 1 to 500")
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
	v, err := a.ShareAudit(ctx, name, n)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if !v.Enabled {
		fmt.Fprintf(c.stdout, "The audit log of %s is off; turn it on with: diskyard share set %s --audit\n", v.Share, v.Share)
	}
	if len(v.Lines) == 0 {
		fmt.Fprintln(c.stdout, "No audit lines for this share in the journal.")
		return nil
	}
	rows := [][]string{{"TIME", "USER", "ADDRESS", "OPERATION", "RESULT", "PATH"}}
	for _, l := range v.Lines {
		rows = append(rows, []string{l.Time.Local().Format("2006-01-02 15:04:05"), l.User, l.Address, l.Operation, l.Result, l.Path})
	}
	return c.table(rows)
}

// --- import ---

func (c *cli) importShares(args []string) error {
	var h hostFlags
	var dryRun, acceptDropped, asJSON bool
	fs := c.newFlags("import", &h)
	fs.BoolVar(&dryRun, "dry-run", false, "show what importing would do; change nothing")
	fs.BoolVar(&acceptDropped, "accept-dropped", false, "import shares whose dropped settings would be lost")
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET or POST /api/import")
	// Names and flags may come in any order.
	var names []string
	for {
		if err := fs.Parse(args); err != nil {
			return errUsage
		}
		if fs.NArg() == 0 {
			break
		}
		names = append(names, fs.Arg(0))
		args = fs.Args()[1:]
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if dryRun || len(names) == 0 {
		v, err := a.ImportPreview(ctx)
		if err != nil {
			return err
		}
		if asJSON {
			return c.writeJSON(v)
		}
		c.printImportPreview(v, names)
		if !dryRun {
			fmt.Fprintln(c.stdout, "\nNothing was imported. Name the shares to import: diskyard import NAME...")
		}
		return nil
	}
	res, err := a.ImportLatest(ctx, names, acceptDropped)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(res)
	}
	for _, w := range res.Warnings {
		fmt.Fprintln(c.stderr, "warning:", w)
	}
	fmt.Fprintf(c.stdout, "Imported %s (revision %d).\n", strings.Join(names, ", "), res.Revision)
	for _, sh := range res.Imported {
		for _, r := range sh.RemoveFrom {
			fmt.Fprintf(c.stdout, "  %s: remove lines %s of %s (%s)\n", sh.Name, r.Lines, r.File, r.What)
		}
	}
	fmt.Fprintln(c.stdout, res.Next)
	return nil
}

func (c *cli) printImportPreview(v app.ImportView, only []string) {
	want := map[string]bool{}
	for _, n := range only {
		want[strings.ToLower(n)] = true
	}
	for _, e := range v.Errors {
		fmt.Fprintln(c.stderr, "warning:", e)
	}
	if len(v.Items) == 0 {
		fmt.Fprintln(c.stdout, "No hand-written shares were found to import.")
	}
	for _, it := range v.Items {
		if len(want) > 0 && !want[strings.ToLower(it.Name)] {
			continue
		}
		var from []string
		for _, s := range it.Samba {
			from = append(from, fmt.Sprintf("%s lines %s", s.File, s.Lines))
		}
		if it.NFS != nil {
			from = append(from, fmt.Sprintf("%s line %s", it.NFS.File, it.NFS.Lines))
		}
		fmt.Fprintf(c.stdout, "\n%s: %s (%s)\n", it.Name, it.Status, strings.Join(from, "; "))
		fmt.Fprintf(c.stdout, "  path %s; smb %s; nfs %s\n", orDash(it.Share.Path), smbSummary(it.Share.SMB), nfsSummary(it.Share.NFS))
		for _, n := range it.Share.SMB.ExtraNames() {
			fmt.Fprintf(c.stdout, "  kept as an option: %s = %s\n", n, it.Share.SMB.Extra[n])
		}
		for _, x := range it.Replaced {
			fmt.Fprintf(c.stdout, "  replaced: %s\n", x)
		}
		for _, x := range it.Dropped {
			fmt.Fprintf(c.stdout, "  dropped: %s\n", x)
		}
		for _, x := range it.Problems {
			fmt.Fprintf(c.stdout, "  problem: %s\n", x)
		}
		for _, x := range it.Notes {
			fmt.Fprintf(c.stdout, "  note: %s\n", x)
		}
	}
	for _, sk := range v.Skipped {
		if len(want) == 0 {
			fmt.Fprintf(c.stdout, "\nskipped %s\n", sk.Reason)
		}
	}
}

// --- service ---

func (c *cli) serviceCmd(args []string) error {
	if len(args) == 0 || args[0] != "start" {
		return usagef("usage: diskyard service start smb|nfs")
	}
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("service start", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as POST /api/services/NAME/start")
	name, err := parse(fs, args[1:], true)
	if err != nil {
		return err
	}
	if name != system.ServiceSMB && name != system.ServiceNFS {
		return usagef("service start takes smb or nfs, not %q", name)
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	v, err := a.StartService(ctx, name)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	fmt.Fprintf(c.stdout, "%s is %s and %s at boot.\n", v.Unit, v.Active, v.Enabled)
	return nil
}

// --- schedule ---

func (c *cli) schedule(args []string) error {
	if len(args) == 0 || args[0] != "preview" {
		return usagef("usage: diskyard schedule preview --at HH:MM [--days mon,thu | --day-of-month N] [--count N]")
	}
	var h hostFlags
	var at, days string
	var dom, count int
	var asJSON bool
	fs := c.newFlags("schedule preview", &h)
	fs.StringVar(&at, "at", "", "the time of day, HH:MM")
	fs.StringVar(&days, "days", "", "weekdays, such as mon,thu; empty for every day")
	fs.IntVar(&dom, "day-of-month", 0, "run once a month on this day, 1 to 28")
	fs.IntVar(&count, "count", 5, "how many runs to list, 1 to 10")
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/schedule/preview")
	if _, err := parse(fs, args[1:], false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	s := system.JobSchedule{At: at, DayOfMonth: dom}
	if days != "" {
		s.Days = strings.Split(days, ",")
	}
	v, err := a.SchedulePreview(s, count)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	fmt.Fprintf(c.stdout, "%s (%s):\n", v.Schedule.Text, v.Zone)
	for _, t := range v.Runs {
		fmt.Fprintf(c.stdout, "  %s\n", t.Format("Mon 2006-01-02 15:04 MST"))
	}
	return nil
}

// --- backup test-ssh ---

func (c *cli) backupTestSSH(args []string) error {
	var h hostFlags
	var asJSON, save bool
	fs := c.newFlags("backup test-ssh", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as POST /api/backups/NAME/test-ssh")
	fs.BoolVar(&save, "save", false, "keep the result for the web service (what diskyard-backup-ssh@NAME.service runs)")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := needRoot(h, "test-ssh"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	t, err := a.TestSSHHere(ctx, name, save)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(t)
	}
	failed := 0
	for _, r := range t.Results {
		if r.OK {
			fmt.Fprintf(c.stdout, "ok      %s (%.1fs)\n", r.Source, r.Seconds)
			continue
		}
		failed++
		fmt.Fprintf(c.stdout, "failed  %s (%.1fs): %s\n", r.Source, r.Seconds, r.Error)
	}
	if failed > 0 {
		return errors.New(plural(failed, "one pull source cannot be reached", fmt.Sprintf("%d pull sources cannot be reached", failed)))
	}
	return nil
}
