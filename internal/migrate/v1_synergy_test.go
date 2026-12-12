package migrate

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// writeV1Config writes a minimal V1 config.json (and an empty state) into a
// fresh V1 directory and returns it.
func writeV1Config(t *testing.T, cfg map[string]any) string {
	t.Helper()
	v1Dir := filepath.Join(t.TempDir(), "v1")
	if _, ok := cfg["share_roots"]; !ok {
		cfg["share_roots"] = []string{"/srv"}
	}
	raw, _ := json.Marshal(cfg)
	writeTestFile(t, filepath.Join(v1Dir, "config.json"), string(raw), 0o600)
	writeTestFile(t, filepath.Join(v1Dir, "state.json"), `{"revision":1,"shares":[]}`, 0o600)
	return v1Dir
}

func analyze(t *testing.T, v1Dir string) *MigrationReport {
	t.Helper()
	root := t.TempDir()
	rep, err := AnalyzeV1(v1Dir, filepath.Join(root, "none.conf"), filepath.Join(root, "none.exports"))
	if err != nil {
		t.Fatalf("AnalyzeV1: %v", err)
	}
	return rep
}

func reportJob(rep *MigrationReport, id string) (JobMigration, bool) {
	for _, j := range rep.Jobs {
		if j.Job.ID == id {
			return j, true
		}
	}
	return JobMigration{}, false
}

func plannedRoute(rep *MigrationReport, id string) (plannedAlertRoute, bool) {
	for _, r := range rep.plan.alertRoutes {
		if r.route.ID == id {
			return r, true
		}
	}
	return plannedAlertRoute{}, false
}

// A V1 restic job's scheduled verify becomes a V2 backup.verify job that the
// real driver accepts, with its own copy of the repository password and the
// Healthchecks verify ping, which the report shows redacted.
func TestMigrateResticVerifyJob(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, "offsite.env")
	writeTestFile(t, env, "RESTIC_PASSWORD=pw-secret\nHC_VERIFY=https://hc-ping.com/verify-uuid-secret\n", 0o600)
	v1Dir := writeV1Config(t, map[string]any{
		"backups": []map[string]any{{
			"name": "offsite", "kind": "restic", "repository": "/mnt/repo", "env_file": env,
			"job": map[string]any{
				"schedule": map[string]any{"at": "02:00"},
				"sources":  []map[string]any{{"path": "/srv/photos"}},
				"verify": map[string]any{
					"schedule":         map[string]any{"at": "05:15", "days": []string{"sat"}},
					"read_data_subset": "2/7",
					"restore_sample":   false,
					"sample_under":     []string{"/srv/photos"},
				},
				"heartbeat": map[string]any{"kind": "healthchecks", "url_env": "HC_RUN", "verify_url_env": "HC_VERIFY"},
			},
		}},
	})
	rep := analyze(t, v1Dir)

	jm, ok := reportJob(rep, "v1-verify-offsite")
	if !ok {
		t.Fatalf("no verify job; warnings: %v", rep.Warnings)
	}
	if jm.Job.Kind != "backup.verify" || jm.Job.Schedule != "15 5 * * 6" {
		t.Fatalf("verify job = %+v", jm.Job)
	}
	var pj plannedJob
	for _, p := range rep.plan.jobs {
		if p.job.ID == "v1-verify-offsite" {
			pj = p
		}
	}
	if err := jobs.NewEngine(nil, nil, nil).ValidateJob(pj.job); err != nil {
		t.Fatalf("planned verify job rejected by V2: %v", err)
	}
	var spec struct {
		Repo             string `json:"repo"`
		ReadDataSubset   string `json:"readDataSubset"`
		VerifyRandomFile *bool  `json:"verifyRandomFile"`
		PingURL          string `json:"pingUrl"`
		SecretName       string `json:"secretName"`
	}
	if err := json.Unmarshal(pj.job.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Repo != "/mnt/repo" || spec.ReadDataSubset != "2/7" || spec.VerifyRandomFile == nil || *spec.VerifyRandomFile ||
		spec.PingURL != "https://hc-ping.com/verify-uuid-secret" || spec.SecretName != "job:v1-verify-offsite:secret" {
		t.Fatalf("verify spec = %+v", spec)
	}
	if pj.secretKey != spec.SecretName || pj.secretVal != "pw-secret" {
		t.Fatalf("verify secret = %q/%q", pj.secretKey, pj.secretVal)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), "verify-uuid-secret") || strings.Contains(FormatReport(rep), "verify-uuid-secret") {
		t.Fatal("verify ping URL leaked into the report")
	}
	// The per-run heartbeat has no V2 equivalent and must be called out.
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "per-run healthchecks heartbeat") {
		t.Fatalf("missing per-run heartbeat warning: %v", rep.Warnings)
	}
}

