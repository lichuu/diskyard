package main

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"diskyard/internal/domain"
	"diskyard/internal/unraid"

	"github.com/spf13/cobra"
)

// newUnraidImportCmd is `import unraid`: reads an Unraid flash drive's config
// folder and shows, or with --apply imports, the shares and share users it
// defines. Like `share import`, without --apply it only previews.
func newUnraidImportCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	var (
		from, root    string
		only          []string
		apply         bool
		acceptDropped []string
		passwordsFrom string
		keepOwnership bool
		createOwner   bool
	)
	cmd := &cobra.Command{
		Use:   "unraid",
		Short: "Import the shares and share users of an Unraid config folder",
		Long: `Import the shares an Unraid flash drive defines, without retyping them.

Reads the config folder (ident.cfg, passwd, smbpasswd and shares/*.cfg) and
shows every share with its folder, SMB access, NFS clients, and anything that
cannot be carried over. An imported share is never more open than the
original; a share diskyard cannot keep is imported only when acknowledged with
--accept-dropped NAME. With --apply the shares are imported; the share users
they name are created first, keeping their passwords from --passwords-from (an
smbpasswd-format file) when it has them.

New files over SMB belong to the user who connects. With --keep-ownership they
belong to user 99 and group 100 with modes 0666 and 0777, as on Unraid, so
containers running as 99:100 keep their access; files already there are not
changed. When no account has user ID 99, --create-owner confirms creating
unraid-nobody (no password, no login, not a share user).`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(from) == "" {
				return fmt.Errorf("name the Unraid config folder with --from DIR")
			}
			client := opts.resolve(cmd)
			ctx := cmd.Context()
			w := cmd.OutOrStdout()
			if !apply {
				var resp struct {
					Importable []domain.ImportableShare `json:"importable"`
					Users      []domain.UnraidUser      `json:"users"`
					Notes      []string                 `json:"notes,omitempty"`
					Ownership  domain.UnraidOwnership   `json:"ownership"`
				}
				err := client.doJSON(ctx, "POST", "/api/v1/shares/import/unraid/preview",
					domain.ImportUnraidRequest{Dir: from, Root: root}, &resp)
				if err != nil {
					return err
				}
				if opts.wantJSON(cmd) {
					return opts.emit(cmd, resp)
				}
				if err := printUnraidPreview(w, resp.Importable, resp.Users, resp.Notes, from, passwordsFrom); err != nil {
					return err
				}
				return printUnraidOwnership(w, resp.Ownership, resp.Importable)
			}
			req := domain.ImportUnraidRequest{
				Dir: from, Root: root, Names: only, All: len(only) == 0,
				Acknowledge: acceptDropped, PasswordsFile: passwordsFrom,
				KeepOwnership: keepOwnership, CreateOwner: createOwner,
			}
			var res domain.ImportUnraidResult
			if err := client.doJSON(ctx, "POST", "/api/v1/shares/import/unraid", req, &res); err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return opts.emit(cmd, res)
			}
			printUnraidResult(w, res)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&from, "from", "", "The Unraid config folder (required)")
	f.StringVar(&root, "root", unraid.DefaultRoot, "Parent of the imported share folders")
	f.StringSliceVar(&only, "only", nil, "Import only these shares, by name (repeatable; default: every importable share)")
	f.BoolVar(&apply, "apply", false, "Import, not just preview")
	f.StringSliceVar(&acceptDropped, "accept-dropped", nil, "Import this share although diskyard cannot keep some of its access limits (repeatable)")
	f.StringVar(&passwordsFrom, "passwords-from", "", "An smbpasswd-format file; imported users keep their passwords from it")
	f.BoolVar(&keepOwnership, "keep-ownership", false, "Write new files over SMB as user 99 and group 100, modes 0666 and 0777, as Unraid did")
	f.BoolVar(&createOwner, "create-owner", false, "Create the account for user 99 when none exists (with --keep-ownership)")
	bindMissingClientFlags(cmd, opts)
	return cmd
}

