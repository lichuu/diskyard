package mcp

import (
	"context"
	"encoding/json"

	"diskyard/internal/app"
)

// Restoring from a snapshot. No tool lists a snapshot's files: no MCP tool
// shows a share's file names (list_folders shows folders only), and the
// page keeps them to admins. The restore itself is a change, offered only
// with --allow-changes.
func init() { allTools = append(allTools, restoreTool) }

var restoreTool = &tool{
	Name: "restore_from_snapshot",
	Description: "Copy one file or folder out of a snapshot of a share (a name list_snapshots shows) back into the share, at the same place, keeping owner, group, mode, times and extended attributes (Windows permissions). " +
		"If nothing is there now it gets its own name; if something is, the copy goes beside it as \"NAME (from YYYY-MM-DD HH-MM).EXT\" (the snapshot's time). Nothing in the share is ever replaced, merged into or deleted, and a whole share is never rolled back. " +
		"path is relative to the snapshot's top, such as Projects/report.docx. The folder it goes back to must still exist in the share. One restore per share at a time. " +
		"Returns the restore's record: outcome running (the server copies in the background; how it ended shows in the share's Snapshots dialog in the web page and in the audit log as snapshot.restore), ok or failed, result (a sentence), into and name (where it went).",
	InputSchema: object(props{
		"name":     nameSchema("The share name."),
		"snapshot": map[string]any{"type": "string", "minLength": 1, "description": "The snapshot's name, as list_snapshots shows it."},
		"path":     map[string]any{"type": "string", "minLength": 1, "description": "The file or folder inside the snapshot, relative to its top, such as Projects/report.docx."},
	}, "name", "snapshot", "path"),
	Annotations: withTitle(annotations{}, "Restore from a snapshot"),
	changes:     true,
	call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
		var args struct {
			Name     *string `json:"name"`
			Snapshot string  `json:"snapshot"`
			Path     string  `json:"path"`
		}
		if err := decodeArgs("restore_from_snapshot", raw, &args); err != nil {
			return nil, "", err
		}
		if err := needName("restore_from_snapshot", args.Name); err != nil {
			return nil, "", err
		}
		if args.Snapshot == "" || args.Path == "" {
			return nil, "", invalidParams("restore_from_snapshot needs snapshot and path.")
		}
		rec, err := a.StartRestore(ctx, *args.Name, args.Snapshot, args.Path)
		return rec, *args.Name, err
	},
}
