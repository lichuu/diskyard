package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/storage"
)

// --- storage and backups: read-only status ---

// storage prints the disks, the pools, then the problems. It exits 0 when
// the report was read, whatever it says.
func (c *cli) storage(args []string) error {
	if len(args) > 0 && args[0] == "health" {
		return c.storageHealth(args[1:])
	}
	if len(args) > 0 && (args[0] == "replace" || args[0] == "add") {
		return c.storageGuide(args[0], args[1:])
	}
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("storage", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/storage returns it")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	v, err := a.Storage(ctx, false)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	var notes []string
	if v.Disks == nil {
		fmt.Fprintln(c.stdout, "Disks: couldn't list them.")
	} else if len(v.Disks) == 0 {
		fmt.Fprintln(c.stdout, "Disks: none found.")
	} else {
		rows := [][]string{{"DISK", "SIZE", "MODEL", "SERIAL", "TRANSPORT", "HEALTH", "TEMP", "POWER-ON"}}
		for _, d := range v.Disks {
			health, temp, hours := "not read", "-", "-"
			if hl := d.Health; hl != nil {
				health = hl.Status
				if hl.Status == "unsupported" {
					health = "no SMART"
				}
				if hl.TemperatureC != nil {
					temp = fmt.Sprintf("%d C", *hl.TemperatureC)
				}
				if hl.PowerOnHours != nil {
					hours = fmt.Sprintf("%d h", *hl.PowerOnHours)
				}
				if hl.Error != "" {
					notes = append(notes, fmt.Sprintf("%s: %s", d.Name, hl.Error))
				}
				if hl.Note != "" {
					notes = append(notes, fmt.Sprintf("%s: %s", d.Name, hl.Note))
				}
			}
			rows = append(rows, []string{d.Path, sizeText(d.SizeBytes), dash(d.Model), dash(d.Serial), dash(d.Transport), health, temp, hours})
		}
		if err := c.table(rows); err != nil {
			return err
		}
	}
	fmt.Fprintln(c.stdout)
	if len(v.Pools) == 0 {
		fmt.Fprintln(c.stdout, "Pools: none found.")
	} else {
		rows := [][]string{{"POOL", "KIND", "STATE", "SIZE", "USED", "MOUNTPOINT", "SUMMARY"}}
		for _, p := range v.Pools {
			rows = append(rows, []string{p.Name, p.Kind, p.State, sizeText(p.SizeBytes), sizeText(p.UsedBytes), dash(p.Mountpoint), p.Summary})
		}
		if err := c.table(rows); err != nil {
			return err
		}
	}
	for _, s := range v.Sources {
		if s.Error != "" {
			notes = append(notes, fmt.Sprintf("%s: %s", s.Name, s.Error))
		}
		if s.Note != "" {
			notes = append(notes, fmt.Sprintf("%s: %s", s.Name, s.Note))
		}
	}
	if len(notes) > 0 {
		fmt.Fprintln(c.stdout, "\nNotes:")
		for _, n := range notes {
			fmt.Fprintln(c.stdout, "  "+n)
		}
	}
	c.problems(v.Problems)
	fmt.Fprintf(c.stdout, "\nRead at %s.\n", v.CheckedAt.Local().Format("2006-01-02 15:04:05 MST"))
	return nil
}

// storageGuide prints how to replace a member or add a disk, or, without a
// disk, which disks can be the new one. It runs none of it.
func (c *cli) storageGuide(action string, args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("storage "+action, &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/storage/guide returns it")
	// Positional arguments may come before or after the flags.
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return errUsage
		}
		args = fs.Args()
		if len(args) > 0 {
			pos, args = append(pos, args[0]), args[1:]
		}
	}
	req := storage.GuideRequest{Action: action}
	if len(pos) == 0 {
		return usagef("storage %s needs a POOL", action)
	}
	req.Pool = pos[0]
	if kind, name, ok := strings.Cut(pos[0], ":"); ok && kind != "" && !strings.HasPrefix(pos[0], "/") {
		req.Kind, req.Pool = kind, name
	}
	pos = pos[1:]
	if action == "replace" {
		if len(pos) == 0 {
			return usagef("storage replace needs a MEMBER, as named by diskyard storage --json")
		}
		req.Member, pos = pos[0], pos[1:]
		if len(pos) > 1 {
			return usagef("storage replace takes one DISK")
		}
	}
	req.Disks = pos
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	v, err := a.StorageGuide(ctx, req)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if v.Guide == nil {
		rows := [][]string{{"DISK", "SIZE", "MODEL", "SERIAL", "CAN BE THE NEW DISK"}}
		for _, d := range v.Candidates {
			can := "yes"
			if !d.Offered {
				can = "no: " + d.Reason
			}
			rows = append(rows, []string{d.Path, sizeText(d.SizeBytes), dash(d.Model), dash(d.Serial), can})
		}
		if err := c.table(rows); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "\nPass a disk marked yes as DISK to see the steps.\n")
		return nil
	}
	g := v.Guide
	fmt.Fprintln(c.stdout, g.Summary)
	n := 0
	for _, s := range g.Steps {
		n++
		opt := ""
		if s.Optional {
			opt = "(Optional) "
		}
		fmt.Fprintf(c.stdout, "\n%d. %s%s\n", n, opt, s.Text)
		if s.Warning != "" {
			fmt.Fprintf(c.stdout, "   Warning: %s\n", s.Warning)
		}
		if s.Command != "" {
			fmt.Fprintf(c.stdout, "     %s\n", s.Command)
		}
		if s.Line != "" {
			fmt.Fprintf(c.stdout, "   In %s:\n     %s\n", s.File, s.Line)
		}
	}
	if len(g.Docs) > 0 {
		fmt.Fprintf(c.stdout, "\nRead more: %s.\n", strings.Join(g.Docs, "; "))
	}
	if g.Supported {
		fmt.Fprintln(c.stdout, "\ndiskyard runs none of this; run each command yourself, as root, in order.")
	}
	return nil
}

