package mcp

import (
	"context"
	"encoding/json"

	"diskyard/internal/app"
)

func init() { allTools = append(allTools, timeMachineTool) }

var timeMachineTool = &tool{
	Name: "get_time_machine",
	Description: "Report whether this server announces its Time Machine shares to Macs over mDNS (Samba through Avahi), so they appear in Time Machine settings: shares (asked about), state (advertised; restart: in place, but Samba announces a share only when it starts, so it must be restarted; probably: in place, but what is announced could not be read; blocked: problems say what stops it and what to do), sambaAvahi, avahi, announced (null when unknown), problems, message, byHand (how a Mac reaches it without the announcement), beta (Time Machine support is a beta: pass that sentence on). " +
		"With share, asks about that one name, saved or not; without, about every share with Time Machine on. Changes nothing.",
	InputSchema: object(props{"share": str("A share name; optional. Leave it out for every Time Machine share.")}),
	Annotations: withTitle(readOnly, "Get Time Machine announcement status"),
	call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
		var args struct {
			Share string `json:"share"`
		}
		if err := decodeArgs("get_time_machine", raw, &args); err != nil {
			return nil, "", err
		}
		v, err := a.TimeMachine(ctx, args.Share)
		return v, args.Share, err
	},
}
