package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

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
	return cmd
}
