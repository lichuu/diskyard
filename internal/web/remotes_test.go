package web

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/app"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// Folders from other servers over HTTP, on the fake host: an admin adds,
// edits keeping the password, and removes one; nothing that comes back,
// nothing logged and nothing audited holds the password; a viewer reads
// but cannot change; an admin key may change; an app's token may read
// but not change.
func TestRemoteRoutes(t *testing.T) {
	f := oauthFixture(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := sys.Runner.(*system.DevRunner).ResetAccounts("alice"); err != nil {
		t.Fatal(err)
	}
	f.srv.App = app.New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)})
	admin := f.login(t)
	const secret = "SECRET-SMB-PASSWORD"
	body := `{"protocol":"smb","server":"nas.example.com","share":"Photos","mountPoint":"/srv/photos","user":"alice","owner":"alice","group":"users","password":"` + secret + `"}`

	w := f.do("POST", "/api/remotes", body, admin)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"password":true`) || !strings.Contains(w.Body.String(), `"state":"connected"`) {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	answers := []string{w.Body.String()}
	id := url.PathEscape("srv-photos")
	// A change without the password keeps it.
	w = f.do("PUT", "/api/remotes/"+id, `{"protocol":"smb","server":"nas.example.com","share":"Photos","mountPoint":"/srv/photos","user":"alice","owner":"alice","group":"users","readOnly":true}`, admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"readOnly":true`) || !strings.Contains(w.Body.String(), `"state":"connected"`) {
		t.Fatalf("edit: %d %s", w.Code, w.Body)
	}
	answers = append(answers, w.Body.String())
	// A wrong password says so in words.
	w = f.do("POST", "/api/remotes", strings.Replace(strings.Replace(body, "/srv/photos", "/srv/other", 1), secret, "a wrong "+secret, 1), admin)
	wantError(t, w, http.StatusUnprocessableEntity, "invalid")
	if !strings.Contains(w.Body.String(), "refused the user name or password") {
		t.Errorf("wrong password: %s", w.Body)
	}
	answers = append(answers, w.Body.String())

	// A viewer reads, and may not change.
	viewer, _ := f.srv.newSession("sub:v1 <v@example.com>", RoleViewer)
	w = f.do("GET", "/api/remotes", "", viewer)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"mountPoint":"/srv/photos"`) {
		t.Fatalf("viewer read: %d %s", w.Code, w.Body)
	}
	answers = append(answers, w.Body.String())
	wantError(t, f.do("POST", "/api/remotes/"+id+"/connect", "", viewer), http.StatusForbidden, "forbidden")

	// An admin key may connect it.
	key := f.newKey(t, "script", "admin")
	if w := f.do("POST", "/api/remotes/"+id+"/connect", "", "", bearer(key)...); w.Code != http.StatusOK {
		t.Fatalf("admin key: %d %s", w.Code, w.Body)
	}

	// An admin's app token may read but not change.
	cid := f.register(t, `{"client_name":"Script","redirect_uris":["`+appRedirect+`"]}`)
	verifier, challenge := pkce("r")
	q := authQuery(cid, challenge)
	q.Set("resource", pub+"/api")
	code := f.approve(t, admin, f.authorize(t, q), "admin")
	v := redeem(cid, code, verifier)
	v.Set("resource", pub+"/api")
	tw, tok := f.token(t, v)
	if tw.Code != 200 {
		t.Fatalf("token: %d %s", tw.Code, tw.Body)
	}
	if w := f.do("GET", "/api/remotes", "", "", bearer(tok.Access)...); w.Code != http.StatusOK {
		t.Fatalf("app read: %d", w.Code)
	}
	for _, p := range []string{"POST /api/remotes", "PUT /api/remotes/" + id, "DELETE /api/remotes/" + id, "POST /api/remotes/" + id + "/connect"} {
		m, path, _ := strings.Cut(p, " ")
		w := f.do(m, path, `{}`, "", bearer(tok.Access)...)
		wantError(t, w, http.StatusForbidden, "forbidden")
		if !strings.Contains(w.Body.String(), "An app's token can't change") {
			t.Errorf("%s: %s", p, w.Body)
		}
	}

	if w := f.do("DELETE", "/api/remotes/"+id, "", admin); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("DELETE", "/api/remotes/"+id, "", admin), http.StatusNotFound, "not_found")
	wantError(t, f.do("GET", "/api/remotes?refresh=2", "", admin), http.StatusUnprocessableEntity, "invalid")

	audit, _ := os.ReadFile(f.srv.App.AuditPath())
	for _, text := range append(answers, f.logs.String(), string(audit)) {
		if strings.Contains(text, secret) {
			t.Errorf("the password leaked: %s", text)
		}
	}
	for _, want := range []string{`"action":"remote.add"`, `"action":"remote.change"`, `"action":"remote.connect"`, `"action":"remote.remove"`} {
		if !strings.Contains(string(audit), want) {
			t.Errorf("audit has no %s:\n%s", want, audit)
		}
	}
}
