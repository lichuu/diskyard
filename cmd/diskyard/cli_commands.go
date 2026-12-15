package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
	"diskyard/internal/web"

	"github.com/spf13/cobra"
)

type cliOpener struct {
	openStore func() (*store.Store, error)
	openAll   func() (*store.Store, driver.Host, error)
}

func registerOperationalCommands(root *cobra.Command, op cliOpener) {
	importCmd := &cobra.Command{
		Use:   "import",
		Short: "Import shares defined outside diskyard",
	}
	importCmd.AddCommand(newUnraidImportCmd(op))
	root.AddCommand(
		newShareCmd(op),
		importCmd,
		newUserCmd(op),
		newFolderCmd(op),
		newStorageCmd(op),
		newSnapshotCmd(op),
		newJobCmd(op),
		newClientCmd(op),
		newAlertCmd(op),
		newKeyCmd(op),
		newAuditCmd(op),
	)
}

func readPasswordInput(flagVal, prompt string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	fmt.Fprint(os.Stderr, prompt)
	sc := bufio.NewScanner(os.Stdin)
	if !sc.Scan() {
		return "", errors.New("no password provided")
	}
	pw := strings.TrimSpace(sc.Text())
	if pw == "" {
		return "", errors.New("password cannot be empty")
	}
	return pw, nil
}

// --- storage ---

func newStorageCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "storage",
		Short: "Inspect disks, SMART health, and storage pools",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			rep, err := web.JudgeStorage(host, st).InspectStorage(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(rep)
		},
	}
	cmd.AddCommand(&cobra.Command{Use: "preview RULE.json", Short: "Preview folder placement without changing files", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		raw, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		var rule domain.PlacementRule
		if err = json.Unmarshal(raw, &rule); err != nil {
			return err
		}
		req := domain.StorageOpRequest{Kind: "placement", Action: "preview", Placement: &domain.PlacementRequest{Proposed: &rule}}
		st, host, err := op.openAll()
		if err != nil {
			return err
		}
		defer st.Close()
		if err = st.CheckPlacement(cmd.Context(), req); err != nil {
			return err
		}
		plan, err := host.PlanStorageOp(cmd.Context(), req)
		if err != nil {
			return err
		}
		return printJSON(plan.Placement)
	}})
	cmd.AddCommand(newStorageFolderCmd(op))
	cmd.AddCommand(newStorageAdoptCmds(op)...)
	cmd.AddCommand(newStorageBalanceCmd(op))
	return cmd
}

// --- client list ---

func newClientCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "client", Short: "Inspect connected SMB and NFS clients"}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List active SMB and NFS clients",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			list, err := host.ListClients(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(list)
		},
	})
	return cmd
}

// --- alert list ---

func newAlertCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "alert", Aliases: []string{"alerts"}, Short: "Inspect alerts and test alert destinations"}
	var includeResolved bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List system alerts (checked every minute by diskyard-web)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, _, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			list, err := st.ListAlerts(cmd.Context(), includeResolved)
			if err != nil {
				return err
			}
			return printJSON(list)
		},
	}
	listCmd.Flags().BoolVar(&includeResolved, "all", false, "Include resolved alerts from history")
	cmd.AddCommand(listCmd)
	cmd.AddCommand(&cobra.Command{
		Use:   "test",
		Short: "Send a test notification to every enabled destination",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			res, err := alerts.NewEngine(st, host, nil).TestAll(cmd.Context())
			if err != nil {
				return err
			}
			if err := printJSON(res); err != nil {
				return err
			}
			for _, r := range res {
				if !r.OK {
					return fmt.Errorf("%s: %s", r.Name, r.Error)
				}
			}
			return nil
		},
	})
	return cmd
}

// --- audit ---

func newAuditCmd(op cliOpener) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Query recent entries from the SQLite audit log",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := op.openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			entries, err := st.ListAudit(cmd.Context(), limit)
			if err != nil {
				return err
			}
			return printJSON(entries)
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 100, "Maximum number of audit log entries to return")
	return cmd
}
