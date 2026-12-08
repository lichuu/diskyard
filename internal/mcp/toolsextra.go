package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"diskyard/internal/app"
	"diskyard/internal/system"
)

func init() { allTools = append(allTools, extraTools...) }

var extraTools = []*tool{
	{
		Name:        "get_smb_options",
		Description: "List the extra Samba options a share may carry in share.smb.extra, the only ones diskyard writes: per option its canonical name, kind (boolean: yes or no; enum: one of values; integer: from min to max; mode: four octal digits such as 0664; hosts: addresses, networks or host names separated by spaces, optionally EXCEPT; patterns: /name/name/ with * and ?; users: account names or @group separated by spaces), default (Samba's), description and group. No option takes % substitutions. auditOperations are what the audit log switch records. Changes nothing.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "List extra Samba options"),
		call: func(_ context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("get_smb_options", raw); err != nil {
				return nil, "", err
			}
			return a.SMBOptions(), "", nil
		},
	},
	{
		Name:        "get_share_clients",
		Description: "Report who has one share open right now over SMB: smb (the sessions, in get_clients' shape), sessions, users, smbAvailable and smbError (when the sessions could not be read, nothing is known), nfs (what is known of NFS clients: the server does not say which export a client uses) and checkedAt. Use it before update_share or delete_share with disconnect. Changes nothing.",
		InputSchema: object(props{"name": nameSchema("The share name.")}, "name"),
		Annotations: withTitle(readOnly, "Get a share's connected clients"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name *string `json:"name"`
			}
			if err := decodeArgs("get_share_clients", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("get_share_clients", args.Name); err != nil {
				return nil, "", err
			}
			v, err := a.ShareClients(ctx, *args.Name)
			return v, *args.Name, err
		},
	},
	{
		Name:        "preview_import",
		Description: "List the shares a person wrote by hand in smb.conf (and the files it includes), /etc/exports and /etc/exports.d, and what importing each into diskyard would do. items: name, status (ready; partial: the settings in dropped would be lost, import_shares needs acceptDropped; blocked: problems say why and what to do), samba and nfs (file and lines where it is defined), share (what would be stored; settings without a field of their own are in share.smb.extra), replaced, dropped, problems, notes (which definition wins until the hand-written lines are removed), addRoot (the directory to add to share_roots when the folder is outside them), usersWithoutPassword and removeFrom (the lines to delete afterwards). skipped: sections never imported ([global], [homes], printers). errors: files that could not be read. Changes nothing.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "Preview importing hand-written shares"),
		privileged:  true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("preview_import", raw); err != nil {
				return nil, "", err
			}
			v, err := a.ImportPreview(ctx)
			return v, "", err
		},
	},
	{
		Name:        "import_shares",
		Description: "Import hand-written shares (by the names preview_import gives) into diskyard, all or none: checked, written and reloaded like any change, rolled back on failure. diskyard never edits the hand-written files: the result lists, per share, the lines a person must remove (removeFrom); until they do, the share is defined twice and get_health says so. A partial item needs acceptDropped true, and only when a person has agreed to lose those settings. Returns the new revision, warnings, imported and next.",
		InputSchema: object(props{
			"revision": revisionSchema(),
			"names": map[string]any{"type": "array", "minItems": 1, "maxItems": 256, "items": map[string]any{"type": "string", "minLength": 1},
				"description": "The names of the items to import, as preview_import lists them."},
			"acceptDropped": boolean("true to import partial items, losing what their dropped lists. Optional; default false."),
		}, "revision", "names"),
		Annotations: withTitle(annotations{}, "Import hand-written shares"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Revision      *int     `json:"revision"`
				Names         []string `json:"names"`
				AcceptDropped bool     `json:"acceptDropped"`
			}
			if err := decodeArgs("import_shares", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needRevision("import_shares", args.Revision); err != nil {
				return nil, "", err
			}
			res, err := a.Import(ctx, *args.Revision, args.Names, args.AcceptDropped)
			return res, strings.Join(args.Names, ", "), err
		},
	},
	{
		Name:        "start_service",
		Description: "Start Samba (smb) or the NFS server (nfs) and make it start at boot (systemctl enable --now). get_status says whether each is installed, running (active) and enabled, and canStart. Refused when the service is not installed or its unit is masked. Returns the service's new status; a unit systemd would not start comes back as an error with systemd's own words.",
		InputSchema: object(props{
			"service": map[string]any{"type": "string", "enum": []string{system.ServiceSMB, system.ServiceNFS}, "description": "smb or nfs."},
		}, "service"),
		Annotations: withTitle(annotations{IdempotentHint: true}, "Start a file service"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Service string `json:"service"`
			}
			if err := decodeArgs("start_service", raw, &args); err != nil {
				return nil, "", err
			}
			if args.Service != system.ServiceSMB && args.Service != system.ServiceNFS {
				return nil, "", invalidParams("start_service needs service smb or nfs.")
			}
			v, err := a.StartService(ctx, args.Service)
			return v, args.Service, err
		},
	},
	{
		Name:        "preview_schedule",
		Description: "Check a backup or maintenance schedule as the config does and list its next runs in the host's time zone: schedule (with text, the schedule in words), runs (RFC 3339 times) and zone. at is HH:MM; days (mon to sun) or day_of_month (1 to 28), not both; neither means every day. Changes nothing.",
		InputSchema: object(props{
			"at":           map[string]any{"type": "string", "pattern": "^[0-2][0-9]:[0-5][0-9]$", "description": "The time of day, HH:MM."},
			"days":         map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": system.Weekdays}, "description": "The weekdays to run on; empty for every day."},
			"day_of_month": map[string]any{"type": "integer", "minimum": 0, "maximum": 28, "description": "Run once a month on this day instead; 0 for none."},
			"count":        map[string]any{"type": "integer", "minimum": 1, "maximum": app.MaxSchedulePreview, "description": "How many runs to list. Optional; default 5."},
		}, "at"),
		Annotations: withTitle(readOnly, "Preview a schedule"),
		call: func(_ context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				At         string   `json:"at"`
				Days       []string `json:"days"`
				DayOfMonth int      `json:"day_of_month"`
				Count      *int     `json:"count"`
			}
			if err := decodeArgs("preview_schedule", raw, &args); err != nil {
				return nil, "", err
			}
			count := 5
			if args.Count != nil {
				count = *args.Count
			}
			v, err := a.SchedulePreview(system.JobSchedule{At: args.At, Days: args.Days, DayOfMonth: args.DayOfMonth}, count)
			return v, "", err
		},
	},
	{
		Name:        "test_backup_ssh",
		Description: "Test the SSH connection of every pull source of a backup job, exactly as a run makes it (as root, with root's keys, BatchMode), running a harmless command on the remote host (test -e on the path, or the ls a newest-match pick uses). Each source is bounded to 20 seconds. results: per source its pull (source), host, ok, seconds and error, which says what failed (host key not accepted or changed, key refused, timeout, refused, name not found, path missing) and what to do. Refused for a job without pull sources. Changes nothing on either host.",
		InputSchema: object(props{"name": nameSchema("The backup's name, as get_backups lists it.")}, "name"),
		Annotations: withTitle(annotations{ReadOnlyHint: true, OpenWorldHint: true}, "Test a backup's SSH connections"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name *string `json:"name"`
			}
			if err := decodeArgs("test_backup_ssh", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("test_backup_ssh", args.Name); err != nil {
				return nil, "", err
			}
			v, err := a.TestSSH(ctx, *args.Name)
			return v, *args.Name, err
		},
	},
}
