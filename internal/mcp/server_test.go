package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/mcp"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
)

type rpcResponse struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id"`
	Result  struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func newTestMCPServer(t *testing.T) (*mcp.Server, *store.Store, *driver.MockHost, *jobs.Engine, *metrics.Collector) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	host := driver.NewMock()
	jobEng := jobs.NewEngine(st, host, nil)
	if err := jobEng.Start(context.Background()); err != nil {
		t.Fatalf("start jobs: %v", err)
	}
	t.Cleanup(jobEng.Stop)

	alertEng := alerts.NewEngine(st, host, nil)
	metricsCol := metrics.NewCollector(st, host, true)
	metricsCol.Start(context.Background())
	t.Cleanup(metricsCol.Stop)

	srv := &mcp.Server{
		Store:   st,
		Host:    host,
		Jobs:    jobEng,
		Alerts:  alertEng,
		Metrics: metricsCol,
		Version: "2.0.0-test",
	}
	return srv, st, host, jobEng, metricsCol
}

func callHTTP(t *testing.T, srv *mcp.Server, p auth.Principal, method string, params any) rpcResponse {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal rpc request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp rpcResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal rpc response: %v (body=%s)", err, rec.Body.String())
	}
	return resp
}

func callToolHTTP(t *testing.T, srv *mcp.Server, p auth.Principal, name string, args any) rpcResponse {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	return callHTTP(t, srv, p, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
}

func TestStdioJSONRPC(t *testing.T) {
	srv, _, _, _, _ := newTestMCPServer(t)

	// Read-only stdio session (allowChanges = false)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"create_user","arguments":{"name":"stdiouser","password":"long-password-123"}}}`,
		`not-valid-json`,
		`{"jsonrpc":"2.0","id":5,"method":"unknown/method"}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"nonexistent_tool","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out, false); err != nil {
		t.Fatalf("ServeStdio read-only: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// notifications/initialized produces no output -> 7 responses expected
	if len(lines) != 7 {
		t.Fatalf("expected 7 stdio responses, got %d:\n%s", len(lines), out.String())
	}

	var r1, r2, r3, r4, r5, r6, r7 rpcResponse
	for i, target := range []*rpcResponse{&r1, &r2, &r3, &r4, &r5, &r6, &r7} {
		if err := json.Unmarshal([]byte(lines[i]), target); err != nil {
			t.Fatalf("decode line %d: %v (%s)", i, err, lines[i])
		}
	}

	// No version requested: the newest this server speaks.
	if r1.Error != nil || r1.Result.ProtocolVersion != "2025-11-25" || r1.Result.ServerInfo.Name != "diskyard" {
		t.Fatalf("unexpected initialize response: %+v", r1)
	}
	if r2.Error != nil || len(r2.Result.Tools) == 0 {
		t.Fatalf("expected read-only tools/list to return tools, got %+v", r2)
	}
	for _, td := range r2.Result.Tools {
		if td.Name == "create_user" || td.Name == "delete_share" || td.Name == "execute_storage_plan" {
			t.Fatalf("read-only stdio exposed mutating tool %q", td.Name)
		}
	}
	if r3.Error != nil || r3.Result.IsError || len(r3.Result.Content) == 0 || !strings.Contains(r3.Result.Content[0].Text, "nas-dev.local") {
		t.Fatalf("expected get_status success, got %+v", r3)
	}
	if r4.Error == nil || r4.Error.Code != -32003 {
		t.Fatalf("expected -32003 scope error for create_user in read-only stdio, got %+v", r4)
	}
	if r5.Error == nil || r5.Error.Code != -32700 {
		t.Fatalf("expected -32700 parse error for malformed JSON, got %+v", r5)
	}
	if r6.Error == nil || r6.Error.Code != -32601 {
		t.Fatalf("expected -32601 for unknown method, got %+v", r6)
	}
	if r7.Error == nil || r7.Error.Code != -32601 {
		t.Fatalf("expected -32601 for unknown tool, got %+v", r7)
	}

	// Admin stdio session (allowChanges = true)
	adminIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":10,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"create_user","arguments":{"name":"stdiouser","password":"long-password-123"}}}`,
	}, "\n") + "\n"
	var adminOut bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(adminIn), &adminOut, true); err != nil {
		t.Fatalf("ServeStdio allowChanges: %v", err)
	}
	adminLines := strings.Split(strings.TrimSpace(adminOut.String()), "\n")
	if len(adminLines) != 2 {
		t.Fatalf("expected 2 admin stdio responses, got %d", len(adminLines))
	}
	var aList, aCall rpcResponse
	_ = json.Unmarshal([]byte(adminLines[0]), &aList)
	_ = json.Unmarshal([]byte(adminLines[1]), &aCall)
	if len(aList.Result.Tools) != len(srv.ToolNames()) {
		t.Fatalf("expected admin tools/list to expose all %d tools, got %d", len(srv.ToolNames()), len(aList.Result.Tools))
	}
	if aCall.Error != nil || aCall.Result.IsError {
		t.Fatalf("expected create_user to succeed in allowChanges stdio, got %+v", aCall)
	}
}

