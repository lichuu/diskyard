package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

type busyMountHost struct {
	*driver.MockHost
	busy bool
}

func (h *busyMountHost) UnmountRemote(ctx context.Context, path string) error {
	if h.busy {
		return errors.New("target is busy")
	}
	return h.MockHost.UnmountRemote(ctx, path)
}

func TestEndToEndAllPhases(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	host := &busyMountHost{driver.NewMock(), true}
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	if err := jobEng.Start(context.Background()); err != nil {
		t.Fatalf("start jobs: %v", err)
	}
	defer jobEng.Stop()

	alertEng := alerts.NewEngine(st, host, ev.Publish)
	metricsCol := metrics.NewCollector(st, host, true)
	metricsCol.Start(context.Background())
	defer metricsCol.Stop()

	srv := web.NewServer(st, host, authMgr, jobEng, alertEng, metricsCol, ev, "2.0.0-test", "mock", false)
	h := srv.Handler()

	// 1. OpenAPI 3.1 schema exports all Phase 0-4 routes
	specBytes, err := srv.OpenAPIJSON()
	if err != nil || !bytes.Contains(specBytes, []byte("/api/v1/cloud/remotes")) || !bytes.Contains(specBytes, []byte("/api/v1/metrics/history")) {
		t.Fatalf("openapi export missing routes: err=%v", err)
	}

	// 2. First-run admin setup + session cookie
	rec := doJSON(h, "POST", "/api/v1/auth/setup", setupBody(t, srv), nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("setup failed: %d %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]

	// 3. Cross-site CSRF mutation is blocked
	req := httptest.NewRequest("POST", "/api/v1/shares/apply", bytes.NewReader([]byte("{}")))
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(cookie)
	csrfRec := httptest.NewRecorder()
	h.ServeHTTP(csrfRec, req)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-site mutation, got %d", csrfRec.Code)
	}

	// 4. Create share + verify in-use user deletion blocked
	rec = doJSON(h, "POST", "/api/v1/shares", domain.Share{
		Name: "media", Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}, RecycleBin: true, RecycleRetentionDays: 14},
	}, cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create share: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(h, "DELETE", "/api/v1/users/alice", nil, cookie, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting in-use user, got %d", rec.Code)
	}

	// 5. Phase 3 Storage Plan-Preview-Execute (create_pool + mdadm/lvm/btrfs plan checks)
	rec = doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
		Action: "create_pool", Kind: "zfs", Pool: "archive", Layout: "mirror", Devices: []string{"/dev/sdc", "/dev/sdd"},
	}, cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("plan storage op: %d %s", rec.Code, rec.Body.String())
	}
	var plan domain.StoragePlan
	_ = json.Unmarshal(rec.Body.Bytes(), &plan)
	if r := doJSON(h, "POST", "/api/v1/storage/execute", domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: "wrong"}, cookie, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on wrong confirm phrase, got %d", r.Code)
	}
	if r := doJSON(h, "POST", "/api/v1/storage/execute", domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase}, cookie, ""); r.Code != http.StatusOK {
		t.Fatalf("execute storage plan: %d %s", r.Code, r.Body.String())
	}

	// 6. Phase 2 Snapshots + Cloud Remotes + Backup Restore
	if r := doJSON(h, "POST", "/api/v1/shares/media/snapshots", map[string]string{"snapName": "before-upgrade"}, cookie, ""); r.Code != http.StatusOK {
		t.Fatalf("create snapshot: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, "POST", "/api/v1/cloud/remotes", map[string]any{
		"remote": map[string]any{"name": "s3-archive", "provider": "s3", "endpoint": "https://s3.example.com", "options": map[string]string{"provider": "Other", "access_key_id": "AKIA"}},
		"secret": "my-secret-key",
	}, cookie, ""); r.Code != http.StatusOK {
		t.Fatalf("save cloud remote: %d %s", r.Code, r.Body.String())
	}
	// Restoring from a backup job: see backup_restore_test.go.

	// 7. Phase 3 Remote Mounts
	if r := doJSON(h, "POST", "/api/v1/remotes", map[string]any{
		"password": "mount-pass", "mount": map[string]any{"id": "remote1", "name": "nas2-media", "protocol": "nfs", "source": "192.0.2.50:/srv/media", "mountpoint": "/mnt/nas2"},
	}, cookie, ""); r.Code != http.StatusOK {
		t.Fatalf("create remote mount: %d %s", r.Code, r.Body.String())
	}

	// Re-adding with the same ID must not overwrite the row of a live mount.
	if r := doJSON(h, "POST", "/api/v1/remotes", map[string]any{
		"mount": map[string]any{"id": "remote1", "name": "other", "protocol": "nfs", "source": "192.0.2.51:/srv/x", "mountpoint": "/mnt/other"},
	}, cookie, ""); r.Code != http.StatusConflict {
		t.Fatalf("reused remote mount id: want 409, got %d %s", r.Code, r.Body.String())
	}

	ctx := context.Background()
	if r := doJSON(h, "DELETE", "/api/v1/remotes/remote1", nil, cookie, ""); r.Code != 409 || !strings.Contains(r.Body.String(), "busy") {
		t.Fatalf("busy mount: %d %s", r.Code, r.Body.String())
	}
	mounts, err := st.ListRemoteMounts(ctx)
	pw, pwErr := st.GetSecret(ctx, "remote_mount:remote1")
	if err != nil || len(mounts) != 1 || !host.IsMounted(ctx, "/mnt/nas2") || string(pw) != "mount-pass" || pwErr != nil {
		t.Fatalf("lost mount or password after failed unmount: %v %v %v", mounts, err, pwErr)
	}
	host.busy = false
	if r := doJSON(h, "DELETE", "/api/v1/remotes/remote1", nil, cookie, ""); r.Code != 200 {
		t.Fatalf("retry: %d %s", r.Code, r.Body.String())
	}
	if has, err := st.HasSecret(ctx, "remote_mount:remote1"); err != nil || has || host.IsMounted(ctx, "/mnt/nas2") {
		t.Fatal("mount or secret survived successful retry")
	}
	// 8. Phase 2 Unified Job Engine (snap.create + mirror.rclone)
	rec = doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "Mirror media", "kind": "mirror.rclone", "enabled": true,
		"spec": map[string]any{"shareName": "media", "remoteName": "s3-archive", "destPath": "media", "maxDelete": 25},
	}, cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create mirror job: %d %s", rec.Code, rec.Body.String())
	}
	var j domain.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &j)
	if r := doJSON(h, "POST", "/api/v1/jobs/"+j.ID+"/trigger", nil, cookie, ""); r.Code != http.StatusOK {
		t.Fatalf("trigger job: %d %s", r.Code, r.Body.String())
	}
	time.Sleep(50 * time.Millisecond)

	// 9. Phase 4 SQLite Metrics + Prometheus /metrics + Alert Routes
	if r := doJSON(h, "GET", "/api/v1/metrics/history?range=1h", nil, cookie, ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "cpu_pct") {
		t.Fatalf("metrics history: %d %s", r.Code, r.Body.String())
	}
	// The Overview's space charts ask for the pools' series only.
	if r := doJSON(h, "GET", "/api/v1/metrics/history?range=24h&prefix=pool_used_", nil, cookie, ""); r.Code != http.StatusOK ||
		strings.Contains(r.Body.String(), "cpu_pct") || !strings.Contains(r.Body.String(), "pool_used_bytes:zfs:tank") {
		t.Fatalf("metrics history for pools: %d %s", r.Code, r.Body.String())
	}
	// Its activity tiles ask for four series, thinned to what they can draw.
	var hist domain.MetricsHistory
	r := doJSON(h, "GET", "/api/v1/metrics/history?range=24h&series=cpu_pct&series=net_mbps&points=10", nil, cookie, "")
	if err := json.Unmarshal(r.Body.Bytes(), &hist); err != nil || r.Code != http.StatusOK || len(hist.Series) != 2 ||
		len(hist.Series["net_mbps"]) == 0 || len(hist.Series["cpu_pct"]) == 0 || len(hist.Series["cpu_pct"]) > 10 {
		t.Fatalf("thinned metrics history: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, "GET", "/api/v1/metrics/history?prefix=none_", nil, cookie, ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"series":{}`) {
		t.Fatalf("metrics history of no series: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, "GET", "/metrics", nil, cookie, ""); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "diskyard_pool_healthy") {
		t.Fatalf("prometheus metrics: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, "POST", "/api/v1/alerts/routes", map[string]any{
		"route": map[string]any{"name": "Ops ntfy", "kind": "ntfy", "enabled": true, "endpoint": "https://ntfy.example.com/diskyard", "minLevel": "warning"},
	}, cookie, ""); r.Code != http.StatusOK {
		t.Fatalf("save alert route: %d %s", r.Code, r.Body.String())
	}

	// 10. Phase 4 Scoped MCP over HTTP (read-only key blocked from create_user, admin key succeeds!)
	_, roTok, _ := authMgr.CreateAPIKey(context.Background(), "mcp-ro", []string{"read"})
	_, rwTok, _ := authMgr.CreateAPIKey(context.Background(), "mcp-admin", []string{"admin"})

	callCreate := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "create_user", "arguments": map[string]string{"name": "mcpuser", "password": "long-password-123"}},
	}
	if r := doJSON(h, "POST", "/api/v1/mcp", callCreate, nil, roTok); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "missing scope") {
		t.Fatalf("expected MCP scope refusal for read-only key, got %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, "POST", "/api/v1/mcp", callCreate, nil, rwTok); r.Code != http.StatusOK || strings.Contains(r.Body.String(), "isError") {
		t.Fatalf("expected MCP create_user success for admin key, got %d %s", r.Code, r.Body.String())
	}
}

