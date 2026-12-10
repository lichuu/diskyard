package mcp

import (
	"context"
	"encoding/json"

	"diskyard/internal/app"
)

func init() { allTools = append(allTools, mirrorTools...) }

var mirrorTools = []*tool{
	{
		Name:        "get_mirrors",
		Description: "Report the cloud mirrors: folders diskyard copies to cloud storage with rclone on a schedule. A mirror is not a backup: it keeps no history, so a file deleted or damaged here is soon the same at the destination (mirror mode) or kept there forever (copy mode); get_backups has the backups. mirrors: per mirror its name, origin (config or page), mode (copy: rclone copy, never deletes at the destination; mirror: rclone sync, deletes there what is gone here, at most maxDelete files per run), folder, destination (REMOTE:path), remote, schedule and nextRun, limitUploadKiB, excludes, running and runningKind (run or check), lastRun and lastCheck (kind, trigger, by, mode, started, finished, outcome running, ok, failed, refused (the folder was missing, empty, unmounted or reached through a link, and nothing was sent) or stopped; step; result, one sentence saying what happened and what to do; error, rclone's error reduced and redacted; durationSeconds; progress while running; counts: new, updated, deleted, deletesRefused, bytes, errors; a check's items: the first 50 files it would copy, update or delete), checkCurrent (the last check matches the settings in force), lastOk, stale (no good run within twice the schedule's interval) and startError. rclone: whether it is installed, its version, the oldest version diskyard works with, and the remotes of root's rclone config. pageRemotes: the B2 and S3 remotes set on the page (never their keys). problems: mirror:NAME:failed, mirror:NAME:stale and mirror:NAME:start-failed. run_mirror starts a run or a check. Changes nothing.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "Get cloud mirrors"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("get_mirrors", raw); err != nil {
				return nil, "", err
			}
			v, err := a.Mirrors()
			return v, "", err
		},
	},
	{
		Name:        "run_mirror",
		Description: "Start a run of a cloud mirror now, as its schedule would, or with check true a check: the same rclone command with --dry-run, which changes nothing and reports what a run would copy, update and delete (lastCheck in get_mirrors). It returns at once with the mirror's name, the kind and the systemd unit started; a first run can take days, and its progress and outcome show in get_mirrors. A mirror that is running is refused. A run in mirror mode stops at the mirror's delete limit and says so; allowing more deletions for one run is left to a person, on the Backups page or with diskyard mirror run NAME --allow-deletes N in a terminal.",
		InputSchema: object(props{
			"name":  nameSchema("The mirror's name, as get_mirrors lists it."),
			"check": boolean("true to check what a run would change instead of running it. Optional; default false."),
		}, "name"),
		Annotations: withTitle(annotations{}, "Run a cloud mirror"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name  *string `json:"name"`
				Check bool    `json:"check"`
			}
			if err := decodeArgs("run_mirror", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("run_mirror", args.Name); err != nil {
				return nil, "", err
			}
			if args.Check {
				res, err := a.CheckMirror(ctx, *args.Name, "")
				return res, *args.Name, err
			}
			res, err := a.RunMirror(ctx, *args.Name, 0)
			return res, *args.Name, err
		},
	},
}
