package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/declarative"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/render"
	"diskyard/internal/store"
)

// Server implements Model Context Protocol (JSON-RPC 2.0) over both stdio
// (`diskyard mcp`) and HTTP (`POST /api/v1/mcp`) with full capability-scoped parity.
type Server struct {
	Store   *store.Store
	Host    driver.Host
	Jobs    *jobs.Engine
	Alerts  *alerts.Engine
	Metrics *metrics.Collector
	Version string
	// API, when set, serves the HTTP API in-process as the given principal
	// (web.Server.LocalHandler). Tools whose logic lives in an HTTP route call
	// that route through it, so scopes, validation and audit are the same.
	API func(auth.Principal) http.Handler
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDef struct {
	Name        string                                                       `json:"name"`
	Description string                                                       `json:"description"`
	InputSchema map[string]any                                               `json:"inputSchema"`
	Scope       string                                                       `json:"-"`
	Call        func(ctx context.Context, args json.RawMessage) (any, error) `json:"-"`
}

type shareChange struct {
	domain.Share
	Disconnect bool `json:"disconnect"`
}

func (s *Server) baseTools() []toolDef {
	empty := map[string]any{"type": "object", "properties": map[string]any{}}
	shareProps := map[string]any{
		"id":      map[string]any{"type": "string"},
		"name":    map[string]any{"type": "string"},
		"path":    map[string]any{"type": "string"},
		"comment": map[string]any{"type": "string"},
		"smb":     map[string]any{"type": "object"},
		"nfs":     map[string]any{"type": "object"},
	}
	updateShareProps := map[string]any{
		"id":       map[string]any{"type": "string"},
		"name":     map[string]any{"type": "string"},
		"path":     map[string]any{"type": "string"},
		"comment":  map[string]any{"type": "string"},
		"smb":      map[string]any{"type": "object"},
		"nfs":      map[string]any{"type": "object"},
		"revision": map[string]any{"type": "integer"},
	}

	return []toolDef{
		// --- Shares ---
		{
			Name: "list_shares", Description: "List all configured SMB and NFS shares.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.Store.ListShares(ctx)
			},
		},
		{
			Name: "create_share", Description: "Create and apply a new share. Enable SMB with an explicit access mode, NFS with clients, or both.", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"name", "path"}, "properties": shareProps},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var sh domain.Share
				if err := declarative.DecodeShareJSON(args, &sh); err != nil {
					return nil, err
				}
				saved, _, err := s.Store.SaveShare(ctx, s.Host, sh, true)
				return saved, err
			},
		},
		{
			Name: "update_share", Description: "Update an existing SMB/NFS share with optimistic revision and share ID enforcement. disconnect: true closes the share's SMB sessions after saving, so the change applies to everyone at once (Samba applies it only to new connections).", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"name", "path", "id", "revision"}, "properties": withDisconnect(updateShareProps)},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var sh shareChange
				if err := declarative.DecodeShareJSON(args, &sh); err != nil {
					return nil, err
				}
				saved, _, err := s.Store.SaveShare(ctx, s.Host, sh.Share, false)
				if err != nil {
					return nil, err
				}
				if err := s.disconnectIfAsked(ctx, sh.Disconnect, saved.Name); err != nil {
					return nil, err
				}
				return saved, nil
			},
		},
		{
			Name: "delete_share", Description: "Delete a share and apply updated SMB/NFS configs. disconnect: true closes the share's SMB sessions afterwards.", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"name", "id", "revision"}, "properties": map[string]any{
				"name": updateShareProps["name"], "id": updateShareProps["id"], "revision": updateShareProps["revision"],
				"disconnect": map[string]any{"type": "boolean"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var sh shareChange
				if err := declarative.DecodeShareJSON(args, &sh); err != nil {
					return nil, err
				}
				res, err := s.Store.DeleteShare(ctx, s.Host, sh.Share)
				if err != nil {
					return nil, err
				}
				if err := s.disconnectIfAsked(ctx, sh.Disconnect, sh.Name); err != nil {
					return nil, err
				}
				if s.Jobs != nil {
					if err := s.Jobs.Reload(context.WithoutCancel(ctx)); err != nil {
						return nil, fmt.Errorf("change saved but schedules could not be refreshed: %w", err)
					}
				}
				return res, nil
			},
		},
		{
			Name: "preview_share", Description: "Validate a share and preview generated Samba and NFS configuration text.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "required": []string{"name", "path"}, "properties": shareProps},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var sh domain.Share
				if err := declarative.DecodeShareJSON(args, &sh); err != nil {
					return nil, err
				}
				list, err := s.Store.ListShares(ctx)
				if err != nil {
					return nil, err
				}
				smb, nfs, err := render.PreviewShare(list, sh)
				if err != nil {
					return nil, err
				}
				return map[string]string{"smbText": smb, "nfsText": nfs}, nil
			},
		},
		{
			Name: "apply_shares", Description: "Re-render and apply Samba and NFS configuration files from SQLite state.", Scope: "shares:write", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.Store.ApplyShares(ctx, s.Host)
			},
		},
		{
			Name: "preview_import_shares", Description: "Inspect hand-written shares in smb.conf and /etc/exports available to import.", Scope: "shares:write", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				cfg, err := s.Store.GetConfig(ctx)
				if err != nil {
					return nil, err
				}
				cur, err := s.Store.ListShares(ctx)
				if err != nil {
					return nil, err
				}
				return s.Host.InspectImportableShares(ctx, cfg, cur)
			},
		},
		{
			Name: "import_shares", Description: "Import the named hand-written shares from smb.conf or /etc/exports (or all with all: true). Names nothing: imports nothing. A share whose restrictions (access limits diskyard cannot keep) are listed by preview_import_shares is imported only when named in acknowledge.", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"names":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"all":         map[string]any{"type": "boolean"},
				"acknowledge": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var req domain.ImportSharesRequest
				if len(args) > 0 {
					if err := json.Unmarshal(args, &req); err != nil {
						return nil, err
					}
				}
				return s.Store.ImportShares(ctx, s.Host, req)
			},
		},
		{
			Name: "disconnect_share_clients", Description: "Disconnect active SMB clients on a share.", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"share"}, "properties": map[string]any{
				"share": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Share string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, s.Host.DisconnectShareClients(ctx, p.Share)
			},
		},

		// --- Users ---
		{
			Name: "list_users", Description: "List Samba share users and linked SSO emails.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				users, err := s.Host.ListUsers(ctx)
				if err != nil {
					return nil, err
				}
				links, err := s.Store.ListUserLinks(ctx)
				if err != nil {
					return nil, err
				}
				for i := range users {
					users[i].LinkedEmail = links[users[i].Name]
				}
				return users, nil
			},
		},
		{
			Name: "create_user", Description: "Create a new Samba share user (full admin parity over MCP).", Scope: "users:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"name", "password"}, "properties": map[string]any{
				"name": map[string]any{"type": "string"}, "password": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Name, Password string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, s.Host.CreateUser(ctx, p.Name, p.Password)
			},
		},
		{
			Name: "set_user_password", Description: "Change a Samba share user's password.", Scope: "users:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"name", "password"}, "properties": map[string]any{
				"name": map[string]any{"type": "string"}, "password": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Name, Password string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, s.Host.SetUserPassword(ctx, p.Name, p.Password)
			},
		},
		{
			Name: "delete_user", Description: "Delete a Samba share user (refuses if still referenced by a share).", Scope: "users:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"name"}, "properties": map[string]any{
				"name": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Name string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if err := s.Store.DeleteShareUser(ctx, p.Name, s.Host.DeleteUser); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, nil
			},
		},

		// --- Folders ---
		{
			Name: "list_folders", Description: "List folders inside configured share roots.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"path": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Path string }
				if len(args) > 0 {
					if err := json.Unmarshal(args, &p); err != nil {
						return nil, err
					}
				}
				cfg, err := s.Store.GetConfig(ctx)
				if err != nil {
					return nil, err
				}
				list, err := s.Host.ListFolders(ctx, cfg.ShareRoots, p.Path)
				if err != nil {
					return nil, err
				}
				return map[string]any{"roots": cfg.ShareRoots, "folders": list}, nil
			},
		},
		{
			Name: "create_folder", Description: "Create a directory inside an allowed share root.", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"path"}, "properties": map[string]any{
				"path":  map[string]any{"type": "string"},
				"owner": map[string]any{"type": "string"},
				"group": map[string]any{"type": "string"},
				"mode":  map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Path, Owner, Group, Mode string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				cfg, err := s.Store.GetConfig(ctx)
				if err != nil {
					return nil, err
				}
				if err := s.Host.CreateFolder(ctx, cfg.ShareRoots, p.Path, p.Owner, p.Group, p.Mode); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, nil
			},
		},
		{
			Name: "get_folder_perms", Description: "Read owner, group, mode, and POSIX ACLs of a folder.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "required": []string{"path"}, "properties": map[string]any{
				"path": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Path string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				cfg, err := s.Store.GetConfig(ctx)
				if err != nil {
					return nil, err
				}
				return s.Host.GetFolderPerms(ctx, cfg.ShareRoots, p.Path)
			},
		},
		{
			Name: "set_folder_perms", Description: "Update owner, group, mode, and POSIX ACLs of a folder. Run it with dryRun true first and show the person the report (how many folders and files change, with examples); with recursive, files keep execute only where they had it and never get set-ID bits, and links, other filesystems, snapshot folders and hard-linked files are left alone.", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"path"}, "properties": map[string]any{
				"path":             map[string]any{"type": "string"},
				"owner":            map[string]any{"type": "string"},
				"group":            map[string]any{"type": "string"},
				"mode":             map[string]any{"type": "string", "description": "octal, such as 2775; the group digit is the owning group's own permission"},
				"mask":             map[string]any{"type": "string", "description": "ACL mask such as r-x; leave out to keep or recompute it"},
				"acl":              map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"defaultAcl":       map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"recursive":        map[string]any{"type": "boolean"},
				"includeHardLinks": map[string]any{"type": "boolean"},
				"dryRun":           map[string]any{"type": "boolean", "description": "report what would change without changing it"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var req domain.SetFolderPermsRequest
				if err := json.Unmarshal(args, &req); err != nil {
					return nil, err
				}
				cfg, err := s.Store.GetConfig(ctx)
				if err != nil {
					return nil, err
				}
				return s.Host.SetFolderPerms(ctx, cfg.ShareRoots, req)
			},
		},

		// --- Storage ---
		{
			Name: "inspect_storage", Description: "Inspect physical disks, SMART health, and ZFS/Btrfs/mdadm/LVM/SnapRAID/mergerfs pools.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.Host.InspectStorage(ctx)
			},
		},
		{
			Name: "plan_storage_op", Description: "Use kind placement with action preview and placement.proposed for read-only placement. Generate a dry-run StoragePlan for create_pool, add_disk, attach_disk, replace_disk, readd_disk, remove_disk, wipe_disk, scrub_pool, balance_pool, sync_array, fix_array, destroy_pool, export_pool, import_pool, adopt_disk or release_disk. The plan is refused when a disk is in use or not blank; it expires after 10 minutes. balance_pool kind btrfs takes only the pool: it moves the data out of mostly empty data chunks (usage 0, 10, then 25%) to give back unallocated space when inspect_storage shows allocation.metadataLow. A disk that already holds files (hasFiles in inspect_storage) is taken over with adopt_disk kind disk: layout readonly (default) with a mountpoint mounts it read-only and writes nothing; layout readwrite then mounts it read-write from /etc/fstab, which writes to the disk; release_disk takes it back. For create_pool snapraid, keep names the data devices whose files stay as they are; a data disk with files is never formatted.", Scope: "storage:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"action", "kind"}, "properties": map[string]any{
				"placement":     placementSchema(),
				"action":        map[string]any{"type": "string"},
				"kind":          map[string]any{"type": "string", "enum": []string{"placement", "zfs", "btrfs", "mdadm", "lvm", "snapraid", "mergerfs", "disk"}},
				"pool":          map[string]any{"type": "string"},
				"layout":        map[string]any{"type": "string"},
				"targetMember":  map[string]any{"type": "string"},
				"targetMembers": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "SnapRAID data disks to replace together, paired in order with devices."},
				"devices":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"parityDevices": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"branches":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Existing mounted folders to pool or add for mergerfs create_pool/add_disk without formatting."},
				"filesystem":    map[string]any{"type": "string", "enum": []string{"ext4", "xfs"}},
				"keep":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "create_pool snapraid: data devices kept as they are (mounted read-write, in /etc/fstab), never formatted."},
				"compression":   map[string]any{"type": "string", "description": "adopt_disk readwrite on Btrfs: the compress= option to keep, such as zstd:3."},
				"mountpoint":    map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var req domain.StorageOpRequest
				if err := json.Unmarshal(args, &req); err != nil {
					return nil, err
				}
				if req.Kind == "placement" && req.Action == "activate" {
					return nil, fmt.Errorf("activation of a saved rule goes through activate_placement_rule, which plans the saved rule the server loads; this tool takes a caller-supplied rule body")
				}
				if err := s.Store.CheckPlacement(ctx, req); err != nil {
					return nil, err
				}
				plan, err := s.Host.PlanStorageOp(ctx, req)
				if err != nil {
					return nil, err
				}
				cfg, err := s.Store.GetConfig(ctx)
				if err != nil {
					return nil, err
				}
				shares, err := s.Store.ListShares(ctx)
				if err != nil {
					return nil, err
				}
				if err := domain.CheckStoragePlanAgainstShares(plan, cfg.ShareRoots, shares); err != nil {
					return nil, err
				}
				return plan, nil
			},
		},
		{
			Name: "execute_storage_plan", Description: "Start a previously planned storage operation, with mandatory confirmPhrase verification. It runs in the background; follow it with get_storage_operations. It is refused while another operation works on the same pool or disk.", Scope: "storage:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"planId", "confirmPhrase"}, "properties": map[string]any{
				"planId":        map[string]any{"type": "string"},
				"confirmPhrase": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var req domain.ExecutePlanRequest
				if err := json.Unmarshal(args, &req); err != nil {
					return nil, err
				}
				if strings.TrimSpace(req.PlanID) == "" || strings.TrimSpace(req.ConfirmPhrase) == "" {
					return nil, errors.New("planId and confirmPhrase are required")
				}
				// A plan made in the console for a saved folder rule can be
				// started here too, so the rule is checked here as well.
				switch err := s.Store.CheckPlacementPlan(ctx, req.PlanID); {
				case errors.Is(err, store.ErrNotFound):
					return nil, errors.New("folder rule not found")
				case errors.Is(err, store.ErrStale):
					return nil, errors.New("this folder rule changed since it was planned; plan it again")
				case err != nil:
					return nil, err
				}
				op, err := s.Host.StartStoragePlan(ctx, req)
				if err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "operation": op}, nil
			},
		},
		{
			Name: "get_storage_operations", Description: "List running and recent storage operations (scrub, sync, fix, rebuild, create, wipe) with status, progress and result; with id, one operation with its output.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"id": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(args, &in)
				if in.ID != "" {
					return s.Host.GetStorageOperation(ctx, in.ID)
				}
				return s.Host.ListStorageOperations(ctx)
			},
		},
		{
			Name: "stop_storage_operation", Description: "Stop a running storage operation by id; a scrub or check it started is stopped too.", Scope: "storage:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(args, &in); err != nil || in.ID == "" {
					return nil, errors.New("id is required")
				}
				return s.Host.StopStorageOperation(ctx, in.ID)
			},
		},
		{
			Name: "list_remote_mounts", Description: "List remote SMB and NFS mounts from other servers.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				list, err := s.Store.ListRemoteMounts(ctx)
				if err != nil {
					return nil, err
				}
				for i := range list {
					list[i].Mounted = s.Host.IsMounted(ctx, list[i].Mountpoint)
					if list[i].Mounted {
						list[i].Status = "mounted"
					} else {
						list[i].Status = "disconnected"
					}
				}
				return list, nil
			},
		},
		{
			Name: "create_remote_mount", Description: "Add and mount a remote SMB share or NFS export.", Scope: "storage:write",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"mount":      map[string]any{"type": "object"},
				"name":       map[string]any{"type": "string"},
				"protocol":   map[string]any{"type": "string"},
				"source":     map[string]any{"type": "string"},
				"mountpoint": map[string]any{"type": "string"},
				"username":   map[string]any{"type": "string"},
				"options":    map[string]any{"type": "string"},
				"password":   map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					Mount      *domain.RemoteMount `json:"mount"`
					ID         string              `json:"id"`
					Name       string              `json:"name"`
					Protocol   string              `json:"protocol"`
					Source     string              `json:"source"`
					Mountpoint string              `json:"mountpoint"`
					Username   string              `json:"username"`
					Options    string              `json:"options"`
					Password   string              `json:"password"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				var m domain.RemoteMount
				if p.Mount != nil {
					m = *p.Mount
				} else {
					m = domain.RemoteMount{
						ID:         p.ID,
						Name:       p.Name,
						Protocol:   p.Protocol,
						Source:     p.Source,
						Mountpoint: p.Mountpoint,
						Username:   p.Username,
						Options:    p.Options,
					}
				}
				return s.Store.CreateRemoteMount(ctx, s.Host, m, p.Password)
			},
		},
		{
			Name: "delete_remote_mount", Description: "Unmount and remove a remote SMB/NFS mount by ID.", Scope: "storage:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ ID string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if err := s.Store.DeleteRemoteMount(ctx, p.ID, s.Host.UnmountRemote); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, nil
			},
		},

		// --- Protection & Jobs ---
		{
			Name: "list_snapshots", Description: "List ZFS/Btrfs snapshots for a share.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "required": []string{"share"}, "properties": map[string]any{
				"share": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Share string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				sh, err := s.Store.GetShare(ctx, p.Share)
				if err != nil {
					return nil, err
				}
				return s.Host.ListSnapshots(ctx, sh.Name, sh.Path)
			},
		},
		{
			Name: "create_snapshot", Description: "Take an immediate ZFS/Btrfs snapshot of a share.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"share", "name"}, "properties": map[string]any{
				"share": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					Share    string `json:"share"`
					Name     string `json:"name"`
					SnapName string `json:"snapName"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				snapName := p.Name
				if snapName == "" {
					snapName = p.SnapName
				}
				sh, err := s.Store.GetShare(ctx, p.Share)
				if err != nil {
					return nil, err
				}
				return s.Host.CreateSnapshot(ctx, sh.Name, sh.Path, snapName)
			},
		},
		{
			Name: "delete_snapshot", Description: "Delete a ZFS/Btrfs snapshot of a share.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"share", "name"}, "properties": map[string]any{
				"share": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					Share    string `json:"share"`
					Name     string `json:"name"`
					SnapName string `json:"snapName"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				snapName := p.Name
				if snapName == "" {
					snapName = p.SnapName
				}
				sh, err := s.Store.GetShare(ctx, p.Share)
				if err != nil {
					return nil, err
				}
				if err := s.Host.DeleteSnapshot(ctx, sh.Name, sh.Path, snapName); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, nil
			},
		},
		{
			Name: "list_cloud_remotes", Description: "List configured rclone cloud remotes.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.Host.ListCloudRemotes(ctx)
			},
		},
		{
			Name: "save_cloud_remote", Description: "Create or update an rclone cloud remote.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"remote":   map[string]any{"type": "object"},
				"name":     map[string]any{"type": "string"},
				"provider": map[string]any{"type": "string"},
				"endpoint": map[string]any{"type": "string"},
				"bucket":   map[string]any{"type": "string"},
				"region":   map[string]any{"type": "string"},
				"options":  map[string]any{"type": "object", "description": "Non-secret rclone settings of the provider (see GET /api/v1/cloud/providers)"},
				"secret":   map[string]any{"type": "string", "description": "Deprecated: the provider's main secret"},
				"secrets":  map[string]any{"type": "object", "description": "Secret settings by rclone key; one left out keeps its stored value"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					Remote   *domain.CloudRemote `json:"remote"`
					Name     string              `json:"name"`
					Provider string              `json:"provider"`
					Endpoint string              `json:"endpoint"`
					Bucket   string              `json:"bucket"`
					Region   string              `json:"region"`
					Options  map[string]string   `json:"options"`
					Secret   string              `json:"secret"`
					Secrets  map[string]string   `json:"secrets"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				var r domain.CloudRemote
				if p.Remote != nil {
					r = *p.Remote
				} else {
					r = domain.CloudRemote{
						Name:     p.Name,
						Provider: p.Provider,
						Endpoint: p.Endpoint,
						Bucket:   p.Bucket,
						Region:   p.Region,
						Options:  p.Options,
					}
				}
				secrets := p.Secrets
				if secrets == nil {
					secrets = domain.LegacyRemoteSecret(r.Provider, p.Secret)
				}
				if err := jobs.CheckRemoteHostKey(r); err != nil {
					return nil, err
				}
				if err := s.Host.SaveCloudRemote(ctx, r, secrets); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, nil
			},
		},
		{
			Name: "delete_cloud_remote", Description: "Delete an rclone cloud remote by name.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"name"}, "properties": map[string]any{
				"name": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Name string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				users, err := jobs.RemoteUsers(ctx, s.Store, p.Name)
				if err != nil {
					return nil, err
				}
				if len(users) > 0 {
					return nil, fmt.Errorf("remote %q is used by %s; change or delete those jobs first", p.Name, strings.Join(users, ", "))
				}
				if err := s.Host.DeleteCloudRemote(ctx, p.Name); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, nil
			},
		},
		{
			Name: "list_backup_snapshots", Description: "List the snapshots in a restic repository, read with the program of the backup job that writes it (restic when there is none) or with engine.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "required": []string{"repo"}, "properties": map[string]any{
				"repo":   map[string]any{"type": "string"},
				"engine": engineArg,
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Repo, Engine string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if p.Engine == "" {
					p.Engine = jobs.RepoBackupEngine(ctx, s.Store, p.Repo)
				}
				pw := ""
				if b, err := s.Store.GetSecret(ctx, "restic:"+p.Repo); err == nil {
					pw = string(b)
				}
				return s.Host.ListBackupSnapshots(ctx, p.Repo, jobs.RepoCredentials(ctx, s.Store, "restic", p.Repo, pw), p.Engine)
			},
		},
		{
			Name: "list_jobs", Description: "List all unified protection and maintenance jobs.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				list, err := s.Store.ListJobs(ctx)
				if caller, _ := principalFrom(ctx); err == nil && !caller.Can("jobs:run") {
					list = jobs.RedactJobs(list)
				}
				return list, err
			},
		},
		{
			Name: "create_job", Description: "Create a unified protection or maintenance job. Kind backup.restic, spec {repo, engine?: rustic|restic, paths | shareId, exclude?, keepDaily?, keepWeekly?, keepMonthly?, pruneEvery?}, backs up to a restic repository that exists already; without engine it uses rustic when that is installed and can write the repository (local, rclone, S3, B2), else restic. Kind placement.move, spec {ruleId, minAgeHours?, closeFolder?, stopNfsV3?}, moves a folder rule's finished files to its other tier on the schedule: without closeFolder only while nothing uses the folder; with it the folder is closed and its clients disconnected while files move, on the caller's recorded consent. It needs storage:write as well. Kind backup.watch, spec {tool: restic|borg|kopia|pbs, repo, maxAgeHours?, host?, namespace?, backupId?, paths?}, checks that a backup made by another tool is recent; paths, the folders on this machine it holds, make it count as the backup of the shares inside them (checked against restic and Kopia listings, taken as given for Borg and PBS).", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"name", "kind", "spec"}, "properties": map[string]any{
				"name":            map[string]any{"type": "string"},
				"kind":            map[string]any{"type": "string"},
				"schedule":        map[string]any{"type": "string"},
				"enabled":         map[string]any{"type": "boolean"},
				"spec":            map[string]any{"type": "object"},
				"secret":          map[string]any{"type": "string"},
				"repoCredentials": map[string]any{"type": "object", "description": "Storage credentials of the job's repository by variable name (AWS_ACCESS_KEY_ID, B2_ACCOUNT_ID, ...)"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					Name            string            `json:"name"`
					Kind            string            `json:"kind"`
					Schedule        string            `json:"schedule"`
					Enabled         bool              `json:"enabled"`
					Spec            json.RawMessage   `json:"spec"`
					Secret          string            `json:"secret"`
					RepoCredentials map[string]string `json:"repoCredentials"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if strings.TrimSpace(p.Name) == "" {
					return nil, errors.New("job name required")
				}
				idBytes := make([]byte, 8)
				_, _ = rand.Read(idBytes)
				jobID := hex.EncodeToString(idBytes)
				specBytes := p.Spec
				if len(specBytes) == 0 {
					specBytes = json.RawMessage(`{}`)
				}
				j := domain.Job{
					ID:       jobID,
					Name:     strings.TrimSpace(p.Name),
					Kind:     p.Kind,
					Schedule: strings.TrimSpace(p.Schedule),
					Enabled:  p.Enabled,
					Spec:     specBytes,
				}
				if s.Jobs != nil {
					var cerr error
					if j.Spec, cerr = s.Jobs.ChooseBackupEngine(ctx, j.Kind, j.Spec, p.RepoCredentials); cerr != nil {
						return nil, cerr
					}
				}
				caller, _ := principalFrom(ctx)
				if err := jobs.CheckRootFields(j.Kind, nil, j.Spec, caller.Can("admin")); err != nil {
					return nil, err
				}
				if err := jobs.CheckOutsideSources(ctx, s.Store, j.Kind, nil, j.Spec, caller.Can("admin")); err != nil {
					return nil, err
				}
				if err := jobs.CheckSecretUse(ctx, s.Store, j, nil, p.Secret != "", caller.Can("admin")); err != nil {
					return nil, err
				}
				if err := jobs.CheckKindScope(j.Kind, caller.Can); err != nil {
					return nil, err
				}
				var serr error
				if j.Spec, serr = jobs.StampPlacementConsent(j.Kind, nil, j.Spec, caller.Actor, time.Now()); serr != nil {
					return nil, serr
				}
				if s.Jobs != nil {
					if err := s.Jobs.ValidateJob(j); err != nil {
						return nil, err
					}
				}
				if err := jobs.CreateJob(ctx, s.Store, j, p.Secret, p.RepoCredentials, ""); err != nil {
					return nil, err
				}
				if c := jobs.MoveConsent(j.Spec); c != "" {
					s.recordAudit(ctx, caller, "job.move_consent", j.Name, "ok", c)
				}
				if s.Jobs != nil {
					if err := s.Jobs.Reload(context.WithoutCancel(ctx)); err != nil {
						return nil, fmt.Errorf("change saved but schedules could not be refreshed: %w", err)
					}
				}
				return s.Store.GetJob(ctx, j.ID)
			},
		},
		{
			Name: "trigger_job", Description: "Trigger a job immediately by ID.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ ID string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if s.Jobs == nil {
					return nil, errors.New("job engine not configured")
				}
				if err := s.checkJobScope(ctx, p.ID); err != nil {
					return nil, err
				}
				return s.Jobs.Trigger(ctx, p.ID, "mcp")
			},
		},
		{
			Name: "cancel_job", Description: "Cancel a currently running job by ID.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ ID string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if s.Jobs == nil {
					return nil, errors.New("job engine not configured")
				}
				return map[string]bool{"canceled": s.Jobs.Cancel(p.ID)}, nil
			},
		},
		{
			Name: "get_job_run_log", Description: "Read captured log output for a specific job run ID.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "required": []string{"runId"}, "properties": map[string]any{
				"runId": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					RunID string `json:"runId"`
					ID    string `json:"id"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				runID := p.RunID
				if runID == "" {
					runID = p.ID
				}
				logText, live := "", false
				if s.Jobs != nil {
					logText, live = s.Jobs.LiveLog(runID)
				}
				if !live {
					var err error
					if logText, err = s.Store.GetJobRunLog(ctx, runID); err != nil {
						return nil, err
					}
				}
				return map[string]string{"runId": runID, "log": logText}, nil
			},
		},
		{
			Name: "delete_job", Description: "Cancel if running and delete a job by ID.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ ID string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if err := s.checkJobScope(ctx, p.ID); err != nil {
					return nil, err
				}
				if err := s.Store.DeleteJob(ctx, p.ID); err != nil {
					return nil, err
				}
				if s.Jobs != nil {
					s.Jobs.Cancel(p.ID)
					if err := s.Jobs.Reload(context.WithoutCancel(ctx)); err != nil {
						return nil, fmt.Errorf("change saved but schedules could not be refreshed: %w", err)
					}
				}
				return map[string]bool{"ok": true}, nil
			},
		},
		{
			Name: "update_job", Description: "Edit a job by ID: name, schedule, enabled and every spec field; the job keeps its ID. Send only what changes: an omitted name, schedule, enabled or spec keeps the job's current value, and a spec that is sent replaces the stored spec as a whole. Omit secret to keep the stored one; a job on a restic repository whose spec omits engine keeps its program (restic or rustic). Refused while the job runs if the spec, secret or credentials change.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id":                   map[string]any{"type": "string"},
				"name":                 map[string]any{"type": "string", "description": "Omit to keep the job's name"},
				"schedule":             map[string]any{"type": "string", "description": "5-field cron, or \"\" for manual only; omit to keep the job's schedule"},
				"enabled":              map[string]any{"type": "boolean", "description": "Omit to keep the job's current state"},
				"spec":                 map[string]any{"type": "object", "description": "The whole spec, replacing the stored one; omit to keep it"},
				"secret":               map[string]any{"type": "string"},
				"clearSecret":          map[string]any{"type": "boolean"},
				"repoCredentials":      map[string]any{"type": "object"},
				"clearRepoCredentials": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					ID                   string            `json:"id"`
					Name                 *string           `json:"name"`
					Schedule             *string           `json:"schedule"`
					Enabled              *bool             `json:"enabled"`
					Spec                 json.RawMessage   `json:"spec"`
					Secret               string            `json:"secret"`
					ClearSecret          bool              `json:"clearSecret"`
					RepoCredentials      map[string]string `json:"repoCredentials"`
					ClearRepoCredentials []string          `json:"clearRepoCredentials"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if s.Jobs == nil {
					return nil, errors.New("job engine not configured")
				}
				if err := s.checkJobScope(ctx, p.ID); err != nil {
					return nil, err
				}
				cur, err := s.Store.GetJob(ctx, p.ID)
				if err != nil {
					return nil, err
				}
				caller, _ := principalFrom(ctx)
				j, err := s.Jobs.UpdateJob(ctx, p.ID, jobs.JobChange{
					Name: p.Name, Schedule: p.Schedule, Enabled: p.Enabled, Spec: p.Spec,
					Secret: p.Secret, ClearSecret: p.ClearSecret,
					RepoCredentials: p.RepoCredentials, ClearRepoCredentials: p.ClearRepoCredentials,
					Admin: caller.Can("admin"), Actor: caller.Actor,
				})
				if err != nil {
					return nil, err
				}
				if before, after := jobs.MoveConsent(cur.Spec), jobs.MoveConsent(j.Spec); before != after {
					if after == "" {
						after = "withdrawn: runs no longer close the folder"
					}
					s.recordAudit(ctx, caller, "job.move_consent", j.Name, "ok", after)
				}
				return j, nil
			},
		},
		{
			Name: "set_job_program", Description: "Choose the program, rustic or restic, that a backup.restic, backup.verify or backup.watch job uses for its restic repository. The repository and its snapshots stay. Refused, with the reason, when the program cannot do that job.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"id", "program"}, "properties": map[string]any{
				"id":      map[string]any{"type": "string"},
				"program": map[string]any{"type": "string", "enum": []string{"rustic", "restic"}},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ ID, Program string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if s.Jobs == nil {
					return nil, errors.New("job engine not configured")
				}
				if err := s.checkJobScope(ctx, p.ID); err != nil {
					return nil, err
				}
				caller, _ := principalFrom(ctx)
				return s.Jobs.SetProgram(ctx, p.ID, p.Program, caller.Can("admin"), caller.Actor)
			},
		},
		{
			Name: "pause_job", Description: "Pause a job's schedule by ID (a run in progress continues).", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ ID string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if s.Jobs == nil {
					return nil, errors.New("job engine not configured")
				}
				if err := s.checkJobScope(ctx, p.ID); err != nil {
					return nil, err
				}
				return s.Jobs.SetEnabled(ctx, p.ID, false)
			},
		},
		{
			Name: "resume_job", Description: "Resume a paused job's schedule by ID.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ ID string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if s.Jobs == nil {
					return nil, errors.New("job engine not configured")
				}
				if err := s.checkJobScope(ctx, p.ID); err != nil {
					return nil, err
				}
				return s.Jobs.SetEnabled(ctx, p.ID, true)
			},
		},
		{
			Name: "list_job_runs", Description: "A job's own run history by job ID, newest first.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
				"id":    map[string]any{"type": "string"},
				"limit": map[string]any{"type": "integer"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					ID    string `json:"id"`
					Limit int    `json:"limit"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if _, err := s.Store.GetJob(ctx, p.ID); err != nil {
					return nil, err
				}
				if p.Limit <= 0 {
					p.Limit = 20
				}
				return s.Store.ListJobRuns(ctx, p.ID, p.Limit)
			},
		},
		{
			Name: "preview_schedule", Description: "Check a 5-field cron schedule and list its next run times (server time zone).", Scope: "read",
			InputSchema: map[string]any{"type": "object", "required": []string{"schedule"}, "properties": map[string]any{
				"schedule": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Schedule string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				times, err := jobs.NextRuns(p.Schedule, time.Now(), 3)
				if err != nil {
					return nil, err
				}
				out := []string{}
				for _, t := range times {
					out = append(out, t.Format(time.RFC3339))
				}
				return map[string]any{"next": out}, nil
			},
		},
		{
			Name: "set_backup_credentials", Description: "Store a backup repository's storage credentials (by variable name, e.g. AWS_ACCESS_KEY_ID) and, for restic, its password. Values are never returned.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"repo"}, "properties": map[string]any{
				"tool":        map[string]any{"type": "string", "enum": []string{"restic", "borg", "kopia", "pbs"}},
				"repo":        map[string]any{"type": "string"},
				"password":    map[string]any{"type": "string"},
				"credentials": map[string]any{"type": "object"},
				"clear":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					Tool        string            `json:"tool"`
					Repo        string            `json:"repo"`
					Password    string            `json:"password"`
					Credentials map[string]string `json:"credentials"`
					Clear       []string          `json:"clear"`
				}
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if p.Tool == "" {
					p.Tool = "restic"
				}
				p.Repo = strings.TrimSpace(p.Repo)
				if err := jobs.SetRepoCredentials(ctx, s.Store, p.Tool, p.Repo, p.Password, p.Credentials, p.Clear); err != nil {
					return nil, err
				}
				return jobs.RepoCredentialStatus(ctx, s.Store, p.Tool, p.Repo)
			},
		},
		{
			Name: "test_cloud_remote", Description: "Test a saved rclone cloud remote with a real rclone lsd call.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"name"}, "properties": map[string]any{
				"name": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Name string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				msg, err := s.Host.TestCloudRemote(ctx, p.Name)
				if err != nil {
					return map[string]any{"ok": false, "message": err.Error()}, nil
				}
				return map[string]any{"ok": true, "message": msg}, nil
			},
		},
		{
			Name: "import_cloud_remotes", Description: "Copy remotes made with `rclone config` (root's config) into Diskyard's rclone config. With no names, lists the ones that can be imported.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"names": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Names []string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				if len(p.Names) == 0 {
					return s.Host.ListImportableRemotes(ctx)
				}
				names, err := s.Host.ImportCloudRemotes(ctx, p.Names)
				if err != nil {
					return nil, err
				}
				return map[string]any{"imported": names}, nil
			},
		},

		// --- Observability & System ---
		{
			Name: "get_status", Description: "Get server status, services, and sync state.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				cfg, err := s.Store.GetConfig(ctx)
				if err != nil {
					return nil, err
				}
				shares, err := s.Store.ListShares(ctx)
				if err != nil {
					return nil, err
				}
				return s.Host.Status(ctx, cfg, shares)
			},
		},
		{
			Name: "list_clients", Description: "List active SMB and NFS connected clients.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.Host.ListClients(ctx)
			},
		},
		{
			Name: "list_alerts", Description: "Return the active system alerts (checked every minute in the background).", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.Store.ListAlerts(ctx, false)
			},
		},
		{
			Name: "get_metrics_history", Description: "Query SQLite downsampled CPU, memory, disk, and network metrics (1h, 24h, 7d, 30d).", Scope: "read",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"range": map[string]any{"type": "string", "enum": []string{"1h", "24h", "7d", "30d"}},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					Range string `json:"range"`
				}
				if len(args) > 0 {
					if err := json.Unmarshal(args, &p); err != nil {
						return nil, err
					}
				}
				if s.Metrics != nil {
					return s.Metrics.Query(ctx, p.Range)
				}
				return metrics.NewCollector(s.Store, s.Host, false).Query(ctx, p.Range)
			},
		},
		{
			Name: "list_audit", Description: "Query recent entries from the SQLite audit log.", Scope: "read",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"limit": map[string]any{"type": "integer"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct {
					Limit int `json:"limit"`
				}
				if len(args) > 0 {
					if err := json.Unmarshal(args, &p); err != nil {
						return nil, err
					}
				}
				return s.Store.ListAudit(ctx, p.Limit)
			},
		},
		{
			Name: "get_config", Description: "Get unified system configuration.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.Store.GetConfig(ctx)
			},
		},
		{
			Name: "update_config", Description: "Update unified system configuration (admin scope required).", Scope: "admin",
			InputSchema: map[string]any{"type": "object", "required": []string{"shareRoots"}, "properties": map[string]any{
				"shareRoots":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"shareHost":    map[string]any{"type": "string"},
				"publicUrl":    map[string]any{"type": "string"},
				"sambaMain":    map[string]any{"type": "string"},
				"sambaInclude": map[string]any{"type": "string"},
				"nfsExports":   map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				cur, err := s.Store.GetConfig(ctx)
				if err != nil {
					return nil, err
				}
				if cur.Declarative {
					return nil, errors.New("server is running in --declarative mode")
				}
				cfg := cur
				if err := json.Unmarshal(args, &cfg); err != nil {
					return nil, err
				}
				// Through the API, which checks it and signs people out
				// when the single sign-on rules change.
				return s.callAPI(ctx, http.MethodPut, "/api/v1/config", map[string]any{"config": cfg})
			},
		},
	}
}

