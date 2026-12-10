package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// Where alerts go, over HTTP: an admin session and an admin key may set and
// test a destination; nothing that comes back, and nothing in the log or
// the audit log, holds the secret; a viewer sees names and kinds only; an
// app's token may read but not change.
func TestAlertSettingsRoutes(t *testing.T) {
	f := oauthFixture(t)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer hook.Close()
	secret := hook.URL + "/hook/SECRET-WEB-PATH"
	admin := f.login(t)

	w := f.do("POST", "/api/settings/alerts/destinations", `{"kind":"json","name":"phone","secrets":{"url":"`+secret+`"}}`, admin)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"id":"webhook:phone"`) {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	answers := []string{w.Body.String()}
	// Edit without the secret keeps it; a test goes out.
	w = f.do("PUT", "/api/settings/alerts/destinations/webhook:phone", `{"kind":"json","name":"phone"}`, admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"url":true`) {
		t.Fatalf("edit: %d %s", w.Code, w.Body)
	}
	w = f.do("POST", "/api/settings/alerts/destinations/webhook:phone/test", "", admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("test: %d %s", w.Code, w.Body)
	}
	answers = append(answers, w.Body.String())
	w = f.do("GET", "/api/settings/alerts", "", admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"source":"page"`) {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	answers = append(answers, w.Body.String(), f.do("GET", "/api/alerts", "", admin).Body.String())

	// A refused save says why in words, and holds nothing of the secret.
	w = f.do("POST", "/api/settings/alerts/destinations", `{"kind":"ntfy","name":"pub","secrets":{"url":"http://ntfy.example.com/SECRET-TOPIC"}}`, admin)
	wantError(t, w, http.StatusUnprocessableEntity, "invalid")
	answers = append(answers, w.Body.String())

	// An admin key may change them.
	key := f.newKey(t, "script", "admin")
	if w := f.do("PUT", "/api/settings/alerts/remind", `{"remindHours":12}`, "", bearer(key)...); w.Code != http.StatusNoContent {
		t.Fatalf("admin key: %d %s", w.Code, w.Body)
	}

	// A viewer sees the destination's name and kind, not the settings.
	viewer, _ := f.srv.newSession("sub:v1 <v@example.com>", RoleViewer)
	w = f.do("GET", "/api/alerts", "", viewer)
	if !strings.Contains(w.Body.String(), `"name":"phone","kind":"json"`) {
		t.Fatalf("viewer alerts: %s", w.Body)
	}
	wantError(t, f.do("GET", "/api/settings/alerts", "", viewer), http.StatusForbidden, "forbidden")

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
	if w := f.do("GET", "/api/settings/alerts", "", "", bearer(tok.Access)...); w.Code != http.StatusOK {
		t.Fatalf("app read: %d", w.Code)
	}
	for _, p := range []string{"POST /api/settings/alerts/destinations/webhook:phone/test", "DELETE /api/settings/alerts/destinations/webhook:phone", "PUT /api/settings/heartbeat"} {
		m, path, _ := strings.Cut(p, " ")
		w := f.do(m, path, `{}`, "", bearer(tok.Access)...)
		wantError(t, w, http.StatusForbidden, "forbidden")
		if !strings.Contains(w.Body.String(), "An app's token can't change") {
			t.Errorf("%s: %s", p, w.Body)
		}
	}

	if w := f.do("DELETE", "/api/settings/alerts/destinations/webhook:phone", "", admin); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	audit, _ := os.ReadFile(f.srv.App.AuditPath())
	for _, text := range append(answers, f.logs.String(), string(audit)) {
		for _, s := range []string{"SECRET-WEB-PATH", "SECRET-TOPIC"} {
			if strings.Contains(text, s) {
				t.Errorf("%s leaked: %s", s, text)
			}
		}
	}
	if !strings.Contains(string(audit), `"target":"webhook:phone (json): added, URL set"`) {
		t.Errorf("audit:\n%s", audit)
	}
}
