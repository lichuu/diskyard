package web_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestUnraidImportEndpoints(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	host := driver.NewMock()
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	_ = jobEng.Start(ctx)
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

	// The import creates share users, so a key that may only change shares
	// is refused before anything is read.
	_, sharesOnly, err := authMgr.CreateAPIKey(ctx, "shares-only", []string{"read", "shares:write"})
	if err != nil {
		t.Fatal(err)
	}
	denied := httptest.NewRequest("POST", "/api/v1/shares/import/unraid", strings.NewReader(`{"dir":"/nonexistent","all":true}`))
	denied.Header.Set("Content-Type", "application/json")
	denied.Header.Set("Authorization", "Bearer "+sharesOnly)
	deniedRec := httptest.NewRecorder()
	h.ServeHTTP(deniedRec, denied)
	if deniedRec.Code != http.StatusForbidden {
		t.Fatalf("import with a shares-only key: got %d, want 403: %s", deniedRec.Code, deniedRec.Body.String())
	}

	// The fixture's share folders, real on disk and known to the host,
	// under a root that contains nothing else.
	root := t.TempDir()
	for _, name := range []string{"crlf", "films", "papers"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := host.CreateFolder(ctx, []string{root}, filepath.Join(root, name), "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := st.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ShareRoots = []string{root}
	if err := st.SaveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	unraid := "../unraid/testdata/basic"

	// A preview lists the shares and the share users, and says which users
	// diskyard already knows.
	r := doJSON(h, "POST", "/api/v1/shares/import/unraid/preview", map[string]any{"dir": unraid, "root": root}, cookie, "")
	if r.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", r.Code, r.Body.String())
	}
	for _, want := range []string{`"films"`, `"papers"`, `"ann"`, `"hasPassword":true`, "Unraid kept new files on fast storage first",
		`"ownership":{"uid":99,"gid":100,"user":"unraid-nobody","userExists":false,"group":"users","fileMode":"0666","directoryMode":"0777"}`} {
		if !strings.Contains(r.Body.String(), want) {
			t.Errorf("preview missing %s: %s", want, r.Body.String())
		}
	}
	if strings.Contains(r.Body.String(), `"exists":true`) {
		t.Errorf("preview marks a user diskyard does not know as existing: %s", r.Body.String())
	}

	if r := doJSON(h, "POST", "/api/v1/shares/import/unraid/preview", map[string]any{"dir": ""}, cookie, ""); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "name the Unraid config folder") {
		t.Errorf("empty dir: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, "POST", "/api/v1/shares/import/unraid/preview", map[string]any{"dir": filepath.Join(dir, "nope")}, cookie, ""); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "does not exist") {
		t.Errorf("missing dir: %d %s", r.Code, r.Body.String())
	}

	// Keeping Unraid's ownership needs the account for user 99, which is
	// created only when confirmed.
	r = doJSON(h, "POST", "/api/v1/shares/import/unraid", map[string]any{
		"dir": unraid, "root": root, "all": true, "passwordsFile": filepath.Join(unraid, "smbpasswd"), "keepOwnership": true,
	}, cookie, "")
	if r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "confirm creating unraid-nobody") {
		t.Fatalf("unconfirmed owner: %d %s", r.Code, r.Body.String())
	}

	// The import creates the users with their hashes and imports the
	// shares whose folders exist.
	r = doJSON(h, "POST", "/api/v1/shares/import/unraid", map[string]any{
		"dir": unraid, "root": root, "all": true, "passwordsFile": filepath.Join(unraid, "smbpasswd"),
		"keepOwnership": true, "createOwner": true,
	}, cookie, "")
	if r.Code != http.StatusOK {
		t.Fatalf("import: %d %s", r.Code, r.Body.String())
	}
	body := r.Body.String()
	for _, want := range []string{`"imported":["crlf","films","papers"]`, `"created":["ann","sam"]`, `"needsPassword":["kim","ted"]`, "archive: its folder", `"createdOwner":"unraid-nobody"`} {
		if !strings.Contains(body, want) {
			t.Errorf("import missing %s: %s", want, body)
		}
	}
	for _, name := range []string{"crlf", "films", "papers"} {
		sh, err := st.GetShare(ctx, name)
		if err != nil {
			t.Fatalf("share %s: %v", name, err)
		}
		if sh.Path != filepath.Join(root, name) {
			t.Errorf("share %s path = %q", name, sh.Path)
		}
		if sh.SMB.ForceUser != "unraid-nobody" || sh.SMB.ForceGroup != "users" {
			t.Errorf("share %s owner = %q:%q", name, sh.SMB.ForceUser, sh.SMB.ForceGroup)
		}
	}
	users, err := host.ListUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ann", "sam"} {
		if !containsName(users, want) {
			t.Errorf("users missing %s: %+v", want, users)
		}
	}
}

func containsName(users []domain.ShareUser, name string) bool {
	for _, u := range users {
		if u.Name == name {
			return true
		}
	}
	return false
}
