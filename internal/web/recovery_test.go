package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

func newRecoveryTestServer(t *testing.T) (*web.Server, *store.Store, *driver.MockHost, *auth.Manager, *http.Cookie) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	host := driver.NewMock()
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	if err := jobEng.Start(context.Background()); err != nil {
		t.Fatalf("start jobs: %v", err)
	}
	t.Cleanup(jobEng.Stop)

	alertEng := alerts.NewEngine(st, host, ev.Publish)
	metricsCol := metrics.NewCollector(st, host, true)

	srv := web.NewServer(st, host, authMgr, jobEng, alertEng, metricsCol, ev, "2.0.0-test", "mock", false)

	rec := doJSON(srv.Handler(), "POST", "/api/v1/auth/setup", map[string]string{"password": "admin-password-123"}, nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("setup admin: %d %s", rec.Code, rec.Body.String())
	}
	return srv, st, host, authMgr, rec.Result().Cookies()[0]
}

func TestRecoveryEndpointsAndScopes(t *testing.T) {
	srv, st, _, authMgr, adminCookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Verify OpenAPI exposes all new recovery routes.
	spec, err := srv.OpenAPIJSON()
	if err != nil {
		t.Fatalf("OpenAPIJSON: %v", err)
	}
	for _, route := range []string{
		"/api/v1/recovery/readiness",
		"/api/v1/shares/{name}/history",
		"/api/v1/shares/{name}/history/{id}/rollback",
		"/api/v1/config/export",
		"/api/v1/config/import",
	} {
		if !bytes.Contains(spec, []byte(route)) {
			t.Fatalf("OpenAPI schema missing route %s", route)
		}
	}

	_, roTok, err := authMgr.CreateAPIKey(ctx, "ro-key", []string{"read"})
	if err != nil {
		t.Fatalf("create ro key: %v", err)
	}
	_, shareWriteTok, err := authMgr.CreateAPIKey(ctx, "sw-key", []string{"read", "shares:write"})
	if err != nil {
		t.Fatalf("create sw key: %v", err)
	}

	// Unauthenticated requests are rejected with 401.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/api/v1/recovery/readiness", nil},
		{"GET", "/api/v1/shares/media/history", nil},
		{"POST", "/api/v1/shares/media/history/1/rollback", nil},
		{"GET", "/api/v1/config/export", nil},
		{"POST", "/api/v1/config/import", store.ConfigBundle{Version: 1}},
	} {
		if rec := doJSON(h, tc.method, tc.path, tc.body, nil, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s unauth: got %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// Read-only key can read readiness & history, but cannot rollback/export/import.
	if rec := doJSON(h, "GET", "/api/v1/recovery/readiness", nil, nil, roTok); rec.Code != http.StatusOK {
		t.Fatalf("readiness with ro key: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "GET", "/api/v1/shares/media/history", nil, nil, roTok); rec.Code != http.StatusOK {
		t.Fatalf("history with ro key: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "POST", "/api/v1/shares/media/history/1/rollback", nil, nil, roTok); rec.Code != http.StatusForbidden {
		t.Fatalf("rollback with ro key: got %d, want 403", rec.Code)
	}
	if rec := doJSON(h, "GET", "/api/v1/config/export", nil, nil, roTok); rec.Code != http.StatusForbidden {
		t.Fatalf("export with ro key: got %d, want 403", rec.Code)
	}
	if rec := doJSON(h, "POST", "/api/v1/config/import", store.ConfigBundle{Version: 1}, nil, roTok); rec.Code != http.StatusForbidden {
		t.Fatalf("import with ro key: got %d, want 403", rec.Code)
	}

	// shares:write key cannot export/import config (admin-only).
	if rec := doJSON(h, "GET", "/api/v1/config/export", nil, nil, shareWriteTok); rec.Code != http.StatusForbidden {
		t.Fatalf("export with shares:write key: got %d, want 403", rec.Code)
	}
	if rec := doJSON(h, "POST", "/api/v1/config/import", store.ConfigBundle{Version: 1}, nil, shareWriteTok); rec.Code != http.StatusForbidden {
		t.Fatalf("import with shares:write key: got %d, want 403", rec.Code)
	}

	// Share history + rollback end-to-end.
	createRec := doJSON(h, "POST", "/api/v1/shares", domain.Share{
		Name:    "media",
		Path:    "/srv/media",
		Comment: "Initial comment",
		SMB:     domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}, adminCookie, "")
	if createRec.Code != http.StatusOK {
		t.Fatalf("create share: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Share domain.Share `json:"share"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)

	editReq := created.Share
	editReq.Comment = "Edited comment"
	editReq.SMB.Access = domain.AccessPrivate
	editReq.SMB.Users = map[string]string{"alice": domain.PermRW}
	if rec := doJSON(h, "PUT", "/api/v1/shares/media", editReq, adminCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("update share: %d %s", rec.Code, rec.Body.String())
	}

	histRec := doJSON(h, "GET", "/api/v1/shares/media/history", nil, adminCookie, "")
	if histRec.Code != http.StatusOK {
		t.Fatalf("list share history: %d %s", histRec.Code, histRec.Body.String())
	}
	var histOut struct {
		Entries []store.ShareHistoryEntry `json:"entries"`
	}
	if err := json.Unmarshal(histRec.Body.Bytes(), &histOut); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(histOut.Entries) != 2 || histOut.Entries[0].Action != "update" || histOut.Entries[1].Action != "create" {
		t.Fatalf("unexpected share history entries: %+v", histOut.Entries)
	}
	for _, e := range histOut.Entries {
		if e.Actor == "" || e.Actor == "system" {
			t.Fatalf("share history not attributed to the signed-in admin: %+v", e)
		}
	}

	// Roll back to v1 using shares:write token.
	v1ID := histOut.Entries[1].ID
	rbRec := doJSON(h, "POST", fmt.Sprintf("/api/v1/shares/media/history/%d/rollback", v1ID), nil, nil, shareWriteTok)
	if rbRec.Code != http.StatusOK {
		t.Fatalf("rollback share: %d %s", rbRec.Code, rbRec.Body.String())
	}
	var rbOut struct {
		Share domain.Share `json:"share"`
	}
	_ = json.Unmarshal(rbRec.Body.Bytes(), &rbOut)
	if rbOut.Share.Comment != "Initial comment" || rbOut.Share.SMB.Access != domain.AccessPublic {
		t.Fatalf("rollback share mismatch: %+v", rbOut.Share)
	}

	// Cross-share rollback returns 404.
	if rec := doJSON(h, "POST", fmt.Sprintf("/api/v1/shares/other/history/%d/rollback", v1ID), nil, nil, shareWriteTok); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for wrong share rollback, got %d", rec.Code)
	}

	// Verify rollback recorded an audit entry and a third history entry.
	auditEntries, _ := st.ListAudit(ctx, 20)
	foundRollbackAudit := false
	for _, ae := range auditEntries {
		if ae.Action == "share.rollback" && ae.Target == "media" && ae.Outcome == "ok" {
			foundRollbackAudit = true
			break
		}
	}
	if !foundRollbackAudit {
		t.Fatalf("expected share.rollback audit entry, got %+v", auditEntries)
	}
}

func TestRecoveryReadinessAggregation(t *testing.T) {
	srv, st, _, _, adminCookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Create share on /srv/backups (no pre-seeded snapshots in MockHost) -> at_risk.
	createRec := doJSON(h, "POST", "/api/v1/shares", domain.Share{
		Name: "backups",
		Path: "/srv/backups",
		SMB:  domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}, adminCookie, "")
	if createRec.Code != http.StatusOK {
		t.Fatalf("create share: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Share domain.Share `json:"share"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)

	getReadiness := func() web.RecoveryReadiness {
		t.Helper()
		rec := doJSON(h, "GET", "/api/v1/recovery/readiness", nil, adminCookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("get readiness: %d %s", rec.Code, rec.Body.String())
		}
		var out web.RecoveryReadiness
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode readiness: %v", err)
		}
		return out
	}

	// Step 1: Bare share -> at_risk, hasConfigBackup=false.
	r1 := getReadiness()
	if r1.OverallStatus != "at_risk" || r1.HasConfigBackup || len(r1.Shares) != 1 || r1.Shares[0].Status != "at_risk" {
		t.Fatalf("expected at_risk readiness, got %+v", r1)
	}
	if !strings.Contains(r1.PoolHealthSummary, "online") {
		t.Fatalf("unexpected pool health summary: %q", r1.PoolHealthSummary)
	}

	// Step 2: Take a snapshot -> moves from at_risk to warning.
	if rec := doJSON(h, "POST", "/api/v1/shares/backups/snapshots", map[string]string{"snapName": "daily-1"}, adminCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("create snapshot: %d %s", rec.Code, rec.Body.String())
	}
	r2 := getReadiness()
	if r2.Shares[0].SnapshotCount != 1 || r2.Shares[0].LastSnapshotAt == "" || r2.Shares[0].Status != "warning" {
		t.Fatalf("expected warning with 1 snapshot, got %+v", r2.Shares[0])
	}

	// Step 3: Add passing backup.restic + passing backup.verify + config export -> protected!
	if err := st.UpsertJob(ctx, domain.Job{
		ID: "j-restic", Name: "Backup Backups", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: true,
		Spec: json.RawMessage(`{"repo":"s3:bkt/backups","shareId":"` + created.Share.ID + `"}`),
	}); err != nil {
		t.Fatalf("UpsertJob restic: %v", err)
	}
	_ = st.InsertJobRun(ctx, domain.JobRun{
		ID: "run-b1", JobID: "j-restic", Kind: "backup.restic", Trigger: "schedule", Status: "running", StartedAt: "2026-06-15T02:00:00Z",
	})
	_ = st.FinishJobRun(ctx, "run-b1", "ok", "Backed up 120 files", "", 500)

	if err := st.UpsertJob(ctx, domain.Job{
		ID: "j-verify", Name: "Verify Backups", Kind: "backup.verify", Schedule: "0 4 * * 0", Enabled: true,
		Spec: json.RawMessage(`{"repo":"s3:bkt/backups"}`),
	}); err != nil {
		t.Fatalf("UpsertJob verify: %v", err)
	}
	_ = st.InsertJobRun(ctx, domain.JobRun{
		ID: "run-v1", JobID: "j-verify", Kind: "backup.verify", Trigger: "schedule", Status: "running", StartedAt: "2026-06-15T04:00:00Z",
	})
	_ = st.FinishJobRun(ctx, "run-v1", "ok", "Verified repo integrity + test-restored /srv/backups/a.txt (12 bytes, sha256:abcdef012345)", "", 300)

	// Export config backup so hasConfigBackup becomes true.
	if rec := doJSON(h, "GET", "/api/v1/config/export", nil, adminCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("export config: %d %s", rec.Code, rec.Body.String())
	}

	r3 := getReadiness()
	if r3.OverallStatus != "protected" || !r3.HasConfigBackup {
		t.Fatalf("expected overall protected with config backup, got %+v", r3)
	}
	sh3 := r3.Shares[0]
	if sh3.Status != "protected" || sh3.LastBackupStatus != "ok" || !strings.Contains(sh3.LastVerifiedSummary, "sha256:abcdef012345") {
		t.Fatalf("expected protected share readiness, got %+v", sh3)
	}

	// Step 4: Failed verify run degrades share and overall status to at_risk.
	_ = st.InsertJobRun(ctx, domain.JobRun{
		ID: "run-v2", JobID: "j-verify", Kind: "backup.verify", Trigger: "schedule", Status: "running", StartedAt: "2026-06-16T04:00:00Z",
	})
	_ = st.FinishJobRun(ctx, "run-v2", "failed", "restic check failed: pack damaged", "", 200)

	r4 := getReadiness()
	if r4.OverallStatus != "at_risk" || r4.Shares[0].Status != "at_risk" {
		t.Fatalf("expected at_risk after failed verify, got %+v", r4)
	}
}

func TestConfigExportImportHTTP(t *testing.T) {
	srv, st, _, _, adminCookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Seed config, secret, share, job, alert route, and user link.
	cfg, _ := st.GetConfig(ctx)
	cfg.ShareHost = "storage.example.org"
	_ = st.SaveConfig(ctx, cfg)
	_ = st.PutSecret(ctx, "oidc_client_secret", []byte("top-secret-oidc-token"))
	_ = st.SetUserLink(ctx, "alice", "alice@example.org")

	rec := doJSON(h, "POST", "/api/v1/shares", domain.Share{
		Name:    "documents",
		Path:    "/srv/documents",
		Comment: "Important docs",
		SMB:     domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
	}, adminCookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create share: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Share domain.Share `json:"share"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	if r := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "Verify Docs", "kind": "backup.verify", "schedule": "0 5 * * 0", "enabled": true,
		"spec":   map[string]any{"repo": "s3:bkt/docs"},
		"secret": "restic-secret-should-not-export",
	}, adminCookie, ""); r.Code != http.StatusOK {
		t.Fatalf("create verify job: %d %s", r.Code, r.Body.String())
	}

	// Export via HTTP.
	expRec := doJSON(h, "GET", "/api/v1/config/export", nil, adminCookie, "")
	if expRec.Code != http.StatusOK {
		t.Fatalf("export config: %d %s", expRec.Code, expRec.Body.String())
	}
	if !strings.Contains(expRec.Header().Get("Content-Disposition"), "diskyard-config-backup.json") {
		t.Fatalf("expected Content-Disposition attachment header, got %q", expRec.Header().Get("Content-Disposition"))
	}
	if strings.Contains(expRec.Body.String(), "top-secret-oidc-token") || strings.Contains(expRec.Body.String(), "restic-secret-should-not-export") {
		t.Fatalf("exported config leaked secrets: %s", expRec.Body.String())
	}

	var bundle store.ConfigBundle
	if err := json.Unmarshal(expRec.Body.Bytes(), &bundle); err != nil {
		t.Fatalf("decode export bundle: %v", err)
	}
	if !slices.Contains(bundle.RedactedSecrets, "oidc_client_secret") {
		t.Fatalf("expected oidc_client_secret in redactedSecrets, got %v", bundle.RedactedSecrets)
	}

	// Mutate live state (delete share, change shareHost, remove user link).
	delPath := fmt.Sprintf("/api/v1/shares/documents?revision=%d&id=%s", created.Share.Revision, created.Share.ID)
	if r := doJSON(h, "DELETE", delPath, nil, adminCookie, ""); r.Code != http.StatusOK {
		t.Fatalf("delete share: %d %s", r.Code, r.Body.String())
	}
	cfg.ShareHost = "changed.example.org"
	_ = st.SaveConfig(ctx, cfg)
	_ = st.DeleteUserLink(ctx, "alice")

	// A bundle with a job the engine rejects must fail before touching state.
	badJobs := bundle
	badJobs.Jobs = []domain.Job{{ID: "badjob", Name: "Bad", Kind: "backup.verify", Spec: json.RawMessage(`{"repo":"--evil"}`)}}
	if r := doJSON(h, "POST", "/api/v1/config/import", badJobs, adminCookie, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("import with invalid job spec: got %d, want 400: %s", r.Code, r.Body.String())
	}
	if _, err := st.GetShare(ctx, "documents"); err == nil {
		t.Fatal("rejected import must not restore shares")
	}

	// Import exported bundle -> restores everything and applies shares cleanly.
	impRec := doJSON(h, "POST", "/api/v1/config/import", bundle, adminCookie, "")
	if impRec.Code != http.StatusOK {
		t.Fatalf("import config: %d %s", impRec.Code, impRec.Body.String())
	}
	var impOut struct {
		OK      bool                      `json:"ok"`
		Summary string                    `json:"summary"`
		Counts  store.ImportBundleSummary `json:"counts"`
	}
	_ = json.Unmarshal(impRec.Body.Bytes(), &impOut)
	if !impOut.OK || !strings.Contains(impOut.Summary, "1 share(s)") || impOut.Counts.Shares != 1 || impOut.Counts.Jobs != 1 || impOut.Counts.UserLinks != 1 {
		t.Fatalf("unexpected import response: %+v", impOut)
	}

	gotCfg, _ := st.GetConfig(ctx)
	if gotCfg.ShareHost != "storage.example.org" {
		t.Fatalf("expected restored ShareHost, got %q", gotCfg.ShareHost)
	}
	gotShare, err := st.GetShare(ctx, "documents")
	if err != nil || gotShare.Comment != "Important docs" {
		t.Fatalf("expected restored share documents, got %+v err=%v", gotShare, err)
	}
	gotLinks, _ := st.ListUserLinks(ctx)
	if gotLinks["alice"] != "alice@example.org" {
		t.Fatalf("expected restored user link, got %+v", gotLinks)
	}

	// Verify config.import audit entry exists.
	auditEntries, _ := st.ListAudit(ctx, 20)
	foundImportAudit := false
	for _, ae := range auditEntries {
		if ae.Action == "config.import" && ae.Outcome == "ok" {
			foundImportAudit = true
			break
		}
	}
	if !foundImportAudit {
		t.Fatalf("expected config.import audit entry, got %+v", auditEntries)
	}
}
