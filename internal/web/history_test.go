package web

import (
	"encoding/json"
	"net/http"
	"testing"

	"diskyard/internal/app"
)

// A viewer and an admin read the history; a bad range is
// refused; nothing on the host runs. A member is refused by the route test
// in roles_test.go (TestMemberIsRefusedEveryRouteButItsOwn covers every route).
func TestHistoryRoute(t *testing.T) {
	f := newFixture(t, true)
	viewer := f.newKey(t, "reader", app.KeyRoleViewer)
	cookie := f.login(t)
	for _, req := range []struct {
		path    string
		headers []string
		cookie  string
	}{
		{"/api/history", bearer(viewer), ""},
		{"/api/history?range=year", nil, cookie},
	} {
		w := f.do("GET", req.path, "", req.cookie, req.headers...)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", req.path, w.Code, w.Body)
		}
		var v struct {
			Range  string `json:"range"`
			Series []any  `json:"series"`
			Notes  []string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Series == nil || v.Notes == nil {
			t.Fatalf("%s: %s %v", req.path, w.Body, err)
		}
	}
	wantError(t, f.do("GET", "/api/history?range=week", "", cookie), http.StatusUnprocessableEntity, "invalid")
	monitor := f.newKey(t, "prom", app.KeyRoleMonitor)
	if w := f.do("GET", "/api/history", "", "", bearer(monitor)...); w.Code != http.StatusForbidden {
		t.Fatalf("monitor key: %d", w.Code)
	}
	if w := f.do("GET", "/api/history", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("no session: %d", w.Code)
	}
	if len(f.runner.Calls) != 0 {
		t.Fatalf("the history ran %q", f.runner.Calls)
	}
}
