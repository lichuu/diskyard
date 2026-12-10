package mcp

import (
	"context"
	"encoding/json"

	"diskyard/internal/app"
)

func init() { allTools = append(allTools, replicationTools...) }

var replicationTools = []*tool{
	{
		Name:        "get_replications",
		Description: "Report the shares whose snapshots diskyard sends to another pool or another server (ZFS or Btrfs send and receive; each run sends only what changed since the last). replications: per share its source (config or page), target (host: empty for this server, port, user, dataset for ZFS or path for Btrfs) and targetText, kind (zfs or btrfs), schedule (afterSnapshots: it runs after each scheduled snapshot of the share; own: it has its own at/days/dayOfMonth; takesSnapshot: the share has no snapshot schedule, so each run takes a snapshot to send; text), limitKiB (0: no speed limit), keep (null: the copy keeps every snapshot sent), lastRun (trigger schedule, catch-up, after-snapshot or manual; started, finished, outcome running, ok, warning, failed or stopped; result: one sentence saying what happened and what to do; step; sending, bytesSent and bytesTotal while running; sent: the snapshots it sent; resumed: it went on with an interrupted transfer; raw: sent encrypted; snapshot: the newest on the copy; removed: snapshots pruned from the copy; durationSeconds), running, nextRun, here (the newest scheduled snapshot of the share) and there (the newest on the copy), behindSeconds and behind (more than twice the interval: a problem), encrypted (the copy cannot be opened without the share's key), trusted (the far server's host key is trusted), startError, reason (why the share cannot be replicated) and problems. settingsError says why replications set on the page could not be read. run_replication starts a run. Changes nothing.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "Get replications"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := decodeArgs("get_replications", raw, &struct{}{}); err != nil {
				return nil, "", err
			}
			v, err := a.Replications(ctx)
			return v, "", err
		},
	},
	{
		Name:        "run_replication",
		Description: "Start a run of a share's replication now, as its schedule would: it sends the share's snapshots the copy lacks (the first run sends the oldest in full, the rest as changes), through diskyard-replicate@SHARE.service. It returns at once with the share and the unit; the run can take hours, and its progress and outcome show in get_replications (running, lastRun). A replication that is running is refused. A copy that has changed since the last run is never overwritten: the run fails and says what to do.",
		InputSchema: object(props{"name": nameSchema("The share's name, as get_replications lists it.")}, "name"),
		Annotations: withTitle(annotations{}, "Run a replication"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			name, err := shareArg("run_replication", raw)
			if err != nil {
				return nil, "", err
			}
			res, err := a.RunReplication(ctx, name)
			return res, name, err
		},
	},
}
