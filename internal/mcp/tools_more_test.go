package mcp_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/mcp"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

// newAPIBackedMCP builds the MCP server the way the web server and
// `diskyard mcp` do, so tools that wrap an HTTP route can reach it.
func newAPIBackedMCP(t *testing.T) (*mcp.Server, *store.Store, *driver.MockHost) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	host := driver.NewMock()
	ev := web.NewEventBroker()
	srv := web.NewServer(st, host, auth.NewManager(st), jobs.NewEngine(st, host, ev.Publish), alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, false), ev, "test", "mock", false)
	return srv.MCP, st, host
}

var (
	adminKey  = auth.Principal{Actor: "key:admin", Role: "admin", AuthMethod: "apikey", Scopes: []string{"admin"}}
	viewerKey = auth.Principal{Actor: "key:ro", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read"}}
)

func mustTool(t *testing.T, srv *mcp.Server, p auth.Principal, name string, args any) string {
	t.Helper()
	r := callToolHTTP(t, srv, p, name, args)
	if r.Error != nil || r.Result.IsError {
		t.Fatalf("%s: %+v", name, r)
	}
	return r.Result.Content[0].Text
}

func TestMoreToolsAreListedWithTheirHTTPScopes(t *testing.T) {
	srv, _, _ := newAPIBackedMCP(t)
	want := map[string]string{
		"get_share": "read", "get_share_clients": "read", "set_share_limit": "shares:write",
		"list_share_history": "read", "rollback_share": "shares:write",
		"link_user": "users:write", "unlink_user": "users:write",
		"list_snapshot_files": "read", "restore_from_snapshot": "shares:write",
		"test_backup_ssh": "jobs:run", "preview_schedule": "read",
		"get_pool_history": "read", "get_pool_log": "read",
		"export_config": "admin", "get_recovery_readiness": "read",
	}
	got := map[string]string{}
	for _, e := range srv.ToolNames() {
		name, scope, _ := strings.Cut(e, " (")
		got[name] = strings.TrimSuffix(scope, ")")
	}
	for name, scope := range want {
		if got[name] != scope {
			t.Errorf("tool %s scope = %q, want %q", name, got[name], scope)
		}
	}
	for name, scope := range want {
		if scope == "read" {
			continue
		}
		r := callToolHTTP(t, srv, viewerKey, name, map[string]any{})
		if r.Error == nil || r.Error.Code != -32003 {
			t.Errorf("viewer was not refused %s: %+v", name, r)
		}
	}
}

func TestMoreToolsWrapTheAPI(t *testing.T) {
	srv, st, _ := newAPIBackedMCP(t)
	ctx := context.Background()
	mustTool(t, srv, adminKey, "create_share", domain.Share{Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}})

	if out := mustTool(t, srv, adminKey, "get_share", map[string]string{"name": "media"}); !strings.Contains(out, `"/srv/media"`) {
		t.Fatalf("get_share: %s", out)
	}
	if out := mustTool(t, srv, adminKey, "get_share_clients", map[string]string{"name": "media"}); !strings.Contains(out, "192.0.2.42") {
		t.Fatalf("get_share_clients: %s", out)
	}
	mustTool(t, srv, adminKey, "set_share_limit", map[string]any{"name": "media", "quotaGb": 10})
	// The route's own audit entry is written, under the MCP caller.
	entries, err := st.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Action == "share.quota" && e.Actor == "key:admin" && e.Outcome == "ok" {
			found = true
		}
	}
	if !found {
		t.Fatalf("set_share_limit did not go through the quota route's audit: %+v", entries)
	}
	if r := callToolHTTP(t, srv, adminKey, "set_share_limit", map[string]any{"name": "nope", "quotaGb": 1}); !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "share not found") {
		t.Fatalf("set_share_limit on a missing share: %+v", r)
	}

	hist := mustTool(t, srv, adminKey, "list_share_history", map[string]any{"name": "media"})
	var h struct {
		Entries []struct {
			ID int64 `json:"id"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(hist), &h); err != nil || len(h.Entries) == 0 {
		t.Fatalf("list_share_history: %s %v", hist, err)
	}
	mustTool(t, srv, adminKey, "rollback_share", map[string]any{"name": "media", "id": h.Entries[0].ID})

	mustTool(t, srv, adminKey, "link_user", map[string]string{"name": "alice", "email": "alice@example.com"})
	if links, _ := st.ListUserLinks(ctx); links["alice"] != "alice@example.com" {
		t.Fatalf("link_user did not link: %v", links)
	}
	mustTool(t, srv, adminKey, "unlink_user", map[string]string{"name": "alice"})
	if links, _ := st.ListUserLinks(ctx); links["alice"] != "" {
		t.Fatalf("unlink_user did not unlink: %v", links)
	}

	mustTool(t, srv, adminKey, "list_snapshot_files", map[string]string{"share": "media", "snapshot": "manual_20260101-000000"})
	if out := mustTool(t, srv, adminKey, "restore_from_snapshot", map[string]string{"share": "media", "snapshot": "manual_20260101-000000", "path": "Films/a.mkv"}); !strings.Contains(out, "restoredPath") {
		t.Fatalf("restore_from_snapshot: %s", out)
	}
	if out := mustTool(t, srv, adminKey, "preview_schedule", map[string]any{"schedule": "30 2 * * 1,4", "count": 3}); strings.Count(out, "T02:30:00") != 3 {
		t.Fatalf("preview_schedule: %s", out)
	}
	if r := callToolHTTP(t, srv, adminKey, "preview_schedule", map[string]any{"schedule": "not cron"}); !r.Result.IsError {
		t.Fatalf("preview_schedule accepted a bad schedule: %+v", r)
	}
	if out := mustTool(t, srv, adminKey, "export_config", nil); !strings.Contains(out, "media") {
		t.Fatalf("export_config: %s", out)
	}
	mustTool(t, srv, adminKey, "get_recovery_readiness", nil)
	mustTool(t, srv, adminKey, "get_folder_perms", map[string]string{"path": "/srv/media"})

	// Pool history and log come from the pool's maintenance job runs.
	if err := st.UpsertJob(ctx, domain.Job{ID: "scrub-tank", Name: "Scrub tank", Kind: "maint.scrub", Enabled: true, Spec: json.RawMessage(`{"kind":"zfs","pool":"tank"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertJobRun(ctx, domain.JobRun{ID: "run-1", JobID: "scrub-tank", Kind: "maint.scrub", Trigger: "manual", Status: "succeeded", StartedAt: "2026-12-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if out := mustTool(t, srv, adminKey, "get_pool_history", map[string]string{"pool": "tank"}); !strings.Contains(out, "run-1") {
		t.Fatalf("get_pool_history: %s", out)
	}
	if out := mustTool(t, srv, adminKey, "get_pool_log", map[string]string{"pool": "tank"}); !strings.Contains(out, "run-1") {
		t.Fatalf("get_pool_log: %s", out)
	}
	if r := callToolHTTP(t, srv, adminKey, "get_pool_log", map[string]string{"pool": "other"}); !r.Result.IsError {
		t.Fatalf("get_pool_log for a pool with no runs: %+v", r)
	}
}

// A tool that wraps an HTTP route says so when the server has no API.
func TestV1WrapperWithoutAPIFailsClearly(t *testing.T) {
	srv, _, _, _, _ := newTestMCPServer(t)
	r := callToolHTTP(t, srv, adminKey, "export_config", nil)
	if !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "needs the diskyard API") {
		t.Fatalf("export_config without API: %+v", r)
	}
}

func TestUpdateAndDeleteShareDisconnectWhenAsked(t *testing.T) {
	srv, _, _ := newAPIBackedMCP(t)
	var sh domain.Share
	if err := json.Unmarshal([]byte(mustTool(t, srv, adminKey, "create_share", domain.Share{Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}})), &sh); err != nil {
		t.Fatal(err)
	}
	clients := func() string {
		return mustTool(t, srv, adminKey, "get_share_clients", map[string]string{"name": "media"})
	}

	sh.Comment = "Films"
	if err := json.Unmarshal([]byte(mustTool(t, srv, adminKey, "update_share", sh)), &sh); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(clients(), "192.0.2.42") {
		t.Fatal("update_share without disconnect closed the sessions")
	}
	args := map[string]any{"id": sh.ID, "name": sh.Name, "path": sh.Path, "revision": sh.Revision, "comment": "Movies", "smb": sh.SMB, "disconnect": true}
	if err := json.Unmarshal([]byte(mustTool(t, srv, adminKey, "update_share", args)), &sh); err != nil {
		t.Fatal(err)
	}
	if sh.Comment != "Movies" || strings.Contains(clients(), "192.0.2") {
		t.Fatalf("update_share with disconnect: comment=%q clients=%s", sh.Comment, clients())
	}

	// delete_share with disconnect: the share's sessions are closed afterwards.
	other, _, host := newAPIBackedMCP(t)
	if err := json.Unmarshal([]byte(mustTool(t, other, adminKey, "create_share", domain.Share{Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}})), &sh); err != nil {
		t.Fatal(err)
	}
	mustTool(t, other, adminKey, "delete_share", map[string]any{"id": sh.ID, "name": sh.Name, "revision": sh.Revision, "disconnect": true})
	list, err := host.ListClients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.Share == "media" {
			t.Fatalf("delete_share with disconnect left %+v connected", c)
		}
	}
}

