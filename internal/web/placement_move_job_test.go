package web_test

import (
	"context"
	"encoding/json"
	"net/http"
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

// A scheduled folder move over the API: creating, editing, pausing, running
// and deleting one needs storage:write as well as jobs:run, its spec names
// a saved rule, a rule that is not active ends the run as skipped, and the
// rule cannot be detached while the job names it.
func TestPlacementMoveJobAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	host := driver.NewMock()
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	if err := jobEng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobEng.Stop)
	srv := web.NewServer(st, host, authMgr, jobEng, alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, true), ev, "2.0.0-test", "mock", false)
	h := srv.Handler()
	_, jobsTok, err := authMgr.CreateAPIKey(ctx, "jobs", []string{"read", "jobs:run"})
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := authMgr.CreateAPIKey(ctx, "mover", []string{"read", "jobs:run", "storage:write"})
	if err != nil {
		t.Fatal(err)
	}

	d, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "to_secondary",
	})
	if err != nil {
		t.Fatal(err)
	}
	rule, err := st.ActivatePlacementRule(ctx, d.ID, d.Revision, []domain.ApprovedAssignment{
		{DirPath: "/mnt/tank/imports", FSType: "zfs", DatasetID: "ds-1"},
		{DirPath: "/mnt/disk1/imports", FSType: "ext4", FSUUID: "fs-1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	body := map[string]any{"name": "Move imports", "kind": "placement.move", "schedule": "0 3 * * *", "enabled": true,
		"spec": map[string]any{"ruleId": rule.ID, "minAgeHours": 24}}
	if r := doJSON(h, "POST", "/api/v1/jobs", body, nil, jobsTok); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "storage:write") {
		t.Fatalf("create without storage:write: %d %s", r.Code, r.Body.String())
	}
	bad := map[string]any{"name": "Move nothing", "kind": "placement.move", "enabled": true, "spec": map[string]any{"ruleId": "pl-missing"}}
	if r := doJSON(h, "POST", "/api/v1/jobs", bad, nil, tok); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "no folder rule") {
		t.Fatalf("create for a missing rule: %d %s", r.Code, r.Body.String())
	}
	r := doJSON(h, "POST", "/api/v1/jobs", body, nil, tok)
	if r.Code != http.StatusOK {
		t.Fatalf("create: %d %s", r.Code, r.Body.String())
	}
	var job domain.Job
	_ = json.Unmarshal(r.Body.Bytes(), &job)
	if job.Kind != "placement.move" || !strings.Contains(string(job.Spec), rule.ID) {
		t.Fatalf("created %+v", job)
	}

	// Someone with jobs:run alone can touch it in no way that changes what it does.
	edit := map[string]any{"name": "Move imports", "schedule": "0 4 * * *", "spec": map[string]any{"ruleId": rule.ID}}
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/v1/jobs/" + job.ID + "/trigger"},
		{"PUT", "/api/v1/jobs/" + job.ID},
		{"POST", "/api/v1/jobs/" + job.ID + "/pause"},
		{"DELETE", "/api/v1/jobs/" + job.ID},
	} {
		var b any
		if c.method == "PUT" {
			b = edit
		}
		if r := doJSON(h, c.method, c.path, b, nil, jobsTok); r.Code != http.StatusForbidden {
			t.Fatalf("%s %s without storage:write: %d %s", c.method, c.path, r.Code, r.Body.String())
		}
	}
	if r := doJSON(h, "PUT", "/api/v1/jobs/"+job.ID, edit, nil, tok); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"0 4 * * *"`) {
		t.Fatalf("edit: %d %s", r.Code, r.Body.String())
	}

	// The rule cannot be detached from under the job.
	detach := domain.StorageOpRequest{Kind: "placement", Action: "detach", Placement: &domain.PlacementRequest{RuleID: rule.ID, Revision: rule.Revision}}
	if r := doJSON(h, "POST", "/api/v1/storage/plan", detach, nil, tok); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "Move imports") {
		t.Fatalf("detach while the job names the rule: %d %s", r.Code, r.Body.String())
	}

	// A paused rule: the run is skipped, not failed.
	if _, err := st.PausePlacementRule(ctx, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}
	r = doJSON(h, "POST", "/api/v1/jobs/"+job.ID+"/trigger", nil, nil, tok)
	if r.Code != http.StatusOK {
		t.Fatalf("trigger: %d %s", r.Code, r.Body.String())
	}
	var run domain.JobRun
	_ = json.Unmarshal(r.Body.Bytes(), &run)
	fin := waitRunBearer(t, h, tok, job.ID, run.ID)
	if fin.Status != "ok" || !strings.HasPrefix(fin.Summary, "Skipped: the folder rule for /srv/imports is paused") {
		t.Fatalf("run of a paused rule: %+v", fin)
	}

	if r := doJSON(h, "DELETE", "/api/v1/jobs/"+job.ID, nil, nil, tok); r.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", r.Code, r.Body.String())
	}
}

func waitRunBearer(t *testing.T, h http.Handler, tok, jobID, runID string) domain.JobRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var runs struct{ Runs []domain.JobRun }
		_ = json.Unmarshal(doJSON(h, "GET", "/api/v1/jobs/"+jobID+"/runs", nil, nil, tok).Body.Bytes(), &runs)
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

// Consent to close the folder while files move: given only with
// storage:write, recorded in the job in the giver's name whatever the
// caller wrote, and in the audit log, as is taking it back.
func TestPlacementMoveJobConsentAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	host := driver.NewMock()
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	if err := jobEng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobEng.Stop)
	h := web.NewServer(st, host, authMgr, jobEng, alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, true), ev, "2.0.0-test", "mock", false).Handler()
	_, jobsTok, _ := authMgr.CreateAPIKey(ctx, "jobs", []string{"read", "jobs:run"})
	_, tok, _ := authMgr.CreateAPIKey(ctx, "mover", []string{"read", "jobs:run", "storage:write"})
	d, err := st.CreatePlacementDraft(ctx, domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/tank/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/disk1/imports"}, ReserveBytes: 16 << 20},
		Direction:  "to_secondary",
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := func(extra string) json.RawMessage { return json.RawMessage(`{"ruleId":"` + d.ID + `"` + extra + `}`) }
	consent := func(j domain.Job) (by, at string) {
		var s struct{ ConsentBy, ConsentAt string }
		_ = json.Unmarshal(j.Spec, &s)
		return s.ConsentBy, s.ConsentAt
	}
	audits := func() []string {
		entries, err := st.ListAudit(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			if e.Action == "job.move_consent" {
				out = append(out, e.Actor+": "+e.Detail)
			}
		}
		return out
	}

	body := map[string]any{"name": "Move imports", "kind": "placement.move", "schedule": "0 3 * * *", "enabled": true,
		"spec": spec(`,"closeFolder":true,"consentBy":"forged","consentAt":"2020-01-01T00:00:00Z"`)}
	if r := doJSON(h, "POST", "/api/v1/jobs", body, nil, jobsTok); r.Code != http.StatusForbidden {
		t.Fatalf("consent without storage:write: %d %s", r.Code, r.Body.String())
	}
	r := doJSON(h, "POST", "/api/v1/jobs", body, nil, tok)
	if r.Code != http.StatusOK {
		t.Fatalf("create: %d %s", r.Code, r.Body.String())
	}
	var job domain.Job
	_ = json.Unmarshal(r.Body.Bytes(), &job)
	by, at := consent(job)
	if by == "" || by == "forged" || at == "2020-01-01T00:00:00Z" {
		t.Fatalf("consent recorded as %q at %q", by, at)
	}
	if a := audits(); len(a) != 1 || !strings.HasPrefix(a[0], by+": close the folder while files move (stop NFSv3 exports: no), given by "+by) {
		t.Fatalf("audit %q", a)
	}

	// Without storage:write nobody can turn the consent on, or change it.
	plain := map[string]any{"name": "Move plain", "kind": "placement.move", "enabled": true, "spec": spec("")}
	r = doJSON(h, "POST", "/api/v1/jobs", plain, nil, tok)
	var plainJob domain.Job
	_ = json.Unmarshal(r.Body.Bytes(), &plainJob)
	turnOn := map[string]any{"name": "Move plain", "spec": spec(`,"closeFolder":true`)}
	if r := doJSON(h, "PUT", "/api/v1/jobs/"+plainJob.ID, turnOn, nil, jobsTok); r.Code != http.StatusForbidden {
		t.Fatalf("turning consent on without storage:write: %d %s", r.Code, r.Body.String())
	}
	if j, _ := st.GetJob(ctx, plainJob.ID); strings.Contains(string(j.Spec), "closeFolder") {
		t.Fatalf("the refused edit changed the job: %s", j.Spec)
	}

	// An edit that keeps the consent keeps its giver; adding NFSv3 is a new
	// consent; taking it off is recorded too.
	r = doJSON(h, "PUT", "/api/v1/jobs/"+job.ID, map[string]any{"name": "Move imports", "spec": spec(`,"closeFolder":true,"minAgeHours":12`)}, nil, tok)
	_ = json.Unmarshal(r.Body.Bytes(), &job)
	if b2, a2 := consent(job); b2 != by || a2 != at || len(audits()) != 1 {
		t.Fatalf("kept consent: %q %q, audit %q", b2, a2, audits())
	}
	r = doJSON(h, "PUT", "/api/v1/jobs/"+job.ID, map[string]any{"name": "Move imports", "spec": spec(`,"closeFolder":true,"stopNfsV3":true`)}, nil, tok)
	if r.Code != http.StatusOK || len(audits()) != 2 {
		t.Fatalf("nfs consent: %d %s, audit %q", r.Code, r.Body.String(), audits())
	}
	r = doJSON(h, "PUT", "/api/v1/jobs/"+job.ID, map[string]any{"name": "Move imports", "spec": spec("")}, nil, tok)
	_ = json.Unmarshal(r.Body.Bytes(), &job)
	if b, _ := consent(job); b != "" || !strings.Contains(strings.Join(audits(), "|"), "withdrawn") {
		t.Fatalf("withdrawn: %s, audit %q", job.Spec, audits())
	}
}
