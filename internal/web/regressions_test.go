package web_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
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

func deleteURL(sh domain.Share) string {
	return fmt.Sprintf("/api/v1/shares/%s?id=%s&revision=%d", sh.Name, sh.ID, sh.Revision)
}

func TestV1BugRegressions(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "diskyard.db")
	keyPath := filepath.Join(dir, "master.key")
	st, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	host := driver.NewMock()
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	_ = jobEng.Start(context.Background())
	defer jobEng.Stop()
	alertEng := alerts.NewEngine(st, host, ev.Publish)
	metricsCol := metrics.NewCollector(st, host, true)

	srv := web.NewServer(st, host, authMgr, jobEng, alertEng, metricsCol, ev, "2.0.0-test", "mock", false)
	h := srv.Handler()

	rec := doJSON(h, "POST", "/api/v1/auth/setup", setupBody(t, srv), nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("setup: %d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]

	// Bug 1 (Critical): Backup retention must NEVER delete snapshots belonging to another backup job.
	t.Run("restic_retention_isolated_per_job", func(t *testing.T) {
		r1 := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
			"name": "Backup Docs", "kind": "backup.restic", "schedule": "0 2 * * *", "enabled": true,
			"spec": map[string]any{"repo": "s3:shared-repo", "paths": []string{"/srv/documents"}, "keepDaily": 1},
		}, cookie, "")
		r2 := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
			"name": "Backup Media", "kind": "backup.restic", "schedule": "0 3 * * *", "enabled": true,
			"spec": map[string]any{"repo": "s3:shared-repo", "paths": []string{"/srv/media"}, "keepDaily": 1},
		}, cookie, "")
		var j1, j2 domain.Job
		_ = json.Unmarshal(r1.Body.Bytes(), &j1)
		_ = json.Unmarshal(r2.Body.Bytes(), &j2)

		// Run job 2 once, then run job 1 twice (triggering keepDaily=1 pruning on job 1)
		for _, id := range []string{j2.ID, j1.ID, j1.ID} {
			if r := doJSON(h, "POST", "/api/v1/jobs/"+id+"/trigger", nil, cookie, ""); r.Code != http.StatusOK {
				t.Fatalf("trigger: %d %s", r.Code, r.Body.String())
			}
			for deadline := time.Now().Add(10 * time.Second); jobEng.IsRunning(id); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("job %s did not finish", id)
				}
			}
		}

		snaps, err := host.ListBackupSnapshots(context.Background(), "s3:shared-repo", domain.RepoCredentials{}, "")
		if err != nil {
			t.Fatalf("list snapshots: %v", err)
		}
		j1Count, j2Count := 0, 0
		for _, sn := range snaps {
			for _, tag := range sn.Tags {
				if tag == "diskyard-job:"+j1.ID {
					j1Count++
				}
				if tag == "diskyard-job:"+j2.ID {
					j2Count++
				}
			}
		}
		if j1Count != 1 {
			t.Fatalf("expected job 1 pruned to 1 snapshot, got %d", j1Count)
		}
		if j2Count != 1 {
			t.Fatalf("CRITICAL REGRESSION: job 1 retention deleted job 2's snapshot (j2Count=%d)", j2Count)
		}
	})

	// Bug 2 (High): A scheduled backup job that has never run must NOT appear
	// healthy, but a job created a minute ago has not missed anything yet.
	t.Run("never_run_backup_job_alerts", func(t *testing.T) {
		r := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
			"name": "Unrun Nightly Backup", "kind": "backup.restic", "schedule": "0 1 * * *", "enabled": true,
			"spec": map[string]any{"repo": "s3:never-ran", "paths": []string{"/srv/documents"}},
		}, cookie, "")
		if r.Code != http.StatusOK {
			t.Fatalf("create job: %d %s", r.Code, r.Body.String())
		}
		var created domain.Job
		_ = json.Unmarshal(r.Body.Bytes(), &created)
		for i := 0; i < 3; i++ {
			if _, err := alertEng.Evaluate(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		alRes := doJSON(h, "GET", "/api/v1/alerts", nil, cookie, "")
		if alRes.Code != http.StatusOK || strings.Contains(alRes.Body.String(), "has never completed a run") {
			t.Fatalf("a job created just now must not raise never-ran: %d %s", alRes.Code, alRes.Body.String())
		}

		// A job like it created three days ago has missed its first runs.
		old := created
		old.ID, old.Name = created.ID+"-old", "Old Unrun Backup"
		old.CreatedAt = time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339Nano)
		if err := st.UpsertJob(context.Background(), old); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if _, err := alertEng.Evaluate(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		alRes = doJSON(h, "GET", "/api/v1/alerts", nil, cookie, "")
		if alRes.Code != http.StatusOK || !strings.Contains(alRes.Body.String(), "has never completed a run") {
			t.Fatalf("expected never-run warning alert, got %d %s", alRes.Code, alRes.Body.String())
		}
	})

	// Bug 3 (High): Outdated share editor must NEVER silently restore public write access.
	t.Run("stale_share_editor_cannot_restore_public_access", func(t *testing.T) {
		// Create public share
		r := doJSON(h, "POST", "/api/v1/shares", domain.Share{
			Name: "docs", Path: "/srv/documents",
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, cookie, "")
		if r.Code != http.StatusOK {
			t.Fatalf("create share: %d %s", r.Code, r.Body.String())
		}
		orig, _ := st.GetShare(context.Background(), "docs")
		// Admin hardens it to private
		r = doJSON(h, "PUT", "/api/v1/shares/docs", domain.Share{
			ID: orig.ID, Name: "docs", Path: "/srv/documents", Revision: orig.Revision,
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
		}, cookie, "")
		if r.Code != http.StatusOK {
			t.Fatalf("harden share: %d %s", r.Code, r.Body.String())
		}
		// Stale editor with original revision tries to save public access -> MUST be 409 Conflict
		if stale := doJSON(h, "PUT", "/api/v1/shares/docs", domain.Share{
			ID: orig.ID, Name: "docs", Path: "/srv/documents", Revision: orig.Revision,
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, cookie, ""); stale.Code != http.StatusConflict {
			t.Fatalf("expected 409 for stale rev, got %d", stale.Code)
		}
		// Stale/malformed editor omitting revision (0) -> MUST ALSO be 409 Conflict
		if zeroRev := doJSON(h, "PUT", "/api/v1/shares/docs", domain.Share{
			Name: "docs", Path: "/srv/documents", Revision: 0,
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, cookie, ""); zeroRev.Code != http.StatusConflict {
			t.Fatalf("expected 409 for omitted rev 0, got %d", zeroRev.Code)
		}
		sh, _ := st.GetShare(context.Background(), "docs")
		if sh.SMB.Access != domain.AccessPrivate {
			t.Fatalf("share access was overwritten to %q", sh.SMB.Access)
		}
	})

	// Bug 4 (High): Recreated share must NOT inherit old replication target or snapshot schedule.
	t.Run("deleted_share_atomically_cleans_jobs", func(t *testing.T) {
		doJSON(h, "POST", "/api/v1/shares", domain.Share{
			Name: "ephemeral", Path: "/srv/media",
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, cookie, "")
		doJSON(h, "POST", "/api/v1/jobs", map[string]any{
			"name": "Ephemeral Snap", "kind": "snap.create", "schedule": "0 * * * *", "enabled": true,
			"spec": map[string]any{"shareName": "ephemeral", "keepCount": 5},
		}, cookie, "")
		doJSON(h, "POST", "/api/v1/jobs", map[string]any{
			"name": "Ephemeral Repl", "kind": "repl.send", "schedule": "0 4 * * *", "enabled": true,
			"spec": map[string]any{"shareName": "ephemeral", "target": "offsite/ephemeral"},
		}, cookie, "")

		ephemeral, _ := st.GetShare(context.Background(), "ephemeral")
		if del := doJSON(h, "DELETE", deleteURL(ephemeral), nil, cookie, ""); del.Code != http.StatusOK {
			t.Fatalf("delete share: %d %s", del.Code, del.Body.String())
		}
		jobsAfter, _ := st.ListJobs(context.Background())
		for _, j := range jobsAfter {
			if strings.Contains(string(j.Spec), `"ephemeral"`) {
				t.Fatalf("orphaned job %q survived share deletion", j.Name)
			}
		}
	})

	// Bug 5 (High): Incomplete/corrupted state file fails closed instead of losing shares.
	t.Run("corrupted_db_fails_closed", func(t *testing.T) {
		badPath := filepath.Join(t.TempDir(), "corrupt.db")
		if err := os.WriteFile(badPath, []byte("not a valid sqlite file truncated"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Open(badPath, keyPath); err == nil {
			t.Fatal("expected corrupted/incomplete sqlite db to fail closed on Open")
		}
	})

	// Bug 6 (Medium): Invalid share does not create folder or return stale preview.
	t.Run("invalid_share_creates_no_folder_and_refuses_preview", func(t *testing.T) {
		badShare := domain.Share{
			Name: "badshare", Path: "/srv/does-not-exist",
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate}, // invalid: no users
		}
		if r := doJSON(h, "POST", "/api/v1/shares", badShare, cookie, ""); r.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 creating invalid share, got %d", r.Code)
		}
		if r := doJSON(h, "POST", "/api/v1/shares/preview", badShare, cookie, ""); r.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 previewing invalid share, got %d", r.Code)
		}
		if _, err := host.GetFolderPerms(context.Background(), []string{"/srv"}, "/srv/does-not-exist"); err == nil {
			t.Fatal("invalid share must never create missing folder as side effect")
		}
	})

	// Bug 7 (Low): Enabling Time Machine on an existing share returns the restart warning.
	t.Run("enabling_timemachine_on_existing_share_warns_restart", func(t *testing.T) {
		cur, _ := st.GetShare(context.Background(), "docs")
		r := doJSON(h, "PUT", "/api/v1/shares/docs", domain.Share{
			ID: cur.ID, Name: "docs", Path: "/srv/documents", Revision: cur.Revision,
			SMB: domain.SMBConfig{
				Enabled: true, Browseable: true, Access: domain.AccessPrivate,
				Users: map[string]string{"alice": domain.PermRW}, TimeMachine: true, TimeMachineMaxGB: 500,
			},
		}, cookie, "")
		if r.Code != http.StatusOK {
			t.Fatalf("enable time machine: %d %s", r.Code, r.Body.String())
		}
		if !strings.Contains(r.Body.String(), "restart smbd") {
			t.Fatalf("expected Time Machine restart warning in response, got %s", r.Body.String())
		}
	})

	// Reviewer Bug C: Old edit from deleted share MUST NOT overwrite recreated share with reused name.
	t.Run("old_edit_cannot_overwrite_recreated_share_same_name", func(t *testing.T) {
		r := doJSON(h, "POST", "/api/v1/shares", domain.Share{
			Name: "reused", Path: "/srv/media",
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, cookie, "")
		if r.Code != http.StatusOK {
			t.Fatalf("create reused v1: %d %s", r.Code, r.Body.String())
		}
		first, _ := st.GetShare(context.Background(), "reused")

		// Delete and recreate with a DIFFERENT folder
		doJSON(h, "DELETE", deleteURL(first), nil, cookie, "")
		r = doJSON(h, "POST", "/api/v1/shares", domain.Share{
			Name: "reused", Path: "/srv/backups",
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
		}, cookie, "")
		if r.Code != http.StatusOK {
			t.Fatalf("recreate reused v2: %d %s", r.Code, r.Body.String())
		}
		second, _ := st.GetShare(context.Background(), "reused")
		if second.Revision <= first.Revision || second.ID == first.ID {
			t.Fatalf("recreated share must have strictly higher monotonic revision and new ID: first=%+v second=%+v", first, second)
		}

		// Old editor submits original share's revision/ID -> MUST fail with 409 Conflict!
		oldSave := doJSON(h, "PUT", "/api/v1/shares/reused", domain.Share{
			ID: first.ID, Name: "reused", Path: "/srv/media", Revision: first.Revision,
			SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
		}, cookie, "")
		if oldSave.Code != http.StatusConflict {
			t.Fatalf("REGRESSION Bug C: old edit overwrote replacement share (status=%d)", oldSave.Code)
		}
		// Outdated DELETE carrying old share's ID/revision -> MUST ALSO fail with 409 Conflict!
		oldDel := doJSON(h, "DELETE", deleteURL(first), nil, cookie, "")
		if oldDel.Code != http.StatusConflict {
			t.Fatalf("REGRESSION Finding 5a: outdated delete removed replacement share (status=%d)", oldDel.Code)
		}
		for _, query := range []string{"", "?id=" + second.ID, fmt.Sprintf("?revision=%d", second.Revision)} {
			r := doJSON(h, "DELETE", "/api/v1/shares/reused"+query, nil, cookie, "")
			if r.Code < 400 || r.Code >= 500 {
				t.Fatalf("incomplete delete %q returned %d", query, r.Code)
			}
		}
		after, _ := st.GetShare(context.Background(), "reused")
		if after.Path != "/srv/backups" {
			t.Fatalf("replacement share path was clobbered to %q", after.Path)
		}
	})

	// Reviewer Bug A (backend preservation) + SnapRAID/mergerfs + Clients + Share Import
	t.Run("nfs_ro_multi_client_snapraid_mergerfs_clients_import", func(t *testing.T) {
		// Multi-client read-only NFS share
		r := doJSON(h, "POST", "/api/v1/shares", domain.Share{
			Name: "nfsmulti", Path: "/srv/media", Comment: "initial",
			NFS: domain.NFSConfig{
				Enabled: true,
				Clients: []domain.NFSClient{
					{Host: "192.0.2.0/24", ReadOnly: true, Squash: domain.SquashRoot},
					{Host: "198.51.100.10", ReadOnly: false, Squash: domain.SquashNone},
				},
			},
		}, cookie, "")
		if r.Code != http.StatusOK {
			t.Fatalf("create multi-client nfs: %d %s", r.Code, r.Body.String())
		}
		cur, _ := st.GetShare(context.Background(), "nfsmulti")
		cur.Comment = "edited comment only"
		r = doJSON(h, "PUT", "/api/v1/shares/nfsmulti", cur, cookie, "")
		if r.Code != http.StatusOK {
			t.Fatalf("update comment: %d %s", r.Code, r.Body.String())
		}
		after, _ := st.GetShare(context.Background(), "nfsmulti")
		if len(after.NFS.Clients) != 2 || !after.NFS.Clients[0].ReadOnly {
			t.Fatalf("NFS clients mutated unexpectedly: %+v", after.NFS.Clients)
		}

		// SnapRAID + mergerfs inventory & SnapRAID sync plan
		storRes := doJSON(h, "GET", "/api/v1/storage", nil, cookie, "")
		if !strings.Contains(storRes.Body.String(), `"snapraid"`) || !strings.Contains(storRes.Body.String(), `"mergerfs"`) {
			t.Fatalf("expected snapraid and mergerfs in storage report: %s", storRes.Body.String())
		}
		syncPlan := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{
			Action: "sync_array", Kind: "snapraid", Pool: "snapraid",
		}, cookie, "")
		if syncPlan.Code != http.StatusOK || !strings.Contains(syncPlan.Body.String(), `"snapraid"`) {
			t.Fatalf("snapraid sync plan failed: %d %s", syncPlan.Code, syncPlan.Body.String())
		}

		// Connected clients + disconnect
		cliRes := doJSON(h, "GET", "/api/v1/clients", nil, cookie, "")
		if cliRes.Code != http.StatusOK || !strings.Contains(cliRes.Body.String(), `"alice"`) {
			t.Fatalf("list clients: %d %s", cliRes.Code, cliRes.Body.String())
		}
		if dRes := doJSON(h, "POST", "/api/v1/shares/media/disconnect", nil, cookie, ""); dRes.Code != http.StatusOK {
			t.Fatalf("disconnect share: %d %s", dRes.Code, dRes.Body.String())
		}

		// Existing share import preview + import
		impPrev := doJSON(h, "GET", "/api/v1/shares/import/preview", nil, cookie, "")
		if impPrev.Code != http.StatusOK || !strings.Contains(impPrev.Body.String(), `"legacy-archive"`) {
			t.Fatalf("import preview: %d %s", impPrev.Code, impPrev.Body.String())
		}
		impRes := doJSON(h, "POST", "/api/v1/shares/import", map[string]any{"names": []string{"legacy-archive"}}, cookie, "")
		if impRes.Code != http.StatusOK || !strings.Contains(impRes.Body.String(), `"legacy-archive"`) {
			t.Fatalf("import shares: %d %s", impRes.Code, impRes.Body.String())
		}
	})
}