func TestMCPShareChangesRequireExplicitAccessAndQuota(t *testing.T) {
	srv, st, _ := newAPIBackedMCP(t)
	for name, args := range map[string]map[string]any{
		"missing":    {},
		"disabled":   {"smb": map[string]any{"enabled": false, "access": "private"}},
		"misspelled": {"smb": map[string]any{"enabled": true, "access": "public", "hostAllow": []string{"192.0.2.1"}}},
	} {
		args["name"], args["path"] = name, "/srv/media"
		if r := callToolHTTP(t, srv, adminKey, "create_share", args); !r.Result.IsError {
			t.Errorf("accepted %s access settings", name)
		}
	}
	if shares, err := st.ListShares(t.Context()); err != nil || len(shares) != 0 {
		t.Errorf("unexpected shares after invalid requests: %d, err %v", len(shares), err)
	}
	mustTool(t, srv, adminKey, "create_share", domain.Share{Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}})
	for _, args := range []map[string]any{{"name": "media"}, {"name": "media", "quotaGb": nil}} {
		if r := callToolHTTP(t, srv, adminKey, "set_share_limit", args); !r.Result.IsError {
			t.Error("implicit zero quota accepted")
		}
	}
	mustTool(t, srv, adminKey, "set_share_limit", map[string]any{"name": "media", "quotaGb": 0})
}

