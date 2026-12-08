package main

import (
	"fmt"
	"time"

	"diskyard/internal/app"
)

// key manages the API keys for the HTTP API and MCP over HTTP.
func (c *cli) key(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(c.stderr, usage)
		return errUsage
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.keyList(rest)
	case "add":
		return c.keyAdd(rest)
	case "rm":
		return c.keyRm(rest)
	case "help", "-h", "--help":
		fmt.Fprint(c.stdout, usage)
		return nil
	}
	return usagef("unknown key command %q", sub)
}

func (c *cli) keyList(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("key list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	keys, err := a.Keys()
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(keys)
	}
	if len(keys) == 0 {
		fmt.Fprintln(c.stdout, "No API keys.")
		return nil
	}
	rows := [][]string{{"NAME", "ROLE", "STARTS WITH", "CREATED", "LAST USED"}}
	for _, k := range keys {
		used := "never"
		if k.LastUsedAt != nil {
			used = k.LastUsedAt.Format(time.RFC3339)
		}
		rows = append(rows, []string{k.Name, k.Role, k.Prefix, k.CreatedAt.Format(time.RFC3339), used})
	}
	return c.table(rows)
}

// keyAdd prints the new key alone on stdout, so it can be piped or captured,
// and the note that it will not be shown again on stderr.
func (c *cli) keyAdd(args []string) error {
	var h hostFlags
	var role string
	fs := c.newFlags("key add", &h)
	fs.StringVar(&role, "role", app.KeyRoleViewer, "viewer (reads only), admin, or monitor (reads only /api/health and /metrics)")
	name, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	if role != app.KeyRoleViewer && role != app.KeyRoleAdmin && role != app.KeyRoleMonitor {
		return usagef("--role must be viewer, admin or monitor")
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	key, info, err := a.CreateKey(ctx, name, role)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, key)
	fmt.Fprintf(c.stderr, "Created %s key %q. Copy the key now: it is not stored and will not be shown again.\n", info.Role, info.Name)
	return nil
}

func (c *cli) keyRm(args []string) error {
	var h hostFlags
	fs := c.newFlags("key rm", &h)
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
	if err := a.RevokeKeyNamed(ctx, name); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Revoked API key %q.\n", name)
	return nil
}