func TestHTTPScopeEnforcement(t *testing.T) {
	srv, _, _, _, _ := newTestMCPServer(t)

	// Invalid JSON body -> HTTP 400
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader("{bad"))
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq, auth.Principal{Actor: "ro", Role: "viewer", Scopes: []string{"read"}})
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for invalid JSON body, got %d", badRec.Code)
	}

	ro := auth.Principal{Actor: "key:ro", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read"}}
	admin := auth.Principal{Actor: "key:admin", Role: "admin", AuthMethod: "apikey", Scopes: []string{"admin"}}

	// Collect all mutating tools from ToolNames() ("name (scope)")
	var mutatingTools []struct{ name, scope string }
	var readTools []string
	for _, entry := range srv.ToolNames() {
		parts := strings.SplitN(entry, " (", 2)
		name := parts[0]
		scope := strings.TrimSuffix(parts[1], ")")
		if scope == "read" {
			readTools = append(readTools, name)
		} else {
			mutatingTools = append(mutatingTools, struct{ name, scope string }{name: name, scope: scope})
		}
	}
	if len(mutatingTools) < 20 || len(readTools) < 15 {
		t.Fatalf("unexpected tool split: read=%d mutating=%d", len(readTools), len(mutatingTools))
	}

	// Read-only key: tools/list must contain ONLY read tools
	roList := callHTTP(t, srv, ro, "tools/list", nil)
	if roList.Error != nil {
		t.Fatalf("ro tools/list error: %+v", roList.Error)
	}
	if len(roList.Result.Tools) != len(readTools) {
		t.Fatalf("ro tools/list returned %d tools, want %d read tools", len(roList.Result.Tools), len(readTools))
	}

	// Read-only key must be blocked with -32003 on EVERY single mutating tool
	for _, mt := range mutatingTools {
		resp := callToolHTTP(t, srv, ro, mt.name, map[string]any{})
		if resp.Error == nil || resp.Error.Code != -32003 || !strings.Contains(resp.Error.Message, mt.scope) {
			t.Fatalf("read-only key was not refused for mutating tool %s (scope %s): %+v", mt.name, mt.scope, resp)
		}
	}

	// Granular scope isolation: shares:write cannot call users:write, storage:write, jobs:run, or admin
	sharesOnly := auth.Principal{Actor: "key:shares", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "shares:write"}}
	for _, blocked := range []string{"create_user", "plan_storage_op", "trigger_job", "update_config"} {
		resp := callToolHTTP(t, srv, sharesOnly, blocked, map[string]any{})
		if resp.Error == nil || resp.Error.Code != -32003 {
			t.Fatalf("shares:write key should be blocked from %s, got %+v", blocked, resp)
		}
	}
	// shares:write CAN call create_folder
	okFolder := callToolHTTP(t, srv, sharesOnly, "create_folder", map[string]any{"path": "/srv/scoped-folder"})
	if okFolder.Error != nil || okFolder.Result.IsError {
		t.Fatalf("shares:write key should succeed on create_folder, got %+v", okFolder)
	}

	// Admin key can list all tools and call admin-scoped update_config
	adminList := callHTTP(t, srv, admin, "tools/list", nil)
	if len(adminList.Result.Tools) != len(srv.ToolNames()) {
		t.Fatalf("admin tools/list got %d, want %d", len(adminList.Result.Tools), len(srv.ToolNames()))
	}
	// It goes through the API, which checks it and applies the sign-on rules.
	srv.API = func(auth.Principal) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut || r.URL.Path != "/api/v1/config" {
				t.Errorf("update_config called %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.Copy(w, r.Body)
		})
	}
	updCfg := callToolHTTP(t, srv, admin, "update_config", map[string]any{
		"shareRoots": []string{"/srv", "/mnt"},
		"shareHost":  "nas.example.local",
	})
	if updCfg.Error != nil || updCfg.Result.IsError || !strings.Contains(updCfg.Result.Content[0].Text, "nas.example.local") {
		t.Fatalf("admin update_config failed: %+v", updCfg)
	}
}

