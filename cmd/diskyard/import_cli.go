package main

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"diskyard/internal/domain"

	"github.com/spf13/cobra"
)

// newImportCmd is `share import` (and V1's top-level `import`). Like V1, with
// no share named it only shows what would be imported: importing needs the
// shares' names or an explicit --all.
func newImportCmd(op cliOpener, use string) *cobra.Command {
	opts := &cliClientOpts{local: newLocalTransport(op)}
	var (
		all, preview, acceptAll bool
		acknowledge             []string
	)
	cmd := &cobra.Command{
		Use:   use + " [NAME...]",
		Short: "Import hand-written shares from smb.conf and /etc/exports (no NAME: preview only)",
		Long: `Import hand-written Samba and NFS shares into diskyard.

With no NAME and no --all this only shows what would be imported, with every
setting that would change. An imported share is never more open than the
original. A share whose original limits access in a way diskyard cannot keep
(hosts allow, invalid users, groups, ...) is imported only when acknowledged
with --acknowledge NAME (or --accept-dropped for every named share).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client := opts.resolve(cmd)
			ctx := cmd.Context()
			w := cmd.OutOrStdout()
			if preview || (len(args) == 0 && !all) {
				var resp struct {
					Importable []domain.ImportableShare `json:"importable"`
				}
				if err := client.doJSON(ctx, http.MethodGet, "/api/v1/shares/import/preview", nil, &resp); err != nil {
					return err
				}
				if opts.wantJSON(cmd) {
					return writeJSONOut(w, resp.Importable)
				}
				return printImportPreview(w, resp.Importable, use)
			}
			if all && len(args) > 0 {
				return fmt.Errorf("give share names or --all, not both")
			}
			req := domain.ImportSharesRequest{Names: args, All: all, Acknowledge: acknowledge}
			if acceptAll {
				if all {
					req.Acknowledge = append(req.Acknowledge, "*")
				}
				req.Acknowledge = append(req.Acknowledge, args...)
			}
			var res domain.ImportSharesResult
			if err := client.doJSON(ctx, http.MethodPost, "/api/v1/shares/import", req, &res); err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(w, res)
			}
			_, _ = fmt.Fprintf(w, "Imported: %s\n", strings.Join(res.Imported, ", "))
			for _, s := range res.Skipped {
				_, _ = fmt.Fprintf(w, "skipped %s\n", s)
			}
			for _, warn := range res.Warnings {
				_, _ = fmt.Fprintf(w, "warning: %s\n", warn)
			}
			if len(res.RemoveFrom) > 0 {
				_, _ = fmt.Fprintln(w, "Each imported share is now defined twice. Remove the hand-written definitions, then reload Samba and run exportfs -ra:")
				for _, r := range res.RemoveFrom {
					_, _ = fmt.Fprintf(w, "  %s\n", r)
				}
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&all, "all", false, "Import every importable share")
	f.BoolVar(&preview, "preview", false, "Only show what would be imported (the default with no NAME)")
	f.BoolVar(&preview, "dry-run", false, "Same as --preview")
	f.StringSliceVar(&acknowledge, "acknowledge", nil, "Import this share although diskyard cannot keep some of its access limits (repeatable)")
	f.BoolVar(&acceptAll, "accept-dropped", false, "Acknowledge the lost access limits of every share being imported (V1 flag)")
	return cmd
}

func printImportPreview(w io.Writer, list []domain.ImportableShare, use string) error {
	if len(list) == 0 {
		_, err := fmt.Fprintln(w, "No hand-written shares to import.")
		return err
	}
	for _, imp := range list {
		sh := imp.Share
		var proto []string
		if sh.SMB.Enabled {
			p := "SMB " + sh.SMB.Access
			if len(sh.SMB.Users) > 0 {
				var us []string
				for _, u := range slices.Sorted(maps.Keys(sh.SMB.Users)) {
					us = append(us, u+":"+sh.SMB.Users[u])
				}
				p += " (" + strings.Join(us, " ") + ")"
			}
			proto = append(proto, p)
		}
		if sh.NFS.Enabled {
			var cl []string
			for _, c := range sh.NFS.Clients {
				mode := "rw"
				if c.ReadOnly {
					mode = "ro"
				}
				cl = append(cl, c.Host+":"+mode+":"+c.Squash)
			}
			proto = append(proto, "NFS "+strings.Join(cl, " "))
		}
		_, _ = fmt.Fprintf(w, "%s  %s  [%s]  from %s\n", sh.Name, sh.Path, strings.Join(proto, "; "), imp.Source)
		if imp.Unsupported != "" {
			_, _ = fmt.Fprintf(w, "  cannot import: %s\n", imp.Unsupported)
		}
		for _, r := range imp.Restrictions {
			_, _ = fmt.Fprintf(w, "  NOT KEPT (needs --acknowledge %s): %s\n", sh.Name, r)
		}
		for _, warn := range imp.Warnings {
			_, _ = fmt.Fprintf(w, "  warning: %s\n", warn)
		}
	}
	_, err := fmt.Fprintf(w, "\nNothing was imported. To import: diskyard %s NAME... (or --all).\n", use)
	return err
}
