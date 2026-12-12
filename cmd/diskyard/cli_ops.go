package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Every command that changes something goes through the API's own routes:
// served in this process by default (localTransport), or by a running server
// with --url/--token. Either way it gets the web console's validation,
// refusals and audit log entry.

func localOpts(op cliOpener) *cliClientOpts {
	return &cliClientOpts{local: newLocalTransport(op)}
}

func (o *cliClientOpts) call(cmd *cobra.Command, method, path string, body, out any) error {
	return o.resolve(cmd).doJSON(cmd.Context(), method, path, body, out)
}

func (o *cliClientOpts) emit(cmd *cobra.Command, v any) error {
	return writeJSONOut(cmd.OutOrStdout(), v)
}

func esc(s string) string { return url.PathEscape(s) }

// gone is a V1 command whose concept no longer exists in diskyard 2. It
// takes any arguments and flags, and fails saying what to use instead, so a
// script never mistakes it for success.
func gone(use, msg string) *cobra.Command {
	return &cobra.Command{
		Use:                use,
		Short:              "V1 command: " + msg,
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return fmt.Errorf("%s: %s", cmd.CommandPath(), msg)
		},
	}
}

// --- share ---

func newShareCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	cmd := &cobra.Command{Use: "share", Short: "Manage SMB/NFS shares"}
	bindMissingClientFlags(cmd, opts)

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List configured shares",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := opts.resolve(cmd).listShares(cmd.Context())
			if err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return opts.emit(cmd, res.Shares)
			}
			return renderSharesTable(cmd.OutOrStdout(), res.Shares)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "show <name>",
		Short: "Show one share",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sh, err := opts.resolve(cmd).findShare(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return opts.emit(cmd, sh)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "apply",
		Short: "Re-render and apply Samba and NFS files from the database",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var res domain.ApplyResult
			if err := opts.call(cmd, http.MethodPost, "/api/v1/shares/apply", nil, &res); err != nil {
				return err
			}
			return opts.emit(cmd, res)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "disconnect <share>",
		Short: "Disconnect active SMB clients on a share",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.resolve(cmd).disconnectShare(cmd.Context(), args[0]); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "share": args[0]})
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "clients <name>",
		Short: "Show who has the share open",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var resp struct {
				Clients []domain.ConnectedClient `json:"clients"`
			}
			if err := opts.call(cmd, http.MethodGet, "/api/v1/clients", nil, &resp); err != nil {
				return err
			}
			out := []domain.ConnectedClient{}
			for _, c := range resp.Clients {
				if strings.EqualFold(c.Share, args[0]) {
					out = append(out, c)
				}
			}
			return opts.emit(cmd, out)
		},
	})
	cmd.AddCommand(newImportCmd(op, "share import"))
	cmd.AddCommand(
		gone("options", "diskyard 2 has no catalogue of extra Samba options; give one with `share edit NAME --option NAME=VALUE` and it is checked when saved"),
		gone("audit", "diskyard 2 does not read the SMB audit log yet; read it with `journalctl -t smbd_audit`, whose lines are user|address|share|operation"),
		gone("time-machine", "diskyard 2 does not check Time Machine announcements; check with `avahi-browse -rt _adisk._tcp` and `systemctl status avahi-daemon`"),
	)
	return cmd
}

// --- user ---

func newUserCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	cmd := &cobra.Command{Use: "user", Short: "Manage Samba share users"}
	bindMissingClientFlags(cmd, opts)

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List share users",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var resp struct {
				Users []domain.ShareUser `json:"users"`
			}
			if err := opts.call(cmd, http.MethodGet, "/api/v1/users", nil, &resp); err != nil {
				return err
			}
			if resp.Users == nil {
				resp.Users = []domain.ShareUser{}
			}
			return opts.emit(cmd, resp.Users)
		},
	})

	var addPassword string
	addCmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Create a Samba share user (password from --password or stdin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pw, err := readPasswordInput(addPassword, fmt.Sprintf("Password for %s (min 8 chars): ", args[0]))
			if err != nil {
				return err
			}
			if err := opts.call(cmd, http.MethodPost, "/api/v1/users", map[string]string{"name": args[0], "password": pw}, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "name": args[0]})
		},
	}
	addCmd.Flags().StringVar(&addPassword, "password", "", "Password for the new user (read from stdin if omitted)")
	cmd.AddCommand(addCmd)

	var passwdValue string
	passwdCmd := &cobra.Command{
		Use:   "passwd <name>",
		Short: "Change a share user's Samba password (from --password or stdin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pw, err := readPasswordInput(passwdValue, fmt.Sprintf("New password for %s (min 8 chars): ", args[0]))
			if err != nil {
				return err
			}
			if err := opts.call(cmd, http.MethodPut, "/api/v1/users/"+esc(args[0])+"/password", map[string]string{"password": pw}, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "name": args[0]})
		},
	}
	passwdCmd.Flags().StringVar(&passwdValue, "password", "", "New password (read from stdin if omitted)")
	cmd.AddCommand(passwdCmd)

	cmd.AddCommand(&cobra.Command{
		Use:   "rm <name>",
		Short: "Delete a share user (refuses while a share lists it)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The route checks the users lists; a share that writes files as
			// this user (force user) must not lose it either.
			shares, err := opts.resolve(cmd).listShares(cmd.Context())
			if err != nil {
				return err
			}
			for _, sh := range shares.Shares {
				if sh.SMB.ForceUser == args[0] {
					return fmt.Errorf("user %q is still referenced by share %q", args[0], sh.Name)
				}
			}
			if err := opts.call(cmd, http.MethodDelete, "/api/v1/users/"+esc(args[0]), nil, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "name": args[0]})
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "link <name> <email>",
		Short: "Link a share user to a sign-in email",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var out any
			if err := opts.call(cmd, http.MethodPut, "/api/v1/users/"+esc(args[0])+"/link", map[string]string{"email": args[1]}, &out); err != nil {
				return err
			}
			return opts.emit(cmd, out)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "unlink <name>",
		Short: "Remove a share user's sign-in link",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var out any
			if err := opts.call(cmd, http.MethodDelete, "/api/v1/users/"+esc(args[0])+"/link", nil, &out); err != nil {
				return err
			}
			return opts.emit(cmd, out)
		},
	})
	return cmd
}

// --- folder ---

func newFolderCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	cmd := &cobra.Command{Use: "folder", Short: "Inspect folders and manage POSIX permissions/ACLs"}
	bindMissingClientFlags(cmd, opts)

	var listPath string
	listCmd := &cobra.Command{
		Use:   "list [PATH]",
		Short: "List folders in PATH, or in the share roots",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if listPath != "" {
					return errors.New("give the folder as PATH or --path, not both")
				}
				listPath = args[0]
			}
			var out any
			if err := opts.call(cmd, http.MethodGet, "/api/v1/folders?path="+url.QueryEscape(listPath), nil, &out); err != nil {
				return err
			}
			return opts.emit(cmd, out)
		},
	}
	listCmd.Flags().StringVar(&listPath, "path", "", "Parent folder inside a share root")
	cmd.AddCommand(listCmd)

	var addGroup, addMode, addOwner, addAs, addLimit string
	addCmd := &cobra.Command{
		Use:   "add <path>",
		Short: "Create a folder inside a share root",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if addAs != "" || addLimit != "" {
				return errors.New("--as and --limit are not available when creating a folder in diskyard 2: create the folder, share it, then set a limit with `diskyard volume limit SHARE SIZE`")
			}
			body := map[string]string{"path": args[0], "owner": addOwner, "group": addGroup, "mode": addMode}
			if err := opts.call(cmd, http.MethodPost, "/api/v1/folders", body, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "path": args[0]})
		},
	}
	addCmd.Flags().StringVar(&addGroup, "group", "users", "Group of the new folder")
	addCmd.Flags().StringVar(&addMode, "mode", "2775", "Mode of the new folder")
	addCmd.Flags().StringVar(&addOwner, "owner", "", "Owner of the new folder")
	addCmd.Flags().StringVar(&addAs, "as", "", "V1: dataset|subvolume (not available)")
	addCmd.Flags().StringVar(&addLimit, "limit", "", "V1: size limit (not available; see volume limit)")
	cmd.AddCommand(addCmd)

	var setGroup, setMode string
	setCmd := &cobra.Command{
		Use:   "set <path>",
		Short: "Set one folder's group and mode",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if setGroup == "" && setMode == "" {
				return errors.New("give --group and/or --mode")
			}
			body := map[string]any{"path": args[0], "group": setGroup, "mode": setMode}
			if err := opts.call(cmd, http.MethodPut, "/api/v1/folders/perms", body, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "path": args[0]})
		},
	}
	setCmd.Flags().StringVar(&setGroup, "group", "", "Group")
	setCmd.Flags().StringVar(&setMode, "mode", "", "Mode, e.g. 2775")
	cmd.AddCommand(setCmd)

	cmd.AddCommand(newFolderPermsCmd(opts))
	return cmd
}

