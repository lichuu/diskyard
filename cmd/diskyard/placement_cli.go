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
			body["revision"] = editRevision
			var rec store.PlacementRuleRecord
			if err := opts.call(cmd, http.MethodPut, "/api/v1/storage/folders/"+esc(editID), body, &rec); err != nil {
				return err
			}
			return opts.emit(cmd, rec)
		},
	}
	saveCmd.Flags().StringVar(&editID, "id", "", "Id of the saved rule to replace (from `diskyard storage folder list`)")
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

	var actRevision int64
	var actConfirm string
	activateCmd := &cobra.Command{
		Use:   "activate ID",
		Short: "Activate a saved draft rule: plan its mount from the saved rule, confirm the phrase, run it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if actRevision < 1 {
				return errors.New("give --revision N from `diskyard storage folder list`")
			}
			// The server loads the saved rule itself; only its id and the
			// revision it was read at are sent.
			var plan domain.StoragePlan
			if err := opts.call(cmd, http.MethodPost, "/api/v1/storage/plan", domain.StorageOpRequest{
				Kind: "placement", Action: "activate",
				Placement: &domain.PlacementRequest{RuleID: args[0], Revision: actRevision},
			}, &plan); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "%s\n", plan.Summary)
			for i, st := range plan.Steps {
				fmt.Fprintf(cmd.ErrOrStderr(), "  %d. %s\n", i+1, st.Description)
			}
			phrase := actConfirm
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
			// Follow the operation to its end: the rule is recorded active only
			// when the run ends verified.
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
				if r.ID == args[0] {
					out["rule"] = r
				}
			}
			if err := opts.emit(cmd, out); err != nil {
				return err
			}
			// The run ended in a state other than verified: say so, with the
			// operation's own result, and leave the rule as it stands.
			if op.Status != "ok" {
				return fmt.Errorf("the activation operation ended %s: %s", op.Status, op.Result)
			}
			return nil
		},
	}
	activateCmd.Flags().Int64Var(&actRevision, "revision", 0, "Revision the rule was read at (required)")
	activateCmd.Flags().StringVar(&actConfirm, "confirm", "", "The plan's confirmation phrase (prompted for when absent)")
	cmd.AddCommand(activateCmd)
	return cmd
}
