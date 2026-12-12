package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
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

// --- share list/rm/apply/disconnect/import ---

func newShareCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "share", Short: "Manage SMB/NFS shares"}

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List configured shares",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := op.openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			list, err := st.ListShares(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(list)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "rm <name>",
		Short: "Remove a share and apply updated SMB/NFS configs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			cur, err := st.ListShares(ctx)
			if err != nil {
				return err
			}
			next := make([]domain.Share, 0, len(cur))
			var matchedName string
			for _, sh := range cur {
				if strings.EqualFold(sh.Name, args[0]) {
					matchedName = sh.Name
					continue
				}
				next = append(next, sh)
			}
			if matchedName == "" {
				return fmt.Errorf("share %q not found", args[0])
			}
			cfg, err := st.GetConfig(ctx)
			if err != nil {
				return err
			}
			res, err := host.ApplyShares(ctx, cfg, next)
			if err != nil {
				return err
			}
			if err := st.DeleteShare(ctx, matchedName); err != nil {
				return err
			}
			return printJSON(res)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "apply",
		Short: "Re-render and apply Samba and NFS files from SQLite state",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			cfg, err := st.GetConfig(ctx)
			if err != nil {
				return err
			}
			shares, err := st.ListShares(ctx)
			if err != nil {
				return err
			}
			res, err := host.ApplyShares(ctx, cfg, shares)
			if err != nil {
				return err
			}
			return printJSON(res)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "disconnect <share>",
		Short: "Disconnect active SMB clients on a share",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			if err := host.DisconnectShareClients(cmd.Context(), args[0]); err != nil {
				return err
			}
			return printJSON(map[string]any{"ok": true, "share": args[0]})
		},
	})

	var importPreview bool
	importCmd := &cobra.Command{
		Use:   "import [names...]",
		Short: "Preview or import hand-written shares from smb.conf and /etc/exports",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			cfg, err := st.GetConfig(ctx)
			if err != nil {
				return err
			}
			existing, err := st.ListShares(ctx)
			if err != nil {
				return err
			}
			avail, err := host.InspectImportableShares(ctx, cfg, existing)
			if err != nil {
				return err
			}
			if importPreview {
				return printJSON(avail)
			}
			want := make(map[string]bool, len(args))
			for _, n := range args {
				want[n] = true
			}
			next := append([]domain.Share(nil), existing...)
			var added []domain.Share
			for _, imp := range avail {
				if len(want) > 0 && !want[imp.Share.Name] {
					continue
				}
				if err := imp.Share.Validate(); err != nil {
					continue
				}
				next = append(next, imp.Share)
				added = append(added, imp.Share)
			}
			if len(added) == 0 {
				return errors.New("no valid shares matched for import")
			}
			if _, err := host.ApplyShares(ctx, cfg, next); err != nil {
				return err
			}
			imported := make([]string, 0, len(added))
			for _, sh := range added {
				if _, err := st.UpsertShare(ctx, sh, nil); err == nil {
					imported = append(imported, sh.Name)
				}
			}
			return printJSON(map[string]any{"imported": imported})
		},
	}
	importCmd.Flags().BoolVar(&importPreview, "preview", false, "Preview importable shares without applying changes")
	cmd.AddCommand(importCmd)

	return cmd
}

// --- user list/add/passwd/rm ---

func newUserCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "user", Short: "Manage Samba share users"}

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List share users",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			users, err := host.ListUsers(cmd.Context())
			if err != nil {
				return err
			}
			links, _ := st.ListUserLinks(cmd.Context())
			for i := range users {
				users[i].LinkedEmail = links[users[i].Name]
			}
			return printJSON(users)
		},
	})

	var addPassword string
	addCmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Create a Samba share user",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pw, err := readPasswordInput(addPassword, fmt.Sprintf("Password for %s (min 8 chars): ", args[0]))
			if err != nil {
				return err
			}
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			if err := host.CreateUser(cmd.Context(), args[0], pw); err != nil {
				return err
			}
			return printJSON(map[string]any{"ok": true, "name": args[0]})
		},
	}
	addCmd.Flags().StringVar(&addPassword, "password", "", "Password for the new user (prompts on stdin if omitted)")
	cmd.AddCommand(addCmd)

	var passwdValue string
	passwdCmd := &cobra.Command{
		Use:   "passwd <name>",
		Short: "Change a share user's Samba password",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pw, err := readPasswordInput(passwdValue, fmt.Sprintf("New password for %s (min 8 chars): ", args[0]))
			if err != nil {
				return err
			}
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			if err := host.SetUserPassword(cmd.Context(), args[0], pw); err != nil {
				return err
			}
			return printJSON(map[string]any{"ok": true, "name": args[0]})
		},
	}
	passwdCmd.Flags().StringVar(&passwdValue, "password", "", "New password (prompts on stdin if omitted)")
	cmd.AddCommand(passwdCmd)

	cmd.AddCommand(&cobra.Command{
		Use:   "rm <name>",
		Short: "Delete a share user (refuses if still referenced by a share)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			shares, err := st.ListShares(ctx)
			if err != nil {
				return err
			}
			for _, sh := range shares {
				if _, used := sh.SMB.Users[args[0]]; used || sh.SMB.ForceUser == args[0] {
					return fmt.Errorf("user %q is still referenced by share %q", args[0], sh.Name)
				}
			}
			if err := host.DeleteUser(ctx, args[0]); err != nil {
				return err
			}
			_ = st.DeleteUserLink(ctx, args[0])
			return printJSON(map[string]any{"ok": true, "name": args[0]})
		},
	})

	return cmd
}

// --- folder list/perms ---

func newFolderCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "folder", Short: "Inspect folders and manage POSIX permissions/ACLs"}

	var listPath string
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List folders inside configured share roots",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			cfg, err := st.GetConfig(ctx)
			if err != nil {
				return err
			}
			folders, err := host.ListFolders(ctx, cfg.ShareRoots, listPath)
			if err != nil {
				return err
			}
			return printJSON(map[string]any{"roots": cfg.ShareRoots, "folders": folders})
		},
	}
	listCmd.Flags().StringVar(&listPath, "path", "", "Optional parent directory inside a share root")
	cmd.AddCommand(listCmd)

	var (
		owner     string
		group     string
		mode      string
		recursive bool
	)
	permsCmd := &cobra.Command{
		Use:   "perms <path>",
		Short: "Get or set owner, group, mode, and POSIX ACLs on a folder",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			cfg, err := st.GetConfig(ctx)
			if err != nil {
				return err
			}
			if owner != "" || group != "" || mode != "" {
				req := domain.SetFolderPermsRequest{
					Path:      args[0],
					Owner:     owner,
					Group:     group,
					Mode:      mode,
					Recursive: recursive,
				}
				if err := host.SetFolderPerms(ctx, cfg.ShareRoots, req); err != nil {
					return err
				}
			}
			fp, err := host.GetFolderPerms(ctx, cfg.ShareRoots, args[0])
			if err != nil {
				return err
			}
			return printJSON(fp)
		},
	}
	permsCmd.Flags().StringVar(&owner, "owner", "", "Set folder owner")
	permsCmd.Flags().StringVar(&group, "group", "", "Set folder group")
	permsCmd.Flags().StringVar(&mode, "mode", "", "Set folder octal mode (e.g. 2775)")
	permsCmd.Flags().BoolVar(&recursive, "recursive", false, "Apply permissions recursively")
	cmd.AddCommand(permsCmd)

	return cmd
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

// --- snapshot list/take/rm ---

func newSnapshotCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "snapshot", Short: "Manage ZFS/Btrfs share snapshots"}

	cmd.AddCommand(&cobra.Command{
		Use:   "list <share>",
		Short: "List snapshots for a share",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			sh, err := st.GetShare(ctx, args[0])
			if err != nil {
				return err
			}
			snaps, err := host.ListSnapshots(ctx, sh.Name, sh.Path)
			if err != nil {
				return err
			}
			return printJSON(snaps)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "take <share> <name>",
		Short: "Create a snapshot of a share immediately",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			sh, err := st.GetShare(ctx, args[0])
			if err != nil {
				return err
			}
			snap, err := host.CreateSnapshot(ctx, sh.Name, sh.Path, args[1])
			if err != nil {
				return err
			}
			return printJSON(snap)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "rm <share> <name>",
		Short: "Delete a share snapshot",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			sh, err := st.GetShare(ctx, args[0])
			if err != nil {
				return err
			}
			if err := host.DeleteSnapshot(ctx, sh.Name, sh.Path, args[1]); err != nil {
				return err
			}
			return printJSON(map[string]any{"ok": true, "share": sh.Name, "name": args[1]})
		},
	})

	return cmd
}

// --- job list/trigger/log ---

func newJobCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "job", Short: "List, trigger, or inspect unified protection/maintenance jobs"}

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List jobs",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := op.openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			list, err := st.ListJobs(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(list)
		},
	})

	var waitForRun bool
	triggerCmd := &cobra.Command{
		Use:   "trigger <job-id>",
		Short: "Trigger a job immediately",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, host, err := op.openAll()
			if err != nil {
				return err
			}
			defer st.Close()
			ctx := cmd.Context()
			eng := jobs.NewEngine(st, host, nil)
			run, err := eng.Trigger(ctx, args[0], "cli")
			if err != nil {
				return err
			}
			if waitForRun {
				run = waitJobRun(ctx, st, run)
			}
			return printJSON(run)
		},
	}
	triggerCmd.Flags().BoolVar(&waitForRun, "wait", true, "Wait for the triggered job run to finish")
	cmd.AddCommand(triggerCmd)

	cmd.AddCommand(&cobra.Command{
		Use:   "log <run-id>",
		Short: "Print captured log output for a job run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := op.openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			text, err := st.GetJobRunLog(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			fmt.Print(text)
			if text != "" && !strings.HasSuffix(text, "\n") {
				fmt.Println()
			}
			return nil
		},
	})

	return cmd
}

func waitJobRun(ctx context.Context, st *store.Store, run domain.JobRun) domain.JobRun {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		runs, err := st.ListJobRuns(ctx, run.JobID, 20)
		if err == nil {
			for _, r := range runs {
				if r.ID == run.ID && r.Status != "running" {
					return r
				}
			}
		}
		select {
		case <-ctx.Done():
			return run
		case <-ticker.C:
		}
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

// --- key list/add/rm ---

func newKeyCmd(op cliOpener) *cobra.Command {
	cmd := &cobra.Command{Use: "key", Short: "Manage scoped API keys"}

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List API keys",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := op.openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			keys, err := st.ListAPIKeys(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(keys)
		},
	})

	var scopes []string
	addCmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Create a scoped API key (secret token printed once)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := op.openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			k, tok, err := auth.NewManager(st).CreateAPIKey(cmd.Context(), args[0], scopes)
			if err != nil {
				return err
			}
			return printJSON(map[string]any{"key": k, "token": tok})
		},
	}
	addCmd.Flags().StringSliceVar(&scopes, "scopes", []string{"read"}, "Comma-separated capability scopes (read, shares:write, users:write, storage:write, jobs:run, admin)")
	cmd.AddCommand(addCmd)

	cmd.AddCommand(&cobra.Command{
		Use:   "rm <id>",
		Short: "Revoke an API key by ID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := op.openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			if err := st.DeleteAPIKey(cmd.Context(), args[0]); err != nil {
				return err
			}
			return printJSON(map[string]any{"ok": true, "id": args[0]})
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
