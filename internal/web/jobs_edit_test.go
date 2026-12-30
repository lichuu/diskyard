package web_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
)

// A job edited, paused and resumed over the API keeps its id, password,
// storage credentials and runs; the API never returns a credential.
func TestJobEditAPI(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	c := setupAdmin(t, srv)
	const repo = "s3:http://minio:9000/bucket"

	rec := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "Offsite", "kind": "backup.restic", "schedule": "0 2 * * *", "enabled": true,
		"spec":            map[string]any{"repo": repo, "paths": []string{"/srv/media"}, "keepDaily": 7},
		"secret":          "repo-password",
		"repoCredentials": map[string]string{"AWS_ACCESS_KEY_ID": "minio-id", "AWS_SECRET_ACCESS_KEY": "minio-secret"},
	}, c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var job domain.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &job)
	// Nobody named a program: the demo host has Rustic, and it takes S3.
	if !strings.Contains(string(job.Spec), `"engine":"rustic"`) {
		t.Fatalf("new job without a program: %s", job.Spec)
	}

	rec = doJSON(h, "POST", "/api/v1/jobs/"+job.ID+"/trigger", nil, c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("trigger: %d %s", rec.Code, rec.Body.String())
	}
	var runs struct{ Runs []domain.JobRun }
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec = doJSON(h, "GET", "/api/v1/jobs/"+job.ID+"/runs", nil, c, "")
		_ = json.Unmarshal(rec.Body.Bytes(), &runs)
		if len(runs.Runs) == 1 && runs.Runs[0].Status != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run did not finish: %s", rec.Body.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if runs.Runs[0].Status != "ok" {
		t.Fatalf("run = %+v", runs.Runs[0])
	}

	// Edit every field; the form sends no secret and no credentials.
	rec = doJSON(h, "PUT", "/api/v1/jobs/"+job.ID, map[string]any{
		"expectedUpdatedAt": job.UpdatedAt, "name": "Offsite weekly", "schedule": "30 3 * * 0", "enabled": true,
		"spec": map[string]any{"repo": repo, "paths": []string{"/srv/media", "/srv/docs"}, "keepDaily": 3, "keepWeekly": 4},
	}, c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	var edited domain.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &edited)
	if edited.ID != job.ID || edited.Name != "Offsite weekly" || edited.Schedule != "30 3 * * 0" || edited.LastSuccess == nil {
		t.Fatalf("edited = %+v", edited)
	}
	if !strings.Contains(string(edited.Spec), `"secretName"`) {
		t.Fatalf("edit lost the password: %s", edited.Spec)
	}
	if !strings.Contains(string(edited.Spec), `"engine":"rustic"`) {
		t.Fatalf("edit lost the program: %s", edited.Spec)
	}

	// A second tab still has the old form. A stale save must not change
	// the new schedule or commit any password writes.
	rec = doJSON(h, "PUT", "/api/v1/jobs/"+job.ID, map[string]any{
		"expectedUpdatedAt": job.UpdatedAt, "schedule": "", "secret": "stale-password",
	}, c, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale job edit: %d %s", rec.Code, rec.Body.String())
	}
	current, err := srv.Store.GetJob(t.Context(), job.ID)
	if err != nil || current.UpdatedAt != edited.UpdatedAt || current.Schedule != edited.Schedule {
		t.Fatalf("stale save changed job: %+v %v", current, err)
	}
	if got, err := srv.Store.GetSecret(t.Context(), jobs.JobSecretName(job.ID)); err != nil || string(got) != "repo-password" {
		t.Fatal("stale save changed password")
	}

	// The program alone, and one there is no such thing as.
	for _, program := range []string{"restic", "rustic"} {
		rec = doJSON(h, "POST", "/api/v1/jobs/"+job.ID+"/program", map[string]any{"program": program}, c, "")
		var j domain.Job
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		if rec.Code != http.StatusOK || !strings.Contains(string(j.Spec), `"engine":"`+program+`"`) || !strings.Contains(string(j.Spec), `"keepWeekly":4`) {
			t.Fatalf("program %s: %d %s", program, rec.Code, rec.Body.String())
		}
	}
	if rec = doJSON(h, "POST", "/api/v1/jobs/"+job.ID+"/program", map[string]any{"program": "borg"}, c, ""); rec.Code < 400 {
		t.Fatalf("borg was accepted: %d %s", rec.Code, rec.Body.String())
	}
	if rec = doJSON(h, "POST", "/api/v1/jobs/"+job.ID+"/program", map[string]any{"program": "restic"}, nil, ""); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("changed without a login: %d", rec.Code)
	}

	for _, path := range []string{"/pause", "/resume"} {
		rec = doJSON(h, "POST", "/api/v1/jobs/"+job.ID+path, nil, c, "")
		var j domain.Job
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		if rec.Code != http.StatusOK || j.ID != job.ID || j.Enabled != (path == "/resume") {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	rec = doJSON(h, "GET", "/api/v1/jobs/"+job.ID+"/runs", nil, c, "")
	_ = json.Unmarshal(rec.Body.Bytes(), &runs)
	if len(runs.Runs) != 1 {
		t.Fatalf("history after edit/pause/resume = %d runs", len(runs.Runs))
	}

	// Credentials: status only, never values.
	rec = doJSON(h, "GET", "/api/v1/backups/credentials?tool=restic&repo="+repo, nil, c, "")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "minio-secret") || strings.Contains(body, "repo-password") {
		t.Fatalf("credentials view: %d %s", rec.Code, body)
	}
	if !strings.Contains(body, `"backupEngine":"rustic"`) || !strings.Contains(body, `"verifyEngine":"rustic"`) {
		t.Fatalf("programs for new jobs: %s", body)
	}
	if b := doJSON(h, "GET", "/api/v1/backups/credentials?tool=restic&repo=sftp:nas@host:/r", nil, c, "").Body.String(); !strings.Contains(b, `"backupEngine":"restic"`) {
		t.Fatalf("programs for an sftp repository: %s", b)
	}
	// With an exclude pattern Rustic cannot apply, and one with a comma,
	// a new job gets restic.
	if b := doJSON(h, "GET", "/api/v1/backups/credentials?tool=restic&repo="+repo+"&exclude=*.tmp&exclude=%3F.log", nil, c, "").Body.String(); !strings.Contains(b, `"backupEngine":"restic"`) {
		t.Fatalf("programs with an exclude Rustic cannot apply: %s", b)
	}
	if b := doJSON(h, "GET", "/api/v1/backups/credentials?tool=restic&repo="+repo+"&exclude=x,..", nil, c, "").Body.String(); !strings.Contains(b, `"backupEngine":"rustic"`) {
		t.Fatalf("programs with a comma in an exclude: %s", b)
	}
	var view struct {
		PasswordSet bool `json:"passwordSet"`
		Fields      []struct {
			Key   string `json:"key"`
			Set   bool   `json:"set"`
			Value string `json:"value"`
		} `json:"fields"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &view)
	set := map[string]bool{}
	for _, f := range view.Fields {
		set[f.Key] = f.Set
		if f.Key == "AWS_SECRET_ACCESS_KEY" && f.Value != "" {
			t.Fatalf("secret value returned: %+v", f)
		}
	}
	if !view.PasswordSet || !set["AWS_ACCESS_KEY_ID"] || !set["AWS_SECRET_ACCESS_KEY"] || set["AWS_DEFAULT_REGION"] {
		t.Fatalf("credential status = %s", body)
	}
	rec = doJSON(h, "PUT", "/api/v1/backups/credentials", map[string]any{"tool": "restic", "repo": repo, "credentials": map[string]string{"LD_PRELOAD": "/x"}}, c, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown variable: %d %s", rec.Code, rec.Body.String())
	}

	// Invalid edits are refused with the reason.
	for _, bad := range []map[string]any{
		{"name": "x", "kind": "mirror.rclone", "spec": map[string]any{"repo": repo, "paths": []string{"/srv"}}},
	} {
		if rec := doJSON(h, "PUT", "/api/v1/jobs/"+job.ID, bad, c, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad edit %v: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	if rec := doJSON(h, "PUT", "/api/v1/jobs/missing", map[string]any{"name": "x", "spec": map[string]any{}}, c, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing job: %d", rec.Code)
	}
}

func TestSchedulePreviewAPI(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	c := setupAdmin(t, srv)
	var p struct {
		Valid bool     `json:"valid"`
		Error string   `json:"error"`
		Next  []string `json:"next"`
	}
	rec := doJSON(h, "POST", "/api/v1/schedule/preview", map[string]any{"schedule": "15 4 * * *"}, c, "")
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if !p.Valid || len(p.Next) != 3 {
		t.Fatalf("preview: %s", rec.Body.String())
	}
	for _, n := range p.Next {
		ts, err := time.Parse(time.RFC3339, n)
		if err != nil || ts.Hour() != 4 || ts.Minute() != 15 {
			t.Fatalf("next run %q", n)
		}
	}
	rec = doJSON(h, "POST", "/api/v1/schedule/preview", map[string]any{"schedule": "15 4 * *"}, c, "")
	p = struct {
		Valid bool     `json:"valid"`
		Error string   `json:"error"`
		Next  []string `json:"next"`
	}{}
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.Valid || !strings.Contains(p.Error, "5 fields") {
		t.Fatalf("invalid preview: %s", rec.Body.String())
	}
}

// A remote a job uses cannot be removed; one nothing uses can.
func TestCloudRemoteDeleteRefusedWhileInUse(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	c := setupAdmin(t, srv)
	rec := doJSON(h, "POST", "/api/v1/cloud/remotes", map[string]any{
		"remote":  map[string]any{"name": "minio", "provider": "s3", "options": map[string]string{"provider": "Minio", "access_key_id": "id", "endpoint": "http://minio:9000"}},
		"secrets": map[string]string{"secret_access_key": "s3-secret-value"},
	}, c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("save remote: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "s3-secret-value") {
		t.Fatalf("secret echoed: %s", rec.Body.String())
	}
	rec = doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "To minio", "kind": "backup.restic", "enabled": true,
		"spec": map[string]any{"repo": "rclone:minio:bucket/restic", "paths": []string{"/srv/media"}},
	}, c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create job: %d %s", rec.Code, rec.Body.String())
	}
	var job domain.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &job)
	rec = doJSON(h, "DELETE", "/api/v1/cloud/remotes/minio", nil, c, "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "To minio") {
		t.Fatalf("delete in use: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(h, "DELETE", "/api/v1/jobs/"+job.ID, nil, c, ""); rec.Code >= 300 {
		t.Fatalf("delete job: %d", rec.Code)
	}
	if rec := doJSON(h, "DELETE", "/api/v1/cloud/remotes/minio", nil, c, ""); rec.Code >= 300 {
		t.Fatalf("delete unused remote: %d %s", rec.Code, rec.Body.String())
	}
}

// An edit that leaves a setting out keeps it: a client that sends only the
// name and spec must not stop a nightly backup from running. "" clears the
// schedule; a new one is checked.
func TestJobEditKeepsWhatItLeavesOut(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	c := setupAdmin(t, srv)
	const repo = "s3:http://minio:9000/bucket"
	spec := func(keep int) map[string]any {
		return map[string]any{"repo": repo, "paths": []string{"/srv/media"}, "keepDaily": keep,
			"report": map[string]any{"type": "gatus", "url": "https://status.example/api/v1/endpoints/x/external"}}
	}
	rec := doJSON(h, "POST", "/api/v1/jobs", map[string]any{
		"name": "Offsite", "kind": "backup.restic", "schedule": "0 2 * * *", "enabled": false,
		"spec": spec(7), "secret": "repo-password", "reportToken": "tok",
		"repoCredentials": map[string]string{"AWS_ACCESS_KEY_ID": "minio-id", "AWS_SECRET_ACCESS_KEY": "minio-secret"},
	}, c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var job domain.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &job)
	put := func(body map[string]any) (domain.Job, *httptest.ResponseRecorder) {
		t.Helper()
		rec := doJSON(h, "PUT", "/api/v1/jobs/"+job.ID, body, c, "")
		var j domain.Job
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		return j, rec
	}
	kept := func(what string, j domain.Job, name, schedule string, keep int) {
		t.Helper()
		if j.ID != job.ID || j.Name != name || j.Schedule != schedule || j.Enabled {
			t.Fatalf("%s: %+v", what, j)
		}
		for _, want := range []string{`"secretName"`, `"engine":"rustic"`, `"hasToken":true`, fmt.Sprintf(`"keepDaily":%d`, keep)} {
			if !strings.Contains(string(j.Spec), want) {
				t.Fatalf("%s lost %s: %s", what, want, j.Spec)
			}
		}
		if pw, err := srv.Store.GetSecret(context.Background(), jobs.JobSecretName(job.ID)); err != nil || string(pw) != "repo-password" {
			t.Fatalf("%s: password %q err=%v", what, pw, err)
		}
		if env, _ := jobs.LoadRepoEnv(context.Background(), srv.Store, "restic", repo); env["AWS_SECRET_ACCESS_KEY"] != "minio-secret" {
			t.Fatalf("%s: storage credentials %v", what, env)
		}
	}

	j, rec := put(map[string]any{"name": "Offsite B", "spec": spec(9)})
	if rec.Code != http.StatusOK {
		t.Fatalf("name and spec only: %d %s", rec.Code, rec.Body.String())
	}
	kept("name and spec only", j, "Offsite B", "0 2 * * *", 9)

	j, rec = put(map[string]any{"spec": spec(10)})
	if rec.Code != http.StatusOK {
		t.Fatalf("spec only: %d %s", rec.Code, rec.Body.String())
	}
	kept("spec only", j, "Offsite B", "0 2 * * *", 10)

	j, rec = put(map[string]any{"schedule": "@weekly"})
	if rec.Code != http.StatusOK {
		t.Fatalf("schedule only: %d %s", rec.Code, rec.Body.String())
	}
	kept("schedule only", j, "Offsite B", "@weekly", 10)

	if _, rec = put(map[string]any{"schedule": "61 * * * *"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad schedule: %d %s", rec.Code, rec.Body.String())
	}
	if _, rec = put(map[string]any{"name": " "}); rec.Code != http.StatusBadRequest {
		t.Fatalf("blank name: %d %s", rec.Code, rec.Body.String())
	}
	j, rec = put(map[string]any{"name": "Offsite C", "schedule": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear schedule: %d %s", rec.Code, rec.Body.String())
	}
	kept("cleared schedule", j, "Offsite C", "", 10)
	if stored, err := srv.Store.GetJob(context.Background(), job.ID); err != nil || stored.Schedule != "" {
		t.Fatalf("stored after clearing: %+v err=%v", stored, err)
	}
}

func TestRejectedJobCreateKeepsRepositoryPassword(t *testing.T) {
	srv, _ := newTestServer(t, false)
	c := setupAdmin(t, srv)
	ctx := context.Background()
	const repo = "s3:http://minio:9000/bucket"
	if err := srv.Store.PutSecret(ctx, "restic:"+repo, []byte("original")); err != nil {
		t.Fatal(err)
	}
	rec := doJSON(srv.Handler(), "POST", "/api/v1/jobs", map[string]any{
		"name": "Offsite", "kind": "backup.restic", "enabled": true,
		"spec":   map[string]any{"repo": repo, "paths": []string{"/srv/media"}},
		"secret": "replacement", "reportToken": "no-report-address",
	}, c, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "report address") {
		t.Fatalf("expected report rejection: %d %s", rec.Code, rec.Body.String())
	}
	if got, err := srv.Store.GetSecret(ctx, "restic:"+repo); err != nil || string(got) != "original" {
		t.Fatalf("rejected job changed the repository password: %q, %v", got, err)
	}
}

func TestRejectedRepoCredentialsKeepPassword(t *testing.T) {
	srv, _ := newTestServer(t, false)
	c := setupAdmin(t, srv)
	ctx := context.Background()
	const repo = "s3:http://minio:9000/bucket"
	if err := srv.Store.PutSecret(ctx, "restic:"+repo, []byte("original")); err != nil {
		t.Fatal(err)
	}
	rec := doJSON(srv.Handler(), "PUT", "/api/v1/backups/credentials", map[string]any{
		"repo": repo, "password": "replacement", "credentials": map[string]string{"unknown": "no"},
	}, c, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected unsupported credential rejection: %d %s", rec.Code, rec.Body.String())
	}
	if got, err := srv.Store.GetSecret(ctx, "restic:"+repo); err != nil || string(got) != "original" {
		t.Fatalf("rejected credentials changed the repository password: %q, %v", got, err)
	}
}

func TestAuditHidesTheWholeRepoLogin(t *testing.T) {
	srv, _ := newTestServer(t, false)
	c := setupAdmin(t, srv)
	for _, pw := range []string{"fir@SECOND", "fir/SECOND"} {
		rec := doJSON(srv.Handler(), "PUT", "/api/v1/backups/credentials", map[string]any{
			"tool": "restic", "repo": "rest:https://bob:" + pw + "@h.example/r", "password": "repo-password",
		}, c, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
	entries, err := srv.Store.ListAudit(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if e.Action != "backup.credentials" {
			continue
		}
		n++
		if e.Target != "rest:https://***@h.example/r" {
			t.Errorf("audit target %q", e.Target)
		}
	}
	if n != 2 {
		t.Errorf("%d entries", n)
	}
}

// The parse error of an address quotes it, and viewers read the audit log.
func TestRefusedPingAddressIsNotRepeated(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	c := setupAdmin(t, srv)
	body := func(ping string) map[string]any {
		return map[string]any{"name": "Check", "kind": "backup.verify", "enabled": true,
			"spec": map[string]any{"repo": "/mnt/repo", "pingUrl": ping}}
	}
	rec := doJSON(h, "POST", "/api/v1/jobs", body("https://hc.example/x"), c, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var job domain.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	pings := []string{"https://hc.example:SECRETKEY/x", "https://hc.example/%zzSECRETKEY"}
	for _, ping := range pings {
		for _, r := range [][2]string{{"POST", "/api/v1/jobs"}, {"PUT", "/api/v1/jobs/" + job.ID}} {
			rec := doJSON(h, r[0], r[1], body(ping), c, "")
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "pingUrl") {
				t.Errorf("%s %s: %d %s", r[0], ping, rec.Code, rec.Body)
			}
			if s := rec.Body.String(); strings.Contains(s, "SECRETKEY") || strings.Contains(s, "%zz") {
				t.Errorf("%s answers with the address: %s", r[0], s)
			}
		}
	}
	entries, err := srv.Store.ListAudit(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	for _, e := range entries {
		if e.Action == "job.update" && e.Outcome == "error" {
			refused++
		}
		if s := fmt.Sprintf("%+v", e); strings.Contains(s, "SECRETKEY") || strings.Contains(s, "%zz") {
			t.Errorf("audit entry holds the address: %s", s)
		}
	}
	if refused != len(pings) {
		t.Errorf("%d refused edits in the audit log, want %d", refused, len(pings))
	}
}