func printUnraidPreview(w io.Writer, shares []domain.ImportableShare, users []domain.UnraidUser, notes []string, from, passwordsFrom string) error {
	if len(shares) == 0 {
		_, err := fmt.Fprintln(w, "No shares to import from the Unraid config folder.")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SHARE\tFOLDER\tSMB\tWHO CAN USE IT\tNFS")
	for _, imp := range shares {
		sh := imp.Share
		folder := sh.Path
		if folder == "" {
			folder = "-"
		}
		smb := "no"
		switch {
		case !sh.SMB.Enabled:
		case sh.SMB.Browseable:
			smb = "yes"
		default:
			smb = "hidden"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", sh.Name, folder, smb, whoCanUseIt(sh), nfsColumn(sh))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, imp := range shares {
		if imp.Unsupported != "" {
			_, _ = fmt.Fprintf(w, "%s: cannot import: %s\n", imp.Share.Name, imp.Unsupported)
		}
		for _, r := range imp.Restrictions {
			_, _ = fmt.Fprintf(w, "%s: NOT KEPT (needs --accept-dropped %s): %s\n", imp.Share.Name, imp.Share.Name, r)
		}
		for _, warn := range imp.Warnings {
			_, _ = fmt.Fprintf(w, "%s: warning: %s\n", imp.Share.Name, warn)
		}
	}
	for _, note := range notes {
		_, _ = fmt.Fprintln(w, note)
	}
	if len(users) > 0 {
		inFile := smbPasswdNames(passwordsFrom)
		_, _ = fmt.Fprintln(w, "\nUSERS")
		for _, u := range users {
			switch {
			case u.Exists:
				_, _ = fmt.Fprintf(w, "%s (uid %d): already a diskyard user\n", u.Name, u.UID)
			case inFile[u.Name]:
				_, _ = fmt.Fprintf(w, "%s (uid %d): password kept from %s\n", u.Name, u.UID, passwordsFrom)
			default:
				_, _ = fmt.Fprintf(w, "%s (uid %d): set a password with: diskyard user add %s\n", u.Name, u.UID, u.Name)
			}
		}
	}
	_, err := fmt.Fprintf(w, "\nNothing was imported. To import: diskyard import unraid --from %s --apply\n", from)
	return err
}

// printUnraidOwnership says who new files over SMB would belong to, with
// and without --keep-ownership.
func printUnraidOwnership(w io.Writer, own domain.UnraidOwnership, shares []domain.ImportableShare) error {
	if !slices.ContainsFunc(shares, func(im domain.ImportableShare) bool { return im.Share.SMB.Enabled && im.Unsupported == "" }) {
		return nil
	}
	_, _ = fmt.Fprintln(w, "\nNEW FILES OVER SMB")
	_, _ = fmt.Fprintln(w, "default: owned by the user who connects (guests: nobody)")
	if own.Problem != "" {
		_, err := fmt.Fprintf(w, "--keep-ownership: not possible here: %s\n", own.Problem)
		return err
	}
	_, _ = fmt.Fprintf(w, "--keep-ownership: %s:%s (%d:%d), files %s, folders %s\n", own.User, own.Group, own.UID, own.GID, own.FileMode, own.DirectoryMode)
	if !own.UserExists {
		_, _ = fmt.Fprintf(w, "no account has user ID %d: add --create-owner to create %s (no password, no login, not a share user)\n", own.UID, own.User)
	}
	if len(own.Unwritable) > 0 {
		_, _ = fmt.Fprintf(w, "not writable by %d:%d: %s\n", own.UID, own.GID, strings.Join(own.Unwritable, ", "))
	}
	return nil
}

func printUnraidResult(w io.Writer, res domain.ImportUnraidResult) {
	if res.CreatedOwner != "" {
		_, _ = fmt.Fprintf(w, "Created account %s (user ID %d)\n", res.CreatedOwner, domain.UnraidOwnerUID)
	}
	if len(res.Imported) > 0 {
		_, _ = fmt.Fprintf(w, "Imported: %s\n", strings.Join(res.Imported, ", "))
	}
	if len(res.Created) > 0 {
		_, _ = fmt.Fprintf(w, "Created users: %s\n", strings.Join(res.Created, ", "))
	}
	if len(res.NeedsPassword) > 0 {
		_, _ = fmt.Fprintf(w, "Needs a password: %s — set one with: diskyard user add NAME\n", strings.Join(res.NeedsPassword, ", "))
	}
	for _, s := range res.Skipped {
		_, _ = fmt.Fprintf(w, "skipped %s\n", s)
	}
	for _, warn := range res.Warnings {
		_, _ = fmt.Fprintf(w, "warning: %s\n", warn)
	}
}

// whoCanUseIt summarizes a share's SMB access for the preview table.
func whoCanUseIt(sh domain.Share) string {
	if !sh.SMB.Enabled {
		return "-"
	}
	switch sh.SMB.Access {
	case domain.AccessPublic:
		return "everyone (read and write)"
	case domain.AccessReadOnly:
		return "everyone (read only)"
	case domain.AccessSecure:
		var writers []string
		for _, u := range slices.Sorted(maps.Keys(sh.SMB.Users)) {
			if sh.SMB.Users[u] == domain.PermRW {
				writers = append(writers, u)
			}
		}
		if len(writers) == 0 {
			return "everyone (read only)"
		}
		return "everyone reads; " + strings.Join(writers, ", ") + " write"
	case domain.AccessPrivate:
		var parts []string
		for _, u := range slices.Sorted(maps.Keys(sh.SMB.Users)) {
			if sh.SMB.Users[u] == domain.PermRW {
				parts = append(parts, u+" (read and write)")
			} else {
				parts = append(parts, u+" (read)")
			}
		}
		return strings.Join(parts, ", ")
	default:
		return "-"
	}
}

func nfsColumn(sh domain.Share) string {
	if !sh.NFS.Enabled {
		return "-"
	}
	var clients []string
	for _, c := range sh.NFS.Clients {
		host := c.Host
		if host == "*" {
			host = "everyone"
		}
		mode := "rw"
		if c.ReadOnly {
			mode = "ro"
		}
		clients = append(clients, host+" "+mode)
	}
	return strings.Join(clients, ", ")
}

// smbPasswdNames lists the users whose smbpasswd entry carries a valid hash,
// so the preview can say which passwords an import would keep. An unreadable
// file lists nobody; the import itself reports it.
func smbPasswdNames(file string) map[string]bool {
	out := map[string]bool{}
	if file == "" {
		return out
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return out
	}
	for _, e := range unraid.ParseSMBPasswd(string(text)) {
		if unraid.ValidNTHash(e.NTHash) {
			out[e.Name] = true
		}
	}
	return out
}