// storageHealth is what diskyard-smart.service runs: it reads every disk's
// SMART health and LVM, as "diskyard storage" does, and writes them for the
// web service, which cannot open the disks inside its sandbox. Each disk
// that could not be read, and why LVM was not, is printed, for the journal.
// It fails only when a report could not be written or the disks could not
// be listed.
func (c *cli) storageHealth(args []string) error {
	var h hostFlags
	fs := c.newFlags("storage health", &h)
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("storage health doesn't work on the fake host; serve --dev reads its fake disks itself")
	}
	if geteuid() != 0 {
		return fmt.Errorf("diskyard storage health must run as root; %s runs it", app.SmartUnit)
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	f, lf, path, err := a.WriteDiskHealth(ctx)
	if err != nil {
		return err
	}
	switch {
	case lf.Error != "":
		fmt.Fprintln(c.stdout, "lvm: "+lf.Error)
	case lf.Note != "":
		fmt.Fprintln(c.stdout, "lvm: "+lf.Note)
	case len(lf.VGs) > 0:
		fmt.Fprintf(c.stdout, "lvm: read %d volume %s.\n", len(lf.VGs), plural(len(lf.VGs), "group", "groups"))
	}
	counts := map[string]int{}
	for _, d := range f.Disks {
		if d.Health == nil {
			counts["not read"]++
			continue
		}
		counts[d.Health.Status]++
		if d.Health.Error != "" {
			fmt.Fprintf(c.stdout, "%s: %s: %s\n", d.Path, d.Health.Status, d.Health.Error)
		}
		if d.Health.Note != "" {
			fmt.Fprintf(c.stdout, "%s: %s: %s\n", d.Path, d.Health.Status, d.Health.Note)
		}
	}
	var parts []string
	for _, s := range []string{"ok", "failing", "asleep", "unsupported", "unknown", "not read"} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	if f.SmartctlError != "" {
		fmt.Fprintln(c.stdout, "smartctl: "+f.SmartctlError)
	}
	if f.Disks == nil {
		return fmt.Errorf("wrote %s, but couldn't list the disks: %s", path, f.LsblkError)
	}
	summary := "no disks"
	if len(parts) > 0 {
		summary = strings.Join(parts, ", ")
	}
	fmt.Fprintf(c.stdout, "Read %d %s (%s); wrote %s and %s.\n", len(f.Disks), plural(len(f.Disks), "disk", "disks"), summary, path, app.LVMReportName)
	return nil
}

