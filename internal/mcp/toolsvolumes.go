package mcp

import (
	"context"
	"encoding/json"

	"diskyard/internal/app"
)

func init() { allTools = append(allTools, volumeTools...) }

// shareArg reads {"name": SHARE} for tool.
func shareArg(tool string, raw json.RawMessage) (string, error) {
	var args struct {
		Name *string `json:"name"`
	}
	if err := decodeArgs(tool, raw, &args); err != nil {
		return "", err
	}
	if err := needName(tool, args.Name); err != nil {
		return "", err
	}
	return *args.Name, nil
}

var volumeTools = []*tool{
	{
		Name:        "get_volumes",
		Description: "Report what every share's folder is and its space: per share kind (directory: a plain folder; dataset: a ZFS dataset of its own; subvolume: a Btrfs subvolume of its own), filesystem, dataset, subvolumeId, usedBytes (the share's own data, null when the filesystem does not say: Btrfs without quotas), limitBytes (null for none), snapshotsBytes (ZFS: what snapshots alone hold), canSetLimit and limitReason (why not), snapshots (canSnapshot and reason, count, diskyard: how many diskyard made, newest, schedule from the config with keep counts, nextRun, lastRun, running, startError, listError), snapshotDir (where the snapshots are inside the folder: .zfs/snapshot or .snapshots), previousVersions (enabled, canEnable, reason, where: how SMB clients find them), nfsSnapshots (enabled, canEnable, reason, path: where under an NFS client's mount, listed: whether the directory shows in listings, alwaysVisible: Btrfs clients see them even when off, where: in a sentence) and error. With refresh false a look up to a minute old may be returned. Changes nothing.",
		InputSchema: object(props{"refresh": boolean("true to look at every folder now. Optional; default false.")}),
		Annotations: withTitle(readOnly, "Get share folders, limits and snapshots"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Refresh bool `json:"refresh"`
			}
			if err := decodeArgs("get_volumes", raw, &args); err != nil {
				return nil, "", err
			}
			v, err := a.Volumes(ctx, args.Refresh)
			return v, "", err
		},
	},
	{
		Name:        "list_snapshots",
		Description: "List a share's snapshots, newest first: name, created, origin (scheduled or manual: diskyard made it, named diskyard-<period>_<UTC time>; other: another tool or a person did), period, usedBytes (what deleting it frees), referencedBytes, canDelete (diskyard deletes only its own) and keptAs (the period retention keeps a scheduled snapshot for; empty when the next run removes it). volume is the share's folder as get_volumes reports it. Changes nothing.",
		InputSchema: object(props{"name": nameSchema("The share name.")}, "name"),
		Annotations: withTitle(readOnly, "List a share's snapshots"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			name, err := shareArg("list_snapshots", raw)
			if err != nil {
				return nil, "", err
			}
			v, err := a.ShareSnapshots(ctx, name)
			return v, name, err
		},
	},
	{
		Name:        "get_folder_options",
		Description: "Say what a new folder at path (which must not exist yet; its parent must be a share root or inside one) could be made as before create_folder: options lists directory, dataset (a ZFS dataset of its own: only directly in the folder of a ZFS dataset) and subvolume (a Btrfs subvolume of its own: anywhere on Btrfs), each with available, reason (why not), dataset (the name a new dataset would get), canLimit and limitReason (a Btrfs subvolume can have a limit only where Btrfs quotas are on; diskyard never turns them on). Changes nothing.",
		InputSchema: object(props{
			"path": map[string]any{"type": "string", "minLength": 2, "description": "The absolute path of the new folder, such as /mnt/projects."},
		}, "path"),
		Annotations: withTitle(readOnly, "Get what a new folder could be"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Path string `json:"path"`
			}
			if err := decodeArgs("get_folder_options", raw, &args); err != nil {
				return nil, "", err
			}
			if args.Path == "" {
				return nil, "", invalidParams("get_folder_options needs path.")
			}
			v, err := a.FolderOptions(ctx, args.Path)
			return v, args.Path, err
		},
	},
	{
		Name:        "create_snapshot",
		Description: "Take a snapshot of a share's ZFS dataset or Btrfs subvolume now, named diskyard-manual_<UTC time>. Retention never removes a manual snapshot; delete_snapshot does. Refused for a plain folder, with the reason. Returns share and snapshot (the name).",
		InputSchema: object(props{"name": nameSchema("The share name.")}, "name"),
		Annotations: withTitle(annotations{}, "Take a snapshot"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			name, err := shareArg("create_snapshot", raw)
			if err != nil {
				return nil, "", err
			}
			v, err := a.CreateSnapshot(ctx, name)
			return v, name, err
		},
	},
	{
		Name:        "delete_snapshot",
		Description: "Delete one of diskyard's snapshots of a share (a name list_snapshots shows with canDelete true). A snapshot another tool or a person made is refused. What it held is gone for good once deleted. Returns nothing on success.",
		InputSchema: object(props{
			"name":     nameSchema("The share name."),
			"snapshot": map[string]any{"type": "string", "minLength": 1, "description": "The snapshot's name, such as diskyard-manual_2026-12-08_10.15.00Z."},
		}, "name", "snapshot"),
		Annotations: withTitle(annotations{DestructiveHint: true, IdempotentHint: true}, "Delete a snapshot"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name     *string `json:"name"`
				Snapshot string  `json:"snapshot"`
			}
			if err := decodeArgs("delete_snapshot", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("delete_snapshot", args.Name); err != nil {
				return nil, "", err
			}
			if args.Snapshot == "" {
				return nil, "", invalidParams("delete_snapshot needs snapshot.")
			}
			if err := a.DeleteSnapshot(ctx, *args.Name, args.Snapshot); err != nil {
				return nil, *args.Name, err
			}
			return map[string]any{"deleted": args.Snapshot}, *args.Name, nil
		},
	},
	{
		Name:        "set_share_limit",
		Description: "Set the limit of a share's ZFS dataset (refquota: the share's own data, not its snapshots) or Btrfs subvolume (its quota group's referenced limit; only where Btrfs quotas are on, which diskyard never turns on), or remove it with limitBytes null. get_volumes says whether a share can have one (canSetLimit) and why not (limitReason). Returns the share's folder as get_volumes reports it.",
		InputSchema: object(props{
			"name":       nameSchema("The share name."),
			"limitBytes": map[string]any{"type": []string{"integer", "null"}, "minimum": 1 << 20, "description": "The limit in bytes, at least 1 MiB; null removes the limit."},
		}, "name", "limitBytes"),
		Annotations: withTitle(annotations{IdempotentHint: true}, "Set a share's limit"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name       *string         `json:"name"`
				LimitBytes json.RawMessage `json:"limitBytes"`
			}
			if err := decodeArgs("set_share_limit", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("set_share_limit", args.Name); err != nil {
				return nil, "", err
			}
			if len(args.LimitBytes) == 0 {
				return nil, "", invalidParams("set_share_limit needs limitBytes: a number of bytes, or null to remove the limit.")
			}
			var limit *int64
			if err := json.Unmarshal(args.LimitBytes, &limit); err != nil {
				return nil, "", invalidParams("limitBytes must be a whole number of bytes, or null.")
			}
			v, err := a.SetShareLimit(ctx, *args.Name, limit)
			return v, *args.Name, err
		},
	},
}
