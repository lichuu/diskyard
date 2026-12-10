package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"diskyard/internal/app"
	"diskyard/internal/mirror"
	"diskyard/internal/system"
)

// --- mirror: cloud mirrors, kept with rclone ---

const mirrorUsage = `usage: diskyard mirror list [--json]
       diskyard mirror show NAME [--json]   show settings, last run and dry run
       diskyard mirror run NAME [--allow-deletes N]
                                            sync now in this terminal (as root)
       diskyard mirror check NAME [--as-mirror]
                                            dry run: show what a run would change
       diskyard mirror stop NAME            stop the running diskyard-mirror@NAME.service
       diskyard mirror log NAME [--check]   show the end of the latest run's log
       diskyard mirror run-unit NAME        run diskyard-mirror@NAME.service's work`

func (c *cli) mirror(args []string) error {
	if len(args) == 0 {
		return usagef("%s", mirrorUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.mirrorList(rest)
	case "show":
		return c.mirrorShow(rest)
	case "run":
		return c.mirrorRun(rest, mirror.KindRun)
	case "check":
		return c.mirrorRun(rest, mirror.KindCheck)
	case "stop":
		return c.mirrorStop(rest)
	case "log":
		return c.mirrorLog(rest)
	case "run-unit":
		return c.mirrorRunUnit(rest)
	}
	return usagef("unknown mirror command %q\n%s", sub, mirrorUsage)
}

func mirrorNeedRoot(h hostFlags, what string) error {
	if h.dev == "" && geteuid() != 0 {
		return fmt.Errorf("diskyard mirror %s must run as root; use sudo", what)
	}
	return nil
}

func when(r *mirror.Record) string {
	if r == nil {
		return "never"
	}
	return r.Started.Local().Format("2006-01-02 15:04") + " " + r.Outcome
}

func (c *cli) mirrorList(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("mirror list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/mirrors shows it")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	if err := mirrorNeedRoot(h, "list"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	v, err := a.Mirrors()
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if v.Error != "" {
		fmt.Fprintf(c.stderr, "warning: %s\n", v.Error)
	}
	if !v.Rclone.Installed {
		fmt.Fprintln(c.stdout, "rclone isn't installed. Install it: apt install rclone, or pacman -S rclone on Arch.")
	}
	if len(v.Mirrors) == 0 {
		fmt.Fprintln(c.stdout, `No cloud mirrors. Add one on the Backups page or under "mirrors" in the config.`)
		return nil
	}
	rows := [][]string{{"MIRROR", "MODE", "FOLDER", "DESTINATION", "SCHEDULE", "NEXT RUN", "LAST RUN"}}
	for _, m := range v.Mirrors {
		next := "-"
		if m.NextRun != nil {
			next = m.NextRun.Local().Format("2006-01-02 15:04")
		}
		last := when(m.LastRun)
		if m.Running {
			last = "running " + m.RunningKind
		}
		rows = append(rows, []string{m.Name, m.Mode, m.Folder, m.Destination, m.Schedule.Text, next, last})
	}
	if err := c.table(rows); err != nil {
		return err
	}
	for _, p := range v.Problems {
		fmt.Fprintf(c.stdout, "\n%s", p.Message)
	}
	fmt.Fprintln(c.stdout)
	return nil
}

func (c *cli) mirrorShow(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("mirror show", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as one entry of GET /api/mirrors")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := mirrorNeedRoot(h, "show"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	v, err := a.Mirrors()
	if err != nil {
		return err
	}
	for _, m := range v.Mirrors {
		if !strings.EqualFold(m.Name, name) {
			continue
		}
		if asJSON {
			return c.writeJSON(m)
		}
		fmt.Fprintf(c.stdout, "%s: %s %s to %s, %s (set in the %s)\n", m.Name, m.Mode, m.Folder, m.Destination, m.Schedule.Text, m.Origin)
		if m.MaxDelete != nil {
			fmt.Fprintf(c.stdout, "  deletes at most %d files per run\n", *m.MaxDelete)
		}
		if m.LimitUploadKiB > 0 {
			fmt.Fprintf(c.stdout, "  uploads at most %d KiB/s\n", m.LimitUploadKiB)
		}
		if len(m.Excludes) > 0 {
			fmt.Fprintf(c.stdout, "  leaves out %s\n", strings.Join(m.Excludes, ", "))
		}
		for _, r := range []*mirror.Record{m.LastRun, m.LastCheck} {
			if r == nil {
				continue
			}
			fmt.Fprintf(c.stdout, "last %s: %s. %s\n", r.Kind, when(r), r.Result)
			if r.Error != "" && r.Outcome != mirror.OutcomeRunning {
				fmt.Fprintf(c.stdout, "  rclone said: %s\n", r.Error)
			}
			c.printItems(r)
		}
		for _, p := range v.Problems {
			if strings.HasPrefix(p.Key, "mirror:"+m.Name+":") {
				fmt.Fprintln(c.stdout, p.Message)
			}
		}
		return nil
	}
	return &app.Error{Code: app.CodeNotFound, Msg: fmt.Sprintf("There is no cloud mirror called %q.", name)}
}

func (c *cli) printItems(r *mirror.Record) {
	for _, it := range r.Items {
		fmt.Fprintf(c.stdout, "  %-6s %s (%s)\n", it.Action, it.Name, mirror.Bytes(it.Size))
	}
	if r.MoreItems > 0 {
		fmt.Fprintf(c.stdout, "  and %d more\n", r.MoreItems)
	}
}

// mirrorRun runs or checks a mirror in this terminal. Ctrl-C stops rclone.
func (c *cli) mirrorRun(args []string, kind string) error {
	var h hostFlags
	var allow int
	var asMirror bool
	fs := c.newFlags("mirror "+kind, &h)
	if kind == mirror.KindRun {
		fs.IntVar(&allow, "allow-deletes", 0, "let this run delete up to N files, past the mirror's limit")
	} else {
		fs.BoolVar(&asMirror, "as-mirror", false, "dry-run a copy as if in mirror mode, to see what it would delete")
	}
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := mirrorNeedRoot(h, kind); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	t, err := a.MirrorTask(name, c.stdout)
	if err != nil {
		return err
	}
	switch {
	case allow < 0 || allow > system.MaxMaxDelete:
		return usagef("--allow-deletes must be 1 to %d", system.MaxMaxDelete)
	case allow > 0 && t.Entry.EffectiveMode() != system.MirrorMirror:
		return fmt.Errorf("mirror %s is a copy, which never deletes", t.Entry.Name)
	}
	t.Kind, t.AllowDeletes = kind, allow
	if asMirror {
		t.Mode = system.MirrorMirror
	}
	if h.dev == "" {
		if err := system.LowerPriority(); err != nil {
			fmt.Fprintf(c.stderr, "warning: couldn't lower this run's priority: %v\n", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rec, err := t.Run(ctx)
	if err != nil {
		return err
	}
	if rec.HeartbeatError != "" {
		fmt.Fprintf(c.stderr, "warning: %s\n", rec.HeartbeatError)
	}
	if rec.Outcome != mirror.OutcomeOK {
		return errors.New(strings.TrimSuffix(rec.Result, "."))
	}
	fmt.Fprintln(c.stdout, rec.Result)
	if kind == mirror.KindCheck {
		c.printItems(&rec)
	}
	return nil
}

func (c *cli) mirrorStop(args []string) error {
	var h hostFlags
	fs := c.newFlags("mirror stop", &h)
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := mirrorNeedRoot(h, "stop"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, done := changeContext()
	defer done()
	if err := a.StopMirror(ctx, name); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Asked %s to stop.\n", app.MirrorUnit(name))
	return nil
}

func (c *cli) mirrorLog(args []string) error {
	var h hostFlags
	var check bool
	fs := c.newFlags("mirror log", &h)
	fs.BoolVar(&check, "check", false, "show the latest dry run's log instead")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := mirrorNeedRoot(h, "log"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	which := mirror.KindRun
	if check {
		which = mirror.KindCheck
	}
	v, err := a.MirrorLog(name, which)
	if err != nil {
		return err
	}
	if v.Text == "" {
		return errors.New("no log yet: the mirror hasn't run on this server")
	}
	if v.Truncated {
		fmt.Fprintln(c.stdout, "[earlier lines cut; the full log is in the mirror's directory]")
	}
	fmt.Fprint(c.stdout, v.Text)
	return nil
}

// mirrorRunUnit is what diskyard-mirror@NAME.service runs: the request the
// web service left, or a scheduled run; NAME _remotes lists rclone's
// remotes.
func (c *cli) mirrorRunUnit(args []string) error {
	var h hostFlags
	fs := c.newFlags("mirror run-unit", &h)
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if err := mirrorNeedRoot(h, "run-unit"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	if h.dev == "" && name != app.RemotesInstance {
		if err := system.LowerPriority(); err != nil {
			fmt.Fprintf(c.stderr, "warning: couldn't lower this run's priority: %v\n", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rec, err := a.MirrorRunUnit(ctx, name, c.stdout)
	if err != nil {
		return err
	}
	if rec != nil && rec.Outcome != mirror.OutcomeOK {
		return errors.New(strings.TrimSuffix(rec.Result, "."))
	}
	return nil
}
