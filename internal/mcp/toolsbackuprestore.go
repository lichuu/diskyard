package mcp

import (
	"context"
	"encoding/json"

	"diskyard/internal/app"
)

// Getting files back from a restic backup. As with the snapshot restore, no
// tool lists a backup's snapshots or files (the page keeps them to
// admins); the restore itself is a change, offered only with
// --allow-changes.
func init() { allTools = append(allTools, backupRestoreTool) }

var backupRestoreTool = &tool{
	Name: "restore_from_backup",
	Description: "Copy one file or folder out of a snapshot of a restic backup (a name get_backups shows) into a folder of a share. " +
		"If nothing there has its name it keeps it; if something does, it goes beside it as \"NAME (from backup YYYY-MM-DD HH-MM).EXT\" (the snapshot's time). Nothing in the share is ever replaced, merged into or deleted. Only restic backups; for Borg, Kopia and Proxmox Backup Server use their own restore command. " +
		"snapshot is a restic snapshot id (8 or more hex digits) or latest. path is the file or folder as the backup holds it, an absolute path such as /mnt/documents/report.docx. " +
		"to is the folder of a share to put it in; leave it out to put it back in the folder it came from, which must still be in a share. The space it needs is checked first. One restore per backup at a time. " +
		"Returns the restore's record: outcome running (the server restores in the background; how it ended shows on the Backups page in the web UI and in the audit log as backup.restore), ok or failed, result (a sentence), to and name (where it went).",
	InputSchema: object(props{
		"name":     nameSchema("The backup's name."),
		"snapshot": map[string]any{"type": "string", "minLength": 1, "description": "A restic snapshot id, or latest."},
		"path":     map[string]any{"type": "string", "minLength": 2, "description": "The file or folder as the backup holds it, such as /mnt/documents/report.docx."},
		"to":       map[string]any{"type": "string", "description": "The folder of a share to put it in, such as /mnt/documents/restored. Leave out for the folder it came from."},
	}, "name", "snapshot", "path"),
	Annotations: withTitle(annotations{}, "Restore from a backup"),
	changes:     true,
	call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
		var args struct {
			Name     *string `json:"name"`
			Snapshot string  `json:"snapshot"`
			Path     string  `json:"path"`
			To       string  `json:"to"`
		}
		if err := decodeArgs("restore_from_backup", raw, &args); err != nil {
			return nil, "", err
		}
		if err := needName("restore_from_backup", args.Name); err != nil {
			return nil, "", err
		}
		if args.Snapshot == "" || args.Path == "" {
			return nil, "", invalidParams("restore_from_backup needs snapshot and path.")
		}
		rec, err := a.StartBackupRestore(ctx, *args.Name, args.Snapshot, args.Path, args.To)
		return rec, *args.Name, err
	},
}