// backups checks every configured backup once, now, and prints the result.
// Only serve and demo check in the background.
func (c *cli) backups(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("backups", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/backups returns it")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	v, err := a.Backups(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if len(v.Backups) == 0 {
		fmt.Fprintln(c.stdout, `No backups configured. Add a "backups" list to the config.`)
		return nil
	}
	rows := [][]string{{"BACKUP", "KIND", "STATE", "LAST SNAPSHOT", "SNAPSHOTS", "SUMMARY"}}
	for _, b := range v.Backups {
		last, count := "-", "-"
		if b.LastSnapshot != nil {
			last = b.LastSnapshot.Time.Local().Format("2006-01-02 15:04 MST")
		}
		if b.State == "ok" || b.State == "stale" || b.State == "never" {
			count = fmt.Sprint(b.SnapshotCount)
		}
		rows = append(rows, []string{b.Name, b.Kind, b.State, last, count, b.Summary})
	}
	if err := c.table(rows); err != nil {
		return err
	}
	var unsure []string
	for _, b := range v.Backups {
		if !b.CoverageKnown {
			unsure = append(unsure, b.Name)
		}
	}
	if len(v.Shares) > 0 {
		fmt.Fprintln(c.stdout)
		rows := [][]string{{"SHARE", "PATH", "BACKED UP BY"}}
		for _, s := range v.Shares {
			by := strings.Join(s.Backups, ", ")
			switch {
			case by == "" && s.CoverageKnown:
				by = "none"
			case by == "":
				by = "unknown; no folder list from " + strings.Join(unsure, ", ")
			}
			rows = append(rows, []string{s.Name, s.Path, by})
		}
		if err := c.table(rows); err != nil {
			return err
		}
	}
	msgs := make([]string, len(v.Problems))
	for i, p := range v.Problems {
		msgs[i] = p.Message
	}
	c.problems(msgs)
	return nil
}

