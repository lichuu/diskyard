package mcp_test

import (
	"context"
	"encoding/json"
	"testing"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
)

// update_job changes only what it is given: an edit without a schedule
// keeps it, "" clears it, and an omitted name or enabled keeps theirs.
func TestUpdateJobKeepsWhatItLeavesOut(t *testing.T) {
	srv, st, _, _, _ := newTestMCPServer(t)
	ctx := context.Background()
	job := domain.Job{ID: "night", Name: "Nightly", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: false,
		Spec: json.RawMessage(`{"paths":["/srv/media"],"repo":"local","keepDaily":7}`)}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	admin := auth.Principal{Actor: "key:admin", Role: "admin", AuthMethod: "apikey", Scopes: []string{"admin"}}
	update := func(args map[string]any) domain.Job {
		t.Helper()
		args["id"] = job.ID
		resp := callToolHTTP(t, srv, admin, "update_job", args)
		if resp.Error != nil || resp.Result.IsError {
			t.Fatalf("update_job %v: %+v", args, resp)
		}
		var j domain.Job
		if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	j := update(map[string]any{"name": "Nightly B", "spec": map[string]any{"paths": []string{"/srv/media"}, "repo": "local", "keepDaily": 9}})
	if j.Name != "Nightly B" || j.Schedule != "0 2 * * *" || j.Enabled {
		t.Fatalf("name and spec only: %+v", j)
	}
	j = update(map[string]any{"schedule": "@weekly"})
	if j.Name != "Nightly B" || j.Schedule != "@weekly" || j.Enabled || string(j.Spec) == string(job.Spec) {
		t.Fatalf("schedule only: %+v %s", j, j.Spec)
	}
	if resp := callToolHTTP(t, srv, admin, "update_job", map[string]any{"id": job.ID, "schedule": "61 * * * *"}); !resp.Result.IsError {
		t.Fatalf("bad schedule accepted: %+v", resp)
	}
	j = update(map[string]any{"schedule": ""})
	if j.Name != "Nightly B" || j.Schedule != "" || j.Enabled {
		t.Fatalf("cleared schedule: %+v", j)
	}
}