func TestMCPMountConflictLeavesHostAlone(t *testing.T) {
	srv, st, host := newAPIBackedMCP(t)
	ctx := t.Context()
	original := domain.RemoteMount{ID: "nas", Name: "Video", Protocol: "nfs", Source: "nas:/video", Mountpoint: "/mnt/video"}
	if err := st.UpsertRemoteMount(ctx, original); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDeclarativeLock(ctx, &store.DeclarativeLock{Source: "config", RemoteMounts: []string{"managed"}}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []domain.RemoteMount{
		{ID: "other", Name: "video", Protocol: "nfs", Source: "nas:/other", Mountpoint: "/mnt/other"},
		{ID: "samepath", Name: "other", Protocol: "nfs", Source: "nas:/other", Mountpoint: "/mnt/video"},
		{ID: "managed", Name: "managed", Protocol: "nfs", Source: "nas:/other", Mountpoint: "/mnt/managed"},
	} {
		r := callToolHTTP(t, srv, adminKey, "create_remote_mount", map[string]any{"mount": m})
		if !r.Result.IsError || host.IsMounted(ctx, m.Mountpoint) {
			t.Errorf("conflicting mount %q touched the host or succeeded", m.ID)
		}
	}
}

func TestMCPPoolLogUsesNewestRunAcrossJobs(t *testing.T) {
	srv, st, _ := newAPIBackedMCP(t)
	for id, started := range map[string]string{"earlier": "2026-12-01T00:00:00Z", "later": "2026-12-01T00:00:00.1Z"} {
		j := domain.Job{ID: id, Name: id, Kind: "maint.scrub", Spec: json.RawMessage(`{"kind":"zfs","pool":"tank"}`)}
		if err := st.UpsertJob(t.Context(), j); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertJobRun(t.Context(), domain.JobRun{ID: id, JobID: id, Kind: j.Kind, Status: "ok", StartedAt: started}); err != nil {
			t.Fatal(err)
		}
	}
	if out := mustTool(t, srv, viewerKey, "get_pool_log", map[string]string{"pool": "tank"}); !strings.Contains(out, "later") {
		t.Fatal("returned a stale pool log")
	}
}

func TestMCPPreviewRenamedExportAndConflictingClients(t *testing.T) {
	srv, _, _ := newAPIBackedMCP(t)
	sh := domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
		NFS: domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "192.0.2.1", Squash: domain.SquashRoot}}}}
	if err := json.Unmarshal([]byte(mustTool(t, srv, adminKey, "create_share", sh)), &sh); err != nil {
		t.Fatal(err)
	}
	sh.Name = "movies"
	r := callToolHTTP(t, srv, viewerKey, "preview_share", sh)
	if r.Result.IsError || len(r.Result.Content) == 0 || !strings.Contains(r.Result.Content[0].Text, "[movies]") || strings.Contains(r.Result.Content[0].Text, "[media]") {
		t.Errorf("preview left original export in place: %+v", r)
	}
	sh.ID, sh.Revision = "", 0
	if r := callToolHTTP(t, srv, viewerKey, "preview_share", sh); !r.Result.IsError {
		t.Error("duplicate export preview accepted without a matching ID")
	}
}