// permBits maps V1's rw|r|none for a folder to its mode bits (a folder needs
// x to be entered).
func permBits(v string) (uint32, error) {
	switch v {
	case "rw":
		return 7, nil
	case "r":
		return 5, nil
	case "none":
		return 0, nil
	}
	return 0, fmt.Errorf("want rw, r or none, got %q", v)
}

func aclPerm(v string) (string, error) {
	switch v {
	case "rw":
		return "rwx", nil
	case "r":
		return "r-x", nil
	case "none":
		return "---", nil
	}
	return "", fmt.Errorf("want rw, r or none, got %q", v)
}

func newFolderPermsCmd(opts *cliClientOpts) *cobra.Command {
	var (
		owner, group, mode           string
		ownerCan, groupCan, otherCan string
		newFilesTakeGroup            string
		grants, revokes              []string
		onDefault, recursive, dryRun bool
	)
	cmd := &cobra.Command{
		Use:   "perms <path>",
		Short: "Show or change a folder's owner, group, mode and ACLs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := args[0]
			var cur domain.FolderPerms
			if err := opts.call(cmd, http.MethodGet, "/api/v1/folders/perms?path="+url.QueryEscape(path), nil, &cur); err != nil {
				return err
			}
			f := cmd.Flags()
			changing := false
			f.Visit(func(fl *pflag.Flag) {
				switch fl.Name {
				case "json", "url", "token", "dry-run":
				default:
					changing = true
				}
			})
			if !changing {
				return opts.emit(cmd, cur)
			}
			body := map[string]any{"path": path, "recursive": recursive}
			if owner != "" {
				body["owner"] = owner
			}
			if group != "" {
				body["group"] = group
			}
			if mode != "" && (ownerCan != "" || groupCan != "" || otherCan != "" || newFilesTakeGroup != "") {
				return errors.New("give --mode or the --owner-can/--group-can/--others-can/--new-files-take-group flags, not both")
			}
			if mode != "" {
				body["mode"] = mode
			} else if ownerCan != "" || groupCan != "" || otherCan != "" || newFilesTakeGroup != "" {
				m, err := strconv.ParseUint(cur.Mode, 8, 32)
				if err != nil {
					return fmt.Errorf("current mode %q: %w", cur.Mode, err)
				}
				for _, c := range []struct {
					v     string
					shift uint
				}{{ownerCan, 6}, {groupCan, 3}, {otherCan, 0}} {
					if c.v == "" {
						continue
					}
					bits, err := permBits(c.v)
					if err != nil {
						return err
					}
					m = m&^(7<<c.shift) | uint64(bits)<<c.shift
				}
				switch newFilesTakeGroup {
				case "":
				case "yes":
					m |= 0o2000
				case "no":
					m &^= 0o2000
				default:
					return errors.New("--new-files-take-group: want yes or no")
				}
				body["mode"] = fmt.Sprintf("%04o", m)
			}
			if len(grants) > 0 || len(revokes) > 0 {
				list := cur.ACL
				key := "acl"
				if onDefault {
					list, key = cur.DefaultACL, "defaultAcl"
				}
				list = slices.Clone(list)
				entry := func(name string) (string, string) {
					if strings.HasPrefix(name, "@") {
						return "group", strings.TrimPrefix(name, "@")
					}
					return "user", name
				}
				for _, g := range grants {
					name, p, ok := strings.Cut(g, ":")
					if !ok {
						return fmt.Errorf("--grant %q: want NAME:rw|r|none", g)
					}
					perm, err := aclPerm(p)
					if err != nil {
						return fmt.Errorf("--grant %q: %w", g, err)
					}
					kind, n := entry(name)
					list = slices.DeleteFunc(list, func(e domain.ACLEntry) bool { return e.Kind == kind && e.Name == n })
					list = append(list, domain.ACLEntry{Kind: kind, Name: n, Perm: perm})
				}
				for _, r := range revokes {
					kind, n := entry(r)
					before := len(list)
					list = slices.DeleteFunc(list, func(e domain.ACLEntry) bool { return e.Kind == kind && e.Name == n })
					if len(list) == before {
						return fmt.Errorf("--revoke %s: the folder has no such entry", r)
					}
				}
				if len(list) == 0 {
					// The API reads an empty list as "leave the ACL alone", so
					// removing the last entry cannot be sent; never report it done.
					return fmt.Errorf("--revoke would leave the folder with no named ACL entries, which diskyard cannot set yet: clear them with `setfacl -%s %s`", map[bool]string{true: "k", false: "b"}[onDefault], path)
				}
				body[key] = list
			} else if onDefault {
				return errors.New("--default applies to --grant and --revoke")
			}
			if dryRun {
				return opts.emit(cmd, map[string]any{"dryRun": true, "current": cur, "request": body})
			}
			if err := opts.call(cmd, http.MethodPut, "/api/v1/folders/perms", body, nil); err != nil {
				return err
			}
			var after domain.FolderPerms
			if err := opts.call(cmd, http.MethodGet, "/api/v1/folders/perms?path="+url.QueryEscape(path), nil, &after); err != nil {
				return err
			}
			return opts.emit(cmd, after)
		},
	}
	f := cmd.Flags()
	f.StringVar(&owner, "owner", "", "Owner")
	f.StringVar(&group, "group", "", "Group")
	f.StringVar(&mode, "mode", "", "Mode, e.g. 2775")
	f.StringVar(&ownerCan, "owner-can", "", "What the owner may do: rw|r|none")
	f.StringVar(&groupCan, "group-can", "", "What the group may do: rw|r|none")
	f.StringVar(&otherCan, "others-can", "", "What everyone else may do: rw|r|none")
	f.StringVar(&newFilesTakeGroup, "new-files-take-group", "", "yes: new files and folders take the folder's group (set-group-ID)")
	f.StringArrayVar(&grants, "grant", nil, "Give NAME (or @GROUP) rw|r|none, as NAME:rw (repeatable)")
	f.StringArrayVar(&revokes, "revoke", nil, "Remove NAME's (or @GROUP's) entry (repeatable)")
	f.BoolVar(&onDefault, "default", false, "--grant/--revoke change what new files and folders inherit")
	f.BoolVar(&recursive, "recursive", false, "Apply to everything inside too (cannot be undone)")
	f.BoolVar(&dryRun, "dry-run", false, "Show the change; make none")
	return cmd
}

