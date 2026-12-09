package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"diskyard/internal/app"
	"diskyard/internal/system"
)

// --- snapshot ls and snapshot restore: getting files back ---

// snapshotArgs parses SHARE SNAPSHOT [PATH] with the host flags (and
// --json for ls). A PATH that starts with a dash follows "--".
func (c *cli) snapshotArgs(cmd string, args []string, needPath bool, asJSON *bool) (a *app.App, share, snapshot, path string, err error) {
	var h hostFlags
	fs := c.newFlags(cmd, &h)
	if asJSON != nil {
		fs.BoolVar(asJSON, "json", false, "print JSON, as GET /api/shares/SHARE/snapshots/SNAPSHOT/files returns it")
	}
	var pos []string
	for len(args) > 0 && len(pos) < 2 && !strings.HasPrefix(args[0], "-") {
		pos, args = append(pos, args[0]), args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return nil, "", "", "", errUsage
	}
	pos = append(pos, fs.Args()...)
	want := "SHARE SNAPSHOT [PATH]"
	if needPath {
		want = "SHARE SNAPSHOT PATH"
	}
	switch {
	case len(pos) < 2 || (needPath && len(pos) < 3):
		return nil, "", "", "", usagef("%s needs %s", cmd, want)
	case len(pos) > 3:
		return nil, "", "", "", usagef("%s: unexpected argument %q", cmd, pos[3])
	}
	if len(pos) == 3 {
		path = strings.Trim(pos[2], "/")
	}
	if err := needRootVolume(h, cmd); err != nil {
		return nil, "", "", "", err
	}
	a, err = c.open(h)
	return a, pos[0], pos[1], path, err
}

// snapshotLs lists a folder of a snapshot.
func (c *cli) snapshotLs(args []string) error {
	var asJSON bool
	a, share, snapshot, path, err := c.snapshotArgs("snapshot ls", args, false, &asJSON)
	if err != nil {
		return err
	}
	v, err := a.SnapshotFiles(context.Background(), share, snapshot, path)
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
		// A name with a newline or other control character is quoted.
		name := e.Name
		if q := strconv.Quote(name); q != `"`+name+`"` {
			name = q
		}
		if e.Kind == system.EntryFolder {
			name += "/"
		}
		if e.Kind == system.EntryLink {
			name += " -> " + e.Target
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

// snapshotRestore copies a file or folder out of a snapshot back into the
// share, in this terminal. Ctrl-C stops it and takes the partial copy
// away.
func (c *cli) snapshotRestore(args []string) error {
	a, share, snapshot, path, err := c.snapshotArgs("snapshot restore", args, true, nil)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	rec, err := a.StartRestore(ctx, share, snapshot, path)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, rec.Result)
	return nil
}

// snapshotRestoreRun is what diskyard-restore@SHARE.service runs.
func (c *cli) snapshotRestoreRun(args []string) error {
	var h hostFlags
	fs := c.newFlags("snapshot restore-run", &h)
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if h.dev != "" {
		return usagef("snapshot restore-run does not run on the fake host; serve --dev restores in its own process")
	}
	if err := needRootVolume(h, "snapshot restore-run"); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rec, err := a.RestoreRun(ctx, name)
	if err != nil {
		return err
	}
	if rec.Outcome != app.RestoreOK {
		return errors.New(strings.TrimSuffix(rec.Result, "."))
	}
	fmt.Fprintln(c.stdout, rec.Result)
	return nil
}
