package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/auth"
	"diskyard/internal/domain"

	"github.com/robfig/cron/v3"
)

// The tools in this file bring back V1's MCP tools that V2 lacked. Where the
// logic lives in an HTTP route, the tool calls that route in-process as the
// caller (Server.API), so the scope check, validation, confirmations and
// audit entry are the route's own.

type principalCtxKey struct{}

func withPrincipal(ctx context.Context, p auth.Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

func principalFrom(ctx context.Context) (auth.Principal, bool) {
	p, ok := ctx.Value(principalCtxKey{}).(auth.Principal)
	return p, ok
}

func (s *Server) tools() []toolDef {
	base := s.baseTools()
	return append(append(append(base, s.v1Tools(base)...), s.backupRestoreTools()...), s.placementRuleTools()...)
}

// callAPI performs one API request in-process as the calling principal and
// returns the decoded JSON reply.
func (s *Server) callAPI(ctx context.Context, method, path string, body any) (any, error) {
	if s.API == nil {
		return nil, errors.New("this tool needs the diskyard API, which this MCP server was started without")
	}
	p, ok := principalFrom(ctx)
	if !ok {
		return nil, errors.New("no caller identity")
	}
	var rd *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.API(p).ServeHTTP(rec, req)
	raw := rec.Body.Bytes()
	if rec.Code >= 400 {
		var problem struct {
			Detail string `json:"detail"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		msg := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &problem) == nil && problem.Detail != "" {
			msg = problem.Detail
			if len(problem.Errors) > 0 && problem.Errors[0].Message != "" {
				msg += ": " + problem.Errors[0].Message
			}
		}
		return nil, fmt.Errorf("%s (HTTP %d)", msg, rec.Code)
	}
	var out any
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func withDisconnect(props map[string]any) map[string]any {
	out := make(map[string]any, len(props)+1)
	for k, v := range props {
		out[k] = v
	}
	out["disconnect"] = map[string]any{"type": "boolean"}
	return out
}

// disconnectIfAsked closes a share's SMB sessions when the tool arguments
// carry disconnect: true, as V1's update and delete tools did.
func (s *Server) disconnectIfAsked(ctx context.Context, args json.RawMessage, share string) error {
	var p struct {
		Disconnect bool `json:"disconnect"`
	}
	_ = json.Unmarshal(args, &p)
	if !p.Disconnect {
		return nil
	}
	if err := s.Host.DisconnectShareClients(ctx, share); err != nil {
		return fmt.Errorf("saved, but closing the share's connections failed: %w", err)
	}
	return nil
}

func obj(required []string, props map[string]any) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

var (
	str  = map[string]any{"type": "string"}
	intg = map[string]any{"type": "integer"}
)

func decode[T any](args json.RawMessage) (T, error) {
	var v T
	if len(args) == 0 {
		return v, nil
	}
	err := json.Unmarshal(args, &v)
	return v, err
}

func esc(s string) string { return url.PathEscape(s) }

// poolJobs returns the maintenance jobs that work on pool.
func (s *Server) poolJobs(ctx context.Context, pool string) ([]domain.Job, error) {
	all, err := s.Store.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	var out []domain.Job
	for _, j := range all {
		if !strings.HasPrefix(j.Kind, "maint.") {
			continue
		}
		var spec struct {
			Pool string `json:"pool"`
		}
		_ = json.Unmarshal(j.Spec, &spec)
		if spec.Pool == "" && j.Kind == "maint.snapraid.sync" {
			spec.Pool = "snapraid"
		}
		if spec.Pool == pool {
			out = append(out, j)
		}
	}
	return out, nil
}

func (s *Server) poolRuns(ctx context.Context, pool string, limit int) ([]domain.JobRun, error) {
	jobs, err := s.poolJobs(ctx, pool)
	if err != nil {
		return nil, err
	}
	runs := []domain.JobRun{}
	for _, j := range jobs {
		rs, err := s.Store.ListJobRuns(ctx, j.ID, limit)
		if err != nil {
			return nil, err
		}
		runs = append(runs, rs...)
	}
	slices.SortFunc(runs, func(a, b domain.JobRun) int { return strings.Compare(b.StartedAt, a.StartedAt) })
	if len(runs) > limit {
		runs = runs[:limit]
	}
	return runs, nil
}

func (s *Server) v1Tools(base []toolDef) []toolDef {
	tools := []toolDef{
		{
			Name: "get_share", Description: "Get one share by name.", Scope: "read",
			InputSchema: obj([]string{"name"}, map[string]any{"name": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct{ Name string }](args)
				if err != nil {
					return nil, err
				}
				return s.Store.GetShare(ctx, p.Name)
			},
		},
		{
			Name: "get_share_clients", Description: "List who has one share open over SMB or NFS.", Scope: "read",
			InputSchema: obj([]string{"name"}, map[string]any{"name": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct{ Name string }](args)
				if err != nil {
					return nil, err
				}
				sh, err := s.Store.GetShare(ctx, p.Name)
				if err != nil {
					return nil, fmt.Errorf("share %q: %w", p.Name, err)
				}
				all, err := s.Host.ListClients(ctx)
				if err != nil {
					return nil, err
				}
				out := []domain.ConnectedClient{}
				for _, c := range all {
					if strings.EqualFold(c.Share, sh.Name) {
						out = append(out, c)
					}
				}
				return out, nil
			},
		},
		{
			Name: "set_share_limit", Description: "Make the share's folder a ZFS dataset or Btrfs subvolume if needed and set its size limit in GiB (0 removes it).", Scope: "shares:write",
			InputSchema: obj([]string{"name", "quotaGb"}, map[string]any{"name": str, "quotaGb": intg, "backend": map[string]any{"type": "string", "enum": []string{"", "zfs", "btrfs"}}}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					Name    string `json:"name"`
					QuotaGB int    `json:"quotaGb"`
					Backend string `json:"backend"`
				}](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodPost, "/api/v1/shares/"+esc(p.Name)+"/quota", map[string]any{"quotaGb": p.QuotaGB, "backend": p.Backend})
			},
		},
		{
			Name: "list_share_history", Description: "List earlier versions of a share's settings, newest first (also for a deleted share).", Scope: "read",
			InputSchema: obj([]string{"name"}, map[string]any{"name": str, "limit": intg}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					Name  string `json:"name"`
					Limit int    `json:"limit"`
				}](args)
				if err != nil {
					return nil, err
				}
				path := "/api/v1/shares/" + esc(p.Name) + "/history"
				if p.Limit > 0 {
					path += "?limit=" + strconv.Itoa(p.Limit)
				}
				return s.callAPI(ctx, http.MethodGet, path, nil)
			},
		},
		{
			Name: "rollback_share", Description: "Restore a share to an earlier version from list_share_history (recreates a deleted share) and apply it.", Scope: "shares:write",
			InputSchema: obj([]string{"name", "id"}, map[string]any{"name": str, "id": intg}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					Name string `json:"name"`
					ID   int64  `json:"id"`
				}](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodPost, fmt.Sprintf("/api/v1/shares/%s/history/%d/rollback", esc(p.Name), p.ID), nil)
			},
		},
		{
			Name: "link_user", Description: "Link a share user to a sign-in email, so that person can change their own share password.", Scope: "users:write",
			InputSchema: obj([]string{"name", "email"}, map[string]any{"name": str, "email": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct{ Name, Email string }](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodPut, "/api/v1/users/"+esc(p.Name)+"/link", map[string]string{"email": p.Email})
			},
		},
		{
			Name: "unlink_user", Description: "Remove a share user's sign-in email link.", Scope: "users:write",
			InputSchema: obj([]string{"name"}, map[string]any{"name": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct{ Name string }](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodDelete, "/api/v1/users/"+esc(p.Name)+"/link", nil)
			},
		},
		{
			Name: "list_snapshot_files", Description: "List a folder inside one of a share's snapshots (path is relative to the share; empty is its top).", Scope: "read",
			InputSchema: obj([]string{"share", "snapshot"}, map[string]any{"share": str, "snapshot": str, "path": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct{ Share, Snapshot, Path string }](args)
				if err != nil {
					return nil, err
				}
				path := "/api/v1/shares/" + esc(p.Share) + "/snapshots/" + esc(p.Snapshot) + "/files"
				if p.Path != "" {
					path += "?path=" + url.QueryEscape(p.Path)
				}
				return s.callAPI(ctx, http.MethodGet, path, nil)
			},
		},
		{
			Name: "restore_from_snapshot", Description: "Restore a file or folder from a share's snapshot beside the current one; never overwrites anything.", Scope: "shares:write",
			InputSchema: obj([]string{"share", "snapshot", "path"}, map[string]any{"share": str, "snapshot": str, "path": str, "targetDir": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					Share     string `json:"share"`
					Snapshot  string `json:"snapshot"`
					Path      string `json:"path"`
					TargetDir string `json:"targetDir"`
				}](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodPost, "/api/v1/shares/"+esc(p.Share)+"/snapshots/"+esc(p.Snapshot)+"/restore",
					map[string]string{"path": p.Path, "targetDir": p.TargetDir})
			},
		},
		{
			Name: "test_backup_ssh", Description: "Test an SSH pull-backup source: connect and check the remote path can be read.", Scope: "jobs:run",
			InputSchema: obj([]string{"sshHost", "remotePath"}, map[string]any{"sshHost": str, "port": intg, "remotePath": str, "privateKeyPem": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					SSHHost       string `json:"sshHost"`
					Port          int    `json:"port"`
					RemotePath    string `json:"remotePath"`
					PrivateKeyPEM string `json:"privateKeyPem"`
				}](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodPost, "/api/v1/backups/ssh/test", p)
			},
		},
		{
			Name: "preview_schedule", Description: "List the next run times of a cron schedule (minute hour day-of-month month day-of-week, or @daily etc.).", Scope: "read",
			InputSchema: obj([]string{"schedule"}, map[string]any{"schedule": str, "count": intg}),
			Call: func(_ context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					Schedule string `json:"schedule"`
					Count    int    `json:"count"`
				}](args)
				if err != nil {
					return nil, err
				}
				return previewSchedule(p.Schedule, p.Count, time.Now())
			},
		},
		{
			Name: "get_pool_history", Description: "List the latest scrub, check and sync runs of a pool, newest first.", Scope: "read",
			InputSchema: obj([]string{"pool"}, map[string]any{"pool": str, "limit": intg}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					Pool  string `json:"pool"`
					Limit int    `json:"limit"`
				}](args)
				if err != nil {
					return nil, err
				}
				if p.Limit <= 0 || p.Limit > 200 {
					p.Limit = 50
				}
				return s.poolRuns(ctx, p.Pool, p.Limit)
			},
		},
		{
			Name: "get_pool_log", Description: "Read the log of a pool's latest scrub, check or sync run.", Scope: "read",
			InputSchema: obj([]string{"pool"}, map[string]any{"pool": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct{ Pool string }](args)
				if err != nil {
					return nil, err
				}
				runs, err := s.poolRuns(ctx, p.Pool, 1)
				if err != nil {
					return nil, err
				}
				if len(runs) == 0 {
					return nil, fmt.Errorf("pool %q has no maintenance runs", p.Pool)
				}
				text, err := s.Store.GetJobRunLog(ctx, runs[0].ID)
				if err != nil {
					return nil, err
				}
				return map[string]any{"run": runs[0], "log": text}, nil
			},
		},
		{
			Name: "export_config", Description: "Export the configuration backup bundle (shares, jobs, alert routes, remote folders, settings; no raw secrets).", Scope: "admin", InputSchema: obj(nil, map[string]any{}),
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.callAPI(ctx, http.MethodGet, "/api/v1/config/export", nil)
			},
		},
		{
			Name: "get_recovery_readiness", Description: "Summarize pool health, configuration backup and each share's recovery readiness.", Scope: "read", InputSchema: obj(nil, map[string]any{}),
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.callAPI(ctx, http.MethodGet, "/api/v1/recovery/readiness", nil)
			},
		},
	}
	// V1 called it get_folder_permissions.
	for _, t := range base {
		if t.Name == "get_folder_perms" {
			alias := t
			alias.Name = "get_folder_permissions"
			alias.Description = "Same as get_folder_perms (V1 name)."
			tools = append(tools, alias)
		}
	}
	return tools
}

// previewSchedule lists the next count (default 5, at most 50) run times of
// a standard cron expression, as the job engine parses it.
func previewSchedule(expr string, count int, from time.Time) (map[string]any, error) {
	expr = strings.TrimSpace(expr)
	sched, err := cron.ParseStandard(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid schedule %q: %w", expr, err)
	}
	if count <= 0 {
		count = 5
	}
	if count > 50 {
		count = 50
	}
	runs := make([]string, 0, count)
	t := from
	for range count {
		t = sched.Next(t)
		if t.IsZero() {
			break
		}
		runs = append(runs, t.Format(time.RFC3339))
	}
	return map[string]any{"schedule": expr, "next": runs}, nil
}
