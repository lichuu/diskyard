package web_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Commands before and after a backup, and LVM snapshot sources, run as root:
// only an admin sets or changes them, through the API and MCP alike. A key
// that may run jobs can still edit the rest of such a job.
func TestOnlyAdminsSetBackupCommandsAndLVMSources(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	code, jobsKey := createKey(t, h, admin, "jobs", "read", "jobs:run")
	if code != http.StatusOK {
		t.Fatalf("jobs key: %d", code)
	}
	createAccount(t, h, admin, "auditor", "viewer", "auditor-pass-123")
	viewer := signIn(t, h, "auditor", "auditor-pass-123")

	hooked := map[string]any{
		"name": "VMs", "kind": "backup.restic", "enabled": true,
		"spec": map[string]any{
			"repo": "/srv/backups/repo", "paths": []string{"/srv/media"}, "keepDaily": 7,
			"before":       [][]string{{"/usr/bin/systemctl", "stop", "app.service"}},
			"lvmSnapshots": []map[string]string{{"volume": "vg0/vm-101"}},
		},
	}
	for who, r := range map[string]*http.Response{
		"jobs key": doJSON(h, http.MethodPost, "/api/v1/jobs", hooked, nil, jobsKey).Result(),
		"viewer":   doJSON(h, http.MethodPost, "/api/v1/jobs", hooked, viewer, "").Result(),
	} {
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s created a job with commands: %d", who, r.StatusCode)
		}
	}
	mcpCreate := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "create_job", "arguments": hooked}}
	if r := doJSON(h, http.MethodPost, "/api/v1/mcp", mcpCreate, nil, jobsKey); !strings.Contains(r.Body.String(), "only an admin") {
		t.Fatalf("MCP create_job with commands by a jobs key: %d %s", r.Code, r.Body.String())
	}

	rec := doJSON(h, http.MethodPost, "/api/v1/jobs", hooked, admin, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin create: %d %s", rec.Code, rec.Body.String())
	}
	var j struct {
		ID   string          `json:"id"`
		Spec json.RawMessage `json:"spec"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &j)
	var spec map[string]any
	_ = json.Unmarshal(j.Spec, &spec)

	// The jobs key edits the retention, sending the commands back as they are.
	spec["keepDaily"] = 14
	keep := map[string]any{"name": "VMs", "spec": spec}
	if r := doJSON(h, http.MethodPut, "/api/v1/jobs/"+j.ID, keep, nil, jobsKey); r.Code != http.StatusOK {
		t.Fatalf("jobs key edit keeping the commands: %d %s", r.Code, r.Body.String())
	}
	// ...but cannot change them, over the API or MCP.
	spec["before"] = [][]string{{"/bin/sh", "-c", "id > /tmp/pwned"}}
	if r := doJSON(h, http.MethodPut, "/api/v1/jobs/"+j.ID, keep, nil, jobsKey); r.Code != http.StatusForbidden {
		t.Fatalf("jobs key changed a command: %d %s", r.Code, r.Body.String())
	}
	mcpUpdate := map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "update_job", "arguments": map[string]any{"id": j.ID, "name": "VMs", "spec": spec}}}
	if r := doJSON(h, http.MethodPost, "/api/v1/mcp", mcpUpdate, nil, jobsKey); !strings.Contains(r.Body.String(), "only an admin") {
		t.Fatalf("MCP update_job changing a command by a jobs key: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/jobs/"+j.ID, keep, viewer, ""); r.Code != http.StatusForbidden {
		t.Fatalf("viewer edit: %d", r.Code)
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/jobs/"+j.ID, keep, admin, ""); r.Code != http.StatusOK {
		t.Fatalf("admin change: %d %s", r.Code, r.Body.String())
	}
}
