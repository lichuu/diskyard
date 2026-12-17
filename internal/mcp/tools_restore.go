package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// engineArg names the program that reads a repository.
var engineArg = map[string]any{"type": "string", "enum": []string{"restic", "rustic"}, "description": "Program that reads the backup; default: the backup job's own"}

// backupRestoreTools browse a backup job's snapshots and restore from them
// through the API's own routes, so an MCP client gets the same checks,
// admin-only scope, background run and audit entry as the web console.
func (s *Server) backupRestoreTools() []toolDef {
	bln := map[string]any{"type": "boolean"}
	return []toolDef{
		{
			Name: "list_job_backups", Description: "List the snapshots in a restic backup job's repository, newest first.", Scope: "admin",
			InputSchema: obj([]string{"jobId"}, map[string]any{"jobId": str, "engine": engineArg}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					JobID  string `json:"jobId"`
					Engine string `json:"engine"`
				}](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodGet, "/api/v1/jobs/"+esc(p.JobID)+"/backups"+engineQuery("?", p.Engine), nil)
			},
		},
		{
			Name: "list_backup_files", Description: "List one folder inside a backup snapshot (absolute path as backed up; default /).", Scope: "admin",
			InputSchema: obj([]string{"jobId", "snapshotId"}, map[string]any{"jobId": str, "snapshotId": str, "path": str, "engine": engineArg}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					JobID      string `json:"jobId"`
					SnapshotID string `json:"snapshotId"`
					Path       string `json:"path"`
					Engine     string `json:"engine"`
				}](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodGet, "/api/v1/jobs/"+esc(p.JobID)+"/backups/"+esc(p.SnapshotID)+"/files?path="+url.QueryEscape(p.Path)+engineQuery("&", p.Engine), nil)
			},
		},
		{
			Name: "restore_backup",
			Description: "Restore a file, folder or whole snapshot from a restic backup job, in the background (follow it with get_job_runs / the run log). " +
				"By default it goes into a new folder beside the original and overwrites nothing; targetDir picks another folder. " +
				"inPlace writes over the original (the current version is kept beside it) and is refused unless confirmOverwrite is true.",
			Scope: "admin",
			InputSchema: obj([]string{"jobId", "snapshotId"}, map[string]any{
				"jobId": str, "snapshotId": str, "path": str, "targetDir": str, "inPlace": bln, "confirmOverwrite": bln, "engine": engineArg,
			}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					JobID            string `json:"jobId"`
					SnapshotID       string `json:"snapshotId"`
					Path             string `json:"path"`
					TargetDir        string `json:"targetDir"`
					InPlace          bool   `json:"inPlace"`
					ConfirmOverwrite bool   `json:"confirmOverwrite"`
					Engine           string `json:"engine"`
				}](args)
				if err != nil {
					return nil, err
				}
				body := map[string]any{
					"path": p.Path, "targetDir": p.TargetDir, "inPlace": p.InPlace, "confirmOverwrite": p.ConfirmOverwrite,
				}
				if p.Engine != "" {
					body["engine"] = p.Engine
				}
				return s.callAPI(ctx, http.MethodPost, "/api/v1/jobs/"+esc(p.JobID)+"/backups/"+esc(p.SnapshotID)+"/restore", body)
			},
		},
	}
}

// engineQuery is the engine query parameter, or nothing for the default.
func engineQuery(sep, engine string) string {
	if engine == "" {
		return ""
	}
	return sep + "engine=" + url.QueryEscape(engine)
}