// An invalid V1 read_data_subset is dropped instead of losing the whole job.
func TestMigrateVerifyDropsInvalidSubset(t *testing.T) {
	v1Dir := writeV1Config(t, map[string]any{
		"backups": []map[string]any{{
			"name": "b", "kind": "restic", "repository": "/mnt/repo",
			"job": map[string]any{
				"sources": []map[string]any{{"path": "/srv/a"}},
				"verify":  map[string]any{"read_data_subset": "bogus", "restore_sample": true},
			},
		}},
	})
	rep := analyze(t, v1Dir)
	jm, ok := reportJob(rep, "v1-verify-b")
	if !ok {
		t.Fatalf("verify job dropped; warnings: %v", rep.Warnings)
	}
	if strings.Contains(string(jm.Job.Spec), "bogus") {
		t.Fatalf("invalid subset kept: %s", jm.Job.Spec)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), `read_data_subset "bogus"`) {
		t.Fatalf("missing subset warning: %v", rep.Warnings)
	}
}

// A V1 watched restic repository becomes a backup.watch job with tool
// restic, and its password is also stored as restic:<repo> for browsing.
func TestMigrateResticWatch(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, "w.env")
	writeTestFile(t, env, "RESTIC_PASSWORD=watch-pw\n", 0o600)
	v1Dir := writeV1Config(t, map[string]any{
		"backups": []map[string]any{{"name": "laptop", "kind": "restic", "repository": "sftp:nas:/r", "env_file": env, "max_age_hours": 72}},
	})
	rep := analyze(t, v1Dir)
	jm, ok := reportJob(rep, "v1-watch-laptop")
	if !ok {
		t.Fatalf("no watch job; warnings: %v", rep.Warnings)
	}
	if err := jobs.NewEngine(nil, nil, nil).ValidateJob(jm.Job); err != nil {
		t.Fatalf("watch job rejected by V2: %v", err)
	}
	if !strings.Contains(string(jm.Job.Spec), `"tool":"restic"`) || !strings.Contains(string(jm.Job.Spec), `"maxAgeHours":72`) {
		t.Fatalf("watch spec = %s", jm.Job.Spec)
	}
	pj := rep.plan.jobs[0]
	if pj.resticRepo != "sftp:nas:/r" || pj.secretVal != "watch-pw" {
		t.Fatalf("planned watch secret = %+v", pj)
	}
}

// Two V1 names that slugify alike must not collapse onto one V2 ID, which
// would silently overwrite one job or route with the other on apply.
func TestMigrateSlugCollisionsGetUniqueIDs(t *testing.T) {
	dir := t.TempDir()
	u1 := filepath.Join(dir, "a.url")
	u2 := filepath.Join(dir, "b.url")
	writeTestFile(t, u1, "https://ntfy.example.com/a\n", 0o600)
	writeTestFile(t, u2, "https://ntfy.example.com/b\n", 0o600)
	v1Dir := writeV1Config(t, map[string]any{
		"backups": []map[string]any{
			{"name": "off site", "kind": "borg", "repository": "/mnt/a"},
			{"name": "off-site", "kind": "borg", "repository": "/mnt/b"},
		},
		"alerts": map[string]any{"webhooks": []map[string]any{
			{"name": "Phone", "format": "ntfy", "url_file": u1},
			{"name": "phone!", "format": "ntfy", "url_file": u2},
		}},
	})
	rep := analyze(t, v1Dir)
	if _, ok := reportJob(rep, "v1-watch-off-site"); !ok {
		t.Fatalf("first job missing: %+v", rep.Jobs)
	}
	if _, ok := reportJob(rep, "v1-watch-off-site-2"); !ok {
		t.Fatalf("second job not given a unique ID: %+v", rep.Jobs)
	}
	if _, ok := plannedRoute(rep, "v1-alert-phone"); !ok {
		t.Fatal("first route missing")
	}
	if r, ok := plannedRoute(rep, "v1-alert-phone-2"); !ok || r.route.Endpoint != "https://ntfy.example.com/b" {
		t.Fatalf("second route = %+v ok=%v", r, ok)
	}
	// Analysis is deterministic, so a repeated apply upserts the same rows.
	rep2 := analyze(t, v1Dir)
	for i := range rep.Jobs {
		if rep.Jobs[i].Job.ID != rep2.Jobs[i].Job.ID {
			t.Fatalf("job IDs differ between runs: %s vs %s", rep.Jobs[i].Job.ID, rep2.Jobs[i].Job.ID)
		}
	}
}

