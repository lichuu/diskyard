package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"diskyard/internal/agent"
	"diskyard/internal/migrate"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

func newMigrateCmd(dbPath, keyPath, socketPath *string) *cobra.Command {
	var (
		fromDir         string
		configPath      string
		envPath         string
		agentPolicyPath string
		dryRun          bool
		apply           bool
		backupDir       string
		rollbackDir     string
		asJSON          bool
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
				reloads := reloadShareServices(cmd.Context())
				if asJSON {
					return printJSON(struct {
						*migrate.RollbackResult
						Reloads []string `json:"reloads,omitempty"`
					}{res, reloads})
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
				for _, r := range reloads {
					fmt.Printf("  %s\n", r)
				}
				fmt.Printf("Restart diskyard-web so it reopens the restored database.\n")
				return nil
			}

			opts := migrate.Options{
				V1Dir:             fromDir,
				ConfigPath:        configPath,
				EnvTarget:         envPath,
				AgentPolicyTarget: agentPolicyPath,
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
			defer func() {
				_ = st.Close()
				// Run as root, migrate may have created the database, its WAL
				// or the master key; diskyard-web runs as the owner of their
				// directory and must still be able to open them.
				for _, p := range []string{*dbPath, *dbPath + "-wal", *dbPath + "-shm", *keyPath} {
					matchDirOwner(p)
				}
			}()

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
			if res.AgentPolicyWritten != "" {
				// The running agent still enforces its old policy: a V1
				// share outside its roots would be refused. diskyard-web
				// applies the shares when it starts, after the restart.
				hostSyncNote = fmt.Sprintf("not applied yet: restart diskyardd so it reads %s, then start diskyard-web, which applies the shares", res.AgentPolicyWritten)
			} else if *socketPath != "" {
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
			if ex := res.Report.AlertExtras; ex != nil && ex.PushSubscriptions > 0 {
				fmt.Printf("  Push subscriptions:    %d\n", ex.PushSubscriptions)
			}
			fmt.Printf("  Remote mounts:         %d\n", res.RemoteMountsAdded)
			fmt.Printf("  SSO user links:        %d\n", res.UserLinksMigrated)
			fmt.Printf("  Secrets copied:        %d\n", res.SecretsCopied)
			fmt.Printf("  Credentials re-entry:  %d\n", res.CredentialsReentry)
			if res.EnvWritten != "" {
				fmt.Printf("  Web settings written:  %s\n", res.EnvWritten)
			}
			if res.AgentPolicyWritten != "" {
				fmt.Printf("  Agent policy written:  %s (restart diskyardd)\n", res.AgentPolicyWritten)
			}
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
			fmt.Printf("\nRestart diskyard-web so its scheduler picks up the migrated jobs.\n")
			fmt.Printf("To roll back: diskyard migrate --rollback %s\n", res.BackupDir)
			return nil
		},
	}

	cmd.Flags().StringVar(&fromDir, "from", migrate.DefaultV1Dir, "V1 state/config directory (also checks /etc/diskyard/config.json)")
	cmd.Flags().StringVar(&configPath, "config", "", "Explicit path to V1 config.json (optional)")
	cmd.Flags().StringVar(&envPath, "env-file", migrate.DefaultEnvPath, "Target V2 systemd EnvironmentFile for migrated listen/TLS/proxy settings")
	cmd.Flags().StringVar(&agentPolicyPath, "agent-policy", migrate.DefaultAgentPolicyPath, "Target V2 root agent policy file for custom share roots and Samba/NFS paths")
	cmd.Flags().BoolVar(&dryRun, "dry-run", true, "Analyze V1 state and print compatibility report without modifying anything")
	cmd.Flags().BoolVar(&apply, "apply", false, "Create rollback backup and migrate V1 configuration into V2 SQLite")
	cmd.Flags().StringVar(&backupDir, "backup-dir", migrate.DefaultBackupDir, "Directory for timestamped rollback backup archives")
	cmd.Flags().StringVar(&rollbackDir, "rollback", "", "Restore V1 state and Samba/NFS configs from a rollback backup directory")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")

	return cmd
}

// matchDirOwner gives path to the owner of its directory when run as root.
// A missing file is left alone.
func matchDirOwner(path string) {
	if os.Geteuid() != 0 || path == "" {
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		return
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return
	}
	f, ok1 := fi.Sys().(*syscall.Stat_t)
	d, ok2 := dir.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 || (f.Uid == d.Uid && f.Gid == d.Gid) {
		return
	}
	_ = os.Chown(path, int(d.Uid), int(d.Gid))
}

// reloadShareServices asks Samba and the NFS server to reread the share
// files a rollback restored. Either may be absent; each outcome is returned
// as a line for the user.
func reloadShareServices(ctx context.Context) []string {
	var out []string
	for _, c := range [][]string{{"smbcontrol", "all", "reload-config"}, {"exportfs", "-ra"}} {
		if _, err := exec.LookPath(c[0]); err != nil {
			continue
		}
		if b, err := exec.CommandContext(ctx, c[0], c[1:]...).CombinedOutput(); err != nil {
			out = append(out, fmt.Sprintf("%s failed: %v %s", strings.Join(c, " "), err, strings.TrimSpace(string(b))))
		} else {
			out = append(out, "Reloaded: "+strings.Join(c, " "))
		}
	}
	return out
}
