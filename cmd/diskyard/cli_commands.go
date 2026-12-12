package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"diskyard/internal/alerts"
	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

type cliOpener struct {
	openStore func() (*store.Store, error)
	openAll   func() (*store.Store, driver.Host, error)
}

func registerOperationalCommands(root *cobra.Command, op cliOpener) {
	root.AddCommand(
		newShareCmd(op),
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
	return &cobra.Command{
		Use:   "storage",
		Short: "Inspect disks, SMART health, and storage pools",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			rep, err := host.InspectStorage(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(rep)
		},
	}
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
	cmd := &cobra.Command{Use: "alert", Short: "Inspect active and historical system alerts"}
	var includeResolved bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "Evaluate and list system alerts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			if includeResolved {
				list, err := st.ListAlerts(ctx, true)
				if err != nil {
					return err
				}
				return printJSON(list)
			}
			eng := alerts.NewEngine(st, host, nil)
			list, err := eng.Evaluate(ctx)
			if err != nil {
				return err
			}
			return printJSON(list)
		},
	}
	listCmd.Flags().BoolVar(&includeResolved, "all", false, "Include resolved alerts from history")
	cmd.AddCommand(listCmd)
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
