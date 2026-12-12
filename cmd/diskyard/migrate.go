package main

import (
	"errors"
	"fmt"
	"os"

	"diskyard/internal/agent"
	"diskyard/internal/migrate"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

func newMigrateCmd(dbPath, keyPath, socketPath *string) *cobra.Command {
	var (
		fromDir     string
		configPath  string
		dryRun      bool
		apply       bool
		backupDir   string
		rollbackDir string
		asJSON      bool
	)

	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Analyze, apply, or roll back a Diskyard v1 to v2 migration",
		Long: "Inspects a Diskyard v1 installation (config.json, state.json, settings.json, " +
			"people.json, remotes.json, keys.json, and host Samba/NFS files), prints a compatibility " +
			"report by default (--dry-run), migrates into v2 SQLite with a timestamped rollback " +
			"backup (--apply), or restores a previous rollback archive (--rollback).",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if rollbackDir != "" && apply {
				return errors.New("--rollback and --apply cannot be used together")
			}
			if apply && cmd.Flags().Changed("dry-run") && dryRun {
				return errors.New("--dry-run and --apply cannot be used together")
			}

			// 1. Rollback mode
			if rollbackDir != "" {
				res, err := migrate.Rollback(rollbackDir)
				if err != nil {
					return err
				}
				if asJSON {
					return printJSON(res)
				}
				fmt.Printf("Rollback verified from %s\n", res.BackupDir)
				fmt.Printf("  Restored files: %d\n", len(res.RestoredFiles))
				for _, p := range res.RestoredFiles {
					fmt.Printf("    - %s\n", p)
				}
				if len(res.RemovedFiles) > 0 {
					fmt.Printf("  Removed post-migration files: %d\n", len(res.RemovedFiles))
					for _, p := range res.RemovedFiles {
						fmt.Printf("    - %s\n", p)
					}
				}
				return nil
			}

			opts := migrate.Options{
				V1Dir:      fromDir,
				ConfigPath: configPath,
			}

			// 2. Default dry-run compatibility report
			if !apply {
				rep, err := migrate.AnalyzeV1WithOptions(opts)
				if err != nil {
					return err
				}
				if asJSON {
					return printJSON(rep)
				}
				fmt.Print(migrate.FormatReport(rep))
				fmt.Printf("\nDry run complete (no files or database modified).\n")
				fmt.Printf("To apply migration with rollback backup: diskyard migrate --apply --from %s --backup-dir %s\n", fromDir, backupDir)
				return nil
			}

			// 3. Apply migration with rollback backup
			st, err := store.Open(*dbPath, *keyPath)
			if err != nil {
				return fmt.Errorf("open v2 store: %w", err)
			}
			defer st.Close()

			res, err := migrate.ApplyV1WithOptions(cmd.Context(), migrate.ApplyOptions{
				Options:   opts,
				Store:     st,
				BackupDir: backupDir,
				DBPath:    *dbPath,
			})
			if err != nil {
				return err
			}

			// If diskyardd is reachable, immediately sync rendered Samba/NFS configs.
			hostSynced := false
			hostSyncNote := ""
			if *socketPath != "" {
				if _, err := os.Stat(*socketPath); err == nil {
					host := agent.NewClient(*socketPath)
					if _, err := st.ApplyShares(cmd.Context(), host); err != nil {
						hostSyncNote = fmt.Sprintf("migrated into SQLite, but live host apply failed: %v", err)
					} else {
						hostSynced = true
					}
				} else {
					hostSyncNote = "diskyardd socket not running; shares will be applied when diskyardd and diskyard-web start"
				}
			}

			if asJSON {
				return printJSON(struct {
					*migrate.ApplyResult
					HostSynced   bool   `json:"hostSynced"`
					HostSyncNote string `json:"hostSyncNote,omitempty"`
				}{
					ApplyResult:  res,
					HostSynced:   hostSynced,
					HostSyncNote: hostSyncNote,
				})
			}

			fmt.Printf("Diskyard V1 -> V2 migration applied successfully.\n")
			fmt.Printf("  Rollback backup:       %s\n", res.BackupDir)
			fmt.Printf("  Shares migrated:       %d\n", res.SharesMigrated)
			fmt.Printf("  Scheduled jobs:        %d\n", res.JobsMigrated)
			fmt.Printf("  Alert routes:          %d\n", res.AlertRoutesMigrated)
			fmt.Printf("  Remote mounts:         %d\n", res.RemoteMountsAdded)
			fmt.Printf("  SSO user links:        %d\n", res.UserLinksMigrated)
			fmt.Printf("  Secrets copied:        %d\n", res.SecretsCopied)
			fmt.Printf("  Credentials re-entry:  %d\n", res.CredentialsReentry)
			if hostSynced {
				fmt.Printf("  Host Samba/NFS sync:   applied via diskyardd\n")
			} else if hostSyncNote != "" {
				fmt.Printf("  Host Samba/NFS sync:   %s\n", hostSyncNote)
			}
			if len(res.Report.Warnings) > 0 {
				fmt.Printf("\nWarnings (%d):\n", len(res.Report.Warnings))
				for _, w := range res.Report.Warnings {
					fmt.Printf("  ! %s\n", w)
				}
			}
			fmt.Printf("\nTo roll back: diskyard migrate --rollback %s\n", res.BackupDir)
			return nil
		},
	}

	cmd.Flags().StringVar(&fromDir, "from", migrate.DefaultV1Dir, "V1 state/config directory (also checks /etc/diskyard/config.json)")
	cmd.Flags().StringVar(&configPath, "config", "", "Explicit path to V1 config.json (optional)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", true, "Analyze V1 state and print compatibility report without modifying anything")
	cmd.Flags().BoolVar(&apply, "apply", false, "Create rollback backup and migrate V1 configuration into V2 SQLite")
	cmd.Flags().StringVar(&backupDir, "backup-dir", migrate.DefaultBackupDir, "Directory for timestamped rollback backup archives")
	cmd.Flags().StringVar(&rollbackDir, "rollback", "", "Restore V1 state and Samba/NFS configs from a rollback backup directory")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")

	return cmd
}
