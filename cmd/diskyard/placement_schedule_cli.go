package main

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

// addPlacementScheduleCommands adds the scheduled moves of folder rules:
// jobs of kind placement.move, made and run through the jobs API like every
// other job, so they need storage:write as well as jobs:run there too.
func addPlacementScheduleCommands(cmd *cobra.Command, opts *cliClientOpts) {
	var name string
	var minAge int
	var closeFolder, stopNFSv3 bool
	scheduleCmd := &cobra.Command{
		Use:   "schedule ID CRON",
		Short: "Move a rule's finished files on a schedule; with --close-folder a run closes the folder while it moves, without it a run is skipped while anything uses it",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			n := strings.TrimSpace(name)
			if n == "" {
				var resp struct {
					Rules []store.PlacementRuleRecord `json:"rules"`
				}
				if err := opts.call(cmd, http.MethodGet, "/api/v1/storage/folders", nil, &resp); err != nil {
					return err
				}
				i := slices.IndexFunc(resp.Rules, func(r store.PlacementRuleRecord) bool { return r.ID == args[0] })
				if i < 0 {
					return fmt.Errorf("there is no folder rule %q: see `diskyard storage folder list`", args[0])
				}
				n = "Move finished files in " + resp.Rules[i].Rule.ClientPath
			}
			spec := map[string]any{"ruleId": args[0]}
			if minAge > 0 {
				spec["minAgeHours"] = minAge
			}
			if stopNFSv3 && !closeFolder {
				return errors.New("--stop-nfsv3 withdraws an NFS export while the folder is closed; give --close-folder too")
			}
			if closeFolder {
				spec["closeFolder"] = true
				spec["stopNfsV3"] = stopNFSv3
			}
			return createJob(cmd, opts, n, jobs.PlacementMoveKind, args[1], spec)
		},
	}
	scheduleCmd.Flags().StringVar(&name, "name", "", "The job's name (default: from the rule's folder)")
	scheduleCmd.Flags().IntVar(&minAge, "min-age-hours", 0, fmt.Sprintf("Move only files unchanged for this many hours, unless the fast tier is under its keep-free amount (0 to %d)", domain.MaxPlacementMinAgeHours))
	scheduleCmd.Flags().BoolVar(&closeFolder, "close-folder", false, "Consent, recorded in your name, to close the folder while files move: its clients are disconnected for a few minutes. Without it files only move when nobody uses the folder")
	scheduleCmd.Flags().BoolVar(&stopNFSv3, "stop-nfsv3", false, "With --close-folder, also withdraw an NFS export; an NFSv3 client's unsent writes cannot be checked")
	// The name it had before it matched folder move's.
	scheduleCmd.Flags().BoolVar(&stopNFSv3, "stop-nfs-v3", false, "")
	_ = scheduleCmd.Flags().MarkHidden("stop-nfs-v3")
	cmd.AddCommand(scheduleCmd)

	fam := jobFamily{noun: "move schedule", kinds: []string{jobs.PlacementMoveKind}, specKey: "ruleId"}
	cmd.AddCommand(
		fam.listCmd(opts, "schedules [ID]", "List scheduled moves, of every rule or of one"),
		fam.runCmd(opts, "run-schedule ID", "Run a rule's scheduled move now, as its schedule would"),
		fam.historyCmd(opts, "history [ID]", "Show the runs of scheduled moves: what moved, or why a run was skipped"),
		fam.logCmd(opts, "log [ID]", "Show the log of the latest scheduled move"),
		fam.removeCmd(opts, "unschedule ID", "Delete a rule's scheduled moves (no file is moved or changed)"),
	)
}
