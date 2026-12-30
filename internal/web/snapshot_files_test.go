package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/agent"
	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

func setupSnapshotFilesTestServer(t *testing.T, host driver.Host) (*web.Server, *store.Store, *auth.Manager, http.Handler, string, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	alertEng := alerts.NewEngine(st, host, ev.Publish)
	metricsCol := metrics.NewCollector(st, host, true)

	srv := web.NewServer(st, host, authMgr, jobEng, alertEng, metricsCol, ev, "2.0.0-test", "mock", false)
	h := srv.Handler()

	_, roTok, err := authMgr.CreateAPIKey(context.Background(), "ro-key", []string{"read"})
	if err != nil {
		t.Fatalf("create ro key: %v", err)
	}
	_, rwTok, err := authMgr.CreateAPIKey(context.Background(), "rw-key", []string{"read", "shares:write"})
	if err != nil {
		t.Fatalf("create rw key: %v", err)
	}
	return srv, st, authMgr, h, roTok, rwTok
}

func TestSnapshotFilesPermWarningsAndQuotaEndpoints(t *testing.T) {
	t.Parallel()

	mockHost := driver.NewMock()
	_, _, _, h, roTok, rwTok := setupSnapshotFilesTestServer(t, mockHost)

	// Create two shares:
	// 1. "media" on /srv/media (mode 2775, alice rwx ACL) -> healthy
	// 2. "pub-backups" on /srv/backups (root:root 0750) -> public SMB conflict!
	for _, sh := range []domain.Share{
		{
			Name: "media", Path: "/srv/media",
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
		},
		{
			Name: "pub-backups", Path: "/srv/backups",
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		},
	} {
		rec := doJSON(h, http.MethodPost, "/api/v1/shares", sh, nil, rwTok)
		if rec.Code != http.StatusOK {
			t.Fatalf("create share %s: %d %s", sh.Name, rec.Code, rec.Body.String())
		}
	}

	// 1. Unauthenticated requests are rejected with 401.
	if rec := doJSON(h, http.MethodGet, "/api/v1/shares/media/snapshots/daily-1/files", nil, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", rec.Code)
	}

	// 2. GET /files succeeds with read scope (root + nested path), blocks path traversal.
	rec := doJSON(h, http.MethodGet, "/api/v1/shares/media/snapshots/daily-1/files", nil, nil, roTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("list snapshot files root: %d %s", rec.Code, rec.Body.String())
	}
	var filesResp struct {
		Files []domain.SnapshotFile `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &filesResp); err != nil || len(filesResp.Files) != 2 {
		t.Fatalf("unexpected files response: %+v err=%v", filesResp, err)
	}

	rec = doJSON(h, http.MethodGet, "/api/v1/shares/media/snapshots/daily-1/files?path=Photos", nil, nil, roTok)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "vacation.jpg") {
		t.Fatalf("list snapshot files subdir: %d %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(h, http.MethodGet, "/api/v1/shares/media/snapshots/daily-1/files?path=../../etc/passwd", nil, nil, roTok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on path traversal, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. POST /restore enforces shares:write scope, blocks traversal & out-of-root targetDir, succeeds side-by-side.
	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/snapshots/daily-1/restore", map[string]string{"path": "notes.txt"}, nil, roTok)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only key on restore, got %d", rec.Code)
	}

	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/snapshots/daily-1/restore", map[string]string{
		"path": "notes.txt", "targetDir": "/etc/cron.d",
	}, nil, rwTok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for out-of-root targetDir, got %d %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/snapshots/daily-1/restore", map[string]string{
		"path": "../secret.txt",
	}, nil, rwTok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal path on restore, got %d %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/snapshots/daily-1/restore", map[string]string{
		"path": "Photos/vacation.jpg",
	}, nil, rwTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore snapshot file: %d %s", rec.Code, rec.Body.String())
	}
	var restoreResp struct {
		RestoredPath string `json:"restoredPath"`
		Summary      string `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &restoreResp); err != nil || !strings.Contains(restoreResp.RestoredPath, "diskyard-snap-restore-") || !strings.HasSuffix(restoreResp.RestoredPath, "/vacation.jpg") {
		t.Fatalf("unexpected restore response: %+v err=%v", restoreResp, err)
	}

	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/snapshots/daily-1/restore", map[string]string{
		"path": "Photos/vacation.jpg", "targetDir": "/srv/photos ",
	}, nil, rwTok)
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &restoreResp) != nil || !strings.HasPrefix(restoreResp.RestoredPath, "/srv/photos /") {
		t.Errorf("restore changed the chosen destination: %d %s", rec.Code, rec.Body.String())
	}

	// 4. GET /perm-warnings detects conflict on pub-backups (0750) and returns empty for media.
	rec = doJSON(h, http.MethodGet, "/api/v1/shares/pub-backups/perm-warnings", nil, nil, roTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("perm-warnings pub-backups: %d %s", rec.Code, rec.Body.String())
	}
	var warnResp struct {
		Warnings []domain.PermissionWarning `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &warnResp); err != nil || len(warnResp.Warnings) == 0 {
		t.Fatalf("expected permission warning for public share on 0750 dir, got %+v err=%v", warnResp, err)
	}

	rec = doJSON(h, http.MethodGet, "/api/v1/shares/media/perm-warnings", nil, nil, roTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("perm-warnings media: %d %s", rec.Code, rec.Body.String())
	}
	warnResp.Warnings = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &warnResp); err != nil || len(warnResp.Warnings) != 0 {
		t.Fatalf("expected 0 permission warnings for healthy media share, got %+v err=%v", warnResp, err)
	}

	// 5. POST /quota enforces shares:write scope, validates backend/quotaGb, succeeds with {ok: true}.
	for _, body := range []map[string]any{{"backend": "zfs"}, {"backend": "zfs", "quotaGb": nil}} {
		rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/quota", body, nil, rwTok)
		if rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("implicit quota removal accepted for %v: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/quota", map[string]any{"backend": "zfs", "quotaGb": 100}, nil, roTok)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only key on quota, got %d", rec.Code)
	}
	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/quota", map[string]any{"backend": "ext4", "quotaGb": 100}, nil, rwTok)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid backend, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/quota", map[string]any{"backend": "zfs", "quotaGb": 100}, nil, rwTok)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("set share quota: %d %s", rec.Code, rec.Body.String())
	}

	// 6. Missing share returns 404 across all 4 endpoints.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/shares/missing/snapshots/s1/files", nil},
		{http.MethodPost, "/api/v1/shares/missing/snapshots/s1/restore", map[string]string{"path": "a.txt"}},
		{http.MethodGet, "/api/v1/shares/missing/perm-warnings", nil},
		{http.MethodPost, "/api/v1/shares/missing/quota", map[string]any{"backend": "zfs", "quotaGb": 10}},
	} {
		rec := doJSON(h, tc.method, tc.path, tc.body, nil, rwTok)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: expected 404, got %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestAgentStorageRecoveryRPCsAndPolicyEnforcement(t *testing.T) {
	t.Parallel()

	sock := filepath.Join(t.TempDir(), "agent-recovery.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agentSrv := &agent.Server{
		Host:        driver.NewMock(),
		AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true},
		Policy: agent.Policy{
			ShareRoots:   []string{"/srv", "/mnt"},
			SambaMain:    "/etc/samba/smb.conf",
			SambaInclude: "/etc/samba/diskyard.conf",
			NFSExports:   "/etc/exports.d/diskyard.exports",
		},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- agentSrv.Serve(ctx, sock, -1) }()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer func() { cancel(); <-errCh }()

	cli := agent.NewClient(sock)

	t.Run("remove extra rights through the console", func(t *testing.T) {
		_, _, _, handler, _, token := setupSnapshotFilesTestServer(t, cli)
		for _, key := range []string{"acl", "defaultAcl"} {
			body := map[string]any{"path": "/srv/media", "recursive": false, key: []domain.ACLEntry{}}
			rec := doJSON(handler, http.MethodPut, "/api/v1/folders/perms", body, nil, token)
			if rec.Code != http.StatusOK {
				t.Fatalf("clear %s: %d %s", key, rec.Code, rec.Body.String())
			}
			got, err := cli.GetFolderPerms(ctx, nil, "/srv/media")
			if err != nil || len(got.ACL) != 0 || (len(got.DefaultACL) == 0) != (key == "defaultAcl") {
				t.Fatalf("after clearing %s: %+v, %v", key, got, err)
			}
		}
	})

	// Allowed paths succeed over Unix socket RPCs.
	if err := cli.EnsureShareDataset(ctx, []string{"/srv"}, "/srv/newds", "zfs", 25); err != nil {
		t.Fatalf("EnsureShareDataset over agent: %v", err)
	}
	files, err := cli.ListSnapshotFiles(ctx, nil, "/srv/media", "daily-1", "")
	if err != nil || len(files) != 2 {
		t.Fatalf("ListSnapshotFiles over agent: %+v err=%v", files, err)
	}
	restored, err := cli.RestoreSnapshotFile(ctx, nil, "/srv/media", "daily-1", "notes.txt", "/srv/media")
	if err != nil || !strings.HasPrefix(restored, "/srv/media/diskyard-snap-restore-") {
		t.Fatalf("RestoreSnapshotFile over agent: %q err=%v", restored, err)
	}
	warns, err := cli.CheckSharePermConflicts(ctx, []string{"/srv"}, domain.Share{
		Name: "pub", Path: "/srv/backups",
		SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
	})
	if err != nil || len(warns) == 0 {
		t.Fatalf("CheckSharePermConflicts over agent: %+v err=%v", warns, err)
	}

	// Out-of-policy paths MUST be rejected even if caller claims roots=["/"].
	if err := cli.EnsureShareDataset(ctx, []string{"/"}, "/etc/pwn", "zfs", 10); err == nil {
		t.Error("expected agent to reject EnsureShareDataset outside policy roots")
	}
	if _, err := cli.ListSnapshotFiles(ctx, nil, "/etc", "snap1", ""); err == nil {
		t.Error("expected agent to reject ListSnapshotFiles outside policy roots")
	}
	if _, err := cli.RestoreSnapshotFile(ctx, nil, "/srv/media", "snap1", "notes.txt", "/etc/cron.d"); err == nil {
		t.Error("expected agent to reject RestoreSnapshotFile with destDir outside policy roots")
	}
	if _, err := cli.CheckSharePermConflicts(ctx, []string{"/"}, domain.Share{Name: "evil", Path: "/etc"}); err == nil {
		t.Error("expected agent to reject CheckSharePermConflicts outside policy roots")
	}
}
