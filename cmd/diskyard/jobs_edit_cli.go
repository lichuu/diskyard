package main

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
)

// addJobEditCommands adds pause, resume, schedule, rename and runs to
// `diskyard job`. A running web server picks the change up within 30s.
// Changes that alter what a run does (spec, passwords, credentials) are
// made in the web UI, the API or MCP, where the engine can refuse them
// while that job is running.
func addJobEditCommands(cmd *cobra.Command, op cliOpener) {
	setEnabled := func(use, short string, enabled bool) *cobra.Command {
		return &cobra.Command{
			Use:   use + " <job-id>",
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				st, err := op.openStore()
				if err != nil {
					return err
				}
				defer st.Close()
				j, err := jobs.NewEngine(st, nil, nil).SetEnabled(cmd.Context(), args[0], enabled)
				if err != nil {
					return err
				}
				return printJSON(j)
			},
		}
	}
	cmd.AddCommand(setEnabled("pause", "Stop a job from running on its schedule (it can still be triggered)", false))
	cmd.AddCommand(setEnabled("resume", "Run a paused job on its schedule again", true))

	// change applies edit to the job's name or schedule, keeping the rest.
	change := func(cmd *cobra.Command, id string, edit func(*jobs.JobChange)) error {
		st, err := op.openStore()
		if err != nil {
			return err
		}
		defer st.Close()
		ctx := cmd.Context()
		j, err := st.GetJob(ctx, id)
		if err != nil {
			return err
		}
		ch := jobs.JobChange{Name: j.Name, Schedule: j.Schedule, Enabled: j.Enabled, Spec: j.Spec}
		edit(&ch)
		out, err := jobs.NewEngine(st, nil, nil).UpdateJob(ctx, id, ch)
		if err != nil {
			return err
		}
		return printJSON(out)
	}

	cmd.AddCommand(&cobra.Command{
		Use:   "schedule <job-id> <cron>",
		Short: `Change when a job runs: a 5-field cron expression ("30 2 * * *"), "@daily", or "" for manual only`,
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[1] != "" {
				next, err := jobs.NextRuns(args[1], time.Now(), 3)
				if err != nil {
					return fmt.Errorf("invalid schedule: %w", err)
				}
				for _, t := range next {
					fmt.Fprintln(cmd.ErrOrStderr(), "next run:", t.Format(time.RFC1123))
				}
			}
			return change(cmd, args[0], func(ch *jobs.JobChange) { ch.Schedule = args[1] })
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "rename <job-id> <name>",
		Short: "Rename a job (its id, history and snapshots stay)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return change(cmd, args[0], func(ch *jobs.JobChange) { ch.Name = args[1] })
		},
	})

	var limit int
	runs := &cobra.Command{
		Use:   "runs <job-id>",
		Short: "List a job's recent runs, newest first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := op.openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			if _, err := st.GetJob(cmd.Context(), args[0]); err != nil {
				return err
			}
			list, err := st.ListJobRuns(cmd.Context(), args[0], limit)
			if err != nil {
				return err
			}
			if list == nil {
				list = []domain.JobRun{}
			}
			return printJSON(list)
		},
	}
	runs.Flags().IntVar(&limit, "limit", 20, "How many runs to list")
	cmd.AddCommand(runs)
}
