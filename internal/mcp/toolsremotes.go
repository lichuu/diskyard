package mcp

import (
	"context"
	"encoding/json"

	"diskyard/internal/app"
)

func init() { allTools = append(allTools, remotesTool) }

// remotesTool reads the folders from other servers. There is no tool to
// add, change or remove one: they store passwords and decide what the
// host mounts, which is for a person on the page or the command line.
var remotesTool = &tool{
	Name:        "get_remote_folders",
	Description: "Report the folders from other servers mounted on this host: SMB shares and NFS exports of another machine, each mounted at a folder inside the share roots by diskyard's own systemd units. remotes: per folder its id, protocol (smb or nfs), server, share and subfolder (SMB) or export (NFS), source (//server/share or server:/export), mountPoint (the folder here), readOnly, allowExec, onDemand (connected when first used), version (\"\" is automatic), user, domain, owner and group (SMB), state (connected; waiting: connects when first used; down: not connected; not-answering: mounted but the other server does not answer; other: something else is mounted there), problem (one sentence saying what is wrong and what to do; empty when fine), sizeBytes, usedBytes and freeBytes when connected, and shares: the shares whose folder is on it. Passwords are never returned. outside: SMB and NFS mounts that were set outside diskyard (fstab or by hand), shown only. tools: whether each protocol's mount helper is installed and the package that has it. helper: whether the web service can make changes (needs diskyard-remote@.service). refresh looks again now instead of using a look up to 30 seconds old. Changes nothing; there is no tool to add, change or remove one.",
	InputSchema: object(props{"refresh": boolean("Look again now instead of using a look up to 30 seconds old. Optional; default false.")}),
	Annotations: withTitle(readOnly, "Get folders from other servers"),
	call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
		var args struct {
			Refresh bool `json:"refresh"`
		}
		if err := decodeArgs("get_remote_folders", raw, &args); err != nil {
			return nil, "", err
		}
		v, err := a.Remotes(ctx, args.Refresh)
		return v, "", err
	},
}
