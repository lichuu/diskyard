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

func newRecoveryTestServer(t *testing.T) (*web.Server, *store.Store, *driver.MockHost, *auth.Manager, *http.Cookie) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mock := driver.NewMock()
	host := healthyDisksHost{mock}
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

	rec := doJSON(srv.Handler(), "POST", "/api/v1/auth/setup", setupBody(t, srv), nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("setup admin: %d %s", rec.Code, rec.Body.String())
	}
	return srv, st, mock, authMgr, rec.Result().Cookies()[0]
}

// healthyDisksHost is the mock with every disk healthy: the demo data has a
// disk with SMART warnings, which would make every readiness "warning".
type healthyDisksHost struct{ *driver.MockHost }

func (h healthyDisksHost) InspectStorage(ctx context.Context) (domain.StorageReport, error) {
	rep, err := h.MockHost.InspectStorage(ctx)
	for i := range rep.Disks {
		rep.Disks[i] = domain.Disk{Name: rep.Disks[i].Name, Path: rep.Disks[i].Path, Health: "ok"}
	}
	rep.Problems = []string{}
	return rep, err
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
		ID: "run-b1", JobID: "j-restic", Kind: "backup.restic", Trigger: "schedule", Status: "running", StartedAt: runStamp(),
	})
	_ = st.FinishJobRun(ctx, "run-b1", "ok", "Backed up 120 files", "", 500)

	if err := st.UpsertJob(ctx, domain.Job{
		ID: "j-verify", Name: "Verify Backups", Kind: "backup.verify", Schedule: "0 4 * * 0", Enabled: true,
		Spec: json.RawMessage(`{"repo":"s3:bkt/backups"}`),
	}); err != nil {
		t.Fatalf("UpsertJob verify: %v", err)
	}
	_ = st.InsertJobRun(ctx, domain.JobRun{
		ID: "run-v1", JobID: "j-verify", Kind: "backup.verify", Trigger: "schedule", Status: "running", StartedAt: runStamp(),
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
		ID: "run-v2", JobID: "j-verify", Kind: "backup.verify", Trigger: "schedule", Status: "running", StartedAt: runStamp(),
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

// runStamp is a job-run start time after every job change made so far, in a
// fixed-width form so SQLite's text ordering matches time order.
func runStamp() string {
	time.Sleep(2 * time.Millisecond)
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func TestRecoveryReadinessRequiresCorrelatedFreshEvidence(t *testing.T) {
	srv, st, _, _, adminCookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	clockOffset := 2 * time.Hour
	defer web.SetRecoveryClock(func() time.Time { return time.Now().Add(clockOffset) })()

	createShare := func(name string) domain.Share {
		t.Helper()
		rec := doJSON(h, "POST", "/api/v1/shares", domain.Share{
			Name: name, Path: "/srv/" + name,
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, adminCookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("create share %s: %d %s", name, rec.Code, rec.Body.String())
		}
		var out struct {
			Share domain.Share `json:"share"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Share
	}
	upsert := func(id, kind, schedule, spec string) {
		t.Helper()
		if err := st.UpsertJob(ctx, domain.Job{ID: id, Name: id, Kind: kind, Schedule: schedule, Enabled: true, Spec: json.RawMessage(spec)}); err != nil {
			t.Fatalf("UpsertJob %s: %v", id, err)
		}
	}
	n := 0
	run := func(jobID, kind, status, summary string) {
		t.Helper()
		n++
		id := fmt.Sprintf("run-%d", n)
		if err := st.InsertJobRun(ctx, domain.JobRun{ID: id, JobID: jobID, Kind: kind, Trigger: "schedule", Status: "running", StartedAt: runStamp()}); err != nil {
			t.Fatalf("InsertJobRun: %v", err)
		}
		if err := st.FinishJobRun(ctx, id, status, summary, "", 10); err != nil {
			t.Fatalf("FinishJobRun: %v", err)
		}
	}
	shareStatus := func(name string) web.ShareRecoveryReadiness {
		t.Helper()
		rec := doJSON(h, "GET", "/api/v1/recovery/readiness", nil, adminCookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("get readiness: %d %s", rec.Code, rec.Body.String())
		}
		var out web.RecoveryReadiness
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode readiness: %v", err)
		}
		for _, sh := range out.Shares {
			if sh.Name == name {
				return sh
			}
		}
		t.Fatalf("share %s missing from readiness %+v", name, out)
		return web.ShareRecoveryReadiness{}
	}

	media := createShare("media")
	other := createShare("backups")
	docs := createShare("documents")

	if got := shareStatus("documents"); got.Status != "at_risk" || got.BackedUp {
		t.Fatalf("a share without a backup is at risk, got %+v", got)
	}
	docs.NoBackup = true
	if rec := doJSON(h, "PUT", "/api/v1/shares/documents", docs, adminCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("mark share: %d %s", rec.Code, rec.Body.String())
	}
	if got := shareStatus("documents"); got.Status != "not_needed" {
		t.Fatalf("a share marked as needing no backup, got %+v", got)
	}
	docs, err := st.GetShare(ctx, "documents")
	if err != nil || !docs.NoBackup {
		t.Fatalf("the mark was not kept: %+v %v", docs, err)
	}
	docs.NoBackup = false
	if rec := doJSON(h, "PUT", "/api/v1/shares/documents", docs, adminCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("unmark share: %d %s", rec.Code, rec.Body.String())
	}

	// Unrelated evidence: an external repository that is watched and verified,
	// and a backup of another share with its own verification. None of it
	// covers media.
	upsert("j-watch-ext", "backup.watch", "0 */6 * * *", `{"tool":"borg","repo":"/mnt/ext/borg"}`)
	upsert("j-verify-ext", "backup.verify", "0 4 * * 0", `{"repo":"/mnt/ext/borg"}`)
	upsert("j-backup-other", "backup.restic", "0 2 * * *", `{"repo":"s3:bkt/other","paths":["/srv/backups"]}`)
	upsert("j-verify-other", "backup.verify", "0 4 * * 0", `{"repo":"s3:bkt/other"}`)
	run("j-watch-ext", "backup.watch", "ok", "newest snapshot 1h old")
	run("j-verify-ext", "backup.verify", "ok", "verified external")
	run("j-backup-other", "backup.restic", "ok", "backed up other")
	run("j-verify-other", "backup.verify", "ok", "verified other")

	// The mock seeds media with snapshots, so it is a warning without backups.
	if got := shareStatus("media"); got.Status != "warning" || got.LastBackupAt != "" || got.LastVerifiedAt != "" {
		t.Fatalf("unrelated watch/verify/backup must not protect media, got %+v", got)
	}
	// documents has no snapshots: with only unrelated evidence it is at risk.
	if got := shareStatus("documents"); got.Status != "at_risk" || got.LastBackupAt != "" || got.LastVerifiedAt != "" {
		t.Fatalf("unrelated external watch+verify must not protect documents, got %+v", got)
	}
	if got := shareStatus("backups"); got.Status != "protected" {
		t.Fatalf("other share with its own backup and verify should be protected, got %+v", got)
	}

	// A current backup of media is not enough without verifying its repository.
	upsert("j-backup-media", "backup.restic", "0 2 * * *", `{"repo":"s3:bkt/media/","shareId":"`+media.ID+`"}`)
	run("j-backup-media", "backup.restic", "ok", "backed up media")
	if got := shareStatus("media"); got.Status != "warning" || got.LastBackupStatus != "ok" || got.LastVerifiedAt != "" {
		t.Fatalf("unverified backup should be a warning, got %+v", got)
	}

	// Verifying the same repository (trailing slash aside) protects it.
	upsert("j-verify-media", "backup.verify", "0 4 * * 0", `{"repo":"s3:bkt/media"}`)
	run("j-verify-media", "backup.verify", "ok", "verified media")
	if got := shareStatus("media"); got.Status != "protected" || got.LastVerifiedSummary != "verified media" {
		t.Fatalf("verified current backup should be protected, got %+v", got)
	}

	// Three days on, the daily backup is overdue even though it succeeded.
	clockOffset = 72 * time.Hour
	if got := shareStatus("media"); got.Status != "warning" || got.LastBackupStatus != "overdue" {
		t.Fatalf("overdue backup must not stay protected, got %+v", got)
	}
	clockOffset = 2 * time.Hour

	// A run still in progress does not hide the last finished one.
	if err := st.InsertJobRun(ctx, domain.JobRun{ID: "run-live", JobID: "j-backup-media", Kind: "backup.restic", Trigger: "schedule", Status: "running", StartedAt: runStamp()}); err != nil {
		t.Fatalf("InsertJobRun running: %v", err)
	}
	if got := shareStatus("media"); got.Status != "protected" {
		t.Fatalf("running backup should keep last finished result, got %+v", got)
	}
	if err := st.FinishJobRun(ctx, "run-live", "ok", "backed up media", "", 10); err != nil {
		t.Fatal(err)
	}
	if got := shareStatus("media"); got.Status != "protected" || got.LastBackupStatus != "ok" {
		t.Fatalf("a verification stays good for its own schedule while backups go on: %+v", got)
	}
	run("j-verify-media", "backup.verify", "ok", "verified latest backup")
	if got := shareStatus("media"); got.Status != "protected" {
		t.Fatalf("fresh verification should cover the latest backup: %+v", got)
	}

	// Changing the backup job's spec makes its earlier runs, and the
	// verification made before the change, stale.
	time.Sleep(2 * time.Millisecond)
	upsert("j-backup-media", "backup.restic", "0 2 * * *", `{"repo":"s3:bkt/media","shareId":"`+media.ID+`","exclude":["*.tmp"]}`)
	if got := shareStatus("media"); got.Status != "warning" || got.LastBackupStatus != "stale" {
		t.Fatalf("changed backup job must not stay protected on old runs, got %+v", got)
	}
	run("j-backup-media", "backup.restic", "ok", "backed up media")
	if got := shareStatus("media"); got.Status != "warning" || !strings.HasPrefix(got.LastVerifiedSummary, "stale") {
		t.Fatalf("verification from before the backup change must not count, got %+v", got)
	}
	run("j-verify-media", "backup.verify", "ok", "verified media again")
	if got := shareStatus("media"); got.Status != "protected" {
		t.Fatalf("fresh backup and verify after change should protect, got %+v", got)
	}

	// Moving the verify job to another repository drops the correlation.
	time.Sleep(2 * time.Millisecond)
	upsert("j-verify-media", "backup.verify", "0 4 * * 0", `{"repo":"s3:bkt/elsewhere"}`)
	run("j-verify-media", "backup.verify", "ok", "verified elsewhere")
	if got := shareStatus("media"); got.Status != "warning" {
		t.Fatalf("verify of another repository must not protect media, got %+v", got)
	}
	upsert("j-verify-media", "backup.verify", "0 4 * * 0", `{"repo":"s3:bkt/media"}`)
	run("j-verify-media", "backup.verify", "ok", "verified media")

	// A failing watch of the same repository puts the share at risk.
	upsert("j-watch-media", "backup.watch", "0 */6 * * *", `{"tool":"restic","repo":"s3:bkt/media"}`)
	run("j-watch-media", "backup.watch", "failed", "newest snapshot 80h old")
	if got := shareStatus("media"); got.Status != "at_risk" {
		t.Fatalf("failing watch of the backup repository should be at_risk, got %+v", got)
	}
	run("j-watch-media", "backup.watch", "ok", "newest snapshot 1h old")
	if got := shareStatus("media"); got.Status != "protected" {
		t.Fatalf("recovered watch should leave media protected, got %+v", got)
	}

	// A job follows the share ID, but its previous backup still has the old path.
	media.Path = "/mnt/tank"
	if rec := doJSON(h, "PUT", "/api/v1/shares/media", media, adminCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("move share: %d %s", rec.Code, rec.Body.String())
	}
	if got := shareStatus("media"); got.Status != "warning" || got.LastBackupStatus != "stale" {
		t.Fatalf("previous folder's backup must not protect a new path: %+v", got)
	}
	run("j-verify-media", "backup.verify", "ok", "verified before the first backup of the new path")
	run("j-backup-media", "backup.restic", "ok", "backed up moved media")
	if got := shareStatus("media"); got.Status != "warning" || !strings.HasPrefix(got.LastVerifiedSummary, "stale") {
		t.Errorf("verification before the first backup of a new path counted: %+v", got)
	}
	run("j-verify-media", "backup.verify", "ok", "verified moved media")
	if got := shareStatus("media"); got.Status != "protected" {
		t.Fatalf("new path should be protected after backup and verification: %+v", got)
	}

	run("j-backup-media", "backup.restic", "failed", "backup failed")
	run("j-backup-media", domain.RunKindBackupRestore, "ok", "restored old data")
	if got := shareStatus("media"); got.BackedUp || got.LastBackupStatus != "failed" {
		t.Fatalf("restore masked the failed backup: %+v", got)
	}

	// A disabled backup job no longer protects the share.
	if err := st.UpsertJob(ctx, domain.Job{ID: "j-backup-media", Name: "j-backup-media", Kind: "backup.restic", Schedule: "0 2 * * *", Enabled: false,
		Spec: json.RawMessage(`{"repo":"s3:bkt/media","shareId":"` + media.ID + `","exclude":["*.tmp"]}`)}); err != nil {
		t.Fatalf("disable backup: %v", err)
	}
	if got := shareStatus("media"); got.Status != "warning" || got.LastBackupStatus != "disabled" {
		t.Fatalf("disabled backup must not protect media, got %+v", got)
	}
	_ = other
}

func TestRecoveryReadinessRejectsFalsePositiveClaims(t *testing.T) {
	srv, st, mock, _, adminCookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()

	// Base time well after job/share creation, with exact whole-second base
	// for testing RFC3339Nano text ordering vs real time ordering.
	base := time.Now().UTC().Truncate(time.Second).Add(2 * time.Second)
	now := base.Add(2 * time.Hour)
	defer web.SetRecoveryClock(func() time.Time { return now })()

	createShare := func(name string) domain.Share {
		t.Helper()
		_ = mock.CreateFolder(ctx, []string{"/srv"}, "/srv/"+name, "", "", "")
		rec := doJSON(h, "POST", "/api/v1/shares", domain.Share{
			Name: name, Path: "/srv/" + name,
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, adminCookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("create share %s: %d %s", name, rec.Code, rec.Body.String())
		}
		var out struct {
			Share domain.Share `json:"share"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.Share
	}
	upsert := func(id, kind, schedule string, enabled bool, spec string) {
		t.Helper()
		if err := st.UpsertJob(ctx, domain.Job{
			ID: id, Name: id, Kind: kind, Schedule: schedule, Enabled: enabled, Spec: json.RawMessage(spec),
		}); err != nil {
			t.Fatalf("UpsertJob %s: %v", id, err)
		}
	}
	runSeq := 0
	insertRun := func(jobID, kind, status, summary, startedAt, finishedAt string) {
		t.Helper()
		runSeq++
		id := fmt.Sprintf("fp-run-%d", runSeq)
		if err := st.InsertJobRun(ctx, domain.JobRun{
			ID: id, JobID: jobID, Kind: kind, Trigger: "schedule",
			Status: status, Summary: summary, StartedAt: startedAt, FinishedAt: finishedAt,
		}); err != nil {
			t.Fatalf("InsertJobRun %s: %v", id, err)
		}
	}
	shareStatus := func(name string) web.ShareRecoveryReadiness {
		t.Helper()
		rec := doJSON(h, "GET", "/api/v1/recovery/readiness", nil, adminCookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("get readiness: %d %s", rec.Code, rec.Body.String())
		}
		var out web.RecoveryReadiness
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode readiness: %v", err)
		}
		for _, sh := range out.Shares {
			if sh.Name == name {
				return sh
			}
		}
		t.Fatalf("share %s missing from readiness %+v", name, out)
		return web.ShareRecoveryReadiness{}
	}

	// 1. A backup edit of what is backed up, via HTTP, immediately stales both backup and verification evidence.
	docs := createShare("documents")
	upsert("j-b-docs", "backup.restic", "0 2 * * *", true, `{"repo":"s3:bkt/docs","shareId":"`+docs.ID+`"}`)
	upsert("j-v-docs", "backup.verify", "0 4 * * 0", true, `{"repo":"s3:bkt/docs"}`)
	bStart := runStamp()
	bFin := runStamp()
	vStart := runStamp()
	vFin := runStamp()
	insertRun("j-b-docs", "backup.restic", "ok", "backed up docs", bStart, bFin)
	insertRun("j-v-docs", "backup.verify", "ok", "verified docs", vStart, vFin)
	if got := shareStatus("documents"); got.Status != "protected" || got.LastVerifiedSummary != "verified docs" {
		t.Fatalf("expected documents protected before HTTP edit, got %+v", got)
	}
	time.Sleep(2 * time.Millisecond)
	editRec := doJSON(h, "PUT", "/api/v1/jobs/j-b-docs", map[string]any{
		"name":     "j-b-docs",
		"schedule": "0 2 * * *",
		"enabled":  true,
		"spec":     map[string]any{"repo": "s3:bkt/docs", "shareId": docs.ID, "exclude": []string{"*.tmp"}},
	}, adminCookie, "")
	if editRec.Code != http.StatusOK {
		t.Fatalf("PUT edit backup job: %d %s", editRec.Code, editRec.Body.String())
	}
	if got := shareStatus("documents"); got.Status != "warning" || got.LastBackupStatus != "stale" || !strings.HasPrefix(got.LastVerifiedSummary, "stale:") {
		t.Fatalf("editing backup job must immediately stale both backup and prior verify, got %+v", got)
	}

	// 2. Missing / partial evidence must never claim protected.
	partial := createShare("partial")
	upsert("j-b-partial", "backup.restic", "0 2 * * *", true, `{"repo":"s3:bkt/partial","shareId":"`+partial.ID+`"}`)
	upsert("j-v-partial", "backup.verify", "0 4 * * 0", true, `{"repo":"s3:bkt/partial"}`)

	// Verify ran ok, but backup has never run -> at_risk and verify marked stale.
	insertRun("j-v-partial", "backup.verify", "ok", "verified empty repo",
		base.Add(10*time.Second).Format(time.RFC3339Nano),
		base.Add(20*time.Second).Format(time.RFC3339Nano))
	if got := shareStatus("partial"); got.Status != "at_risk" || !strings.HasPrefix(got.LastVerifiedSummary, "stale:") {
		t.Fatalf("verify without any backup run must not appear cleanly verified, got %+v", got)
	}

	// Valid backup, but verify ok has missing finished_at -> warning, not protected.
	insertRun("j-b-partial", "backup.restic", "ok", "backed up partial",
		base.Add(30*time.Second).Format(time.RFC3339Nano),
		base.Add(40*time.Second).Format(time.RFC3339Nano))
	insertRun("j-v-partial", "backup.verify", "ok", "verify missing finish",
		base.Add(50*time.Second).Format(time.RFC3339Nano),
		"")
	if got := shareStatus("partial"); got.Status != "warning" || !strings.HasPrefix(got.LastVerifiedSummary, "stale:") {
		t.Fatalf("verify missing finished_at must not protect share, got %+v", got)
	}

	// Verify ok has finished_at before started_at -> warning, not protected.
	insertRun("j-v-partial", "backup.verify", "ok", "verify backwards finish",
		base.Add(70*time.Second).Format(time.RFC3339Nano),
		base.Add(60*time.Second).Format(time.RFC3339Nano))
	if got := shareStatus("partial"); got.Status != "warning" || !strings.HasPrefix(got.LastVerifiedSummary, "stale:") {
		t.Fatalf("verify with finished_at < started_at must not protect share, got %+v", got)
	}

	// Backup ok has finished_at in the future -> not protected.
	insertRun("j-b-partial", "backup.restic", "ok", "future finish",
		base.Add(80*time.Second).Format(time.RFC3339Nano),
		now.Add(10*time.Minute).Format(time.RFC3339Nano))
	insertRun("j-v-partial", "backup.verify", "ok", "valid verify",
		base.Add(90*time.Second).Format(time.RFC3339Nano),
		base.Add(95*time.Second).Format(time.RFC3339Nano))
	if got := shareStatus("partial"); got.Status == "protected" || got.LastBackupStatus != "stale" {
		t.Fatalf("backup with future finished_at must not protect share, got %+v", got)
	}

	// 4a. Verified-before-latest-backup with RFC3339Nano whole-second ordering:
	// "T0Z" sorts AFTER "T0.5Z" in SQLite text order because 'Z' > '.'.
	orderShare := createShare("ordering")
	upsert("j-b-ord", "backup.restic", "0 2 * * *", true, `{"repo":"s3:bkt/ord","shareId":"`+orderShare.ID+`"}`)
	upsert("j-v-ord", "backup.verify", "0 4 * * 0", true, `{"repo":"s3:bkt/ord"}`)
	wholeSec := base.Add(100 * time.Second).Truncate(time.Second)
	insertRun("j-b-ord", "backup.restic", "ok", "backup 1",
		wholeSec.Format(time.RFC3339Nano),
		wholeSec.Add(100*time.Millisecond).Format(time.RFC3339Nano))
	insertRun("j-v-ord", "backup.verify", "ok", "verify after backup 1",
		wholeSec.Add(200*time.Millisecond).Format(time.RFC3339Nano),
		wholeSec.Add(300*time.Millisecond).Format(time.RFC3339Nano))
	insertRun("j-b-ord", "backup.restic", "ok", "backup 2 after verify",
		wholeSec.Add(500*time.Millisecond).Format(time.RFC3339Nano),
		wholeSec.Add(600*time.Millisecond).Format(time.RFC3339Nano))
	if got := shareStatus("ordering"); got.Status != "protected" {
		t.Fatalf("a verify after the first backup should cover later ones, got %+v", got)
	}
	// A failed sub-second run after a whole-second ok run must report at_risk.
	insertRun("j-b-ord", "backup.restic", "failed", "backup 3 failed",
		wholeSec.Add(700*time.Millisecond).Format(time.RFC3339Nano),
		wholeSec.Add(800*time.Millisecond).Format(time.RFC3339Nano))
	if got := shareStatus("ordering"); got.Status != "at_risk" || got.LastBackupStatus != "failed" {
		t.Fatalf("newer sub-second failed backup must not be hidden by whole-second ok run, got %+v", got)
	}

	// 4b. Two covering backup jobs writing to the same repo: if the second backup
	// finishes after the last verify, the share is no longer protected.
	multi := createShare("multi")
	upsert("j-b-multi-1", "backup.restic", "0 2 * * *", true, `{"repo":"s3:bkt/multi","shareId":"`+multi.ID+`"}`)
	upsert("j-b-multi-2", "backup.restic", "0 3 * * *", true, `{"repo":"s3:bkt/multi","paths":["/srv/multi"]}`)
	upsert("j-v-multi", "backup.verify", "0 4 * * 0", true, `{"repo":"s3:bkt/multi"}`)
	insertRun("j-b-multi-1", "backup.restic", "ok", "multi 1",
		base.Add(10*time.Second).Format(time.RFC3339Nano),
		base.Add(20*time.Second).Format(time.RFC3339Nano))
	insertRun("j-v-multi", "backup.verify", "ok", "verified multi 1",
		base.Add(30*time.Second).Format(time.RFC3339Nano),
		base.Add(40*time.Second).Format(time.RFC3339Nano))
	insertRun("j-b-multi-2", "backup.restic", "ok", "multi 2 after verify",
		base.Add(50*time.Second).Format(time.RFC3339Nano),
		base.Add(60*time.Second).Format(time.RFC3339Nano))
	if got := shareStatus("multi"); got.Status != "protected" {
		t.Fatalf("one covering backup verified after its first run should protect, got %+v", got)
	}
	insertRun("j-v-multi", "backup.verify", "ok", "verified multi 2",
		base.Add(70*time.Second).Format(time.RFC3339Nano),
		base.Add(80*time.Second).Format(time.RFC3339Nano))
	if got := shareStatus("multi"); got.Status != "protected" {
		t.Fatalf("verify after latest covering backup to same repo should protect, got %+v", got)
	}

	// When both backups fail, the most recent failure should be shown,
	// even if its job comes second alphabetically.
	insertRun("j-b-multi-1", "backup.restic", "failed", "older failure",
		base.Add(90*time.Second).Format(time.RFC3339Nano),
		base.Add(91*time.Second).Format(time.RFC3339Nano))
	latest := base.Add(95 * time.Second).Format(time.RFC3339Nano)
	insertRun("j-b-multi-2", "backup.restic", "failed", "newer failure",
		base.Add(94*time.Second).Format(time.RFC3339Nano), latest)
	if got := shareStatus("multi"); got.LastBackupStatus != "failed" || got.LastBackupAt != latest {
		t.Fatalf("wanted the latest failed backup at %s, got %+v", latest, got)
	}

	// 5. Unrelated repo paths, shareId+paths mismatch, traversal and sub/sibling paths.
	createShare("target")
	unrelated := createShare("unrelated")

	// Backup job with shareId=unrelated AND paths=["/srv/target"] only backs up unrelated.
	upsert("j-b-both", "backup.restic", "0 2 * * *", true,
		`{"repo":"/mnt/repos/both","shareId":"`+unrelated.ID+`","paths":["/srv/target"]}`)
	upsert("j-v-both", "backup.verify", "0 4 * * 0", true, `{"repo":"/mnt/repos/both"}`)
	insertRun("j-b-both", "backup.restic", "ok", "backed up unrelated",
		base.Add(10*time.Second).Format(time.RFC3339Nano),
		base.Add(20*time.Second).Format(time.RFC3339Nano))
	insertRun("j-v-both", "backup.verify", "ok", "verified both",
		base.Add(30*time.Second).Format(time.RFC3339Nano),
		base.Add(40*time.Second).Format(time.RFC3339Nano))

	// Backup job with traversal / relative / subdir / sibling paths must not cover /srv/target.
	upsert("j-b-tricky", "backup.restic", "0 2 * * *", true,
		`{"repo":"/mnt/repos/tricky","paths":["/srv/unrelated/..","srv/target","","/srv/target/sub","/srv/target2"]}`)
	upsert("j-v-tricky", "backup.verify", "0 4 * * 0", true, `{"repo":"/mnt/repos/tricky"}`)
	insertRun("j-b-tricky", "backup.restic", "ok", "backed up tricky",
		base.Add(10*time.Second).Format(time.RFC3339Nano),
		base.Add(20*time.Second).Format(time.RFC3339Nano))
	insertRun("j-v-tricky", "backup.verify", "ok", "verified tricky",
		base.Add(30*time.Second).Format(time.RFC3339Nano),
		base.Add(40*time.Second).Format(time.RFC3339Nano))

	if got := shareStatus("target"); got.Status != "at_risk" || got.LastBackupAt != "" || got.LastVerifiedAt != "" {
		t.Fatalf("unrelated/ambiguous/traversal paths must not cover target share, got %+v", got)
	}

	// Backup of target to /mnt/repos/target, verified only on parent/child/sibling repo paths.
	upsert("j-b-target", "backup.restic", "0 2 * * *", true, `{"repo":"/mnt/repos/target","paths":["/srv/target"]}`)
	insertRun("j-b-target", "backup.restic", "ok", "backed up target",
		base.Add(10*time.Second).Format(time.RFC3339Nano),
		base.Add(20*time.Second).Format(time.RFC3339Nano))
	for i, badRepo := range []string{"/mnt/repos", "/mnt/repos/target/sub", "/mnt/repos/target2"} {
		vid := fmt.Sprintf("j-v-bad-%d", i)
		upsert(vid, "backup.verify", "0 4 * * 0", true, `{"repo":"`+badRepo+`"}`)
		insertRun(vid, "backup.verify", "ok", "verified "+badRepo,
			base.Add(30*time.Second).Format(time.RFC3339Nano),
			base.Add(40*time.Second).Format(time.RFC3339Nano))
	}
	if got := shareStatus("target"); got.Status != "warning" || got.LastBackupStatus != "ok" || got.LastVerifiedAt != "" {
		t.Fatalf("verify of unrelated parent/child/sibling repo paths must not protect target, got %+v", got)
	}
}

// A backup.watch job whose paths hold a share counts as its backup once its
// latest run is ok and current, showing the snapshot's time; without paths,
// or while failing, it covers nothing.
func TestRecoveryReadinessCountsDeclaredOutsideBackups(t *testing.T) {
	srv, st, mock, _, adminCookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := context.Background()
	defer web.SetRecoveryClock(func() time.Time { return time.Now().Add(2 * time.Hour) })()

	for _, name := range []string{"photos", "photos-old", "films", "music"} {
		_ = mock.CreateFolder(ctx, []string{"/srv"}, "/srv/"+name, "", "", "")
		rec := doJSON(h, "POST", "/api/v1/shares", domain.Share{
			Name: name, Path: "/srv/" + name,
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, adminCookie, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("create share %s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	upsert := func(id, kind, spec string) {
		t.Helper()
		if err := st.UpsertJob(ctx, domain.Job{ID: id, Name: id, Kind: kind, Schedule: "0 */6 * * *", Enabled: true, Spec: json.RawMessage(spec)}); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	run := func(jobID, kind, status string) {
		t.Helper()
		n++
		id := fmt.Sprintf("run-%d", n)
		if err := st.InsertJobRun(ctx, domain.JobRun{ID: id, JobID: jobID, Kind: kind, Trigger: "schedule", Status: "running", StartedAt: runStamp()}); err != nil {
			t.Fatal(err)
		}
		if err := st.FinishJobRun(ctx, id, status, status, "", 10); err != nil {
			t.Fatal(err)
		}
	}
	snapAt := time.Now().UTC().Add(-5 * time.Hour).Truncate(time.Second)
	watchOK := func(jobID string, folders ...string) {
		t.Helper()
		run(jobID, "backup.watch", "ok")
		runs, err := st.ListJobRuns(ctx, jobID, 1)
		if err != nil || len(runs) != 1 {
			t.Fatalf("watch runs: %v, %v", runs, err)
		}
		checked, err := time.Parse(time.RFC3339Nano, runs[0].FinishedAt)
		if err != nil {
			t.Fatal(err)
		}
		res := jobs.WatchResult{CheckedAt: checked, Folders: map[string]time.Time{}}
		for _, f := range folders {
			res.Folders[f] = snapAt
		}
		if err := jobs.SaveWatchResult(ctx, st, jobID, res); err != nil {
			t.Fatal(err)
		}
	}
	share := func(name string) web.ShareRecoveryReadiness {
		t.Helper()
		rec := doJSON(h, "GET", "/api/v1/recovery/readiness", nil, adminCookie, "")
		var out web.RecoveryReadiness
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("readiness: %d %s", rec.Code, rec.Body.String())
		}
		for _, sh := range out.Shares {
			if sh.Name == name {
				return sh
			}
		}
		t.Fatalf("share %s missing", name)
		return web.ShareRecoveryReadiness{}
	}

	// Nothing declared: the repository's freshness says nothing about films.
	upsert("w-plain", "backup.watch", `{"tool":"restic","repo":"/mnt/ext/restic"}`)
	watchOK("w-plain")
	if got := share("films"); got.BackedUp || got.LastBackupAt != "" {
		t.Fatalf("a watch without paths covered films: %+v", got)
	}

	// Declared and confirmed: backed up as of the snapshot, not verified.
	upsert("w-restic", "backup.watch", `{"tool":"restic","repo":"/mnt/ext/restic","paths":["/srv/photos","/srv/films"]}`)
	watchOK("w-restic", "/srv/photos", "/srv/films")
	got := share("photos")
	if !got.BackedUp || got.Status != "warning" || got.LastBackupStatus != "ok" || got.LastBackupAt != snapAt.Format(time.RFC3339Nano) || got.LastVerifiedAt != "" {
		t.Fatalf("declared restic watch: %+v", got)
	}
	if got := share("photos-old"); got.BackedUp {
		t.Fatalf("/srv/photos covered /srv/photos-old: %+v", got)
	}
	// A check of the same repository after the watch makes it protected.
	upsert("v-restic", "backup.verify", `{"repo":"/mnt/ext/restic/"}`)
	run("v-restic", "backup.verify", "ok")
	if got := share("photos"); got.Status != "protected" || !got.BackedUp {
		t.Fatalf("verified restic watch: %+v", got)
	}

	// A subsequent scan may save its result before its run is marked finished.
	if err := jobs.SaveWatchResult(ctx, st, "w-restic", jobs.WatchResult{
		CheckedAt: time.Now().UTC(), Folders: map[string]time.Time{"/srv/photos": snapAt},
	}); err != nil {
		t.Fatal(err)
	}
	if got := share("photos"); got.BackedUp {
		t.Fatalf("a different scan's results counted for the completed run: %+v", got)
	}

	// A folder the run did not find in the snapshots does not count.
	upsert("w-restic", "backup.watch", `{"tool":"restic","repo":"/mnt/ext/restic","paths":["/srv/photos","/srv/films"]}`)
	watchOK("w-restic", "/srv/photos")
	if got := share("films"); got.BackedUp || got.LastBackupStatus == "ok" {
		t.Fatalf("a folder missing from the result counted: %+v", got)
	}

	// A failed run does not count, and makes a share with no other backup at risk.
	run("w-restic", "backup.watch", "failed")
	if got := share("photos"); got.BackedUp || got.Status != "at_risk" || got.LastBackupStatus != "failed" {
		t.Fatalf("failed watch: %+v", got)
	}

	// Borg by declaration: backed up, never verified (backup.verify checks
	// restic only), even with a check job naming the same repository.
	upsert("w-borg", "backup.watch", `{"tool":"borg","repo":"/mnt/ext/borg","paths":["/srv/music"]}`)
	watchOK("w-borg", "/srv/music")
	upsert("v-borg", "backup.verify", `{"repo":"/mnt/ext/borg"}`)
	run("v-borg", "backup.verify", "ok")
	if got := share("music"); !got.BackedUp || got.Status != "warning" || got.LastVerifiedAt != "" {
		t.Fatalf("borg watch: %+v", got)
	}

	// A share protected by its own backup stays protected while an
	// unrelated watch that declares it fails.
	upsert("b-music", "backup.restic", `{"repo":"/mnt/own","paths":["/srv/music"]}`)
	run("b-music", "backup.restic", "ok")
	upsert("v-own", "backup.verify", `{"repo":"/mnt/own"}`)
	run("v-own", "backup.verify", "ok")
	run("w-borg", "backup.watch", "failed")
	if got := share("music"); got.Status != "protected" || got.LastBackupStatus != "ok" {
		t.Fatalf("an unrelated failed watch made music worse: %+v", got)
	}
}
