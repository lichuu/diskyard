package main

import (
	"context"
	"fmt"
	"strings"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

// folder perms PATH: show a folder's permissions, or change them
// (DESIGN.md, "Folder permissions").

// permName reads NAME or @GROUP.
func permName(s string) (kind, name string) {
	if strings.HasPrefix(s, "@") {
		return model.PermGroup, s[1:]
	}
	return model.PermUser, s
}

func (c *cli) folderPerms(args []string) error {
	var h hostFlags
	var asJSON, def, recursive, dryRun, hardLinks bool
	var owner, group, ownerCan, groupCan, othersCan, takeGroup string
	var grants, revokes listFlag
	fs := c.newFlags("folder perms", &h)
	fs.BoolVar(&asJSON, "json", false, "print JSON, as GET /api/folders/permissions returns it (or the preview, with --dry-run)")
	fs.StringVar(&owner, "owner", "", "give the folder this owner, an account on the host (never root)")
	fs.StringVar(&group, "group", "", "give the folder this group, a group on the host (never root)")
	fs.StringVar(&ownerCan, "owner-can", "", "what the owner may do: rw, r or none")
	fs.StringVar(&groupCan, "group-can", "", "what the folder's group may do: rw, r or none")
	fs.StringVar(&othersCan, "others-can", "", "what everyone else may do: rw, r or none")
	fs.StringVar(&takeGroup, "new-files-take-group", "", "yes: new files and folders made here take the folder's group (set-group-ID); no: they do not")
	fs.Var(&grants, "grant", "NAME:rw|r|none, or @GROUP:rw|r|none: add or change an access-list entry (repeat for more)")
	fs.Var(&revokes, "revoke", "NAME or @GROUP: take an entry off the access list (repeat for more)")
	fs.BoolVar(&def, "default", false, "--grant and --revoke edit what new files and folders inside inherit, not the folder's own list")
	fs.BoolVar(&recursive, "recursive", false, "make the same change to everything inside too (cannot be undone as a whole; Ctrl-C stops it)")
	fs.BoolVar(&hardLinks, "hard-links", false, "with --recursive, also change files that have another name elsewhere on the disk (hard links), which changes them under that name too, even outside this folder; without it they are left as they are")
	fs.BoolVar(&dryRun, "dry-run", false, "say what the change would do, and change nothing")
	path, err := parse(fs, args, true)
	if err != nil {
		return err
	}
	ch := model.PermChange{Owner: owner, Group: group, OwnerCan: ownerCan, GroupCan: groupCan, OthersCan: othersCan}
	switch takeGroup {
	case "":
	case "yes", "true":
		t := true
		ch.NewFilesTakeGroup = &t
	case "no", "false":
		f := false
		ch.NewFilesTakeGroup = &f
	default:
		return usagef("--new-files-take-group takes yes or no")
	}
	var g []model.PermEntry
	for _, s := range grants {
		who, can, ok := strings.Cut(s, ":")
		if !ok {
			return usagef("--grant %s: give NAME:rw, NAME:r or NAME:none", s)
		}
		kind, name := permName(who)
		g = append(g, model.PermEntry{Kind: kind, Name: name, Can: can})
	}
	var r []model.PermRef
	for _, s := range revokes {
		kind, name := permName(s)
		r = append(r, model.PermRef{Kind: kind, Name: name})
	}
	if def {
		ch.DefaultGrant, ch.DefaultRevoke = g, r
	} else {
		ch.Grant, ch.Revoke = g, r
	}
	if def && len(g)+len(r) == 0 {
		return usagef("--default edits what --grant and --revoke say; give at least one")
	}
	a, err := c.open(h)
	if err != nil {
		return err
	}
	ctx, stop := changeContext()
	defer stop()
	if ch.Empty() {
		if recursive || dryRun || hardLinks {
			return usagef("--recursive, --hard-links and --dry-run go with a change; give --owner, --group, --owner-can, --grant or another")
		}
		v, err := a.FolderPermissions(ctx, path)
		if err != nil {
			return err
		}
		if asJSON {
			return c.writeJSON(v)
		}
		c.printPerms(v)
		return nil
	}
	if hardLinks && !recursive {
		return usagef("--hard-links goes with --recursive")
	}
	p, err := a.PreviewFolderPermissions(ctx, path, ch, recursive, hardLinks)
	if err != nil {
		return err
	}
	if dryRun {
		if asJSON {
			return c.writeJSON(p)
		}
		c.printPermPreview(p)
		return nil
	}
	finished := make(chan struct{})
	defer close(finished)
	if recursive {
		fmt.Fprintf(c.stderr, "%s\n%s Press Ctrl-C to stop.\n", strings.Join(p.Changes, "\n"), p.Undo)
		go func() {
			select {
			case <-ctx.Done():
				_ = a.StopPermRun(app.WithActor(context.Background(), app.ActorFrom(ctx)))
			case <-finished:
			}
		}()
	}
	last := 0
	res, err := a.ChangeFolderPermissions(ctx, app.PermRequest{Path: path, Change: ch, Recursive: recursive, HardLinks: hardLinks}, func(pr system.InsideProgress) {
		if pr.Done-last >= 1000 {
			last = pr.Done
			fmt.Fprintf(c.stderr, "%d files and folders looked at...\n", pr.Done)
		}
	})
	if err != nil {
		return err
	}
	if asJSON {
		return c.writeJSON(res)
	}
	if len(res.Changes) == 0 {
		fmt.Fprintf(c.stdout, "%s already had these permissions.\n", path)
	} else {
		fmt.Fprintf(c.stdout, "Changed %s:\n", path)
		for _, s := range res.Changes {
			fmt.Fprintln(c.stdout, "  "+s)
		}
	}
	if res.Run != nil {
		fmt.Fprintln(c.stdout, res.Run.Message)
		c.printInsideNames(res.Run.Progress.InsideCount)
		if res.Run.Outcome != app.PermDone || res.Run.Progress.Failed > 0 {
			return fmt.Errorf("the change to everything inside %s did not all go through; see above", path)
		}
	}
	return nil
}

// levelText is a level in words, with the bits when they are not one of
// the three the page offers.
func levelText(l system.Level) string { return l.Words }

func (c *cli) printList(l system.ListPerms, indent string) {
	for _, e := range l.Entries {
		name := e.Name
		if e.Kind == model.PermGroup {
			name = "group " + name
		}
		line := fmt.Sprintf("%s%s: %s", indent, name, levelText(e.Level))
		if e.CutByMask {
			line += fmt.Sprintf(" (cut to %s by the mask)", e.Effective.Words)
		}
		fmt.Fprintln(c.stdout, line)
	}
}

func (c *cli) printPerms(v app.FolderPermsView) {
	fmt.Fprintf(c.stdout, "%s\n", v.Path)
	fmt.Fprintf(c.stdout, "  owner %s: %s\n", v.Owner.Name, v.OwnerCan.Words)
	fmt.Fprintf(c.stdout, "  group %s: %s\n", v.Group.Name, v.GroupCan.Words)
	fmt.Fprintf(c.stdout, "  everyone else: %s\n", v.OthersCan.Words)
	c.printList(v.ListPerms, "  ")
	if v.Mask != nil {
		fmt.Fprintf(c.stdout, "  mask: %s (limits the group and every named entry)\n", v.Mask.Words)
	}
	extra := []string{"mode " + v.Mode}
	if v.NewFilesTakeGroup {
		extra = append(extra, "new files take the folder's group")
	}
	if v.Setuid {
		extra = append(extra, "set-user-ID is set")
	}
	if v.Sticky {
		extra = append(extra, "sticky: only owners may delete or rename")
	}
	fmt.Fprintf(c.stdout, "  %s\n", strings.Join(extra, "; "))
	if d := v.Defaults; d != nil {
		fmt.Fprintf(c.stdout, "New files and folders inside inherit:\n  owner: %s, group: %s, everyone else: %s\n", d.OwnerCan.Words, d.GroupCan.Words, d.OthersCan.Words)
		c.printList(*d, "  ")
	}
	if !v.ACLs {
		fmt.Fprintln(c.stdout, v.ACLNote)
	}
	if !v.CanChange {
		fmt.Fprintln(c.stdout, v.WhyNot)
	}
	for _, s := range append(append([]string{}, v.Notes...), v.Warnings...) {
		fmt.Fprintln(c.stdout, s)
	}
}

func (c *cli) printPermPreview(p app.PermPreview) {
	if len(p.Changes) == 0 {
		fmt.Fprintf(c.stdout, "%s already has these permissions; nothing would change.\n", p.Before.Path)
	}
	for _, s := range p.Changes {
		fmt.Fprintln(c.stdout, s)
	}
	for _, s := range append(append([]string{}, p.Notes...), p.Warn...) {
		fmt.Fprintln(c.stdout, s)
	}
	if p.Undo != "" {
		fmt.Fprintln(c.stdout, p.Undo)
	}
	if p.Inside != nil {
		c.printInsideNames(*p.Inside)
	}
}

// printInsideNames lists the first paths that could not be changed or were
// left as they are, quoted, so a file name cannot carry terminal escapes
// to the screen.
func (c *cli) printInsideNames(n system.InsideCount) {
	for _, f := range n.Failures {
		fmt.Fprintf(c.stderr, "warning: not changed: %q\n", f)
	}
	if !n.HardLinksIncluded {
		for _, f := range n.HardLinkNames {
			fmt.Fprintf(c.stderr, "left as it is (hard link): %q\n", f)
		}
	}
	for _, f := range n.SkippedNames {
		fmt.Fprintf(c.stderr, "left as it is: %q\n", f)
	}
}