func TestShareRevisionAndIDEnforcementViaMCP(t *testing.T) {
	srv, st, _, _, _ := newTestMCPServer(t)
	admin := auth.Principal{Actor: "key:admin", Role: "admin", AuthMethod: "apikey", Scopes: []string{"admin"}}

	// Create share
	r := callToolHTTP(t, srv, admin, "create_share", domain.Share{
		Name: "docs", Path: "/srv/documents",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	})
	if r.Error != nil || r.Result.IsError {
		t.Fatalf("create_share failed: %+v", r)
	}
	var created domain.Share
	if err := json.Unmarshal([]byte(r.Result.Content[0].Text), &created); err != nil {
		t.Fatalf("unmarshal created share: %v", err)
	}
	if created.ID == "" || created.Revision <= 0 {
		t.Fatalf("expected non-empty ID and positive revision, got %+v", created)
	}

	// Update with valid revision & ID -> succeeds
	upd := callToolHTTP(t, srv, admin, "update_share", domain.Share{
		ID: created.ID, Name: "docs", Path: "/srv/documents", Revision: created.Revision,
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
	})
	if upd.Error != nil || upd.Result.IsError {
		t.Fatalf("valid update_share failed: %+v", upd)
	}
	var updated domain.Share
	_ = json.Unmarshal([]byte(upd.Result.Content[0].Text), &updated)
	if updated.Revision <= created.Revision {
		t.Fatalf("expected revision to advance: %d -> %d", created.Revision, updated.Revision)
	}

	// Stale revision must be refused
	stale := callToolHTTP(t, srv, admin, "update_share", domain.Share{
		ID: created.ID, Name: "docs", Path: "/srv/documents", Revision: created.Revision,
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	})
	if !stale.Result.IsError {
		t.Fatalf("expected stale revision update to fail, got %+v", stale)
	}

	// Omitted revision (0) must be refused
	zeroRev := callToolHTTP(t, srv, admin, "update_share", domain.Share{
		Name: "docs", Path: "/srv/documents", Revision: 0,
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	})
	if !zeroRev.Result.IsError {
		t.Fatalf("expected omitted revision update to fail, got %+v", zeroRev)
	}

	// Delete and recreate share with same name: old ID (even with current revision) must be refused
	for _, args := range []any{map[string]string{"name": "docs"}, created} {
		if r := callToolHTTP(t, srv, admin, "delete_share", args); !r.Result.IsError {
			t.Fatalf("unsafe delete succeeded: %+v", args)
		}
	}
	del := callToolHTTP(t, srv, admin, "delete_share", updated)
	if del.Error != nil || del.Result.IsError {
		t.Fatalf("delete_share failed: %+v", del)
	}
	recreatedResp := callToolHTTP(t, srv, admin, "create_share", domain.Share{
		Name: "docs", Path: "/srv/backups",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
	})
	var recreated domain.Share
	_ = json.Unmarshal([]byte(recreatedResp.Result.Content[0].Text), &recreated)
	if recreated.ID == created.ID {
		t.Fatalf("recreated share must get a new immutable ID")
	}

	wrongID := callToolHTTP(t, srv, admin, "update_share", domain.Share{
		ID: created.ID, Name: "docs", Path: "/srv/documents", Revision: recreated.Revision,
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	})
	if !wrongID.Result.IsError {
		t.Fatalf("expected mismatched share ID to fail, got %+v", wrongID)
	}

	// Confirm share in store remained intact
	got, err := st.GetShare(context.Background(), "docs")
	if err != nil || got.Path != "/srv/backups" || got.SMB.Access != domain.AccessPrivate {
		t.Fatalf("share was unexpectedly modified: %+v err=%v", got, err)
	}
}

