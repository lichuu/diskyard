package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

// The session cookie on sign-out is a plain string for clients, and
// sign-out still revokes the session it names.
func TestLogoutSessionCookieIsAString(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host := driver.NewMock()
	ev := web.NewEventBroker()
	srv := web.NewServer(st, host, auth.NewManager(st), jobs.NewEngine(st, host, ev.Publish), alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, true), ev, "2.0.0-test", "mock", false)

	spec, err := srv.OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				In     string         `json:"in"`
				Name   string         `json:"name"`
				Schema map[string]any `json:"schema"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	params := doc.Paths["/api/v1/auth/logout"]["post"].Parameters
	if len(params) != 1 || params[0].In != "cookie" || params[0].Name != "diskyard_session" || params[0].Schema["type"] != "string" || params[0].Schema["$ref"] != nil {
		t.Fatalf("logout parameters = %+v, want one string cookie diskyard_session", params)
	}

	h := srv.Handler()
	rec := doJSON(h, "POST", "/api/v1/auth/setup", setupBody(t, srv), nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]
	if rec := doJSON(h, "POST", "/api/v1/auth/logout", nil, cookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("logout: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := srv.Auth.AuthenticateCookie(context.Background(), cookie.Value); err == nil {
		t.Fatal("the session still works after sign-out")
	}
}
