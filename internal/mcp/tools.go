package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

type annotations struct {
	Title           string `json:"title"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

// tool is one MCP tool. call returns the value to report, the share the call
// was about (for the log line) and an error: an *RPCError for bad arguments,
// anything else for a failed operation.
type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations annotations    `json:"annotations"`

	changes bool
	// privileged reads are offered only where changes are: they show what
	// a viewer never sees (the hand-written shares an import would take).
	privileged bool
	call       func(ctx context.Context, a *app.App, args json.RawMessage) (value any, target string, err error)
}

// --- schemas ---

type props = map[string]any

func object(properties props, required ...string) map[string]any {
	o := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func revisionSchema() map[string]any {
	return map[string]any{
		"type": "integer", "minimum": 0,
		"description": "The revision from your latest read (get_status, list_shares or get_share). A change is refused as stale if the shares changed since; read again and retry.",
	}
}

func nameSchema(desc string) map[string]any {
	return map[string]any{"type": "string", "minLength": 1, "description": desc}
}

// shareSchema is a share as get_share returns it and as the changing tools
// take it. It is spelled out here once and used by every tool that takes a
// share. The server checks the same rules again, and more (the directory
// exists, the users exist), whatever a client does with this schema.
func shareSchema() map[string]any {
	idOrNull := func(desc string) map[string]any {
		return map[string]any{"type": []string{"integer", "null"}, "minimum": 0, "maximum": 4294967294, "description": desc}
	}
	client := object(props{
		"host":     str(`Who may mount: "*" for anyone, an IP address such as 192.0.2.10, a network such as 192.0.2.0/24, or a host name such as nas.example.com (a leading "*." is allowed).`),
		"readOnly": boolean("true to export read-only to this client."),
		"squash": map[string]any{"type": "string", "enum": []string{model.SquashRoot, model.SquashNone, model.SquashAll},
			"description": `"root" (usual): root on the client becomes anonymous. "none": root on the client stays root. "all": every client user becomes anonymous.`},
		"anonUid": idOrNull("The uid anonymous access maps to, or null for the system default."),
		"anonGid": idOrNull("The gid anonymous access maps to, or null for the system default."),
		"async":   boolean("true lets the server answer writes before they reach the disk: faster, but data can be lost if the host crashes. Usually false."),
	}, "host", "readOnly", "squash")
	smb := object(props{
		"enabled":    boolean("true to offer the share over SMB (Windows, macOS and Linux file sharing)."),
		"browseable": boolean("true to list the share when clients browse the host; false hides it but it can still be opened by name."),
		"access": map[string]any{"type": "string", "enum": []string{model.AccessPublic, model.AccessSecure, model.AccessPrivate},
			"description": `"public": anyone may read and write without signing in; users must be empty. "secure": anyone may read; the listed users, all "rw", may write. "private": only the listed users may connect, each "rw" or "ro"; at least one user.`},
		"users": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string", "enum": []string{model.PermRW, model.PermRO}},
			"description": `Share users and their access, e.g. {"alice": "rw", "bob": "ro"}. Each must already be a share user (see list_users); this server cannot add users.`},
		"forceUser":     str("An account every file operation on the share runs as, or empty for none."),
		"forceGroup":    str("A group every file operation on the share runs as, or empty for none."),
		"createMask":    map[string]any{"type": "string", "pattern": "^(0[0-7]{3})?$", "description": "Permissions for new files, such as 0664, or empty for the Samba default."},
		"directoryMask": map[string]any{"type": "string", "pattern": "^(0[0-7]{3})?$", "description": "Permissions for new directories, such as 0775, or empty for the Samba default."},
		"recycleBin":    boolean("true to move files deleted over SMB into .recycle/<user> inside the share instead of deleting them. Nothing ever empties it, so it grows until someone deletes from it on the host. Usually false."),
		"timeMachine":   boolean("true to let Macs back up to the share with Time Machine (vfs fruit; a beta that has not been tried with a real Mac yet: tell the person so and ask them to report how it goes). Needs access \"private\" with at least one \"rw\" user, and recycleBin false. Samba announces it to Macs only after it restarts; get_time_machine says whether it is announced. Usually false."),
		"timeMachineMaxGB": map[string]any{"type": "integer", "minimum": 0, "maximum": model.MaxTimeMachineGB,
			"description": "The most Time Machine may use on this share, in GB (Samba counts a G as 1024^3 bytes); 0 for no limit, and 0 when timeMachine is false. A size limit on the folder itself (set_share_limit) also applies; the smaller wins."},
		"windowsAcls":          boolean("true for Windows permissions: Windows clients can see and edit file permissions (vfs acl_xattr, map acl inherit, store dos attributes). The filesystem needs extended attributes and POSIX ACLs; preview_share warns when it lacks them. Usually false."),
		"audit":                boolean("true to log who makes folders, renames and deletes what over SMB (not files written) to the system journal (vfs full_audit; read with journalctl -t smbd_audit). Usually false."),
		"previousVersions":     boolean("true to show the share's snapshots to Windows clients as Previous Versions (vfs shadow_copy2). Only for a share whose folder is a ZFS dataset or Btrfs subvolume of its own (get_volumes: previousVersions.canEnable); refused otherwise with the reason. Only diskyard's snapshots are listed. Usually false."),
		"previousVersionsFrom": str("Set by diskyard from the share's folder (zfs or btrfs); whatever is sent is replaced. Leave it out."),
		"extra": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"},
			"description": `Extra Samba options by canonical lower-case name, e.g. {"veto files": "/.DS_Store/Thumbs.db/", "hosts allow": "192.0.2.0/24"}. Only the options get_smb_options lists are allowed, each with its kind of value; anything else is refused. Empty or omitted for none.`},
	}, "enabled")
	nfs := object(props{
		"enabled":         boolean("true to export the share over NFS (mostly Linux and other Unix clients)."),
		"clients":         map[string]any{"type": "array", "items": client, "description": "Who may mount the export; at least one when enabled. Each host once."},
		"fsid":            map[string]any{"type": "integer", "minimum": 0, "maximum": 2147483647, "description": "0 for none. Needed only for filesystems without a stable device id, such as a mergerfs pool; unique among shares."},
		"browseSnapshots": boolean("true to let NFS clients browse the share's snapshots, read-only, under their mount: .zfs/snapshot/<snapshot> on a ZFS dataset (the export gets crossmnt), .snapshots/<snapshot> on a Btrfs subvolume (there clients see them even when false). Only for a share whose folder is a ZFS dataset or Btrfs subvolume of its own (get_volumes: nfsSnapshots.canEnable); refused otherwise with the reason. Usually false."),
		"snapshotsFrom":   str("Set by diskyard from the share's folder (zfs or btrfs); whatever is sent is replaced. Leave it out."),
	}, "enabled")
	return object(props{
		"name": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$",
			"description": "The share name clients see: 1-63 letters, digits, dot, dash or underscore. Unique, ignoring case."},
		"path":    str("The absolute path of an existing directory under one of the host's share roots (get_status lists them)."),
		"comment": str("A short description clients see, or empty."),
		"smb":     smb,
		"nfs":     nfs,
	}, "name", "path", "smb", "nfs")
}

// --- arguments ---

type shareArgs struct {
	Revision   *int            `json:"revision"`
	Name       *string         `json:"name"`
	Share      json.RawMessage `json:"share"`
	Original   string          `json:"original"`
	Disconnect bool            `json:"disconnect"`
}

func disconnectSchema() map[string]any {
	return boolean("true to close every SMB connection to the share once the change is saved (smbcontrol smbd close-share), so people lose access now instead of when they next connect; clients still allowed reconnect on their own. NFS mounts cannot be closed. Optional; default false. The result's disconnect says how many sessions were closed.")
}

// decodeShare decodes a share strictly. The four top-level fields the schema
// requires are checked here too: a model that sends only the fields it wants
// to change would otherwise turn SMB or NFS off without meaning to.
func decodeShare(tool string, raw json.RawMessage) (model.Share, error) {
	var sh model.Share
	if len(raw) == 0 {
		return sh, invalidParams("%s needs share.", tool)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return sh, invalidParams("Arguments for %s are not valid: share must be an object.", tool)
	}
	for _, k := range []string{"name", "path", "smb", "nfs"} {
		if _, ok := keys[k]; !ok {
			return sh, invalidParams("share.%s is required: send the whole share, as get_share returns it, with your changes made.", k)
		}
	}
	if err := decodeArgs(tool, raw, &sh); err != nil {
		return sh, err
	}
	return sh, nil
}

func needRevision(tool string, rev *int) error {
	if rev == nil {
		return invalidParams("%s needs revision: read it with get_status, list_shares or get_share.", tool)
	}
	return nil
}

func needName(tool string, name *string) error {
	if name == nil || *name == "" {
		return invalidParams("%s needs name.", tool)
	}
	return nil
}

// --- the tools ---

var readOnly = annotations{ReadOnlyHint: true, IdempotentHint: true}

func noArgs(tool string, raw json.RawMessage) error {
	var none struct{}
	return decodeArgs(tool, raw, &none)
}

var allTools = []*tool{
	{
		Name:        "get_status",
		Description: "Report the state of the host's file sharing: whether Samba (SMB) and the NFS server are installed and running, whether Samba's main smb.conf includes the file diskyard generates (without it Samba ignores every diskyard share), whether the generated files on disk match the stored shares (drift means they were changed by hand or a save failed; reapply fixes it), the number of shares and share users, the directories shares must be inside (shareRoots), and the current revision. It is quick and does not look at disks, pools or backups: call get_storage for disks and pools, get_backups for backups, get_clients for who is connected and get_alerts for open alerts. Changes nothing.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "Get file sharing status"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("get_status", raw); err != nil {
				return nil, "", err
			}
			v, err := a.Summary(ctx)
			return v, "", err
		},
	},
	{
		Name:        "get_storage",
		Description: "Report the host's disks and storage pools and anything wrong with them. disks: each whole disk (name, /dev path, size in bytes, model, serial, transport such as sata, nvme or usb, byId: its /dev/disk/by-id name, pools: the pools it is in, holds: what is on a disk in no pool) with health from SMART: status ok, failing, asleep (in standby; deliberately not woken, nothing else known), unsupported (smartctl read the device and it has no SMART, e.g. a virtual disk or a card reader; nothing is wrong and nothing else is known) or unknown (error says why, e.g. a USB enclosure smartctl cannot see through, which is normal), temperature, power-on hours, reallocated and pending sectors, NVMe wear (percentageUsed) and media errors. disks is null when the disks could not be listed. pools: ZFS pools, mdadm arrays, a SnapRAID array, mergerfs mounts, Btrfs filesystems (profile, per-device write, read, flush, corruption and generation error counts, last scrub) and LVM volume groups (volumes: logical volumes with layout, mountpoint, RAID health and sync percent, thin pool data and metadata percent), each with state healthy, degraded, failed or unknown, a one-sentence summary, sizes, members and the last scrub, sync or rebuild (for SnapRAID and a finished md check, from diskyard's own runs: diskyard never runs snapraid status), and their maintenance: operations (name scrub, check or sync; canStart and the reason when not; schedule and nextRun when one is configured; lastRun; startError; options: a SnapRAID scrub's scrubPercent and scrubOlderThanDays, a sync's maxDeleted and maxUpdated), running (the operation diskyard runs now: started, percent, step, trigger, by, canStop) and lastRun (the newest finished run); start_pool_operation starts one. Each pool's guidance says which members need replacing (replace) and whether adding a disk is written out (add); get_disk_guidance writes the steps. problems: plain sentences naming the disk or pool a person should look at; empty when all is well. sources: per backend (lsblk, smartctl, zfs, mdadm, snapraid, mergerfs, btrfs, lvm) whether it is present, any error reading it, and a note when it was deliberately skipped (LVM on a sleeping disk), so a failed read is never mistaken for nothing there. checkedAt: when it was read. The report is reused for up to 60 seconds; refresh asks for a fresh one (at most every 10 seconds). Reading runs smartctl once per disk and can take several seconds; where diskyard's own service cannot open the disks, a separate unit (diskyard-smart.service) reads them and this waits for it, up to about 40 seconds, and a problem says when that unit is missing or has stopped reporting. Changes nothing and never wakes a sleeping disk.",
		InputSchema: object(props{"refresh": boolean("Read the disks again instead of using a report up to 60 seconds old. Optional; default false.")}),
		Annotations: withTitle(readOnly, "Get disks and pools"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Refresh bool `json:"refresh"`
			}
			if err := decodeArgs("get_storage", raw, &args); err != nil {
				return nil, "", err
			}
			v, err := a.Storage(ctx, args.Refresh)
			return v, "", err
		},
	},
	{
		Name:        "get_disk_guidance",
		Description: "Write out, for a person to run by hand, the commands that replace a pool's member with a new disk (action replace) or add a disk to a pool (action add). diskyard never runs them, and neither may you: show them to the person. Without disks it lists candidates: every disk with offered (in no pool, holding nothing lsblk shows, not failing, at least as large as the disk it replaces) or the reason it is not. With disks it returns guide: summary; supported (false when diskyard has no worked-out sequence for the case, e.g. LVM, a mergerfs branch, a raidz pool with several raidz vdevs; summary then says why and docs where to read); steps in order, each with text, an optional command (one line for a root shell), or file and line (a line to put in a configuration file), a warning shown before what it destroys, and optional; docs naming the upstream documentation the steps follow. Covers ZFS (zpool replace, mirror add, attach to a single disk, raidz expansion), mdadm (fail/remove, partition table copy, add, hot replace, grow), Btrfs (btrfs replace, including a missing device, device add, balance) and SnapRAID (fix -d, add a data disk). get_storage lists pools, members and disks; its pools' guidance says which members need replacing. Changes nothing.",
		InputSchema: object(props{
			"action": map[string]any{"type": "string", "enum": []string{"replace", "add"}, "description": "replace a member, or add a disk."},
			"kind":   str("The pool's kind (zfs, mdadm, btrfs, snapraid, mergerfs, lvm). Optional; needed only when two pools share a name."),
			"pool":   str("The pool's name, as get_storage gives it."),
			"member": str("For replace: the member's name, as get_storage gives it."),
			"disks":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 8, "description": "The new disks' names (sdk) or paths. Optional: leave out to list candidates. Two for a new ZFS mirror; otherwise one."},
		}, "action", "pool"),
		Annotations: withTitle(readOnly, "Get disk replace and add steps"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Action string   `json:"action"`
				Kind   string   `json:"kind"`
				Pool   string   `json:"pool"`
				Member string   `json:"member"`
				Disks  []string `json:"disks"`
			}
			if err := decodeArgs("get_disk_guidance", raw, &args); err != nil {
				return nil, "", err
			}
			v, err := a.StorageGuide(ctx, storage.GuideRequest{Action: args.Action, Kind: args.Kind, Pool: args.Pool, Member: args.Member, Disks: args.Disks})
			return v, "", err
		},
	},
	{
		Name:        "get_backups",
		Description: "Report on the backups configured for this host. diskyard reads the snapshot list of each repository (restic, borg, Proxmox Backup Server or Kopia), whoever writes to it; for a restic backup with a job it also makes the backups itself (see job). backups: per backup its name, kind, repository, state (ok: newest snapshot within maxAgeHours; stale: older; failed: the repository or tool could not be read, error says why; never: the repository holds no snapshots; unknown: not checked yet, or the tool is not installed), a one-sentence summary, the newest snapshot (id, time, host, paths, size) and snapshot count, and checkedAt. problems: one entry per backup a person should act on, each with a stable key such as backup:offsite:stale, job:offsite:run-failed or job:offsite:verify-failed, and a message. job: null when diskyard only reports on the backup; otherwise the job diskyard runs for it: schedule and nextRun, running and step, lastRun and lastVerify (state running, ok, warning (a snapshot was saved but some files could not be read), or failed with step and error; snapshotId, summary, durationSeconds, trigger schedule, catch-up or manual), verifySchedule and nextVerify, sources (kind path, lvm or pull, and a label), retention, heartbeat kind, and startError when diskyard could not start a run. run_backup starts one. shares: for each share, the backups whose newest snapshot holds its directory; coverageKnown is false when none names it but some backup cannot say what it holds (borg and Proxmox Backup Server do not list paths), so it may still be covered. In the web server the backups are checked in the background every 30 minutes and this returns at once; in a separate diskyard mcp process the first call checks every repository, which can take minutes, and later calls reuse that check for a minute. An empty backups list means none are configured. Changes nothing and never writes to or locks a repository.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "Get backup status"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("get_backups", raw); err != nil {
				return nil, "", err
			}
			v, err := a.Backups(ctx)
			return v, "", err
		},
	},
	{
		Name:        "get_clients",
		Description: "Report who is connected to the shares right now. smb: one entry per SMB session with user (\"\" while still signing in; the guest account such as nobody for guests), client address, clientName (only when the client gave one), protocol dialect (SMB3_11, NT1 for the old SMB1, ...), whether the session is encrypted and signed, the shares it has open with the time each was connected (since, RFC 3339), and how many files it has open. nfs: NFS version 4 clients with address, the name the client gave, minor version and state; NFS version 3 clients cannot be listed. sources: per protocol whether it could be read and why not (for example Samba not running); an unavailable source means nothing is known, not that nobody is connected. notes: fixed caveats. checkedAt: when it was read; the list is reused for up to 10 seconds. Changes nothing and never disconnects anyone.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "Get connected clients"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("get_clients", raw); err != nil {
				return nil, "", err
			}
			v, err := a.Clients(ctx)
			return v, "", err
		},
	},
	{
		Name:        "get_alerts",
		Description: "Report diskyard's alerts: whether alerts are configured (configured), where they go (destinations: name and kind, which is ntfy, discord, slack, json, gotify, pushover, telegram, apprise or email; email lists its recipients), the problems tracked now (current: key, a stable identity such as disk:WD-ABC123:failing or backup:offsite:stale; text, one sentence; since, when first seen; announced, whether it has been sent yet: a problem must be seen on two checks in a row before it is sent), how many alerts are waiting to be delivered (pending) and why the last check or delivery failed (lastError). The web server checks every 5 minutes. Without an alerts block, current is what the disks, backups and file services report at this moment, and since is null. Changes nothing and sends nothing; there is no tool to send or silence alerts.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "Get alerts"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("get_alerts", raw); err != nil {
				return nil, "", err
			}
			v, err := a.Alerts(ctx)
			return v, "", err
		},
	},
	{
		Name:        "get_health",
		Description: "Report diskyard's overall health in one answer, the same as GET /api/health: status is ok, degraded or failed; problems lists every problem diskyard sees now (key, a stable identity such as pool:zfs:tank:degraded; source: storage, backups, jobs, maintenance, snapshots, remotes, services or files; level: what it makes the status; message: one sentence saying what to do; since: when first seen). failed means act now: a disk SMART calls failing, a pool or array that lost its redundancy, failed or is not running, or shares nobody can reach (Samba or the NFS server stopped, the Samba include missing, a share on a folder from another server that is down). degraded is everything else: stale, failed or never-run backups, failed backup job runs, disk warnings (pending or reallocated sectors, wear), overdue scrubs, pool maintenance runs that failed, were refused or found errors, generated files out of sync, or a source diskyard could not read. notes say what is not known yet (right after start) and whether diskyard's own heartbeat could be sent; they never change status. checkedAt is when it was worked out (reused for 15 seconds); version is diskyard's. For the details call get_storage, get_backups or get_alerts. Changes nothing.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "Get overall health"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("get_health", raw); err != nil {
				return nil, "", err
			}
			v, err := a.Health(ctx)
			return v, "", err
		},
	},
	{
		Name:        "list_shares",
		Description: "List every share with its full settings (directory, SMB access and users, NFS clients), ordered by name, and the current revision. Changes nothing.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "List shares"),
		call: func(_ context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("list_shares", raw); err != nil {
				return nil, "", err
			}
			st, err := a.State()
			if err != nil {
				return nil, "", err
			}
			return map[string]any{"revision": st.Revision, "shares": st.Shares}, "", nil
		},
	},
	{
		Name:        "get_share",
		Description: "Get one share by name (case-insensitive) with all its settings, and the current revision. To change a share, edit this object and pass the whole of it to update_share. Changes nothing.",
		InputSchema: object(props{"name": nameSchema("The share name.")}, "name"),
		Annotations: withTitle(readOnly, "Get a share"),
		call: func(_ context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name *string `json:"name"`
			}
			if err := decodeArgs("get_share", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("get_share", args.Name); err != nil {
				return nil, "", err
			}
			// One read, so the revision belongs to the share returned.
			st, err := a.State()
			if err != nil {
				return nil, "", err
			}
			i := st.Find(*args.Name)
			if i < 0 {
				return nil, "", &app.Error{Code: app.CodeNotFound, Msg: fmt.Sprintf("There is no share named %q.", *args.Name)}
			}
			return map[string]any{"revision": st.Revision, "share": st.Shares[i]}, *args.Name, nil
		},
	},
	{
		Name:        "list_users",
		Description: "List the share users: the accounts that can sign in to SMB shares, with their uid, whether diskyard created the account (managed), and whether the name is one diskyard leaves alone (unsupported). No passwords are ever returned. Adding, changing or removing users is done by a person with the diskyard command line or web UI, not by this server. Changes nothing.",
		InputSchema: object(props{}),
		Annotations: withTitle(readOnly, "List share users"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			if err := noArgs("list_users", raw); err != nil {
				return nil, "", err
			}
			users, err := a.Users(ctx)
			if err != nil {
				return nil, "", err
			}
			return map[string]any{"users": users}, "", nil
		},
	},
	{
		Name:        "list_folders",
		Description: "List the folders a share could use. Without path, returns the share roots (roots). With path (a share root, or a folder inside one, as an absolute path with no symbolic link in it), returns its sub-directories in entries, names only, sorted, at most 500 (truncated is true when there were more); a symbolic link is listed with link true and is never followed, and cannot be shared. For a path that is not a share root, owner gives its owner, group and mode (four octal digits). Changes nothing.",
		InputSchema: object(props{"path": str("A share root or a folder inside one; omit for the share roots.")}),
		Annotations: withTitle(readOnly, "List folders"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Path string `json:"path"`
			}
			if err := decodeArgs("list_folders", raw, &args); err != nil {
				return nil, "", err
			}
			v, err := a.Folders(ctx, args.Path)
			return v, args.Path, err
		},
	},
	{
		Name:        "get_folder_permissions",
		Description: "Read who may open one folder: path is a share root or a folder inside one, as an absolute path with no symbolic link in it. Returns the owner and group (names, and ids), what the owner (ownerCan), the group (groupCan) and everyone else (othersCan) may do, each as bits and in words (read and write, read-only, no access), the mode as four octal digits, whether new files take the folder's group, the POSIX access list's named entries (entries: a user or group, what it is given, what it gets once the mask limits it, cutByMask), the list new files and folders inherit (defaults, or null), whether the filesystem keeps access lists at all (acls, with aclNote saying what to do when not), whether diskyard can change the folder (canChange, whyNot), the shares the folder is in, notes on what those shares' own settings (a forced user, Windows permissions, guests, NFS) mean for these permissions, warnings naming people a share lets in whom this folder does not, and run: the latest change to everything inside this folder (outcome, counts of what was changed, could not be changed, and left as it is, such as hard-linked files; the files themselves are not named). Changing permissions is done by a person in the web console or with diskyard folder perms; no tool changes them. Changes nothing.",
		InputSchema: object(props{"path": map[string]any{"type": "string", "minLength": 2, "description": "The folder, such as /mnt/media/Films."}}, "path"),
		Annotations: withTitle(readOnly, "Read a folder's permissions"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Path *string `json:"path"`
			}
			if err := decodeArgs("get_folder_permissions", raw, &args); err != nil {
				return nil, "", err
			}
			if args.Path == nil {
				return nil, "", invalidParams("Arguments for get_folder_permissions are not valid: path is required")
			}
			v, err := a.FolderPermissions(ctx, *args.Path)
			// No tool shows the names of files in a share.
			v.HideNames()
			return v, *args.Path, err
		},
	},
	{
		Name:        "create_folder",
		Description: "Create one new folder for a share: path is the full absolute path, its parent must already exist and be a share root or a folder inside one, with no symbolic link anywhere, and path must not exist. The folder is owned by root, with group (default users; must be a group on the host) and mode (default 2775: the group may write and new files keep the folder's group). kind makes it a plain folder (directory, the default), a ZFS dataset of its own (dataset) or a Btrfs subvolume of its own (subvolume), which can then have snapshots and a limit; get_folder_options says which are available here and why not. limitBytes gives a new dataset its limit (refquota). It never creates parent folders and never changes an existing folder. Returns nothing on success.",
		InputSchema: object(props{
			"kind":       map[string]any{"type": "string", "enum": []string{"", "directory", "dataset", "subvolume"}, "description": "directory (or empty), dataset or subvolume."},
			"limitBytes": map[string]any{"type": []string{"integer", "null"}, "minimum": 1 << 20, "description": "A new dataset's limit in bytes, at least 1 MiB; null or omitted for none. Not for a directory or subvolume."},
			"path":       map[string]any{"type": "string", "minLength": 2, "description": "The absolute path of the new folder, such as /mnt/projects."},
			"group":      str("The folder's group; empty for users."),
			"mode":       map[string]any{"type": "string", "enum": append([]string{""}, system.FolderModes...), "description": "The folder's mode; empty for 2775. 0755 and 2775 and so on: owner root writes, the group may (x7x) or may not (x5x) write, others may read (xx5) or not (xx0); 1777 lets everyone write but not delete others' files."},
		}, "path"),
		Annotations: withTitle(annotations{}, "Create a folder"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Path       string `json:"path"`
				Group      string `json:"group"`
				Mode       string `json:"mode"`
				Kind       string `json:"kind"`
				LimitBytes *int64 `json:"limitBytes"`
			}
			if err := decodeArgs("create_folder", raw, &args); err != nil {
				return nil, "", err
			}
			if args.Path == "" {
				return nil, "", invalidParams("create_folder needs path.")
			}
			if err := a.CreateFolderAs(ctx, app.NewFolder{Path: args.Path, Group: args.Group, Mode: args.Mode, Kind: args.Kind, LimitBytes: args.LimitBytes}); err != nil {
				return nil, args.Path, err
			}
			return map[string]any{"created": args.Path}, args.Path, nil
		},
	},
	{
		Name:        "run_backup",
		Description: "Start a run of a backup job now, as its schedule would: diskyard runs restic backups for the entries of get_backups whose job is not null. With verify false (the default) it starts a backup run (snapshots, copies, restic backup, retention, heartbeat); with verify true a verify run (restic check and, when configured, restoring one random file). It returns at once with the job's name, the kind of run and the systemd unit started; the run can take hours, and its progress and outcome show in get_backups (job.running, job.step, job.lastRun, job.lastVerify). A job that is already running is refused. Only one run of a job happens at a time.",
		InputSchema: object(props{
			"name":   nameSchema("The backup's name, as get_backups lists it."),
			"verify": boolean("true to start a verify run instead of a backup run. Optional; default false."),
		}, "name"),
		Annotations: withTitle(annotations{}, "Run a backup job"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name   *string `json:"name"`
				Verify bool    `json:"verify"`
			}
			if err := decodeArgs("run_backup", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("run_backup", args.Name); err != nil {
				return nil, "", err
			}
			res, err := a.RunJob(ctx, *args.Name, args.Verify)
			return res, *args.Name, err
		},
	},
	{
		Name:        "get_pool_history",
		Description: "List the last 50 finished maintenance runs of a pool (ZFS scrub, md check, SnapRAID sync and scrub), newest first. Each run has operation, trigger (schedule, catch-up or manual), by (who started a manual run), force (a SnapRAID sync started with sync anyway), started, finished, outcome (ok, errors: it finished and found errors, failed, refused: a check before it said no, stopped), result (one sentence saying what happened and what to do), durationSeconds and numbers (errors, mismatchCount, the SnapRAID diff counts equal, added, removed, updated, moved, copied, restored, and fileErrors, ioErrors, dataErrors). The current state of each operation is in get_storage (pools[].operations, running, lastRun). Changes nothing.",
		InputSchema: object(props{"name": nameSchema("The pool's name, as get_storage lists it (snapraid for SnapRAID).")}, "name"),
		Annotations: withTitle(readOnly, "Get a pool's maintenance history"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name *string `json:"name"`
			}
			if err := decodeArgs("get_pool_history", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("get_pool_history", args.Name); err != nil {
				return nil, "", err
			}
			runs, err := a.PoolHistory(ctx, *args.Name)
			return map[string]any{"runs": runs}, "", err
		},
	},
	{
		Name:        "get_pool_log",
		Description: "Return the end (at most 64 KiB) of the log of a pool's latest maintenance run of one operation: the commands diskyard ran (zpool, snapraid, the md sysfs writes), their output and the outcome, one timestamped line each. operation is scrub, check or sync; left out, the operation that ran last. Changes nothing.",
		InputSchema: object(props{
			"name":      nameSchema("The pool's name, as get_storage lists it."),
			"operation": map[string]any{"type": "string", "enum": []string{"scrub", "check", "sync"}, "description": "The operation whose log to read. Optional; default the one that ran last."},
		}, "name"),
		Annotations: withTitle(readOnly, "Get a pool maintenance log"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name      *string `json:"name"`
				Operation string  `json:"operation"`
			}
			if err := decodeArgs("get_pool_log", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("get_pool_log", args.Name); err != nil {
				return nil, "", err
			}
			v, err := a.PoolLog(ctx, *args.Name, args.Operation)
			return v, "", err
		},
	},
	{
		Name:        "start_pool_operation",
		Description: "Start a maintenance operation on a pool now, as its schedule would: scrub a ZFS pool, check an md array (it only counts mismatches; diskyard never repairs), or sync or scrub SnapRAID. get_storage lists what each pool offers (pools[].operations, with canStart and the reason when it cannot start). It returns at once with the pool, kind, operation and the systemd unit started; the run can take hours, and its progress and outcome show in get_storage (running, operations[].lastRun) and get_pool_history. Refused while the pool runs another operation (one at a time per pool), while a ZFS pool resilvers or an md array rebuilds or is degraded. A SnapRAID sync first runs snapraid diff and is refused when more files would be removed or updated than the limits allow; force true (sync anyway) passes those limits, never the warning that every file on a disk is missing. Only use force when a person has confirmed the removals are expected.",
		InputSchema: object(props{
			"name":      nameSchema("The pool's name, as get_storage lists it (snapraid for SnapRAID)."),
			"operation": map[string]any{"type": "string", "enum": []string{"scrub", "check", "sync"}, "description": "scrub (ZFS or SnapRAID), check (md) or sync (SnapRAID)."},
			"force":     boolean("Sync anyway: let a SnapRAID sync pass the removed and updated file limits. Optional; default false; only for operation sync."),
		}, "name", "operation"),
		Annotations: withTitle(annotations{}, "Start a pool operation"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name      *string `json:"name"`
				Operation string  `json:"operation"`
				Force     bool    `json:"force"`
			}
			if err := decodeArgs("start_pool_operation", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("start_pool_operation", args.Name); err != nil {
				return nil, "", err
			}
			res, err := a.StartPoolOperation(ctx, *args.Name, args.Operation, args.Force)
			return res, *args.Name, err
		},
	},
	{
		Name:        "stop_pool_operation",
		Description: "Stop the maintenance operation diskyard is running on a pool: a ZFS scrub is stopped with zpool scrub -s, an md check by writing idle, a SnapRAID sync or scrub is interrupted and saves what it has done. It returns at once; the run then ends as stopped in get_pool_history. Nothing is lost, but a stopped scrub or check has not checked the whole pool. Refused when diskyard is running nothing on the pool, or the run was started in a terminal.",
		InputSchema: object(props{"name": nameSchema("The pool's name, as get_storage lists it.")}, "name"),
		Annotations: withTitle(annotations{}, "Stop a pool operation"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Name *string `json:"name"`
			}
			if err := decodeArgs("stop_pool_operation", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needName("stop_pool_operation", args.Name); err != nil {
				return nil, "", err
			}
			res, err := a.StopPoolOperation(ctx, *args.Name)
			return res, *args.Name, err
		},
	},
	{
		Name:        "preview_share",
		Description: "Show the Samba and NFS configuration files exactly as they would be if this share were saved, without changing anything. It refuses what a save would refuse (an invalid value, a missing directory, an unknown user), so it is the way to check a share before create_share or update_share. Give original to preview a change to an existing share (the name it has now); leave it out to preview a new share.",
		InputSchema: object(props{
			"share":    shareSchema(),
			"original": str("The current name of the share being changed; omit for a new share."),
		}, "share"),
		Annotations: withTitle(readOnly, "Preview a share"),
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Share    json.RawMessage `json:"share"`
				Original string          `json:"original"`
			}
			if err := decodeArgs("preview_share", raw, &args); err != nil {
				return nil, "", err
			}
			sh, err := decodeShare("preview_share", args.Share)
			if err != nil {
				return nil, "", err
			}
			r, err := a.Preview(ctx, sh, args.Original)
			return r, sh.Name, err
		},
	},
	{
		Name:        "create_share",
		Description: "Create a share: write the Samba and NFS configuration and reload the services. The directory must already exist under a share root, and every user named must already be a share user. The whole change is checked first and rolled back on failure, so an error means nothing changed. Returns the new revision and any warnings.",
		InputSchema: object(props{"revision": revisionSchema(), "share": shareSchema()}, "revision", "share"),
		Annotations: withTitle(annotations{}, "Create a share"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args shareArgs
			if err := decodeArgs("create_share", raw, &args); err != nil {
				return nil, "", err
			}
			if args.Name != nil || args.Original != "" {
				return nil, "", invalidParams("create_share takes only revision and share.")
			}
			if err := needRevision("create_share", args.Revision); err != nil {
				return nil, "", err
			}
			sh, err := decodeShare("create_share", args.Share)
			if err != nil {
				return nil, "", err
			}
			res, err := a.CreateShare(ctx, *args.Revision, sh)
			return res, sh.Name, err
		},
	},
	{
		Name:        "update_share",
		Description: "Replace the settings of the share called name with share, then write the configuration and reload the services. share is the whole share, not just the fields to change: start from get_share and edit it. share.name may differ from name, which renames the share. Removing a user or a client takes their access away for new connections; an open SMB connection keeps the old access until it ends unless disconnect is true (get_share_clients says who is connected). Checked first and rolled back on failure, so an error means nothing changed. Returns the new revision, any warnings and, with disconnect, what happened to the connections.",
		InputSchema: object(props{
			"revision":   revisionSchema(),
			"name":       nameSchema("The current name of the share to change."),
			"share":      shareSchema(),
			"disconnect": disconnectSchema(),
		}, "revision", "name", "share"),
		Annotations: withTitle(annotations{DestructiveHint: true}, "Update a share"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args shareArgs
			if err := decodeArgs("update_share", raw, &args); err != nil {
				return nil, "", err
			}
			if args.Original != "" {
				return nil, "", invalidParams("update_share takes revision, name and share.")
			}
			if err := needRevision("update_share", args.Revision); err != nil {
				return nil, "", err
			}
			if err := needName("update_share", args.Name); err != nil {
				return nil, "", err
			}
			sh, err := decodeShare("update_share", args.Share)
			if err != nil {
				return nil, "", err
			}
			res, err := a.UpdateShare(ctx, *args.Revision, *args.Name, sh, app.ChangeOptions{Disconnect: args.Disconnect})
			return res, *args.Name, err
		},
	},
	{
		Name:        "delete_share",
		Description: "Delete the share called name: new connections are refused at once; an open SMB connection keeps working until it ends unless disconnect is true (get_share_clients says who is connected). The directory and its files are not touched, nor its ZFS dataset or Btrfs subvolume and their snapshots. Returns the new revision, any warnings and, with disconnect, what happened to the connections.",
		InputSchema: object(props{
			"revision":   revisionSchema(),
			"name":       nameSchema("The name of the share to delete."),
			"disconnect": disconnectSchema(),
		}, "revision", "name"),
		Annotations: withTitle(annotations{DestructiveHint: true}, "Delete a share"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Revision   *int    `json:"revision"`
				Name       *string `json:"name"`
				Disconnect bool    `json:"disconnect"`
			}
			if err := decodeArgs("delete_share", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needRevision("delete_share", args.Revision); err != nil {
				return nil, "", err
			}
			if err := needName("delete_share", args.Name); err != nil {
				return nil, "", err
			}
			res, err := a.DeleteShare(ctx, *args.Revision, *args.Name, app.ChangeOptions{Disconnect: args.Disconnect})
			return res, *args.Name, err
		},
	},
	{
		Name:        "reapply",
		Description: "Write the generated Samba and NFS files again from the stored shares and reload the services. Use it when get_status reports drift. It overwrites any hand edits to the generated files; the shares themselves and the revision do not change.",
		InputSchema: object(props{"revision": revisionSchema()}, "revision"),
		Annotations: withTitle(annotations{DestructiveHint: true, IdempotentHint: true}, "Re-apply the shares"),
		changes:     true,
		call: func(ctx context.Context, a *app.App, raw json.RawMessage) (any, string, error) {
			var args struct {
				Revision *int `json:"revision"`
			}
			if err := decodeArgs("reapply", raw, &args); err != nil {
				return nil, "", err
			}
			if err := needRevision("reapply", args.Revision); err != nil {
				return nil, "", err
			}
			res, err := a.Reapply(ctx, *args.Revision)
			return res, "all shares", err
		},
	},
}

func withTitle(a annotations, title string) annotations {
	a.Title = title
	return a
}
