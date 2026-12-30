package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

// Folder placement rules are managed through the API's own routes, like every
// other changing command: served in this process by default, or by a running
// server with --url/--token. Drafts change no storage.

func newStorageFolderCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	cmd := &cobra.Command{
		Use:   "folder",
		Short: "Save and manage per-folder placement rules (drafts change no storage)",
	}
	bindMissingClientFlags(cmd, opts)

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List saved folder placement rules and pool budgets",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var resp struct {
				Rules   []store.PlacementRuleRecord `json:"rules"`
				Budgets []store.PlacementBudget     `json:"budgets"`
			}
			if err := opts.call(cmd, http.MethodGet, "/api/v1/storage/folders", nil, &resp); err != nil {
				return err
			}
			if resp.Rules == nil {
				resp.Rules = []store.PlacementRuleRecord{}
			}
			if resp.Budgets == nil {
				resp.Budgets = []store.PlacementBudget{}
			}
			return opts.emit(cmd, resp)
		},
	})

	var editID string
	var editRevision int64
	saveCmd := &cobra.Command{
		Use:   "save RULE.json",
		Short: "Save a placement rule from a JSON file as a draft; with --id and --revision, replace that saved rule",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			var rule domain.PlacementRule
			if err := json.Unmarshal(raw, &rule); err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			if editID == "" {
				var rec store.PlacementRuleRecord
				if err := opts.call(cmd, http.MethodPost, "/api/v1/storage/folders", rule, &rec); err != nil {
					return err
				}
				return opts.emit(cmd, rec)
			}
			// The route takes the rule plus the revision it was read at, flat.
			body := map[string]any{}
			if err := json.Unmarshal(raw, &body); err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			if body == nil {
				return fmt.Errorf("%s: the file holds no rule", args[0])
			}
			body["revision"] = editRevision
			var rec store.PlacementRuleRecord
			if err := opts.call(cmd, http.MethodPut, "/api/v1/storage/folders/"+esc(editID), body, &rec); err != nil {
				return err
			}
			return opts.emit(cmd, rec)
		},
	}
	saveCmd.Flags().StringVar(&editID, "id", "", "Id of the saved rule to replace (from diskyard storage folder list)")
	saveCmd.Flags().Int64Var(&editRevision, "revision", 0, "Revision the rule was read at (required with --id)")
	cmd.AddCommand(saveCmd)

	var delRevision int64
	deleteCmd := &cobra.Command{
		Use:   "delete ID",
		Short: "Delete a saved placement rule",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if delRevision < 1 {
				return errors.New("give --revision N from `diskyard storage folder list`")
			}
			if err := opts.call(cmd, http.MethodDelete, fmt.Sprintf("/api/v1/storage/folders/%s?revision=%d", esc(args[0]), delRevision), nil, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "id": args[0]})
		},
	}
	deleteCmd.Flags().Int64Var(&delRevision, "revision", 0, "Revision the rule was read at (required)")
	cmd.AddCommand(deleteCmd)

	// runPlan is the flow every plan-based action on a saved rule shares:
	// the server builds the plan from the saved rule at the revision the
	// caller read, the plan is printed, its phrase is confirmed (prompted for
	// unless given), the run is started and followed to its end, and the
	// reply carries the operation and the rule as it stands. A run that does
	// not end ok says so with the operation's own result; the rule is left as
	// it stands. extra carries what the action itself takes.
	runPlan := func(cmd *cobra.Command, action, label, id string, revision int64, confirm string, extra domain.PlacementRequest) error {
		if revision < 1 {
			return errors.New("give --revision N from `diskyard storage folder list`")
		}
		extra.RuleID = id
		extra.Revision = revision
		var plan domain.StoragePlan
		if err := opts.call(cmd, http.MethodPost, "/api/v1/storage/plan", domain.StorageOpRequest{
			Kind: "placement", Action: action, Placement: &extra,
		}, &plan); err != nil {
			return err
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "%s\n", plan.Summary)
		for i, st := range plan.Steps {
			fmt.Fprintf(cmd.ErrOrStderr(), "  %d. %s\n", i+1, st.Description)
		}
		phrase := confirm
		if phrase == "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "Type %q to confirm: ", plan.ConfirmPhrase)
			line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			phrase = strings.TrimSpace(line)
		}
		if phrase != plan.ConfirmPhrase {
			return errors.New("the confirmation phrase does not match; nothing was started")
		}
		var started struct {
			Operation domain.StorageOperation `json:"operation"`
		}
		if err := opts.call(cmd, http.MethodPost, "/api/v1/storage/execute",
			domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: phrase}, &started); err != nil {
			return err
		}
		// Follow the operation to its end: what the run records depends on
		// how it ended.
		op := started.Operation
		for op.Status == "running" {
			select {
			case <-cmd.Context().Done():
				return cmd.Context().Err()
			case <-time.After(500 * time.Millisecond):
			}
			if err := opts.call(cmd, http.MethodGet, "/api/v1/storage/operations/"+esc(op.ID), nil, &op); err != nil {
				return err
			}
		}
		var rules struct {
			Rules []store.PlacementRuleRecord `json:"rules"`
		}
		if err := opts.call(cmd, http.MethodGet, "/api/v1/storage/folders", nil, &rules); err != nil {
			return err
		}
		out := map[string]any{"operation": op}
		for _, r := range rules.Rules {
			if r.ID == id {
				out["rule"] = r
			}
		}
		if err := opts.emit(cmd, out); err != nil {
			return err
		}
		if op.Status != "ok" {
			return fmt.Errorf("the %s operation ended %s: %s", label, op.Status, op.Result)
		}
		return nil
	}

	var actRevision int64
	var actConfirm string
	activateCmd := &cobra.Command{
		Use:   "activate ID",
		Short: "Activate a saved draft rule: plan its mount from the saved rule, confirm the phrase, run it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPlan(cmd, "activate", "activation", args[0], actRevision, actConfirm, domain.PlacementRequest{})
		},
	}
	activateCmd.Flags().Int64Var(&actRevision, "revision", 0, "Revision the rule was read at (required)")
	activateCmd.Flags().StringVar(&actConfirm, "confirm", "", "The plan's confirmation phrase (prompted for when absent)")
	cmd.AddCommand(activateCmd)

	// pause and resume change only the saved rule's state: one audited call
	// each under the revision rule, never a storage plan.
	for _, action := range []struct{ name, short string }{
		{"pause", "Pause an active rule: automatic runs stop, the folder is served exactly as before"},
		{"resume", "Resume a paused rule: automatic runs may start again"},
	} {
		var revision int64
		stateCmd := &cobra.Command{
			Use:   action.name + " ID",
			Short: action.short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if revision < 1 {
					return errors.New("give --revision N from `diskyard storage folder list`")
				}
				var rec store.PlacementRuleRecord
				if err := opts.call(cmd, http.MethodPost, fmt.Sprintf("/api/v1/storage/folders/%s/%s?revision=%d", esc(args[0]), action.name, revision), nil, &rec); err != nil {
					return err
				}
				return opts.emit(cmd, rec)
			},
		}
		stateCmd.Flags().Int64Var(&revision, "revision", 0, "Revision the rule was read at (required)")
		cmd.AddCommand(stateCmd)
	}

	var mvRevision int64
	var mvClose bool
	var mvStopNFSv3 bool
	var mvConfirm string
	moveCmd := &cobra.Command{
		Use:   "move ID",
		Short: "Move the finished files of an active rule to its other tier; the run closes the folder, so --close-folder is that consent",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !mvClose {
				return errors.New("a move closes the folder for the length of its run and disconnects the clients of the shares at or under it; pass --close-folder to give that consent")
			}
			q := domain.PlacementRequest{DisconnectClients: true, StopNFSv3Exports: mvStopNFSv3}
			return runPlan(cmd, "move", "move", args[0], mvRevision, mvConfirm, q)
		},
	}
	moveCmd.Flags().Int64Var(&mvRevision, "revision", 0, "Revision the rule was read at (required)")
	moveCmd.Flags().BoolVar(&mvClose, "close-folder", false, "Consent to close the folder for the length of the run (required)")
	moveCmd.Flags().BoolVar(&mvStopNFSv3, "stop-nfsv3", false, "Also withdraw an NFS export for the run; an NFSv3 client's unsent writes cannot be checked")
	moveCmd.Flags().StringVar(&mvConfirm, "confirm", "", "The plan's confirmation phrase (prompted for when absent)")
	cmd.AddCommand(moveCmd)

	var drRevision int64
	var drKeep string
	var drConfirm string
	drainCmd := &cobra.Command{
		Use:   "drain ID",
		Short: "Drain a rule: every new file goes to the --keep tier; nothing is moved",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if drKeep != "primary" && drKeep != "secondary" {
				return errors.New("give --keep primary or --keep secondary: the tier that keeps new files")
			}
			q := domain.PlacementRequest{KeepTier: drKeep}
			return runPlan(cmd, "drain", "drain", args[0], drRevision, drConfirm, q)
		},
	}
	drainCmd.Flags().Int64Var(&drRevision, "revision", 0, "Revision the rule was read at (required)")
	drainCmd.Flags().StringVar(&drKeep, "keep", "", "The tier that keeps new files: primary or secondary (required)")
	drainCmd.Flags().StringVar(&drConfirm, "confirm", "", "The plan's confirmation phrase (prompted for when absent)")
	cmd.AddCommand(drainCmd)

	var dtRevision int64
	var dtConfirm string
	detachCmd := &cobra.Command{
		Use:   "detach ID",
		Short: "Detach a rule: the view goes away and the folder is served straight from the one tier holding its files",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPlan(cmd, "detach", "detach", args[0], dtRevision, dtConfirm, domain.PlacementRequest{})
		},
	}
	detachCmd.Flags().Int64Var(&dtRevision, "revision", 0, "Revision the rule was read at (required)")
	detachCmd.Flags().StringVar(&dtConfirm, "confirm", "", "The plan's confirmation phrase (prompted for when absent)")
	cmd.AddCommand(detachCmd)
	addPlacementScheduleCommands(cmd, opts)
	return cmd
}