func TestAppendURLPath(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"https://gotify.example.com", "https://gotify.example.com/message"},
		{"https://gotify.example.com/", "https://gotify.example.com/message"},
		{"https://example.com/gotify?token=abc", "https://example.com/gotify/message?token=abc"},
		{"https://gotify.example.com/message", "https://gotify.example.com/message"},
	} {
		got, err := appendURLPath(c.in, "message")
		if err != nil || got != c.want {
			t.Errorf("appendURLPath(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	if _, err := appendURLPath("ftp://x/y", "message"); err == nil {
		t.Error("non-http URL accepted")
	}
}

type hit struct {
	method, path, query, auth, body string
}

type recorder struct {
	mu   sync.Mutex
	hits []hit
}

func (r *recorder) handler(w http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.hits = append(r.hits, hit{req.Method, req.URL.Path, req.URL.RawQuery, req.Header.Get("Authorization"), string(b)})
	r.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (r *recorder) take() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.hits
	r.hits = nil
	return out
}

// Migrated Gotify, Apprise and Gatus heartbeat routes, applied into a real
// store, are delivered by the real V2 alert engine to the same URLs, with the
// same credentials, that V1 used.
func TestMigratedRoutesDeliverLikeV1(t *testing.T) {
	ctx := context.Background()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	dir := t.TempDir()
	gotifyURL := filepath.Join(dir, "gotify.url")
	gotifyTok := filepath.Join(dir, "gotify.token")
	appriseURL := filepath.Join(dir, "apprise.url")
	hbURL := filepath.Join(dir, "hb.url")
	hbTok := filepath.Join(dir, "hb.token")
	writeTestFile(t, gotifyURL, srv.URL+"/gotify\n", 0o600)
	writeTestFile(t, gotifyTok, "gtoken\n", 0o600)
	writeTestFile(t, appriseURL, srv.URL+"/apprise/\n", 0o600)
	writeTestFile(t, hbURL, srv.URL+"/gatus\n", 0o600)
	writeTestFile(t, hbTok, "gatus-token\n", 0o600)
	v1Dir := writeV1Config(t, map[string]any{
		"alerts": map[string]any{"webhooks": []map[string]any{
			{"name": "g", "format": "gotify", "url_file": gotifyURL, "token_file": gotifyTok},
			{"name": "a", "format": "apprise", "url_file": appriseURL, "key": "nas", "tag": "admins"},
		}},
		"heartbeat": map[string]any{"kind": "gatus", "url_file": hbURL, "token_file": hbTok, "endpoint": "core_nas", "interval_minutes": 5},
	})

	dbDir := t.TempDir()
	st, err := store.Open(filepath.Join(dbDir, "d.db"), filepath.Join(dbDir, "k"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root := t.TempDir()
	if _, err := ApplyV1WithOptions(ctx, ApplyOptions{
		Options:   Options{V1Dir: v1Dir, SambaInclude: filepath.Join(root, "s.conf"), NFSExports: filepath.Join(root, "e")},
		Store:     st,
		BackupDir: filepath.Join(dbDir, "backups"),
		DBPath:    filepath.Join(dbDir, "d.db"),
	}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	routes, err := st.ListAlertRoutes(ctx)
	if err != nil || len(routes) != 3 {
		t.Fatalf("routes = %+v err=%v", routes, err)
	}
	eng := alerts.NewEngine(st, nil, nil)
	byID := map[string]domain.AlertRoute{}
	for _, r := range routes {
		byID[r.ID] = r
	}

	if err := eng.SendTest(ctx, byID["v1-alert-g"]); err != nil {
		t.Fatalf("gotify send: %v", err)
	}
	if h := rec.take(); len(h) != 1 || h[0].path != "/gotify/message" {
		t.Fatalf("gotify hit = %+v, want POST /gotify/message", h)
	}

	if err := eng.SendTest(ctx, byID["v1-alert-a"]); err != nil {
		t.Fatalf("apprise send: %v", err)
	}
	if h := rec.take(); len(h) != 1 || h[0].path != "/apprise/notify/nas" || !strings.Contains(h[0].body, `"tag":"admins"`) {
		t.Fatalf("apprise hit = %+v", h)
	}

	if err := eng.PingHeartbeats(ctx, true, "ok"); err != nil {
		t.Fatalf("heartbeat ok: %v", err)
	}
	h := rec.take()
	if len(h) != 1 || h[0].method != http.MethodPost || h[0].path != "/gatus/api/v1/endpoints/core_nas/external" ||
		h[0].query != "success=true" || h[0].auth != "Bearer gatus-token" {
		t.Fatalf("gatus ok hit = %+v", h)
	}
	if err := eng.PingHeartbeats(ctx, false, "pool degraded"); err != nil {
		t.Fatalf("heartbeat fail: %v", err)
	}
	h = rec.take()
	if len(h) != 1 || h[0].path != "/gatus/api/v1/endpoints/core_nas/external" ||
		!strings.Contains(h[0].query, "success=false") || h[0].auth != "Bearer gatus-token" {
		t.Fatalf("gatus fail hit = %+v", h)
	}
}

// Healthchecks heartbeats keep V1's POST and /fail protocol.
func TestMigrateHealthchecksHeartbeat(t *testing.T) {
	dir := t.TempDir()
	u := filepath.Join(dir, "hc.url")
	writeTestFile(t, u, "https://hc-ping.com/secret-uuid\n", 0o600)
	v1Dir := writeV1Config(t, map[string]any{
		"heartbeat": map[string]any{"kind": "healthchecks", "url_file": u, "fail_on_degraded": true},
	})
	rep := analyze(t, v1Dir)
	pr, ok := plannedRoute(rep, "v1-heartbeat")
	if !ok {
		t.Fatalf("heartbeat not planned; warnings %v", rep.Warnings)
	}
	if pr.route.Endpoint != "https://hc-ping.com/secret-uuid" || pr.route.Config["provider"] != "healthchecks" || pr.route.Config["method"] != "POST" {
		t.Fatalf("route = %+v", pr.route)
	}
	if err := pr.route.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), "secret-uuid") {
		t.Fatal("heartbeat URL leaked into report")
	}
	// fail_on_degraded and V1's default 5-minute interval are carried.
	if pr.route.Config["failOnWarning"] != "true" || pr.route.Config["intervalMinutes"] != "5" {
		t.Fatalf("heartbeat options not carried: %+v", pr.route.Config)
	}
}

// A pushover webhook whose user_file is unreadable is reported for re-entry
// instead of being stored as a route that can never deliver.
func TestMigratePushoverMissingUser(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "po.token")
	writeTestFile(t, tok, "tok\n", 0o600)
	v1Dir := writeV1Config(t, map[string]any{
		"alerts": map[string]any{"webhooks": []map[string]any{
			{"name": "po", "format": "pushover", "token_file": tok, "user_file": filepath.Join(dir, "missing")},
		}},
	})
	rep := analyze(t, v1Dir)
	if _, ok := plannedRoute(rep, "v1-alert-po"); ok {
		t.Fatal("pushover route without a user key was planned")
	}
	if len(rep.AlertRoutes) != 1 || !rep.AlertRoutes[0].NeedsReentry {
		t.Fatalf("report = %+v", rep.AlertRoutes)
	}
}

// A manifest that points outside the archive, at a relative target, or drops
// the checksum is refused before any live file is touched.
func TestRollbackRejectsUnsafeManifest(t *testing.T) {
	victim := filepath.Join(t.TempDir(), "victim")
	writeTestFile(t, victim, "original", 0o600)
	secretOutside := filepath.Join(t.TempDir(), "outside")
	writeTestFile(t, secretOutside, "outside-bytes", 0o600)

	for name, entry := range map[string]RollbackFileEntry{
		"escaping backupRelPath": {Kind: "v1_config", OriginalPath: victim, BackupRelPath: "../../" + filepath.Base(secretOutside), Existed: true, SHA256: sha256Hex([]byte("outside-bytes"))},
		"absolute backupRelPath": {Kind: "v1_config", OriginalPath: victim, BackupRelPath: secretOutside, Existed: true, SHA256: sha256Hex([]byte("outside-bytes"))},
		"relative original":      {Kind: "v1_config", OriginalPath: "etc/x", Existed: false},
		"unclean original":       {Kind: "v1_config", OriginalPath: "/tmp/../etc/shadow", Existed: false},
		"missing checksum":       {Kind: "v1_config", OriginalPath: victim, BackupRelPath: "files/001_x", Existed: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "files", "001_x"), "replacement", 0o600)
			raw, _ := json.Marshal(RollbackManifest{Version: 1, Files: []RollbackFileEntry{entry}})
			writeTestFile(t, filepath.Join(dir, ManifestFileName), string(raw), 0o600)
			if _, err := Rollback(dir); err == nil {
				t.Fatal("unsafe manifest accepted")
			}
			if b, _ := os.ReadFile(victim); string(b) != "original" {
				t.Fatalf("victim modified: %q", b)
			}
		})
	}
}