// --- snapshot ---

func newSnapshotCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	cmd := &cobra.Command{Use: "snapshot", Aliases: []string{"snapshots", "snap"}, Short: "Manage ZFS/Btrfs share snapshots"}
	bindMissingClientFlags(cmd, opts)

	cmd.AddCommand(newSnapshotListCmd(opts))
	cmd.AddCommand(&cobra.Command{
		Use:     "create <share> [name]",
		Aliases: []string{"take"},
		Short:   "Take a snapshot of a share now (default name manual_YYYYMMDD-HHMMSS)",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := "manual_" + time.Now().UTC().Format("20060102-150405")
			if len(args) == 2 {
				name = args[1]
			}
			var snap domain.Snapshot
			if err := opts.call(cmd, http.MethodPost, "/api/v1/shares/"+esc(args[0])+"/snapshots", map[string]string{"snapName": name}, &snap); err != nil {
				return err
			}
			return opts.emit(cmd, snap)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:     "delete <share> <name>",
		Aliases: []string{"rm"},
		Short:   "Delete a share snapshot",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.call(cmd, http.MethodDelete, "/api/v1/shares/"+esc(args[0])+"/snapshots/"+esc(args[1]), nil, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "share": args[0], "name": args[1]})
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "ls <share> <snapshot> [path]",
		Short: "List a folder inside a snapshot",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := ""
			if len(args) == 3 {
				p = args[2]
			}
			var out any
			if err := opts.call(cmd, http.MethodGet, "/api/v1/shares/"+esc(args[0])+"/snapshots/"+esc(args[1])+"/files?path="+url.QueryEscape(p), nil, &out); err != nil {
				return err
			}
			return opts.emit(cmd, out)
		},
	})
	var restoreTo string
	restoreCmd := &cobra.Command{
		Use:   "restore <share> <snapshot> <path>",
		Short: "Restore a file or folder beside the current one, never over it",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			var out any
			body := map[string]string{"path": args[2], "targetDir": restoreTo}
			if err := opts.call(cmd, http.MethodPost, "/api/v1/shares/"+esc(args[0])+"/snapshots/"+esc(args[1])+"/restore", body, &out); err != nil {
				return err
			}
			return opts.emit(cmd, out)
		},
	}
	restoreCmd.Flags().StringVar(&restoreTo, "to", "", "Folder inside the share to restore into")
	cmd.AddCommand(restoreCmd)
	fam := jobFamily{noun: "snapshot schedule", kinds: []string{"snap.create"}, specKey: "shareName"}
	cmd.AddCommand(
		fam.historyCmd(opts, "history <share>", "Show the share's scheduled snapshot runs"),
		fam.logCmd(opts, "log <share>", "Show the end of the latest scheduled run's log"),
		fam.removeCmd(opts, "unschedule <share>", "Delete the share's snapshot schedules (the snapshots stay)"),
		gone("run", "scheduled snapshots run inside diskyard 2; run one now with `diskyard job trigger JOB`"),
		gone("restore-run", "restores run inside diskyard 2; use `diskyard snapshot restore SHARE SNAPSHOT PATH`"),
	)
	return cmd
}

