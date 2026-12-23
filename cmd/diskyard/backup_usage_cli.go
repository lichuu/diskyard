package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"

	"diskyard/internal/domain"

	"github.com/spf13/cobra"
)

// `diskyard backup size|measure|price`: how big backup repositories are and
// what they cost, through the API's own routes like the commands beside it.

func attachBackupUsageCmds(backup *cobra.Command, op *cliOpener) {
	opts := &cliClientOpts{}
	if op != nil {
		opts.local = newLocalTransport(*op)
	}
	find := func(cmd *cobra.Command, target string) (domain.Job, error) {
		list, _, err := listJobs(cmd, opts)
		if err != nil {
			return domain.Job{}, err
		}
		id, err := resolveBackupJobID(list, target)
		if err != nil {
			return domain.Job{}, err
		}
		for _, j := range list {
			if j.ID == id {
				return j, nil
			}
		}
		return domain.Job{}, fmt.Errorf("no backup job %q", target)
	}
	usage := func(cmd *cobra.Command, id string) (domain.RepoUsage, error) {
		var u domain.RepoUsage
		return u, opts.call(cmd, http.MethodGet, "/api/v1/jobs/"+esc(id)+"/usage", nil, &u)
	}
	show := func(cmd *cobra.Command, u domain.RepoUsage) error {
		if opts.wantJSON(cmd) {
			return writeJSONOut(cmd.OutOrStdout(), u)
		}
		return renderRepoUsage(cmd.OutOrStdout(), []domain.RepoUsage{u})
	}

	backup.AddCommand(&cobra.Command{
		Use:   "size [job-id-or-name]",
		Short: "Show how big backup repositories are and about what they cost a month",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				j, err := find(cmd, args[0])
				if err != nil {
					return err
				}
				u, err := usage(cmd, j.ID)
				if err != nil {
					return err
				}
				return show(cmd, u)
			}
			var resp struct {
				Repositories []domain.RepoUsage `json:"repositories"`
			}
			if err := opts.call(cmd, http.MethodGet, "/api/v1/backups/usage", nil, &resp); err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), resp.Repositories)
			}
			return renderRepoUsage(cmd.OutOrStdout(), resp.Repositories)
		},
	})

	backup.AddCommand(&cobra.Command{
		Use:   "measure <job-id-or-name>",
		Short: "Measure a restic backup job's repository now and wait for the result",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			j, err := find(cmd, args[0])
			if err != nil {
				return err
			}
			var u domain.RepoUsage
			if err := opts.call(cmd, http.MethodPost, "/api/v1/jobs/"+esc(j.ID)+"/usage/measure", nil, &u); err != nil {
				return err
			}
			for u.Measuring {
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(300 * time.Millisecond):
				}
				if u, err = usage(cmd, j.ID); err != nil {
					return err
				}
			}
			if u.Error != "" {
				return errors.New("the repository could not be measured: " + u.Error)
			}
			return show(cmd, u)
		},
	})

	var perTB, freeGB float64
	var none bool
	price := &cobra.Command{
		Use:   "price <job-id-or-name>",
		Short: "Set what the storage of a backup job's repository costs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !none && !cmd.Flags().Changed("per-tb") && !cmd.Flags().Changed("free-gb") {
				return errors.New("give --per-tb, --free-gb or --none")
			}
			j, err := find(cmd, args[0])
			if err != nil {
				return err
			}
			var spec struct {
				Repo string `json:"repo"`
			}
			if err := json.Unmarshal(j.Spec, &spec); err != nil {
				return err
			}
			u, err := usage(cmd, j.ID)
			if err != nil {
				return err
			}
			p := u.Price
			if cmd.Flags().Changed("per-tb") {
				p.PerTB = &perTB
			}
			if cmd.Flags().Changed("free-gb") {
				p.FreeGB = freeGB
			}
			if none {
				p = domain.RepoPrice{}
			}
			body := struct {
				Repo string `json:"repo"`
				domain.RepoPrice
			}{spec.Repo, p}
			if err := opts.call(cmd, http.MethodPut, "/api/v1/backups/price", body, nil); err != nil {
				return err
			}
			if u, err = usage(cmd, j.ID); err != nil {
				return err
			}
			return show(cmd, u)
		},
	}
	price.Flags().Float64Var(&perTB, "per-tb", 0, "US dollars per TB (1000^4 bytes) a month")
	price.Flags().Float64Var(&freeGB, "free-gb", 0, "GB (1000^3 bytes) that cost nothing")
	price.Flags().BoolVar(&none, "none", false, "No price: show no cost")
	price.MarkFlagsMutuallyExclusive("none", "per-tb")
	price.MarkFlagsMutuallyExclusive("none", "free-gb")
	backup.AddCommand(price)
}

func renderRepoUsage(w io.Writer, list []domain.RepoUsage) error {
	if len(list) == 0 {
		_, err := fmt.Fprintln(w, "No restic backup jobs.")
		return err
	}
	size := func(n *int64) string {
		if n == nil {
			return "unknown"
		}
		return domain.DecimalSize(*n)
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "REPOSITORY\tSTORED\tOLD VERSIONS\tCOST\tMEASURED\tJOBS")
	for _, u := range list {
		cost, at := "-", "never"
		if u.MonthlyCost != nil {
			cost = domain.MonthlyWords(*u.MonthlyCost)
		}
		if u.MeasuredAt != "" {
			at = u.MeasuredAt
		}
		names := make([]string, 0, len(u.Jobs))
		for _, j := range u.Jobs {
			names = append(names, j.Name)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", u.Repo, size(u.CurrentBytes), size(u.OldBytes), cost, at, strings.Join(names, ", "))
	}
	return tw.Flush()
}