func TestDeleteUserRefusedWhenInUseViaMCP(t *testing.T) {
	srv, _, host, _, _ := newTestMCPServer(t)
	admin := auth.Principal{Actor: "key:admin", Role: "admin", AuthMethod: "apikey", Scopes: []string{"admin"}}

	// Bind alice to a share
	r := callToolHTTP(t, srv, admin, "create_share", domain.Share{
		Name: "private-docs", Path: "/srv/documents",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
	})
	if r.Error != nil || r.Result.IsError {
		t.Fatalf("create_share: %+v", r)
	}

	// Deleting alice must be refused
	delAlice := callToolHTTP(t, srv, admin, "delete_user", map[string]string{"name": "alice"})
	if !delAlice.Result.IsError || !strings.Contains(delAlice.Result.Content[0].Text, "private-docs") {
		t.Fatalf("expected delete_user refusal mentioning private-docs, got %+v", delAlice)
	}

	// Create unused user, change password, and delete -> succeeds
	if cr := callToolHTTP(t, srv, admin, "create_user", map[string]string{"name": "tempuser", "password": "long-password-123"}); cr.Error != nil || cr.Result.IsError {
		t.Fatalf("create_user tempuser: %+v", cr)
	}
	if pw := callToolHTTP(t, srv, admin, "set_user_password", map[string]string{"name": "tempuser", "password": "another-password-456"}); pw.Error != nil || pw.Result.IsError {
		t.Fatalf("set_user_password tempuser: %+v", pw)
	}
	if dl := callToolHTTP(t, srv, admin, "delete_user", map[string]string{"name": "tempuser"}); dl.Error != nil || dl.Result.IsError {
		t.Fatalf("delete_user tempuser: %+v", dl)
	}

	users, _ := host.ListUsers(context.Background())
	foundAlice, foundTemp := false, false
	for _, u := range users {
		if u.Name == "alice" {
			foundAlice = true
		}
		if u.Name == "tempuser" {
			foundTemp = true
		}
	}
	if !foundAlice || foundTemp {
		t.Fatalf("unexpected users state: foundAlice=%v foundTemp=%v", foundAlice, foundTemp)
	}
}

func TestExecuteStoragePlanConfirmPhraseEnforcement(t *testing.T) {
	srv, _, _, _, _ := newTestMCPServer(t)
	stor := auth.Principal{Actor: "key:stor", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "storage:write"}}

	planResp := callToolHTTP(t, srv, stor, "plan_storage_op", domain.StorageOpRequest{
		Action:  "create_pool",
		Kind:    "zfs",
		Pool:    "archive",
		Layout:  "mirror",
		Devices: []string{"/dev/sdc", "/dev/sdd"},
	})
	if planResp.Error != nil || planResp.Result.IsError {
		t.Fatalf("plan_storage_op: %+v", planResp)
	}
	var plan domain.StoragePlan
	if err := json.Unmarshal([]byte(planResp.Result.Content[0].Text), &plan); err != nil {
		t.Fatalf("unmarshal plan: %v", err)
	}
	if plan.PlanID == "" || plan.ConfirmPhrase != "create archive" {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	// Empty confirmPhrase must fail
	emptyConfirm := callToolHTTP(t, srv, stor, "execute_storage_plan", map[string]string{
		"planId":        plan.PlanID,
		"confirmPhrase": "",
	})
	if !emptyConfirm.Result.IsError || !strings.Contains(emptyConfirm.Result.Content[0].Text, "confirmPhrase") {
		t.Fatalf("expected empty confirmPhrase refusal, got %+v", emptyConfirm)
	}

	// Wrong confirmPhrase must fail
	wrongConfirm := callToolHTTP(t, srv, stor, "execute_storage_plan", map[string]string{
		"planId":        plan.PlanID,
		"confirmPhrase": "wrong phrase",
	})
	if !wrongConfirm.Result.IsError || !strings.Contains(wrongConfirm.Result.Content[0].Text, "mismatch") {
		t.Fatalf("expected wrong confirmPhrase refusal, got %+v", wrongConfirm)
	}

	// Exact confirmPhrase succeeds
	okExec := callToolHTTP(t, srv, stor, "execute_storage_plan", map[string]string{
		"planId":        plan.PlanID,
		"confirmPhrase": plan.ConfirmPhrase,
	})
	if okExec.Error != nil || okExec.Result.IsError || !strings.Contains(okExec.Result.Content[0].Text, `"action": "create_pool"`) {
		t.Fatalf("expected execute_storage_plan to start the operation, got %+v", okExec)
	}
	// The operation runs in the background; it is listed until it ends.
	for i := 0; ; i++ {
		ops := callToolHTTP(t, srv, stor, "get_storage_operations", nil)
		if ops.Error != nil || ops.Result.IsError {
			t.Fatalf("get_storage_operations: %+v", ops)
		}
		if strings.Contains(ops.Result.Content[0].Text, `"status": "ok"`) {
			break
		}
		if i > 100 {
			t.Fatalf("the operation did not finish: %s", ops.Result.Content[0].Text)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Verify pool now exists via inspect_storage
	insp := callToolHTTP(t, srv, stor, "inspect_storage", nil)
	if insp.Error != nil || insp.Result.IsError || !strings.Contains(insp.Result.Content[0].Text, `"archive"`) {
		t.Fatalf("expected archive pool in inspect_storage: %+v", insp)
	}
}

type blockingDriver struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingDriver) Kind() string                   { return "test.block" }
func (b *blockingDriver) Validate(json.RawMessage) error { return nil }
func (b *blockingDriver) Run(ctx context.Context, _ string, _ json.RawMessage, logOut io.Writer) (string, error) {
	_, _ = io.WriteString(logOut, "blocking driver started\n")
	close(b.started)
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-b.release:
		return "released", nil
	}
}