// --- job ---

func newJobCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	cmd := &cobra.Command{Use: "job", Short: "List, trigger, or inspect unified protection/maintenance jobs"}
	bindMissingClientFlags(cmd, opts)

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List jobs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, _, err := listJobs(cmd, opts)
			if err != nil {
				return err
			}
			return opts.emit(cmd, list)
		},
	})
	var waitForRun bool
	triggerCmd := &cobra.Command{
		Use:   "trigger <job-id>",
		Short: "Trigger a job immediately",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			run, err := triggerJob(cmd, opts, args[0], waitForRun)
			if err != nil {
				return err
			}
			if err := opts.emit(cmd, run); err != nil {
				return err
			}
			if run.Status == "failed" {
				return fmt.Errorf("job %s failed: %s", args[0], run.Summary)
			}
			return nil
		},
	}
	triggerCmd.Flags().BoolVar(&waitForRun, "wait", true, "Wait for the run to finish")
	cmd.AddCommand(triggerCmd)
	cmd.AddCommand(&cobra.Command{
		Use:   "cancel <job-id>",
		Short: "Stop a job's current run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.call(cmd, http.MethodPost, "/api/v1/jobs/"+esc(args[0])+"/cancel", nil, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "id": args[0]})
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "log <run-id>",
		Short: "Print captured log output for a job run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return printRunLog(cmd, opts, args[0])
		},
	})
	addJobEditCommands(cmd, op)
	return cmd
}

func listJobs(cmd *cobra.Command, opts *cliClientOpts) ([]domain.Job, []domain.JobRun, error) {
	var resp struct {
		Jobs []domain.Job    `json:"jobs"`
		Runs []domain.JobRun `json:"runs"`
	}
	if err := opts.call(cmd, http.MethodGet, "/api/v1/jobs", nil, &resp); err != nil {
		return nil, nil, err
	}
	if resp.Jobs == nil {
		resp.Jobs = []domain.Job{}
	}
	return resp.Jobs, resp.Runs, nil
}

