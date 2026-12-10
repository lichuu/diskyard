package web

import (
	"net/http"
	"strings"
	"testing"
)

// Replications over HTTP: anyone signed in sees them (none here, an empty
// list rather than an error); an admin's app token may read them but not
// set one up, trust a server or look at one's keys; a viewer may not run
// or stop one.
func TestReplicationRoutes(t *testing.T) {
	f := oauthFixture(t)
	admin := f.login(t)
	if w := f.do("GET", "/api/replications", "", admin); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"replications":[]`) {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("GET", "/api/replications/media", "", admin), http.StatusNotFound, "not_found")

	viewer, _ := f.srv.newSession("sub:v1 <v@example.com>", RoleViewer)
	if w := f.do("GET", "/api/replications", "", viewer); w.Code != http.StatusOK {
		t.Fatalf("viewer list: %d %s", w.Code, w.Body)
	}
	for _, p := range []string{"POST /api/replications/media/run", "POST /api/replications/media/stop", "POST /api/settings/replications/scan"} {
		m, path, _ := strings.Cut(p, " ")
		wantError(t, f.do(m, path, `{}`, viewer), http.StatusForbidden, "forbidden")
	}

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
	if w := f.do("GET", "/api/replications", "", "", bearer(tok.Access)...); w.Code != http.StatusOK {
		t.Fatalf("app read: %d", w.Code)
	}
	for p := range replicationSettingsRoutes {
		m, path := concrete(p)
		w := f.do(m, path, `{}`, "", bearer(tok.Access)...)
		wantError(t, w, http.StatusForbidden, "forbidden")
		if !strings.Contains(w.Body.String(), "An app's token can't change") {
			t.Errorf("%s: %s", p, w.Body)
		}
	}
	// An admin key may look at a server's keys (it changes nothing); a
	// name that could be an option is refused before anything runs.
	key := f.newKey(t, "script", "admin")
	w := f.do("POST", "/api/settings/replications/scan", `{"host":"-oProxyCommand=x"}`, "", bearer(key)...)
	wantError(t, w, http.StatusUnprocessableEntity, "invalid")
}
