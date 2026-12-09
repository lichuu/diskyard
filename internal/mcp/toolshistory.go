package mcp

import (
	"context"
	"encoding/json"

	"diskyard/internal/app"
)

func init() { allTools = append(allTools, historyTool) }

var historyTool = &tool{
	Name: "get_history",
	Description: "Report how the server has been doing over a range (hour, the default; day; month; year), from the performance history diskyard records every 10 seconds: series, each with group (disk, net, system, space, clients), subject (a disk such as sda, an interface such as vmbr0, a pool, or \"\" for the whole server: all disks, all interfaces), metric (read, write and busy for disks; in and out for interfaces; cpu, load and memory for system; used for space; connected for SMB clients), unit (B/s, %, B, or \"\" for a plain number), now (null when nothing was recorded in the last two steps), average and max (the highest single sample) over the range, capacity (a pool's size, the memory installed) and, for space, fullIn (days until full at the fitted rate, given only when the trend is rising and steady over at least 14 days). " +
		"step is the seconds each point stands for (10, 120, 3600, 86400); since is when recording began; notes say what is left out or could not be read. points true adds mean (one value per step, null where nothing was recorded: diskyard was not running, or a counter was reset) and peak per step; without it they are left out, as they are long. Interfaces that are members of a bridge or bond (a Proxmox host's taps, veths and the port under vmbr0) are not recorded. In a diskyard mcp process this reads the file diskyard serve saves every 10 minutes. Changes nothing.",
	InputSchema: object(props{
		"range":  map[string]any{"type": "string", "enum": []string{"hour", "day", "month", "year"}, "description": "hour (10 s steps), day (2 min), month (30 days, 1 h) or year (365 days, 1 day). Default hour."},
		"points": boolean("Include the values at every step (long). Default false."),
	}),
	Annotations: withTitle(readOnly, "Get performance history"),
	call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
		var args struct {
			Range  string `json:"range"`
			Points bool   `json:"points"`
		}
		if err := decodeArgs("get_history", raw, &args); err != nil {
			return nil, "", err
		}
		if args.Range == "" {
			args.Range = "hour"
		}
		v, err := a.History(ctx, args.Range)
		if err != nil {
			return nil, args.Range, err
		}
		if !args.Points {
			for i := range v.Series {
				v.Series[i].Mean, v.Series[i].Peak = nil, nil
			}
		}
		return v, args.Range, nil
	},
}
