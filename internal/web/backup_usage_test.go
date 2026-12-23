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

func TestBackupUsageAPI(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	c := setupAdmin(t, srv)
	const repo = "rest:https://user:pa55word@backup.example.com/nas"
	rec := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "Docs", "kind": "backup.restic", "enabled": true,
		"spec": map[string]any{"repo": repo, "paths": []string{"/srv/documents"}}, "secret": "repo-password",
	}, c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var job domain.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &job)
	base := "/api/v1/jobs/" + job.ID + "/usage"
	_, operator := createKey(t, h, c, "operator", "jobs:run")
	_, viewer := createKey(t, h, c, "viewer", "read")
	usage := func(tok string) domain.RepoUsage {
		t.Helper()
		rec := doJSON(h, "GET", base, nil, nil, tok)
		var u domain.RepoUsage
		if err := json.Unmarshal(rec.Body.Bytes(), &u); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("usage: %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "pa55word") || strings.Contains(rec.Body.String(), "repo-password") {
			t.Fatalf("shows a password: %s", rec.Body)
		}
		return u
	}

	if u := usage(viewer); u.CurrentBytes != nil || u.Price.PerTB != nil || u.MonthlyCost != nil || u.Repo != "rest:https://backup.example.com/nas" {
		t.Errorf("before: %+v", u)
	}
	price := map[string]any{"repo": repo, "pricePerTB": 5, "freeGB": 0}
	for _, r := range []struct {
		method, path, tok string
		body              any
		want              int
	}{
		{"POST", base + "/measure", viewer, nil, http.StatusForbidden},
		{"POST", base + "/measure", operator, nil, http.StatusForbidden},
		{"PUT", "/api/v1/backups/price", viewer, price, http.StatusForbidden},
		{"PUT", "/api/v1/backups/price", operator, price, http.StatusOK},
		{"PUT", "/api/v1/backups/price", operator, map[string]any{"repo": repo, "pricePerTB": -1}, http.StatusBadRequest},
		{"PUT", "/api/v1/backups/price", operator, map[string]any{"repo": " ", "pricePerTB": 1}, http.StatusBadRequest},
		{"GET", "/api/v1/backups/usage", "", nil, http.StatusUnauthorized},
		{"GET", "/api/v1/jobs/none/usage", viewer, nil, http.StatusNotFound},
	} {
		if rec := doJSON(h, r.method, r.path, r.body, nil, r.tok); rec.Code != r.want {
			t.Errorf("%s %s: %d %s, want %d", r.method, r.path, rec.Code, rec.Body, r.want)
		}
	}
	if rec := doJSON(h, "POST", base+"/measure", nil, c, ""); rec.Code != http.StatusAccepted || strings.Contains(rec.Body.String(), "pa55word") {
		t.Fatalf("measure: %d %s", rec.Code, rec.Body)
	}
	var u domain.RepoUsage
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if u = usage(viewer); !u.Measuring {
			break
		}
	}
	// 136.4 GB at $5 a TB; this storage does not tell of old versions.
	if u.CurrentBytes == nil || u.OldBytes != nil || u.MonthlyCost == nil || *u.MonthlyCost < 0.681 || *u.MonthlyCost > 0.683 || len(u.History) != 1 {
		t.Errorf("after: %+v", u)
	}
	rec = doJSON(h, "GET", "/api/v1/backups/usage", nil, nil, viewer)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "pa55word") || !strings.Contains(rec.Body.String(), job.ID) {
		t.Errorf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := doJSON(h, "GET", "/api/v1/audit", nil, c, ""); strings.Contains(rec.Body.String(), "pa55word") || !strings.Contains(rec.Body.String(), "backup.price") || !strings.Contains(rec.Body.String(), "backup.measure") {
		t.Errorf("audit: %s", rec.Body)
	}
}

// The New job dialog: B2's price is there before anything is set, and a
// share on a filesystem of its own has a size and a cost.
func TestNewBackupJobSeesShareSizeAndPrice(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	c := setupAdmin(t, srv)
	media := domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}
	if _, _, err := srv.Store.SaveShare(t.Context(), srv.Host, media, true); err != nil {
		t.Fatal(err)
	}
	share, err := srv.Store.GetShare(t.Context(), "media")
	if err != nil {
		t.Fatal(err)
	}
	view := func(repo, shareID string) (v struct {
		Price            *domain.RepoPrice
		ShareBytes       int64
		ShareMonthlyCost *float64
	}) {
		rec := doJSON(h, "GET", "/api/v1/backups/credentials?repo="+url.QueryEscape(repo)+"&shareId="+shareID, nil, c, "")
		if err := json.Unmarshal(rec.Body.Bytes(), &v); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return v
	}
	if v := view("b2:bucket:nas", share.ID); v.Price == nil || v.Price.PerTB == nil || *v.Price.PerTB != 6.95 || v.Price.FreeGB != 10 || v.ShareBytes != 4_200_000_000_000 || v.ShareMonthlyCost == nil {
		t.Errorf("%+v", v)
	}
	if v := view("s3:https://s3.example.com/b", share.ID); v.Price == nil || v.Price.PerTB != nil || v.ShareBytes == 0 || v.ShareMonthlyCost != nil {
		t.Errorf("no price is known: %+v", v)
	}
	if v := view("b2:bucket:nas", ""); v.ShareBytes != 0 || v.ShareMonthlyCost != nil {
		t.Errorf("no share: %+v", v)
	}
}
