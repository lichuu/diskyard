package web

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

// Backups set on the page, over HTTP: an admin session and an admin key
// may add and change one; nothing that comes back, nothing in the log and
// nothing in the audit log holds its password; a viewer may not read the
// settings; an app's token may read but not change.
func TestBackupSettingsRoutes(t *testing.T) {
	f := oauthFixture(t)
	admin := f.login(t)
	const secret = "SECRET-RESTIC-PASSWORD"

	w := f.do("POST", "/api/settings/backups", `{"name":"nightly","kind":"restic","repository":"/srv/backup/nightly","maxAgeHours":26,"secrets":{"password":"`+secret+`"}}`, admin)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"password":true`) {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	answers := []string{w.Body.String()}
	// A change without the password keeps it.
	w = f.do("PUT", "/api/settings/backups/nightly", `{"name":"nightly","kind":"restic","repository":"/srv/backup/nightly","maxAgeHours":30}`, admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"password":true`) || !strings.Contains(w.Body.String(), `"maxAgeHours":30`) {
		t.Fatalf("edit: %d %s", w.Code, w.Body)
	}
	answers = append(answers, w.Body.String())
	w = f.do("GET", "/api/settings/backups", "", admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"name":"nightly"`) {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	answers = append(answers, w.Body.String(), f.do("GET", "/api/backups", "", admin).Body.String())
	if !strings.Contains(answers[len(answers)-1], `"source":"page"`) {
		t.Errorf("GET /api/backups does not say where nightly is set: %s", answers[len(answers)-1])
	}

	// A refused save says why, and holds nothing of what was typed.
	w = f.do("POST", "/api/settings/backups", `{"name":"other","kind":"restic","repository":"rclone:remote:`+secret+`","secrets":{"password":"`+secret+`"}}`, admin)
	wantError(t, w, http.StatusUnprocessableEntity, "invalid")
	answers = append(answers, w.Body.String())
	// Hooks have no field: an unknown field is refused outright.
	w = f.do("POST", "/api/settings/backups", `{"name":"hooked","kind":"restic","repository":"/srv/backup/h","job":{"hooks":{"before":["/bin/true"]}}}`, admin)
	if w.Code < 400 || w.Code >= 500 {
		t.Errorf("hooks: %d %s", w.Code, w.Body)
	}

	// An admin key may change them.
	key := f.newKey(t, "script", "admin")
	if w := f.do("PUT", "/api/settings/backups/nightly", `{"name":"nightly","kind":"restic","repository":"/srv/backup/nightly","maxAgeHours":26}`, "", bearer(key)...); w.Code != http.StatusOK {
		t.Fatalf("admin key: %d %s", w.Code, w.Body)
	}

	// A viewer may not read them.
	viewer, _ := f.srv.newSession("sub:v1 <v@example.com>", RoleViewer)
	wantError(t, f.do("GET", "/api/settings/backups", "", viewer), http.StatusForbidden, "forbidden")

	// An admin's app token for the API may read but not change or test.
	cid := f.register(t, `{"client_name":"Script","redirect_uris":["`+appRedirect+`"]}`)
	verifier, challenge := pkce("s")
	q := authQuery(cid, challenge)
	q.Set("resource", pub+"/api")
	code := f.approve(t, admin, f.authorize(t, q), "admin")
	v := redeem(cid, code, verifier)
	v.Set("resource", pub+"/api")
	tw, tok := f.token(t, v)
	if tw.Code != 200 {
		t.Fatalf("token: %d %s", tw.Code, tw.Body)
	}
	if w := f.do("GET", "/api/settings/backups", "", "", bearer(tok.Access)...); w.Code != http.StatusOK {
		t.Fatalf("app read: %d", w.Code)
	}
	for _, p := range []string{"POST /api/settings/backups", "PUT /api/settings/backups/nightly", "DELETE /api/settings/backups/nightly", "POST /api/settings/backups/test", "POST /api/settings/backups/nightly/test"} {
		m, path, _ := strings.Cut(p, " ")
		w := f.do(m, path, `{}`, "", bearer(tok.Access)...)
		wantError(t, w, http.StatusForbidden, "forbidden")
		if !strings.Contains(w.Body.String(), "An app's token can't change") {
			t.Errorf("%s: %s", p, w.Body)
		}
	}

	if w := f.do("DELETE", "/api/settings/backups/nightly", "", admin); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	audit, _ := os.ReadFile(f.srv.App.AuditPath())
	for _, text := range append(answers, f.logs.String(), string(audit)) {
		if strings.Contains(text, secret) {
			t.Errorf("the password leaked: %s", text)
		}
	}
	for _, want := range []string{`"action":"backup.settings.add"`, `"action":"backup.settings.remove"`} {
		if !strings.Contains(string(audit), want) {
			t.Errorf("audit has no %s:\n%s", want, audit)
		}
	}
}
