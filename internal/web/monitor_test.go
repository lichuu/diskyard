package web

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"diskyard/internal/app"
)

func TestHealthRoute(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	w := f.do("GET", "/api/health?strict=1", "", cookie)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ok, strict: %d %v %s", w.Code, w.Header(), w.Body)
	}
	var got map[string]any
	decodeBody(t, w, &got)
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "checkedAt,notes,problems,status,version" || got["status"] != "ok" || got["version"] != "test-version" {
		t.Fatalf("body %s", w.Body)
	}
	for _, bad := range []string{"yes", "true", "2"} {
		wantError(t, f.do("GET", "/api/health?strict="+bad, "", cookie), http.StatusUnprocessableEntity, "invalid")
	}

	// An SMB share while smb.conf lacks the include: failed.
	g := newFixture(t, true)
	cookie = g.login(t)
	share := `{"name":"media","path":"` + filepath.Join(g.dir, "mnt", "media") + `","smb":{"enabled":true,"browseable":true,"access":"public","users":{}},"nfs":{"enabled":false,"clients":[]}}`
	if w := g.do("POST", "/api/shares", `{"revision":0,"share":`+share+`}`, cookie); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	var v app.HealthView
	w = g.do("GET", "/api/health", "", cookie)
	decodeBody(t, w, &v)
	if w.Code != http.StatusOK || v.Status != app.HealthFailed || len(v.Problems) == 0 {
		t.Fatalf("not strict: %d %s", w.Code, w.Body)
	}
	if p := v.Problems[0]; p.Key != "samba:include-missing" || p.Level != app.HealthFailed || p.Source != "files" || p.Since == nil {
		t.Errorf("first problem %+v", p)
	}
	w = g.do("GET", "/api/health?strict=1", "", cookie)
	decodeBody(t, w, &v)
	if w.Code != http.StatusServiceUnavailable || v.Status != app.HealthFailed {
		t.Fatalf("strict: %d %s", w.Code, w.Body)
	}
	t.Logf("GET /api/health: %s", w.Body)
}

func TestMetricsRoute(t *testing.T) {
	f := newFixture(t, true)
	w := f.do("GET", "/metrics", "", f.login(t))
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if !strings.Contains(w.Body.String(), "# TYPE diskyard_up gauge\ndiskyard_up 1\n") || !strings.Contains(w.Body.String(), `diskyard_build_info{version="test-version"} 1`) {
		t.Fatalf("%s", w.Body)
	}
}

// Who may read /api/health and /metrics, and that a monitor key may read
// nothing else.
func TestMonitorAuthMatrix(t *testing.T) {
	f := newFixture(t, true)
	admin := f.login(t)
	viewer, err := f.srv.newSession("sub:viewer-1", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	monitor := f.newKey(t, "prom", app.KeyRoleMonitor)
	who := map[string][]string{
		"session admin":  {"Cookie", cookieName + "=" + admin},
		"session viewer": {"Cookie", cookieName + "=" + viewer},
		"viewer key":     bearer(f.newKey(t, "reader", app.KeyRoleViewer)),
		"admin key":      bearer(f.newKey(t, "robot", app.KeyRoleAdmin)),
		"monitor key":    bearer(monitor),
	}
	for _, path := range []string{"/api/health", "/metrics"} {
		w := f.do("GET", path, "", "")
		wantError(t, w, http.StatusUnauthorized, "unauthorized")
		if w.Header().Get("WWW-Authenticate") != `Bearer realm="diskyard"` {
			t.Errorf("anonymous %s: WWW-Authenticate %q", path, w.Header().Get("WWW-Authenticate"))
		}
		for name, h := range who {
			if w := f.do("GET", path, "", "", h...); w.Code != http.StatusOK {
				t.Errorf("%s GET %s: %d %s", name, path, w.Code, w.Body)
			}
		}
		if w := f.do("HEAD", path, "", "", bearer(monitor)...); w.Code != http.StatusOK {
			t.Errorf("monitor key HEAD %s: %d", path, w.Code)
		}
		// POST /api/health falls to the /api/ catch-all (403 for a monitor
		// key); /metrics is outside /api, so the mux answers 405.
		if w := f.do("POST", path, "", "", bearer(monitor)...); w.Code != http.StatusForbidden && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("monitor key POST %s: %d", path, w.Code)
		}
	}

	calls := len(f.runner.Calls)
	routes := []string{"GET /api/nonexistent"}
	for p := range f.srv.routes() {
		if !monitorRoutes[p] && p != "/api/" {
			routes = append(routes, p)
		}
	}
	sort.Strings(routes)
	body := `{"revision":0,"share":{},"name":"x","role":"viewer","password":"a good password","path":"/mnt/x"}`
	for _, p := range routes {
		method, path := concrete(p)
		w := f.do(method, path, body, "", bearer(monitor)...)
		wantError(t, w, http.StatusForbidden, "forbidden")
		if !strings.Contains(w.Body.String(), "This key is a monitor key: it can read only /api/health and /metrics.") {
			t.Errorf("%s: %s", p, w.Body)
		}
	}
	w := f.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "", bearer(monitor)...)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "not MCP. Use a viewer or admin key.") {
		t.Fatalf("monitor key on /mcp: %d %s", w.Code, w.Body)
	}
	if len(f.runner.Calls) != calls {
		t.Errorf("a monitor key's refused request reached the host: %q", f.runner.Calls[calls:])
	}

	// The keys API takes and lists the role.
	w = f.do("POST", "/api/keys", `{"name":"gatus","role":"monitor"}`, admin)
	var created struct {
		Key   string         `json:"key"`
		Entry map[string]any `json:"entry"`
	}
	decodeBody(t, w, &created)
	if w.Code != http.StatusCreated || created.Entry["role"] != "monitor" {
		t.Fatalf("create monitor key: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/api/keys", `{"name":"x","role":"root"}`, admin), http.StatusUnprocessableEntity, "invalid")
	var list struct{ Keys []map[string]any }
	decodeBody(t, f.do("GET", "/api/keys", "", admin), &list)
	roles := map[string]string{}
	for _, k := range list.Keys {
		roles[k["name"].(string)] = k["role"].(string)
	}
	if roles["prom"] != "monitor" || roles["gatus"] != "monitor" || roles["reader"] != "viewer" {
		t.Fatalf("listed roles %v", roles)
	}
}

func TestMonitorRoutesInDemo(t *testing.T) {
	f := newFixture(t, false)
	f.srv.Demo, f.srv.PasswordHash = true, ""
	f.h = f.srv.Handler()
	cookie := f.login(t)
	for _, path := range []string{"/api/health", "/metrics"} {
		if w := f.do("GET", path, "", cookie); w.Code != http.StatusOK {
			t.Errorf("demo %s: %d %s", path, w.Code, w.Body)
		}
	}
	var v map[string]any
	if err := json.Unmarshal(f.do("GET", "/api/health", "", cookie).Body.Bytes(), &v); err != nil || v["status"] == nil {
		t.Fatalf("%v %v", v, err)
	}
}
