package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"diskyard/internal/domain"

	"github.com/spf13/cobra"
)

// `diskyard backup snapshots|ls|restore`: browse a restic backup job's
// snapshots and restore from them through the API's own routes (in this
// process by default, or a server with --url/--token), so the same checks,
// admin scope and audit entry apply as in the web console.

func attachBackupRestoreCmds(backup *cobra.Command, op *cliOpener) {
	opts := &cliClientOpts{}
	if op != nil {
		opts.local = newLocalTransport(*op)
	}
	// --engine reads the repository with restic or Rustic instead of the
	// program the job backs up with.
	var engine string
	engineQuery := func(sep string) string {
		if engine == "" {
			return ""
		}
		return sep + "engine=" + url.QueryEscape(engine)
	}
	engineFlag := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&engine, "engine", "", "Program that reads the backup: restic or rustic (default: the job's own)")
		return c
	}
	jobID := func(cmd *cobra.Command, target string) (string, error) {
		jobs, _, err := listJobs(cmd, opts)
		if err != nil {
			return "", err
		}
		return resolveBackupJobID(jobs, target)
	}

	backup.AddCommand(engineFlag(&cobra.Command{
		Use:   "snapshots <job-id-or-name>",
		Short: "List the snapshots in a restic backup job's repository, newest first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := jobID(cmd, args[0])
			if err != nil {
				return err
			}
			var resp struct {
				Snapshots []domain.BackupSnapshot `json:"snapshots"`
			}
			if err := opts.call(cmd, http.MethodGet, "/api/v1/jobs/"+esc(id)+"/backups"+engineQuery("?"), nil, &resp); err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), resp.Snapshots)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tTIME\tSIZE\tPATHS")
			for _, sn := range resp.Snapshots {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", sn.ID, sn.Time, sn.SizeBytes, strings.Join(sn.Paths, ","))
			}
			return tw.Flush()
		},
	}))

	backup.AddCommand(engineFlag(&cobra.Command{
		Use:   "ls <job-id-or-name> <snapshot> [path]",
		Short: "List one folder inside a backup snapshot (default /)",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := jobID(cmd, args[0])
			if err != nil {
				return err
			}
			dir := "/"
			if len(args) == 3 {
				dir = args[2]
			}
			var resp domain.BackupFilesResponse
			if err := opts.call(cmd, http.MethodGet, "/api/v1/jobs/"+esc(id)+"/backups/"+esc(args[1])+"/files?path="+url.QueryEscape(dir)+engineQuery("&"), nil, &resp); err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), resp)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			for _, f := range resp.Files {
				name, size := f.Name, fmt.Sprint(f.SizeBytes)
				if f.IsDir {
					name, size = name+"/", "-"
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", size, f.ModTime, name)
			}
			if resp.Truncated {
				_, _ = fmt.Fprintf(tw, "(only the first %d entries are shown)\n", len(resp.Files))
			}
			return tw.Flush()
		},
	}))

	var to string
	var inPlace, yes, wait bool
	restore := &cobra.Command{
		Use:   "restore <job-id-or-name> <snapshot> [path]",
		Short: "Restore a file, folder or whole snapshot into a new folder beside the original",
		Long: "Restores PATH (a file or folder as backed up; omit it for the whole snapshot) into a new\n" +
			"folder beside the original, or inside --to. Nothing is overwritten. --in-place writes over the\n" +
			"original instead (the current version is kept beside it) and needs --yes-overwrite.",
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := jobID(cmd, args[0])
			if err != nil {
				return err
			}
			body := domain.BackupRestoreOptions{TargetDir: to, InPlace: inPlace, ConfirmOverwrite: yes, Engine: engine}
			if len(args) == 3 {
				body.Path = args[2]
			}
			var started struct {
				Run       domain.JobRun `json:"run"`
				TargetDir string        `json:"targetDir"`
			}
			if err := opts.call(cmd, http.MethodPost, "/api/v1/jobs/"+esc(id)+"/backups/"+esc(args[1])+"/restore", body, &started); err != nil {
				return err
			}
			// Served in this process, the restore ends with the command: wait.
			local := !opts.hasExplicitAPI(cmd) && opts.local != nil
			run := started.Run
			if wait || local {
				if run, err = waitForJobRun(cmd, opts, id, run.ID); err != nil {
					return err
				}
			}
			if opts.wantJSON(cmd) {
				if err := writeJSONOut(cmd.OutOrStdout(), run); err != nil {
					return err
				}
			} else if run.Status == "running" {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Restoring into %s (run %s); follow it with `diskyard job log %s`\n", started.TargetDir, run.ID, run.ID)
			} else {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), run.Summary)
			}
			if run.Status != "running" && run.Status != "ok" {
				return fmt.Errorf("restore %s: %s", run.Status, run.Summary)
			}
			return nil
		},
	}
	restore.Flags().StringVar(&to, "to", "", "Folder to create the restore folder in (default: beside the original)")
	restore.Flags().BoolVar(&inPlace, "in-place", false, "Write over the original file or folder")
	restore.Flags().BoolVar(&yes, "yes-overwrite", false, "Confirm --in-place: current files at the original location are replaced")
	restore.Flags().BoolVar(&wait, "wait", true, "Wait for the restore to finish")
	backup.AddCommand(engineFlag(restore))
}

// waitForJobRun polls a job's run history until the run is over.
func waitForJobRun(cmd *cobra.Command, opts *cliClientOpts, jobID, runID string) (domain.JobRun, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		var resp struct {
			Runs []domain.JobRun `json:"runs"`
		}
		if err := opts.call(cmd, http.MethodGet, "/api/v1/jobs/"+esc(jobID)+"/runs?limit=100", nil, &resp); err != nil {
			return domain.JobRun{}, err
		}
		for _, r := range resp.Runs {
			if r.ID == runID && r.Status != "running" {
				return r, nil
			}
		}
		select {
		case <-cmd.Context().Done():
			return domain.JobRun{}, cmd.Context().Err()
		case <-ticker.C:
		}
	}
}