func (s *Server) Handle(ctx context.Context, p auth.Principal, req rpcReq) rpcResp {
	switch req.Method {
	case "initialize":
		return rpcResp{JSONRPC: "2.0", ID: req.ID, Result: s.initializeResult(req.Params)}
	case "ping":
		return rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		allowed := make([]toolDef, 0)
		for _, t := range s.tools() {
			if p.Can(t.Scope) {
				allowed = append(allowed, t)
			}
		}
		return rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": allowed}}
	case "tools/call":
		var callParams struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &callParams); err != nil {
			return rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: err.Error()}}
		}
		for _, t := range s.tools() {
			if t.Name != callParams.Name {
				continue
			}
			if !p.Can(t.Scope) {
				s.recordAudit(ctx, p, "mcp."+t.Name, "", "denied", "missing scope: "+t.Scope)
				return rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32003, Message: "missing scope: " + t.Scope}}
			}
			val, err := t.Call(withPrincipal(ctx, p), callParams.Arguments)
			if err != nil {
				if t.Scope != "read" {
					s.recordAudit(ctx, p, "mcp."+t.Name, "", "error", err.Error())
				}
				return rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": err.Error()}},
				}}
			}
			if t.Scope != "read" {
				s.recordAudit(ctx, p, "mcp."+t.Name, "", "ok", "")
			}
			pretty, _ := json.MarshalIndent(val, "", "  ")
			return rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": string(pretty)}},
			}}
		}
		return rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "unknown tool: " + callParams.Name}}
	default:
		return rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "method not found: " + req.Method}}
	}
}

func (s *Server) recordAudit(ctx context.Context, p auth.Principal, action, target, outcome, detail string) {
	if s.Store == nil {
		return
	}
	_ = s.Store.AppendAudit(ctx, domain.AuditEntry{
		Actor:   p.Actor,
		Role:    p.Role,
		Action:  action,
		Target:  target,
		Outcome: outcome,
		Detail:  detail,
	})
}

func (s *Server) ToolNames() []string {
	list := s.tools()
	out := make([]string, len(list))
	for i, t := range list {
		out[i] = fmt.Sprintf("%s (%s)", t.Name, t.Scope)
	}
	return out
}
