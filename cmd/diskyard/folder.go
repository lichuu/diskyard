package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"diskyard/internal/system"
)

// --- folders ---

func (c *cli) folder(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(c.stderr, usage)
		return errUsage
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.folderList(rest)
	case "add":
		return c.folderChange("folder add", rest, true)
	case "set":
		return c.folderChange("folder set", rest, false)
	case "help", "-h", "--help":
		fmt.Fprint(c.stdout, usage)
		return nil
	}
	return usagef("unknown folder command %q", sub)
}

func (c *cli) folderList(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("folder list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/folders returns it")
	path := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		path, args = args[0], args[1:]
	}
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	v, err := a.Folders(ctx, path)
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(v)
	}
	if path == "" {
		fmt.Fprintln(c.stdout, "Share roots:")
		for _, r := range v.Roots {
			fmt.Fprintln(c.stdout, "  "+r)
		}
		return nil
	}
	if o := v.Owner; o != nil {
		fmt.Fprintf(c.stdout, "%s: owner %s, group %s, mode %s\n\n", v.Path, o.Owner, o.Group, o.Mode)
	}
	if len(v.Entries) == 0 {
		fmt.Fprintln(c.stdout, "No folders here.")
		return nil
	}
	for _, e := range v.Entries {
		if e.Link {
			fmt.Fprintf(c.stdout, "%s (symbolic link, not followed)\n", e.Name)
		} else {
			fmt.Fprintln(c.stdout, e.Name+"/")
		}
	}
	if v.Truncated {
		fmt.Fprintf(c.stdout, "\nOnly the first %d are shown.\n", system.MaxFolderEntries)
	}
	return nil
}

// folderChange is folder add (create) and folder set.
func (c *cli) folderChange(cmd string, args []string, create bool) error {
	var h hostFlags
	var group, mode string
	fs := c.newFlags(cmd, &h)
	fs.StringVar(&group, "group", system.DefaultFolderGroup, "the folder's group, which must exist on the host")
	fs.StringVar(&mode, "mode", system.DefaultFolderMode, "one of "+strings.Join(system.FolderModes, ", "))
	path, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if create {
		if err := a.CreateFolder(ctx, path, group, mode); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "Created %s (owner root, group %s, mode %s).\n", path, group, mode)
		return nil
	}
	if err := a.SetFolderPermissions(ctx, path, group, mode); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Set %s to group %s, mode %s.\n", path, group, mode)
	return nil
}