// problems ends a report with its problems, or says there are none.
func (c *cli) problems(list []string) {
	if len(list) == 0 {
		fmt.Fprintln(c.stdout, "\nNo problems found.")
		return
	}
	fmt.Fprintf(c.stdout, "\nProblems (%d):\n", len(list))
	for _, p := range list {
		fmt.Fprintln(c.stdout, "  - "+p)
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// sizeText shows a byte count in decimal units, as disks are sold.
func sizeText(n *int64) string {
	if n == nil {
		return "-"
	}
	v := float64(*n)
	for _, u := range []string{"B", "kB", "MB", "GB", "TB"} {
		if v < 1000 || u == "TB" {
			if u == "B" {
				return fmt.Sprintf("%d B", *n)
			}
			return fmt.Sprintf("%.1f %s", v, u)
		}
		v /= 1000
	}
	return ""
}

// --- clients and alerts ---

// clients prints who is connected now, one table per protocol.
func (c *cli) clients(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("clients", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/clients returns it")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	v, err := a.Clients(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	unavailable := map[string]string{}
	for _, s := range v.Sources {
		if !s.Available {
			unavailable[s.Name] = s.Error
		}
	}
	switch {
	case unavailable["smb"] != "":
		fmt.Fprintln(c.stdout, "SMB: "+unavailable["smb"])
	case len(v.SMB) == 0:
		fmt.Fprintln(c.stdout, "SMB: nobody is connected.")
	default:
		rows := [][]string{{"USER", "ADDRESS", "PROTOCOL", "SECURITY", "SHARES", "OPEN FILES", "SINCE"}}
		for _, s := range v.SMB {
			user := s.User
			if user == "" {
				user = "(signing in)"
			}
			if s.ClientName != "" {
				user += " on " + s.ClientName
			}
			sec := "none"
			switch {
			case s.Encrypted:
				sec = "encrypted"
			case s.Signed:
				sec = "signed"
			}
			names := make([]string, len(s.Shares))
			since := ""
			for i, sh := range s.Shares {
				names[i] = sh.Name
				if sh.Since != "" && (since == "" || sh.Since < since) {
					since = sh.Since
				}
			}
			rows = append(rows, []string{user, s.Address, s.Protocol, sec, dash(strings.Join(names, ", ")), fmt.Sprint(s.OpenFiles), dash(localTime(since))})
		}
		if err := c.table(rows); err != nil {
			return err
		}
	}
	fmt.Fprintln(c.stdout)
	switch {
	case unavailable["nfs"] != "":
		fmt.Fprintln(c.stdout, "NFS: "+unavailable["nfs"])
	case len(v.NFS) == 0:
		fmt.Fprintln(c.stdout, "NFS: no NFSv4 clients connected.")
	default:
		rows := [][]string{{"ADDRESS", "VERSION", "STATE", "NAME"}}
		for _, n := range v.NFS {
			ver := "4"
			if n.MinorVersion != nil {
				ver = fmt.Sprintf("4.%d", *n.MinorVersion)
			}
			rows = append(rows, []string{n.Address, ver, dash(n.State), dash(n.Name)})
		}
		if err := c.table(rows); err != nil {
			return err
		}
	}
	var notes []string
	for _, s := range v.Sources {
		if s.Available && s.Error != "" {
			notes = append(notes, s.Name+": "+s.Error)
		}
	}
	notes = append(notes, v.Notes...)
	if len(notes) > 0 {
		fmt.Fprintln(c.stdout, "\nNotes:")
		for _, n := range notes {
			fmt.Fprintln(c.stdout, "  "+n)
		}
	}
	fmt.Fprintf(c.stdout, "\nRead at %s.\n", v.CheckedAt.Local().Format("2006-01-02 15:04:05 MST"))
	return nil
}

// localTime shows an RFC 3339 time in local time; text it cannot read is
// shown as it is.
func localTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("2006-01-02 15:04 MST")
}

// alerts shows the alert setup and what it tracks; "alerts test" sends a
// test message to every destination now, from this process.
func (c *cli) alerts(args []string) error {
	if len(args) > 0 && args[0] == "test" {
		return c.alertsTest(args[1:])
	}
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("alerts", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/alerts returns it")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	v, err := a.Alerts(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if !v.Configured {
		fmt.Fprintln(c.stdout, `Alerts are not configured. Add a destination on the Alerts page or an "alerts" block in the config.`)
		fmt.Fprintln(c.stdout, "\nThey would report:")
	} else {
		if v.Source == app.SourcePage {
			fmt.Fprintln(c.stdout, "Set on the Alerts page.")
		}
		rows := [][]string{{"DESTINATION", "KIND", "TO"}}
		for _, d := range v.Destinations {
			rows = append(rows, []string{d.Name, d.Kind, dash(strings.Join(d.To, ", "))})
		}
		if err := c.table(rows); err != nil {
			return err
		}
		if v.Pending > 0 {
			fmt.Fprintf(c.stdout, "\n%d %s waiting to be delivered.\n", v.Pending, plural(v.Pending, "alert is", "alerts are"))
		}
		fmt.Fprintln(c.stdout)
	}
	if len(v.Current) == 0 {
		fmt.Fprintln(c.stdout, "No problems found.")
		return nil
	}
	rows := [][]string{{"KEY", "SINCE", "SENT", "PROBLEM"}}
	for _, p := range v.Current {
		since, sent := "-", "-"
		if p.Since != nil {
			since = p.Since.Local().Format("2006-01-02 15:04 MST")
			sent = "no"
			if p.Announced {
				sent = "yes"
			}
		}
		rows = append(rows, []string{p.Key, since, sent, p.Text})
	}
	return c.table(rows)
}

func (c *cli) alertsTest(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("alerts test", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as POST /api/alerts/test returns it")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	results, err := a.TestAlerts(ctx)
	if err != nil {
		return err
	}
	failed := 0
	for _, r := range results {
		if !r.OK {
			failed++
		}
	}
	if asJSON {
		if err := c.writeJSON(map[string]any{"results": results}); err != nil {
			return err
		}
	} else {
		for _, r := range results {
			if r.OK {
				fmt.Fprintf(c.stdout, "%s: sent.\n", r.Destination)
			} else {
				fmt.Fprintf(c.stdout, "%s: failed: %s\n", r.Destination, r.Error)
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d destinations didn't get the test alert", failed, len(results))
	}
	return nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
