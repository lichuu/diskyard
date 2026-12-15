package mcp_test

import (
	"strings"
	"testing"

	"diskyard/internal/auth"
)

// create_job asks what the API asks: folders outside the share folders,
// backed up or declared as backed up by another tool, need an admin.
func TestCreateJobOutsideFoldersNeedAnAdmin(t *testing.T) {
	srv, _, _, _, _ := newTestMCPServer(t)
	jobsOnly := auth.Principal{Actor: "key:jobs", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "jobs:run"}}
	for i, spec := range []map[string]any{
		{"repo": "/mnt/r", "paths": []string{"/etc/pve"}},
		{"tool": "borg", "repo": "/mnt/b", "paths": []string{"/etc/pve"}},
	} {
		kind := "backup.restic"
		if i == 1 {
			kind = "backup.watch"
		}
		resp := callToolHTTP(t, srv, jobsOnly, "create_job", map[string]any{"name": kind, "kind": kind, "spec": spec})
		if !resp.Result.IsError || len(resp.Result.Content) == 0 || !strings.Contains(resp.Result.Content[0].Text, "only an admin") {
			t.Fatalf("%s outside the share folders: %+v", kind, resp)
		}
	}
	resp := callToolHTTP(t, srv, jobsOnly, "create_job", map[string]any{"name": "w", "kind": "backup.watch",
		"spec": map[string]any{"tool": "borg", "repo": "/mnt/b", "paths": []string{"/srv/media"}}})
	if resp.Error != nil || resp.Result.IsError {
		t.Fatalf("watch of a share folder: %+v", resp)
	}
}
