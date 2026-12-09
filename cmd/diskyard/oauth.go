package main

import (
	"fmt"
	"time"
)

// oauth lists and revokes the apps connected with OAuth (MCP clients a
// person approved in the web UI).
func (c *cli) oauth(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(c.stderr, usage)
		return errUsage
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return c.oauthList(rest)
	case "revoke":
		return c.oauthRevoke(rest)
	case "help", "-h", "--help":
		fmt.Fprint(c.stdout, usage)
		return nil
	}
	return usagef("unknown oauth command %q", sub)
}

func (c *cli) oauthList(args []string) error {
	var h hostFlags
	var asJSON bool
	fs := c.newFlags("oauth list", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	if _, err := parse(fs, args, false); err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	grants, err := a.OAuthGrants("", true, time.Now())
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(grants)
	}
	if len(grants) == 0 {
		fmt.Fprintln(c.stdout, "No connected apps.")
		return nil
	}
	rows := [][]string{{"ID", "APP", "ROLE", "FOR", "APPROVED BY", "CREATED", "LAST USED"}}
	for _, g := range grants {
		used := "never"
		if g.LastUsedAt != nil {
			used = g.LastUsedAt.Format(time.RFC3339)
		}
		rows = append(rows, []string{g.ID, fmt.Sprintf("%q", g.Client.Name), g.Role, g.Resource, g.ApprovedBy, g.CreatedAt.Format(time.RFC3339), used})
	}
	return c.table(rows)
}

func (c *cli) oauthRevoke(args []string) error {
	var h hostFlags
	fs := c.newFlags("oauth revoke", &h)
	id, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if err := a.RevokeOAuthGrant(ctx, id, "", true, time.Now()); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Revoked connected app %s; its tokens stop working now.\n", id)
	return nil
}
