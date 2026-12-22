package web_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func waitRun(t *testing.T, h http.Handler, c *http.Cookie, jobID, runID string) domain.JobRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var runs struct{ Runs []domain.JobRun }
		rec := doJSON(h, "GET", "/api/v1/jobs/"+jobID+"/runs", nil, c, "")
		_ = json.Unmarshal(rec.Body.Bytes(), &runs)
		for _, r := range runs.Runs {
			if r.ID == runID && r.Status != "running" {
				return r
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("run %s did not finish", runID)
	return domain.JobRun{}
}

// Browsing and restoring a backup job's snapshots over the API: admin only,
// in the background as a run of the job, beside the original unless an
// overwrite in place is confirmed, and only into the share folders.
func TestBackupRestoreAPI(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	c := setupAdmin(t, srv)

	rec := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "Docs", "kind": "backup.restic", "enabled": true,
		"spec":   map[string]any{"repo": "/srv/backups/repo", "paths": []string{"/srv/documents"}},
		"secret": "repo-password",
	}, c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var job domain.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &job)
	base := "/api/v1/jobs/" + job.ID + "/backups"

	rec = doJSON(h, "GET", base, nil, c, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"a1b2c3d4"`) || strings.Contains(rec.Body.String(), "repo-password") {
		t.Fatalf("snapshots: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(h, "GET", base+"/a1b2c3d4/files?path="+url.QueryEscape("/srv/documents"), nil, c, "")
	var files domain.BackupFilesResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &files)
	if rec.Code != http.StatusOK || files.Path != "/srv/documents" || len(files.Files) == 0 || !files.Files[0].IsDir {
		t.Fatalf("files: %d %s", rec.Code, rec.Body.String())
	}
	for _, bad := range []string{"srv", "/srv/documents ", " ", "/srv/../etc", "/srv/documents/notes.txt", "/nowhere"} {
		if rec := doJSON(h, "GET", base+"/a1b2c3d4/files?path="+url.QueryEscape(bad), nil, c, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("files %q: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	if rec := doJSON(h, "GET", base+"/latest/files", nil, c, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("snapshot alias: %d", rec.Code)
	}

	// Not admin: refused, even with jobs:run.
	_, operator := createKey(t, h, c, "operator", "jobs:run")
	_, viewer := createKey(t, h, c, "viewer", "read")
	for _, tok := range []string{operator, viewer} {
		for _, req := range []struct{ method, path string }{
			{"GET", base}, {"GET", base + "/a1b2c3d4/files?path=/"}, {"POST", base + "/a1b2c3d4/restore"},
		} {
			if rec := doJSON(h, req.method, req.path, map[string]any{}, nil, tok); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s as non-admin: %d", req.method, req.path, rec.Code)
			}
		}
	}

	restore := func(body map[string]any) *struct {
		code int
		out  struct {
			Run       domain.JobRun
			TargetDir string
			InPlace   bool
		}
		raw string
	} {
		rec := doJSON(h, "POST", base+"/a1b2c3d4/restore", body, c, "")
		r := &struct {
			code int
			out  struct {
				Run       domain.JobRun
				TargetDir string
				InPlace   bool
			}
			raw string
		}{code: rec.Code, raw: rec.Body.String()}
		_ = json.Unmarshal(rec.Body.Bytes(), &r.out)
		return r
	}

	// Refused before anything runs.
	for _, c := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"path": "/srv/documents/notes.txt", "inPlace": true}, "confirm"},
		{map[string]any{"path": "/srv/documents/notes.txt", "targetDir": "/etc"}, "outside the share folders"},
		{map[string]any{"path": "/etc/passwd"}, "not in this backup"},
	} {
		if r := restore(c.body); r.code != http.StatusBadRequest || !strings.Contains(r.raw, c.want) {
			t.Errorf("%v: %d %s", c.body, r.code, r.raw)
		}
	}
	rec = doJSON(h, "GET", "/api/v1/jobs/"+job.ID+"/runs", nil, c, "")
	if strings.Contains(rec.Body.String(), "backup.restore") {
		t.Fatalf("a refused restore left a run: %s", rec.Body.String())
	}

	// Beside the original, in the background.
	r := restore(map[string]any{"path": "/srv/documents/notes.txt"})
	if r.code != http.StatusAccepted || r.out.Run.Status != "running" || r.out.Run.Kind != "backup.restore" || r.out.TargetDir != "/srv/documents" || r.out.InPlace {
		t.Fatalf("restore: %d %s", r.code, r.raw)
	}
	if busy := restore(map[string]any{"path": "/srv/documents/notes.txt"}); busy.code != http.StatusConflict {
		t.Fatalf("second restore while running: %d %s", busy.code, busy.raw)
	}
	done := waitRun(t, h, c, job.ID, r.out.Run.ID)
	if done.Status != "ok" || !strings.Contains(done.Summary, "/srv/documents/diskyard-restore-") {
		t.Fatalf("restore run: %+v", done)
	}
	rec = doJSON(h, "GET", "/api/v1/jobs/runs/"+r.out.Run.ID+"/log", nil, c, "")
	if !strings.Contains(rec.Body.String(), "Restoring /srv/documents/notes.txt") || strings.Contains(rec.Body.String(), "repo-password") {
		t.Fatalf("log: %s", rec.Body.String())
	}

	// Over the original, confirmed; then canceled.
	r = restore(map[string]any{"path": "/srv/documents/notes.txt", "inPlace": true, "confirmOverwrite": true})
	if r.code != http.StatusAccepted || !r.out.InPlace || r.out.TargetDir != "/srv/documents" {
		t.Fatalf("in place: %d %s", r.code, r.raw)
	}
	if rec := doJSON(h, "POST", "/api/v1/jobs/"+job.ID+"/cancel", nil, c, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "true") {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body.String())
	}
	if done := waitRun(t, h, c, job.ID, r.out.Run.ID); done.Status != "canceled" {
		t.Fatalf("canceled restore: %+v", done)
	}

	// The restore is recorded and audited; the job's last run is not a restore.
	rec = doJSON(h, "GET", "/api/v1/jobs", nil, c, "")
	if strings.Contains(rec.Body.String(), `"lastRun":{"id":"`+r.out.Run.ID) {
		t.Fatalf("a restore became the job's last run: %s", rec.Body.String())
	}
	rec = doJSON(h, "GET", "/api/v1/audit?limit=50", nil, c, "")
	if !strings.Contains(rec.Body.String(), `"backup.restore"`) || !strings.Contains(rec.Body.String(), `"refused"`) {
		t.Fatalf("audit: %s", rec.Body.String())
	}

	// The old restore-in-the-request endpoint is gone.
	if rec := doJSON(h, "POST", "/api/v1/backups/restore", map[string]any{"repo": "/srv/backups/repo", "snapshotId": "a1b2c3d4", "targetDir": "/srv"}, c, ""); rec.Code == http.StatusOK {
		t.Fatalf("synchronous restore still served: %s", rec.Body.String())
	}
}