func doJSON(h http.Handler, method, path string, body any, cookie *http.Cookie, bearer string) *httptest.ResponseRecorder {
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRemoteMountCreateDoesNotLeaveUntrackedMounts(t *testing.T) {
	srv, st, host, _, cookie := newRecoveryTestServer(t)
	ctx := t.Context()
	existing := domain.RemoteMount{ID: "original", Name: "Docs", Protocol: "nfs", Source: "nas:/docs", Mountpoint: "/mnt/docs"}
	if err := st.UpsertRemoteMount(ctx, existing); err != nil {
		t.Fatal(err)
	}
	m := domain.RemoteMount{ID: "other", Name: "docs", Protocol: "smb", Source: "//nas/data", Mountpoint: "/mnt/data", Username: "test"}
	r := doJSON(srv.Handler(), http.MethodPost, "/api/v1/remotes", map[string]any{"mount": m, "password": "fixture"}, cookie, "")
	if r.Code != http.StatusConflict || host.IsMounted(ctx, m.Mountpoint) {
		t.Errorf("duplicate name: status %d, mounted %t", r.Code, host.IsMounted(ctx, m.Mountpoint))
	}
	m.Name = "data"
	m.Mountpoint = "/mnt/external"
	if err := host.MountRemote(ctx, m, ""); err != nil {
		t.Fatal(err)
	}
	r = doJSON(srv.Handler(), http.MethodPost, "/api/v1/remotes", map[string]any{"mount": m}, cookie, "")
	if r.Code != http.StatusConflict || !host.IsMounted(ctx, m.Mountpoint) {
		t.Errorf("already mounted folder: status %d, mounted %t", r.Code, host.IsMounted(ctx, m.Mountpoint))
	}
	if list, err := st.ListRemoteMounts(ctx); err != nil || len(list) != 1 || list[0].ID != existing.ID {
		t.Errorf("unexpected saved mounts: %v, %v", list, err)
	}
}

func TestSharePreviewUsesIdentityOnRename(t *testing.T) {
	srv, st, host, _, cookie := newRecoveryTestServer(t)
	sh, _, err := st.SaveShare(t.Context(), host, domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}, true)
	if err != nil {
		t.Fatal(err)
	}
	sh.Name = "movies"
	r := doJSON(srv.Handler(), http.MethodPost, "/api/v1/shares/preview", sh, cookie, "")
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "[movies]") || strings.Contains(r.Body.String(), "[media]") {
		t.Errorf("preview did not replace prior name: %d %s", r.Code, r.Body.String())
	}
}