// triggerJob starts a run. With wait, it returns once the run is over: a run
// served in this process would otherwise end with the command.
func triggerJob(cmd *cobra.Command, opts *cliClientOpts, id string, wait bool) (domain.JobRun, error) {
	var run domain.JobRun
	if err := opts.call(cmd, http.MethodPost, "/api/v1/jobs/"+esc(id)+"/trigger", nil, &run); err != nil {
		return run, err
	}
	local := !opts.hasExplicitAPI(cmd) && opts.local != nil
	if !wait && !local {
		return run, nil
	}
	ctx := cmd.Context()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, runs, err := listJobs(cmd, opts)
		if err == nil {
			for _, r := range runs {
				if r.ID == run.ID && r.Status != "running" {
					return r, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-ticker.C:
		}
	}
}

func printRunLog(cmd *cobra.Command, opts *cliClientOpts, runID string) error {
	var out struct {
		Log string `json:"log"`
	}
	if err := opts.call(cmd, http.MethodGet, "/api/v1/jobs/runs/"+esc(runID)+"/log", nil, &out); err != nil {
		return err
	}
	text := out.Log
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), text)
	return err
}

// --- key ---

// v1Roles maps V1's key roles to scopes.
var v1Roles = map[string][]string{
	"viewer":  {"read"},
	"monitor": {"read"},
	"admin":   {"admin"},
}

func newKeyCmd(op cliOpener) *cobra.Command {
	opts := localOpts(op)
	cmd := &cobra.Command{Use: "key", Short: "Manage scoped API keys"}
	bindMissingClientFlags(cmd, opts)

	listKeys := func(cmd *cobra.Command) ([]domain.APIKey, error) {
		var resp struct {
			Keys []domain.APIKey `json:"keys"`
		}
		err := opts.call(cmd, http.MethodGet, "/api/v1/keys", nil, &resp)
		if resp.Keys == nil {
			resp.Keys = []domain.APIKey{}
		}
		return resp.Keys, err
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List API keys",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			keys, err := listKeys(cmd)
			if err != nil {
				return err
			}
			return opts.emit(cmd, keys)
		},
	})

	var scopes []string
	var role string
	addCmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Create a scoped API key (the token is printed once)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if role != "" {
				if cmd.Flags().Changed("scopes") {
					return errors.New("give --role or --scopes, not both")
				}
				s, ok := v1Roles[role]
				if !ok {
					return fmt.Errorf("--role %q: want viewer, monitor or admin", role)
				}
				scopes = s
			}
			var out any
			if err := opts.call(cmd, http.MethodPost, "/api/v1/keys", map[string]any{"name": args[0], "scopes": scopes}, &out); err != nil {
				return err
			}
			return opts.emit(cmd, out)
		},
	}
	addCmd.Flags().StringSliceVar(&scopes, "scopes", []string{"read"}, "Comma-separated capability scopes (read, shares:write, users:write, storage:write, jobs:run, admin)")
	addCmd.Flags().StringVar(&role, "role", "", "V1 role: viewer|monitor (read) or admin")
	cmd.AddCommand(addCmd)

	cmd.AddCommand(&cobra.Command{
		Use:   "rm <id-or-name>",
		Short: "Revoke an API key by ID or name",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			keys, err := listKeys(cmd)
			if err != nil {
				return err
			}
			id := args[0]
			var byName []string
			for _, k := range keys {
				if k.ID == args[0] {
					byName = []string{k.ID}
					break
				}
				if k.Name == args[0] {
					byName = append(byName, k.ID)
				}
			}
			switch len(byName) {
			case 0:
			case 1:
				id = byName[0]
			default:
				return fmt.Errorf("%d keys are named %q; revoke one by ID", len(byName), args[0])
			}
			if err := opts.call(cmd, http.MethodDelete, "/api/v1/keys/"+esc(id), nil, nil); err != nil {
				return err
			}
			return opts.emit(cmd, map[string]any{"ok": true, "id": id})
		},
	})
	return cmd
}