func TestFullMCPToolParityAndConcurrency(t *testing.T) {
	srv, st, _, jobEng, _ := newTestMCPServer(t)
	admin := auth.Principal{Actor: "key:admin", Role: "admin", AuthMethod: "apikey", Scopes: []string{"admin"}}

	// Shares: preview_share, create_share, list_shares, apply_shares, preview_import_shares, import_shares, disconnect_share_clients
	prev := callToolHTTP(t, srv, admin, "preview_share", domain.Share{
		Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	})
	if prev.Result.IsError || !strings.Contains(prev.Result.Content[0].Text, "[media]") {
		t.Fatalf("preview_share: %+v", prev)
	}
	if r := callToolHTTP(t, srv, admin, "create_share", domain.Share{
		Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}); r.Result.IsError {
		t.Fatalf("create_share media: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "list_shares", nil); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "media") {
		t.Fatalf("list_shares: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "apply_shares", nil); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, `"applied": true`) {
		t.Fatalf("apply_shares: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "preview_import_shares", nil); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "legacy-archive") {
		t.Fatalf("preview_import_shares: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "import_shares", map[string]any{"names": []string{"legacy-archive"}}); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "legacy-archive") {
		t.Fatalf("import_shares: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "list_clients", nil); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "192.0.2") {
		t.Fatalf("list_clients before disconnect: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "disconnect_share_clients", map[string]string{"share": "media"}); r.Result.IsError {
		t.Fatalf("disconnect_share_clients: %+v", r)
	}

	// Folders: list_folders, create_folder, get_folder_perms, set_folder_perms
	if r := callToolHTTP(t, srv, admin, "create_folder", map[string]string{"path": "/srv/newdir", "owner": "alice", "group": "users", "mode": "2770"}); r.Result.IsError {
		t.Fatalf("create_folder: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "list_folders", map[string]string{"path": "/srv"}); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "/srv/newdir") {
		t.Fatalf("list_folders: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "set_folder_perms", domain.SetFolderPermsRequest{Path: "/srv/newdir", Mode: "0750"}); r.Result.IsError {
		t.Fatalf("set_folder_perms: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "get_folder_perms", map[string]string{"path": "/srv/newdir"}); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "0750") {
		t.Fatalf("get_folder_perms: %+v", r)
	}

	// Remote mounts: create, list, delete
	rmResp := callToolHTTP(t, srv, admin, "create_remote_mount", map[string]any{
		"name": "nas2", "protocol": "nfs", "source": "192.0.2.50:/srv/media", "mountpoint": "/mnt/nas2",
	})
	if rmResp.Result.IsError {
		t.Fatalf("create_remote_mount: %+v", rmResp)
	}
	var rm domain.RemoteMount
	_ = json.Unmarshal([]byte(rmResp.Result.Content[0].Text), &rm)
	if r := callToolHTTP(t, srv, admin, "list_remote_mounts", nil); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "nas2") {
		t.Fatalf("list_remote_mounts: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "delete_remote_mount", map[string]string{"id": rm.ID}); r.Result.IsError {
		t.Fatalf("delete_remote_mount: %+v", r)
	}

	// Snapshots: create, list, delete
	if r := callToolHTTP(t, srv, admin, "create_snapshot", map[string]string{"share": "media", "name": "mcp-snap-1"}); r.Result.IsError {
		t.Fatalf("create_snapshot: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "list_snapshots", map[string]string{"share": "media"}); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "mcp-snap-1") {
		t.Fatalf("list_snapshots: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "delete_snapshot", map[string]string{"share": "media", "name": "mcp-snap-1"}); r.Result.IsError {
		t.Fatalf("delete_snapshot: %+v", r)
	}

	// Cloud remotes: save, list, delete
	if r := callToolHTTP(t, srv, admin, "save_cloud_remote", map[string]any{"name": "s3-mcp", "provider": "s3", "options": map[string]string{"provider": "Minio", "access_key_id": "AKIA", "endpoint": "http://minio:9000"}, "secret": "sec"}); r.Result.IsError {
		t.Fatalf("save_cloud_remote: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "list_cloud_remotes", nil); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "s3-mcp") {
		t.Fatalf("list_cloud_remotes: %+v", r)
	}
	if r := callToolHTTP(t, srv, admin, "delete_cloud_remote", map[string]string{"name": "s3-mcp"}); r.Result.IsError {
		t.Fatalf("delete_cloud_remote: %+v", r)
	}

	// Backup snapshots
	if r := callToolHTTP(t, srv, admin, "list_backup_snapshots", map[string]string{"repo": "s3:backups"}); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "a1b2c3d4") {
		t.Fatalf("list_backup_snapshots: %+v", r)
	}
	// restore_backup goes through the API: see tools_restore_test.go.

	// Jobs: create, list, trigger, cancel, get_job_run_log, delete
	bd := &blockingDriver{started: make(chan struct{}), release: make(chan struct{})}
	jobEng.Register(bd)
	jobResp := callToolHTTP(t, srv, admin, "create_job", map[string]any{
		"name": "Block Test", "kind": "test.block", "enabled": true, "spec": map[string]any{},
	})
	if jobResp.Result.IsError {
		t.Fatalf("create_job: %+v", jobResp)
	}
	var createdJob domain.Job
	_ = json.Unmarshal([]byte(jobResp.Result.Content[0].Text), &createdJob)

	if r := callToolHTTP(t, srv, admin, "list_jobs", nil); r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, createdJob.ID) {
		t.Fatalf("list_jobs: %+v", r)
	}
	trigResp := callToolHTTP(t, srv, admin, "trigger_job", map[string]string{"id": createdJob.ID})
	if trigResp.Result.IsError {
		t.Fatalf("trigger_job: %+v", trigResp)
	}
	var run domain.JobRun
	_ = json.Unmarshal([]byte(trigResp.Result.Content[0].Text), &run)
	<-bd.started

	cancelResp := callToolHTTP(t, srv, admin, "cancel_job", map[string]string{"id": createdJob.ID})
	if cancelResp.Result.IsError || !strings.Contains(cancelResp.Result.Content[0].Text, `"canceled": true`) {
		t.Fatalf("cancel_job: %+v", cancelResp)
	}
	// Wait briefly for job goroutine to persist canceled log
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		logResp := callToolHTTP(t, srv, admin, "get_job_run_log", map[string]string{"runId": run.ID})
		if !logResp.Result.IsError && strings.Contains(logResp.Result.Content[0].Text, "status=canceled") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	logResp := callToolHTTP(t, srv, admin, "get_job_run_log", map[string]string{"runId": run.ID})
	if logResp.Result.IsError || !strings.Contains(logResp.Result.Content[0].Text, "blocking driver started") {
		t.Fatalf("get_job_run_log: %+v", logResp)
	}
	if r := callToolHTTP(t, srv, admin, "delete_job", map[string]string{"id": createdJob.ID}); r.Result.IsError {
		t.Fatalf("delete_job: %+v", r)
	}

	// Observability & System: get_status, list_clients, list_alerts, get_metrics_history (including nil Metrics fallback), list_audit, get_config
	for _, tc := range []struct {
		tool   string
		args   any
		expect string
	}{
		{"get_status", nil, "nas-dev.local"},
		{"list_users", nil, "alice"},
		{"list_alerts", nil, "["},
		{"get_metrics_history", map[string]string{"range": "1h"}, "cpu_pct"},
		{"list_audit", map[string]int{"limit": 20}, "mcp.create_share"},
		{"get_config", nil, "/srv"},
	} {
		r := callToolHTTP(t, srv, admin, tc.tool, tc.args)
		if r.Error != nil || r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, tc.expect) {
			t.Fatalf("tool %s failed: %+v", tc.tool, r)
		}
	}

	// Verify get_metrics_history works even when srv.Metrics == nil (matching web.NewServer wiring)
	noMetricsSrv := &mcp.Server{Store: st, Host: srv.Host, Jobs: srv.Jobs, Alerts: srv.Alerts, Version: "2.0.0-test"}
	mh := callToolHTTP(t, noMetricsSrv, admin, "get_metrics_history", map[string]string{"range": "24h"})
	if mh.Error != nil || mh.Result.IsError || !strings.Contains(mh.Result.Content[0].Text, "cpu_pct") {
		t.Fatalf("get_metrics_history without Metrics pointer failed: %+v", mh)
	}

	// Concurrent requests under -race
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = callToolHTTP(t, srv, admin, "get_status", nil)
			_ = callToolHTTP(t, srv, admin, "list_shares", nil)
			_ = callToolHTTP(t, srv, admin, "get_metrics_history", map[string]string{"range": "1h"})
		}()
	}
	wg.Wait()
}

type busyMountHost struct{ *driver.MockHost }

func (*busyMountHost) UnmountRemote(context.Context, string) error { return errors.New("target busy") }

func TestMCPBusyMountRemainsManaged(t *testing.T) {
	srv, st, host, _, _ := newTestMCPServer(t)
	srv.Host = &busyMountHost{host}
	admin := auth.Principal{Actor: "key:admin", Role: "admin", AuthMethod: "apikey", Scopes: []string{"admin"}}
	ctx := context.Background()
	m := domain.RemoteMount{ID: "r1", Name: "nas", Protocol: "nfs", Source: "192.0.2.50:/srv/media", Mountpoint: "/mnt/nas"}
	if err := st.UpsertRemoteMount(ctx, m); err != nil {
		t.Fatal(err)
	}
	r := callToolHTTP(t, srv, admin, "delete_remote_mount", map[string]string{"id": m.ID})
	mounts, err := st.ListRemoteMounts(ctx)
	if !r.Result.IsError || err != nil || len(mounts) != 1 || mounts[0].ID != m.ID {
		t.Fatalf("busy mount: %+v, remaining %v (%v)", r, mounts, err)
	}
}

func TestPlanStorageOpSchemaDiscoveryAndSafety(t *testing.T) {
	srv, _, _, _, _ := newTestMCPServer(t)
	ro := auth.Principal{Actor: "key:ro", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read"}}
	sharesOnly := auth.Principal{Actor: "key:shares", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "shares:write"}}
	stor := auth.Principal{Actor: "key:stor", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "storage:write"}}

	// Read-only principal must not discover or invoke plan_storage_op.
	roList := callHTTP(t, srv, ro, "tools/list", nil)
	if roList.Error != nil {
		t.Fatalf("ro tools/list error: %+v", roList.Error)
	}
	for _, td := range roList.Result.Tools {
		if td.Name == "plan_storage_op" {
			t.Fatalf("read-only principal should not discover plan_storage_op")
		}
	}
	for _, p := range []auth.Principal{ro, sharesOnly} {
		denied := callToolHTTP(t, srv, p, "plan_storage_op", map[string]any{
			"action": "create_pool",
			"kind":   "mergerfs",
			"pool":   "media",
			"branches": []string{
				"/mnt/disk1",
				"/mnt/disk2",
			},
		})
		if denied.Error == nil || denied.Error.Code != -32003 || !strings.Contains(denied.Error.Message, "storage:write") {
			t.Fatalf("principal %s should be denied plan_storage_op: %+v", p.Actor, denied)
		}
	}

	// storage:write principal discovers plan_storage_op with optional string arrays targetMembers and branches.
	storList := callHTTP(t, srv, stor, "tools/list", nil)
	if storList.Error != nil {
		t.Fatalf("stor tools/list error: %+v", storList.Error)
	}
	var schema map[string]any
	for _, td := range storList.Result.Tools {
		if td.Name == "plan_storage_op" {
			schema = td.InputSchema
			break
		}
	}
	if schema == nil {
		t.Fatalf("plan_storage_op not found in storage:write tools/list")
	}

	reqRaw, ok := schema["required"].([]any)
	if !ok {
		t.Fatalf("unexpected required schema: %#v", schema["required"])
	}
	reqSet := map[string]bool{}
	for _, item := range reqRaw {
		if s, ok := item.(string); ok {
			reqSet[s] = true
		}
	}
	if !reqSet["action"] || !reqSet["kind"] || reqSet["targetMembers"] || reqSet["branches"] {
		t.Fatalf("expected action and kind required and targetMembers/branches optional, got %v", reqRaw)
	}

	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected properties schema: %#v", schema["properties"])
	}
	for _, name := range []string{"action", "kind", "pool", "layout", "targetMember", "targetMembers", "devices", "parityDevices", "branches", "filesystem", "mountpoint", "keep", "compression"} {
		if _, exists := props[name]; !exists {
			t.Fatalf("plan_storage_op schema missing property %q", name)
		}
	}
	for _, arrProp := range []string{"targetMembers", "branches"} {
		def, ok := props[arrProp].(map[string]any)
		if !ok {
			t.Fatalf("property %q is not an object schema: %#v", arrProp, props[arrProp])
		}
		if def["type"] != "array" {
			t.Fatalf("property %q type = %v, want array", arrProp, def["type"])
		}
		items, ok := def["items"].(map[string]any)
		if !ok || items["type"] != "string" {
			t.Fatalf("property %q items = %#v, want string items", arrProp, def["items"])
		}
		if desc, _ := def["description"].(string); strings.TrimSpace(desc) == "" {
			t.Fatalf("property %q should include a description", arrProp)
		}
	}

	preview := func(path string) rpcResponse {
		return callToolHTTP(t, srv, stor, "plan_storage_op", map[string]any{"kind": "placement", "action": "preview", "placement": map[string]any{"proposed": map[string]any{"direction": "off", "clientPath": "/srv/view", "primary": map[string]any{"directories": []string{path}, "reserveBytes": 0}}}})
	}
	if r := preview("/mnt/fast"); r.Error != nil || r.Result.IsError || len(r.Result.Content) == 0 || !strings.Contains(r.Result.Content[0].Text, "demo_no_filesystem") {
		t.Fatalf("preview %+v", r)
	}
	if r := preview("/etc"); !r.Result.IsError {
		t.Fatalf("outside preview %+v", r)
	}
	// Share-root safety check remains enforced on plan_storage_op.
	outside := callToolHTTP(t, srv, stor, "plan_storage_op", map[string]any{
		"action":     "create_pool",
		"kind":       "zfs",
		"pool":       "outside",
		"layout":     "mirror",
		"devices":    []string{"/dev/sdc", "/dev/sdd"},
		"mountpoint": "/tmp/outside",
	})
	if outside.Error != nil || !outside.Result.IsError || !strings.Contains(outside.Result.Content[0].Text, "outside the share roots") {
		t.Fatalf("expected share-root safety refusal, got %+v", outside)
	}
}

// A disk with files is taken over through MCP like through the API: the
// read-only look plans with no fstab change, and a folder outside the share
// roots is refused.
func TestAdoptDiskThroughMCP(t *testing.T) {
	srv, _, _, _, _ := newTestMCPServer(t)
	stor := auth.Principal{Actor: "key:stor", Role: "viewer", AuthMethod: "apikey", Scopes: []string{"read", "storage:write"}}
	out := callToolHTTP(t, srv, stor, "plan_storage_op", domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdh"}, Mountpoint: "/opt/disk3"})
	if !out.Result.IsError || !strings.Contains(out.Result.Content[0].Text, "outside the share roots") {
		t.Fatalf("outside the share roots: %+v", out)
	}
	out = callToolHTTP(t, srv, stor, "plan_storage_op", domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdh"}, Mountpoint: "/mnt/disk3"})
	if out.Error != nil || out.Result.IsError {
		t.Fatalf("look: %+v", out)
	}
	var plan domain.StoragePlan
	if err := json.Unmarshal([]byte(out.Result.Content[0].Text), &plan); err != nil {
		t.Fatal(err)
	}
	for _, st := range plan.Steps {
		if st.File == "/etc/fstab" {
			t.Fatalf("the read-only look changes fstab: %+v", plan.Steps)
		}
	}
	if plan.Destructive || plan.ConfirmPhrase != "look at disk3" {
		t.Fatalf("%+v", plan)
	}
}

func TestMCPExactNumbersAndInvalidMessages(t *testing.T) {
	srv := &mcp.Server{API: func(auth.Principal) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"bytes":9007199254740993}`)
		})
	}}
	if out := mustTool(t, srv, viewerKey, "get_recovery_readiness", nil); !strings.Contains(out, "9007199254740993") {
		t.Errorf("API byte count rounded: %s", out)
	}
	for _, tc := range []struct {
		body   string
		status int
		want   string
	}{
		{`{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`, 200, `"id":9007199254740993`},
		{`{"jsonrpc":"2.0","id":"job","method":"ping"}`, 200, `"id":"job"`},
		{`{"jsonrpc":"2.0","id":1,"result":{}}`, 202, ""},
		{`{"jsonrpc":"2.0","method":"notifications/initialized"}`, 202, ""},
		{`null`, 400, `"code":-32600`},
		{`{}`, 400, `"code":-32600`},
		{`{"jsonrpc":"1.0","id":1,"method":"ping"}`, 400, `"code":-32600`},
		{`{"jsonrpc":"2.0","id":true,"method":"ping"}`, 400, `"code":-32600`},
		{`{"jsonrpc":"2.0","id":1,"method":12}`, 400, `"code":-32600`},
		{`{"jsonrpc":"2.0","id":1}`, 400, `"code":-32600`},
		{`{bad`, 400, `"code":-32700`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req, viewerKey)
		var out bytes.Buffer
		if err := srv.ServeStdio(t.Context(), strings.NewReader(tc.body+"\n"), &out, false); err != nil {
			t.Fatal(err)
		}
		if rec.Code != tc.status || rec.Body.String() != out.String() || !strings.Contains(out.String(), tc.want) ||
			(tc.status == 202 && out.Len() != 0) || (tc.status == 400 && !strings.Contains(out.String(), `"id":null`)) {
			t.Errorf("%s: HTTP %d %q, stdio %q", tc.body, rec.Code, rec.Body.String(), out.String())
		}
	}
}
