package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
)

// The MCP job tools ask for what the API asks for: a scheduled folder move
// needs storage:write as well as jobs:run, to be created, run, edited,
// paused, resumed or deleted.
func TestPlacementMoveJobToolsNeedStorageWrite(t *testing.T) {
	srv, st, _, _, _ := newTestMCPServer(t)
	ctx := context.Background()
	d, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "to_secondary",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobsOnly := auth.Principal{Actor: "key:jobs", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "jobs:run"}}
	mover := auth.Principal{Actor: "key:mover", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "jobs:run", "storage:write"}}
	refused := func(resp rpcResponse) bool {
		return resp.Result.IsError && len(resp.Result.Content) > 0 && strings.Contains(resp.Result.Content[0].Text, "storage:write")
	}

	args := map[string]any{"name": "Move imports", "kind": "placement.move", "schedule": "0 3 * * *", "spec": map[string]any{"ruleId": d.ID}}
	if resp := callToolHTTP(t, srv, jobsOnly, "create_job", args); !refused(resp) {
		t.Fatalf("create_job without storage:write: %+v", resp)
	}
	resp := callToolHTTP(t, srv, mover, "create_job", args)
	if resp.Error != nil || resp.Result.IsError {
		t.Fatalf("create_job: %+v", resp)
	}
	var job domain.Job
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &job); err != nil || job.ID == "" {
		t.Fatalf("created job: %v %s", err, resp.Result.Content[0].Text)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"trigger_job", map[string]any{"id": job.ID}},
		{"pause_job", map[string]any{"id": job.ID}},
		{"resume_job", map[string]any{"id": job.ID}},
		{"update_job", map[string]any{"id": job.ID, "name": "Move imports", "spec": map[string]any{"ruleId": d.ID}}},
		{"delete_job", map[string]any{"id": job.ID}},
	} {
		if resp := callToolHTTP(t, srv, jobsOnly, c.tool, c.args); !refused(resp) {
			t.Fatalf("%s without storage:write: %+v", c.tool, resp)
		}
	}
	if resp := callToolHTTP(t, srv, mover, "delete_job", map[string]any{"id": job.ID}); resp.Error != nil || resp.Result.IsError {
		t.Fatalf("delete_job: %+v", resp)
	}
}

// Through MCP too, consent to close the folder is recorded in the caller's
// name and audited, and a caller without storage:write cannot give it.
func TestPlacementMoveJobConsentThroughMCP(t *testing.T) {
	srv, st, _, _, _ := newTestMCPServer(t)
	ctx := context.Background()
	d, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "to_secondary",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobsOnly := auth.Principal{Actor: "key:jobs", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "jobs:run"}}
	mover := auth.Principal{Actor: "key:mover", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "jobs:run", "storage:write"}}
	spec := map[string]any{"ruleId": d.ID, "closeFolder": true, "stopNfsV3": true, "consentBy": "someone else"}
	args := map[string]any{"name": "Move imports", "kind": "placement.move", "schedule": "0 3 * * *", "spec": spec}
	if resp := callToolHTTP(t, srv, jobsOnly, "create_job", args); !resp.Result.IsError {
		t.Fatalf("consent without storage:write: %+v", resp)
	}
	resp := callToolHTTP(t, srv, mover, "create_job", args)
	if resp.Error != nil || resp.Result.IsError {
		t.Fatalf("create_job: %+v", resp)
	}
	var job domain.Job
	_ = json.Unmarshal([]byte(resp.Result.Content[0].Text), &job)
	var got struct{ ConsentBy, ConsentAt string }
	_ = json.Unmarshal(job.Spec, &got)
	if got.ConsentBy != "key:mover" || got.ConsentAt == "" {
		t.Fatalf("consent recorded as %s", job.Spec)
	}
	entries, _ := st.ListAudit(ctx, 50)
	found := false
	for _, e := range entries {
		found = found || (e.Action == "job.move_consent" && e.Actor == "key:mover" && strings.Contains(e.Detail, "stop NFSv3 exports: yes"))
	}
	if !found {
		t.Fatalf("no consent in the audit log: %+v", entries)
	}
}
