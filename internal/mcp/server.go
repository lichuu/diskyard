package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// Server implements Model Context Protocol (JSON-RPC 2.0) over both stdio
// (`diskyard mcp`) and HTTP (`POST /api/v1/mcp`) with full capability-scoped parity.
type Server struct {
	Store   *store.Store
	Host    driver.Host
	Jobs    *jobs.Engine
	Alerts  *alerts.Engine
	Version string
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id,omitempty"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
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

func (s *Server) tools() []toolDef {
	empty := map[string]any{"type": "object", "properties": map[string]any{}}
	return []toolDef{
		{
			Name: "get_status", Description: "Get server status, services, and sync state.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				cfg, _ := s.Store.GetConfig(ctx)
				shares, _ := s.Store.ListShares(ctx)
				return s.Host.Status(ctx, cfg, shares)
			},
		},
		{
			Name: "list_shares", Description: "List all configured SMB and NFS shares.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) { return s.Store.ListShares(ctx) },
		},
		{
			Name: "create_share", Description: "Create and apply a new SMB/NFS share.", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"name", "path"}, "properties": map[string]any{
				"name": map[string]any{"type": "string"}, "path": map[string]any{"type": "string"}, "comment": map[string]any{"type": "string"},
				"smb": map[string]any{"type": "object"}, "nfs": map[string]any{"type": "object"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var sh domain.Share
				if err := json.Unmarshal(args, &sh); err != nil {
					return nil, err
				}
				if !sh.SMB.Enabled && !sh.NFS.Enabled {
					sh.SMB = domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}
				}
				if err := sh.Validate(); err != nil {
					return nil, err
				}
				cfg, _ := s.Store.GetConfig(ctx)
				cur, _ := s.Store.ListShares(ctx)
				if _, err := s.Host.ApplyShares(ctx, cfg, append(cur, sh)); err != nil {
					return nil, err
				}
				return s.Store.UpsertShare(ctx, sh, nil)
			},
		},
		{
			Name: "list_users", Description: "List Samba share users.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) { return s.Host.ListUsers(ctx) },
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
			Name: "inspect_storage", Description: "Inspect physical disks, SMART health, and ZFS/Btrfs/mdadm/LVM pools.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) { return s.Host.InspectStorage(ctx) },
		},
		{
			Name: "plan_storage_op", Description: "Generate a dry-run StoragePlan for create_pool, add_disk, replace_disk, wipe_disk, or scrub_pool.", Scope: "storage:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"action", "kind"}, "properties": map[string]any{
				"action": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string"},
				"pool": map[string]any{"type": "string"}, "layout": map[string]any{"type": "string"},
				"targetMember": map[string]any{"type": "string"}, "devices": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var req domain.StorageOpRequest
				if err := json.Unmarshal(args, &req); err != nil {
					return nil, err
				}
				return s.Host.PlanStorageOp(ctx, req)
			},
		},
		{
			Name: "list_jobs", Description: "List all unified protection and maintenance jobs.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) { return s.Store.ListJobs(ctx) },
		},
		{
			Name: "trigger_job", Description: "Trigger a job immediately by ID.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "string"}}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ ID string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				return s.Jobs.Trigger(ctx, p.ID, "mcp")
			},
		},
		{
			Name: "list_alerts", Description: "Evaluate and return active system alerts.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				if s.Alerts != nil {
					return s.Alerts.Evaluate(ctx)
				}
				return s.Store.ListAlerts(ctx, false)
			},
		},
		{
			Name: "list_clients", Description: "List active SMB and NFS connected clients.", Scope: "read", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) { return s.Host.ListClients(ctx) },
		},
		{
			Name: "disconnect_share_clients", Description: "Disconnect active SMB clients on a share.", Scope: "shares:write",
			InputSchema: map[string]any{"type": "object", "required": []string{"share"}, "properties": map[string]any{"share": map[string]any{"type": "string"}}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Share string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				return map[string]bool{"ok": true}, s.Host.DisconnectShareClients(ctx, p.Share)
			},
		},
		{
			Name: "preview_import_shares", Description: "Inspect hand-written shares in smb.conf and /etc/exports available to import.", Scope: "shares:write", InputSchema: empty,
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				cfg, _ := s.Store.GetConfig(ctx)
				cur, _ := s.Store.ListShares(ctx)
				return s.Host.InspectImportableShares(ctx, cfg, cur)
			},
		},
		{
			Name: "create_snapshot", Description: "Take an immediate ZFS/Btrfs snapshot of a share.", Scope: "jobs:run",
			InputSchema: map[string]any{"type": "object", "required": []string{"share", "name"}, "properties": map[string]any{
				"share": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"},
			}},
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				var p struct{ Share, Name string }
				if err := json.Unmarshal(args, &p); err != nil {
					return nil, err
				}
				sh, err := s.Store.GetShare(ctx, p.Share)
				if err != nil {
					return nil, err
				}
				return s.Host.CreateSnapshot(ctx, sh.Name, sh.Path, p.Name)
			},
		},
	}
}

func (s *Server) Handle(ctx context.Context, p auth.Principal, req rpcReq) rpcResp {
	switch req.Method {
	case "initialize":
		return rpcResp{
			JSONRPC: "2.0", ID: req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "diskyard", "version": s.Version},
			},
		}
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
				return rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32003, Message: "missing scope: " + t.Scope}}
			}
			val, err := t.Call(ctx, callParams.Arguments)
			if err != nil {
				return rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": err.Error()}},
				}}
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

// ServeHTTP handles POST /api/v1/mcp using the authenticated Principal from the bearer key.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	var req rpcReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid json-rpc request", http.StatusBadRequest)
		return
	}
	resp := s.Handle(r.Context(), p, req)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// ServeStdio runs MCP over stdin/stdout (`diskyard mcp [--allow-changes]`).
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer, allowChanges bool) error {
	scopes := []string{"read"}
	role := "viewer"
	if allowChanges {
		scopes = []string{"admin"}
		role = "admin"
	}
	p := auth.Principal{Actor: "mcp-stdio", Role: role, AuthMethod: "stdio", Scopes: scopes}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcReq
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResp{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		if req.ID == nil && req.Method == "notifications/initialized" {
			continue
		}
		if err := enc.Encode(s.Handle(ctx, p, req)); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (s *Server) ToolNames() []string {
	list := s.tools()
	out := make([]string, len(list))
	for i, t := range list {
		out[i] = fmt.Sprintf("%s (%s)", t.Name, t.Scope)
	}
	return out
}
