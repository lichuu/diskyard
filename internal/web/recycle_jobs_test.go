package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// Saving a share with a recycle bin and a retention from the console is
// enough: the job that empties the bin is there at once, and goes with the
// setting.
func TestShareRecycleRetentionMakesAPruneJob(t *testing.T) {
	t.Parallel()
	_, _, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "rb", []string{"read", "shares:write", "jobs:run"})
	if err != nil {
		t.Fatal(err)
	}
	pruneJobs := func() []domain.Job {
		var out struct {
			Jobs []domain.Job `json:"jobs"`
		}
		_ = json.Unmarshal(doJSON(h, "GET", "/api/v1/jobs", nil, nil, tok).Body.Bytes(), &out)
		var js []domain.Job
		for _, j := range out.Jobs {
			if j.Kind == "recycle.prune" && strings.Contains(string(j.Spec), `"docs"`) {
				js = append(js, j)
			}
		}
		return js
	}
	sh := domain.Share{Name: "docs", Path: "/srv/documents", SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic, RecycleBin: true, RecycleRetentionDays: 14}}
	rec := doJSON(h, "POST", "/api/v1/shares", sh, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("share: %d %s", rec.Code, rec.Body.String())
	}
	if js := pruneJobs(); len(js) != 1 || !strings.Contains(string(js[0].Spec), `"olderThanDays":14`) || js[0].Schedule == "" {
		t.Fatalf("prune jobs after saving the share: %+v", js)
	}
	var saved struct {
		Share domain.Share `json:"share"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &saved)
	saved.Share.SMB.RecycleBin = false
	saved.Share.SMB.RecycleRetentionDays = 0
	if rec := doJSON(h, "PUT", "/api/v1/shares/docs", saved.Share, nil, tok); rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if js := pruneJobs(); len(js) != 0 {
		t.Fatalf("prune jobs after turning the bin off: %+v", js)
	}
}
