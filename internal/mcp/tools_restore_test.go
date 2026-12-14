package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
)

// The MCP restore tools reach the API's routes: admin only, refused in place
// without confirmation, and the restore runs as a run of the job.
func TestBackupRestoreTools(t *testing.T) {
	srv, st, _ := newAPIBackedMCP(t)
	ctx := context.Background()
	if err := st.PutSecret(ctx, "job:bk:secret", []byte("repo-pass")); err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(map[string]any{"repo": "/srv/backups/repo", "paths": []string{"/srv/documents"}, "secretName": "job:bk:secret"})
	if err := st.UpsertJob(ctx, domain.Job{ID: "bk", Name: "Docs", Kind: "backup.restic", Spec: spec}); err != nil {
		t.Fatal(err)
	}

	if out := mustTool(t, srv, adminKey, "list_job_backups", map[string]string{"jobId": "bk"}); !strings.Contains(out, "a1b2c3d4") || strings.Contains(out, "repo-pass") {
		t.Fatalf("list_job_backups: %s", out)
	}
	if out := mustTool(t, srv, adminKey, "list_backup_files", map[string]string{"jobId": "bk", "snapshotId": "a1b2c3d4", "path": "/srv/documents"}); !strings.Contains(out, "notes.txt") {
		t.Fatalf("list_backup_files: %s", out)
	}
	r := callToolHTTP(t, srv, adminKey, "restore_backup", map[string]any{"jobId": "bk", "snapshotId": "a1b2c3d4", "path": "/srv/documents/notes.txt", "inPlace": true})
	if !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "confirm") {
		t.Fatalf("unconfirmed in-place restore: %+v", r)
	}
	out := mustTool(t, srv, adminKey, "restore_backup", map[string]any{"jobId": "bk", "snapshotId": "a1b2c3d4", "path": "/srv/documents/notes.txt"})
	var started struct {
		Run       domain.JobRun `json:"run"`
		TargetDir string        `json:"targetDir"`
	}
	if err := json.Unmarshal([]byte(out), &started); err != nil || started.Run.Kind != domain.RunKindBackupRestore || started.TargetDir != "/srv/documents" {
		t.Fatalf("restore_backup: %s", out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		runs, _ := st.ListJobRuns(ctx, "bk", 10)
		if len(runs) == 1 && runs[0].Status == "ok" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restore did not finish: %+v", runs)
		}
		time.Sleep(20 * time.Millisecond)
	}

	operator := auth.Principal{Actor: "key:op", Role: "operator", AuthMethod: "apikey", Scopes: []string{"jobs:run"}}
	for _, name := range []string{"list_job_backups", "list_backup_files", "restore_backup"} {
		if r := callToolHTTP(t, srv, operator, name, map[string]any{"jobId": "bk", "snapshotId": "a1b2c3d4"}); r.Error == nil && !r.Result.IsError {
			t.Errorf("%s served to a non-admin: %+v", name, r)
		}
	}
}
