package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"diskyard/internal/app"
	"diskyard/internal/system"
)

// --- backup ls and backup restore: getting files back from a restic backup ---

// backupFilesArgs parses NAME [SNAPSHOT [PATH]] with the host flags and
// the command's own; flags may come before or after them.
func (c *cli) backupFilesArgs(cmd string, args []string, min int, want string, extra func(fs *flag.FlagSet)) (*app.App, []string, error) {
	var h hostFlags
	fs := c.newFlags(cmd, &h)
	if extra != nil {
		extra(fs)
	}
	var pos []string
	for len(args) > 0 {
		for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			pos, args = append(pos, args[0]), args[1:]
		}
		if len(args) == 0 {
			break
		}
		if args[0] == "--" {
			pos = append(pos, args[1:]...)
			break
		}
		if err := fs.Parse(args); err != nil {
			return nil, nil, errUsage
		}
		if rest := fs.Args(); len(rest) == len(args) {
			// A lone "-" is an argument, not a flag.
			pos, args = append(pos, rest[0]), rest[1:]
		} else {
			args = rest
		}
	}
	switch {
	case len(pos) < min:
		return nil, nil, usagef("%s needs %s", cmd, want)
	case len(pos) > 3:
		return nil, nil, usagef("%s: unexpected argument %q", cmd, pos[3])
	}
	if err := needRoot(h, strings.TrimPrefix(cmd, "backup ")); err != nil {
		return nil, nil, err
	}
	a, err := c.open(h)
	return a, pos, err
}

// backupLs lists a restic backup's snapshots, or one folder of one.
func (c *cli) backupLs(args []string) error {
	var asJSON bool
	a, pos, err := c.backupFilesArgs("backup ls", args, 1, "NAME [SNAPSHOT [PATH]]", func(fs *flag.FlagSet) {
		fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/backups/NAME/snapshots (or .../snapshots/SNAPSHOT/files) returns it")
	})
	if err != nil {
		return err
	}
	ctx := context.Background()
	if len(pos) == 1 {
		v, err := a.BackupSnapshots(ctx, pos[0])
		if err != nil {
			return err
		}
		if asJSON {
			return c.writeJSON(v)
		}
		if len(v.Snapshots) == 0 {
			fmt.Fprintf(c.stdout, "%s has no snapshots yet.\n", v.Backup)
			return nil
		}
		rows := [][]string{{"ID", "TIME", "HOST", "PATHS", "TAGS"}}
		for _, s := range v.Snapshots {
			rows = append(rows, []string{s.ShortID, s.Time.Local().Format("2006-01-02 15:04"), quoted(s.Host),
				quoted(strings.Join(s.Paths, ", ")), quoted(strings.Join(s.Tags, ","))})
		}
		return c.table(rows)
	}
	snapshot := pos[1]
	if snapshot == "latest" {
		v, err := a.BackupSnapshots(ctx, pos[0])
		if err != nil {
			return err
		}
		if len(v.Snapshots) == 0 {
			return fmt.Errorf("%s has no snapshots yet", v.Backup)
		}
		snapshot = v.Snapshots[0].ID
	}
	dir := "/"
	if len(pos) == 3 {
		dir = pos[2]
	}
	v, err := a.BackupFiles(ctx, pos[0], snapshot, dir)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if len(v.Entries) == 0 {
		fmt.Fprintln(c.stdout, "This folder is empty.")
		return nil
	}
	rows := [][]string{{"NAME", "KIND", "SIZE", "MODIFIED"}}
	for _, e := range v.Entries {
		name := quoted(e.Name)
		if e.Kind == system.EntryFolder {
			name += "/"
		}
		size, mod := "-", "-"
		if e.SizeBytes != nil {
			size = formatSize(*e.SizeBytes)
		}
		if e.Modified != nil {
			mod = e.Modified.Local().Format("2006-01-02 15:04")
		}
		rows = append(rows, []string{name, e.Kind, size, mod})
	}
	if err := c.table(rows); err != nil {
		return err
	}
	switch {
	case v.More:
		fmt.Fprintf(c.stdout, "Showing the first %d of more than %d.\n", len(v.Entries), v.Total)
	case v.Total > len(v.Entries):
		fmt.Fprintf(c.stdout, "Showing the first %d of %d.\n", len(v.Entries), v.Total)
	}
	return nil
}

// quoted quotes a name with a newline or other control character.
func quoted(s string) string {
	if q := strconv.Quote(s); q != `"`+s+`"` {
		return q
	}
	return s
}

// backupRestore restores a file or folder from a restic backup into a
// share, in this terminal. Ctrl-C stops it and takes the partial copy
// away.
func (c *cli) backupRestore(args []string) error {
	var to string
	a, pos, err := c.backupFilesArgs("backup restore", args, 3, "NAME SNAPSHOT PATH", func(fs *flag.FlagSet) {
		fs.StringVar(&to, "to", "", "the folder of a share to put it in (default: the folder it came from, when that is in a share)")
	})
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	rec, err := a.StartBackupRestore(ctx, pos[0], pos[1], pos[2], to)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, rec.Result)
	return nil
}

// backupRestoreRun is what diskyard-backup-restore@NAME.service runs.
func (c *cli) backupRestoreRun(args []string) error {
	var h hostFlags
	fs := c.newFlags("backup restore-run", &h)
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("backup restore-run does not run on the fake host; serve --dev restores in its own process")
	}
	if err := needRoot(h, "restore-run"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	if err := system.LowerPriority(); err != nil {
		fmt.Fprintf(c.stderr, "warning: could not lower this restore's priority: %v\n", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rec, err := a.BackupRestoreRun(ctx, name)
	if err != nil {
		return err
	}
	if rec.Outcome != app.RestoreOK {
		return errors.New(strings.TrimSuffix(rec.Result, "."))
	}
	fmt.Fprintln(c.stdout, rec.Result)
	return nil
}
