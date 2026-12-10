package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"diskyard/internal/system"
)

// adminOnly are the routes a viewer may not call. With viewerPOSTs and the
// GET routes they must cover every registered route, so a route added later
// fails this test until someone decides who may call it.
var adminOnly = map[string]bool{
	"POST /api/shares":                                     true,
	"POST /api/storage/pools/{name}/{operation}":           true,
	"POST /api/storage/pools/{name}/stop":                  true,
	"PUT /api/shares/{name}":                               true,
	"DELETE /api/shares/{name}":                            true,
	"POST /api/apply":                                      true,
	"POST /api/users":                                      true,
	"PUT /api/users/{name}/password":                       true,
	"DELETE /api/users/{name}":                             true,
	"PUT /api/users/{name}/person":                         true,
	"DELETE /api/users/{name}/person":                      true,
	"POST /api/alerts/test":                                true,
	"POST /api/backups/{name}/run":                         true,
	"POST /api/mirrors/remotes":                            true,
	"POST /api/mirrors/{name}/run":                         true,
	"POST /api/mirrors/{name}/check":                       true,
	"POST /api/mirrors/{name}/stop":                        true,
	"POST /api/settings/mirrors":                           true,
	"PUT /api/settings/mirrors/{name}":                     true,
	"DELETE /api/settings/mirrors/{name}":                  true,
	"POST /api/settings/mirrors/remotes":                   true,
	"PUT /api/settings/mirrors/remotes/{name}":             true,
	"DELETE /api/settings/mirrors/remotes/{name}":          true,
	"POST /api/backups/{name}/verify":                      true,
	"POST /api/folders":                                    true,
	"PUT /api/folders":                                     true,
	"POST /api/folders/permissions/preview":                true,
	"PUT /api/folders/permissions":                         true,
	"POST /api/folders/permissions/run/stop":               true,
	"POST /api/keys":                                       true,
	"DELETE /api/keys/{id}":                                true,
	"POST /api/push/test":                                  true,
	"POST /api/import":                                     true,
	"POST /api/services/{service}/start":                   true,
	"POST /api/backups/{name}/test-ssh":                    true,
	"PUT /api/shares/{name}/limit":                         true,
	"POST /api/shares/{name}/snapshots":                    true,
	"DELETE /api/shares/{name}/snapshots/{snapshot}":       true,
	"POST /api/settings/alerts/destinations":               true,
	"PUT /api/settings/alerts/destinations/{id}":           true,
	"DELETE /api/settings/alerts/destinations/{id}":        true,
	"POST /api/settings/alerts/destinations/{id}/test":     true,
	"PUT /api/settings/alerts/remind":                      true,
	"PUT /api/settings/heartbeat":                          true,
	"DELETE /api/settings/heartbeat":                       true,
	"POST /api/settings/heartbeat/test":                    true,
	"POST /api/shares/{name}/snapshots/{snapshot}/restore": true,
	"POST /api/settings/backups":                           true,
	"PUT /api/settings/backups/{name}":                     true,
	"DELETE /api/settings/backups/{name}":                  true,
	"POST /api/settings/backups/test":                      true,
	"POST /api/settings/backups/{name}/test":               true,
	"PUT /api/shares/{name}/snapshots/schedule":            true,
	"DELETE /api/shares/{name}/snapshots/schedule":         true,
	"POST /api/backups/{name}/restore":                     true,
	"POST /api/backups/{name}/restore/stop":                true,
	"POST /api/remotes":                                    true,
	"PUT /api/remotes/{id}":                                true,
	"DELETE /api/remotes/{id}":                             true,
	"POST /api/remotes/{id}/connect":                       true,
	"POST /api/replications/{name}/run":                    true,
	"POST /api/replications/{name}/stop":                   true,
	"POST /api/settings/replications":                      true,
	"PUT /api/settings/replications/{name}":                true,
	"DELETE /api/settings/replications/{name}":             true,
	"POST /api/settings/replications/setup":                true,
	"POST /api/settings/replications/test":                 true,
	"POST /api/settings/replications/scan":                 true,
	"POST /api/settings/replications/trust":                true,
}

func TestEveryRouteHasARole(t *testing.T) {
	f := newFixture(t, true)
	var patterns []string
	for p := range f.srv.routes() {
		patterns = append(patterns, p)
	}
	sort.Strings(patterns)
	for _, p := range patterns {
		method, _, ok := strings.Cut(p, " ")
		switch {
		case !ok:
			// The /api/ catch-all answers 404 to anyone signed in; a
			// viewer's non-GET request to it is refused first.
			if p != "/api/" {
				t.Errorf("route %q has no method", p)
			}
		case method == http.MethodGet:
			if adminOnly[p] || viewerPOSTs[p] {
				t.Errorf("%s is a GET route listed as a change", p)
			}
		case viewerPOSTs[p] && adminOnly[p]:
			t.Errorf("%s is both allowed to viewers and admin only", p)
		case !viewerPOSTs[p] && !adminOnly[p]:
			t.Errorf("%s is a new non-GET route: add it to viewerPOSTs (it changes nothing) or to adminOnly in this test", p)
		}
	}
	for p := range adminOnly {
		if _, ok := f.srv.routes()[p]; !ok {
			t.Errorf("adminOnly lists %s, which is not a route", p)
		}
	}
	for p := range viewerPOSTs {
		if _, ok := f.srv.routes()[p]; !ok {
			t.Errorf("viewerPOSTs lists %s, which is not a route", p)
		}
	}
}

// concrete turns a route pattern into a request path.
func concrete(pattern string) (method, path string) {
	method, path, _ = strings.Cut(pattern, " ")
	path = strings.ReplaceAll(path, "{name}", "media")
	path = strings.ReplaceAll(path, "{id}", "abcdefgh")
	if method == http.MethodDelete && strings.HasPrefix(path, "/api/shares/") {
		path += "?revision=0"
	}
	return method, path
}

func TestViewerCanLookButNotChange(t *testing.T) {
	f := newFixture(t, true)
	token, err := f.srv.newSession("sub:viewer-1 <v@example.com>", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"revision":0,"share":{},"name":"x","password":"a good password","path":"/mnt/x","group":"users","mode":"2775"}`
	for p := range adminOnly {
		method, path := concrete(p)
		w := f.do(method, path, body, token)
		wantError(t, w, http.StatusForbidden, "forbidden")
		if !strings.Contains(w.Body.String(), "This account can look but not change anything.") {
			t.Errorf("%s: %s", p, w.Body)
		}
	}
	// A method no route has is refused too, before it learns that.
	wantError(t, f.do("PATCH", "/api/state", "{}", token), http.StatusForbidden, "forbidden")
	if len(f.runner.Calls) != 0 {
		t.Errorf("a viewer's request reached the host: %q", f.runner.Calls)
	}
	// The audit log has the first few refusals of the minute; the rest are
	// summed up with the next refusal after it.
	f.now = f.now.Add(refusalWindow)
	wantError(t, f.do("PATCH", "/api/state", "{}", token), http.StatusForbidden, "forbidden")
	data, _ := os.ReadFile(f.srv.App.AuditPath())
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != refusalsLogged+2 {
		t.Fatalf("%d audit lines, want %d:\n%s", len(lines), refusalsLogged+2, data)
	}
	for i, l := range lines {
		var e map[string]any
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err)
		}
		if e["outcome"] != "forbidden" || e["actor"] != "sub:viewer-1 <v@example.com>" || e["action"] != "request" {
			t.Errorf("audit line %s", l)
		}
		want := fmt.Sprintf("%d requests", len(adminOnly)+1-refusalsLogged)
		if i == refusalsLogged && e["target"] != want {
			t.Errorf("summary line %s, want target %q", l, want)
		}
		if i == refusalsLogged+1 && e["target"] != "PATCH /api/state" {
			t.Errorf("line after the summary %s", l)
		}
	}

	// Every GET route, and the three harmless POSTs, work; the API keys are
	// for admins only (keys_test.go).
	for p := range f.srv.routes() {
		method, path := concrete(p)
		// The event stream never ends by itself (events_test.go).
		if method != http.MethodGet || keyRoutes[p] || p == "GET /api/events" {
			continue
		}
		w := f.do(method, path, "", token)
		if adminGETs[p] {
			// Reads that show what a viewer never sees elsewhere.
			if w.Code != http.StatusForbidden {
				t.Errorf("viewer GET %s: %d %s, want 403", path, w.Code, w.Body)
			}
			continue
		}
		if w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized {
			t.Errorf("viewer GET %s: %d %s", path, w.Code, w.Body)
		}
	}
	if w := f.do("POST", "/api/preview", `{"share":{"name":"x","path":"/nowhere","smb":{"enabled":false},"nfs":{"enabled":false}},"original":""}`, token); w.Code == http.StatusForbidden {
		t.Errorf("preview: %d", w.Code)
	}
	if w := f.do("POST", "/api/backups/check", "", token); w.Code != http.StatusNoContent {
		t.Errorf("backups check: %d", w.Code)
	}
	// Checking one backup reads too: not refused (there is no such backup).
	if w := f.do("POST", "/api/backups/media/check", "", token); w.Code != http.StatusNotFound {
		t.Errorf("backup check: %d %s", w.Code, w.Body)
	}
	var sess map[string]any
	decodeBody(t, f.do("GET", "/api/session", "", token), &sess)
	if sess["role"] != RoleViewer || sess["authenticated"] != true {
		t.Errorf("session %v", sess)
	}
	if w := f.do("POST", "/api/logout", "", token); w.Code != http.StatusNoContent {
		t.Errorf("logout: %d", w.Code)
	}
	admin := f.login(t)
	decodeBody(t, f.do("GET", "/api/session", "", admin), &sess)
	if sess["role"] != RoleAdmin {
		t.Errorf("admin session %v", sess)
	}
}

// Single sign-on: the admin lists give admin, the viewer lists viewer, and
// someone on both is admin. A viewer-only account cannot change anything.
func TestOIDCViewerRole(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*system.OIDCConfig)
		want string
	}{
		{"viewer subject", func(c *system.OIDCConfig) { c.AllowedSubjects = nil; c.ViewerSubjects = []string{"user-123"} }, RoleViewer},
		{"viewer group", func(c *system.OIDCConfig) {
			c.AllowedSubjects = []string{"someone-else"}
			c.ViewerGroups = []string{"staff"}
		}, RoleViewer},
		{"viewer email", func(c *system.OIDCConfig) {
			c.AllowedSubjects = []string{"someone-else"}
			c.ViewerEmails = []string{"ADMIN@example.com"}
		}, RoleViewer},
		{"on both lists", func(c *system.OIDCConfig) { c.ViewerSubjects = []string{"user-123"} }, RoleAdmin},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newOIDCFixture(t, tt.edit)
			w := f.signIn(t)
			c := cookieNamed(w, cookieName)
			if w.Code != http.StatusOK || c == nil {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			var sess map[string]any
			decodeBody(t, f.do("GET", "/api/session", "", c.Value), &sess)
			if sess["role"] != tt.want {
				t.Fatalf("role %v, want %s", sess["role"], tt.want)
			}
			status := f.do("POST", "/api/apply", `{"revision":0}`, c.Value).Code
			if (tt.want == RoleViewer) != (status == http.StatusForbidden) {
				t.Errorf("apply as %s: %d", tt.want, status)
			}
		})
	}
	f := newOIDCFixture(t, func(c *system.OIDCConfig) { c.AllowedSubjects = []string{"x"}; c.ViewerSubjects = []string{"y"} })
	wantRefused(t, f.signIn(t), http.StatusForbidden, "not allowed")
}

// A member is closed out of everything but their own share account. Every
// route there is gets a refusal, so a route added later is closed to members
// until someone says otherwise.
func TestMemberIsRefusedEveryRouteButItsOwn(t *testing.T) {
	f := newFixture(t, true)
	token, err := f.srv.newSession("sub:dana <dana@example.com>", RoleMember)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"revision":0,"share":{},"name":"dana","email":"dana@example.com","password":"a good password","path":"/mnt/media","group":"users","mode":"2775"}`
	// The session read is open to any signed-in caller and says what they are.
	var sess map[string]any
	w := f.do("GET", "/api/session", "", token)
	decodeBody(t, w, &sess)
	if w.Code != http.StatusOK || sess["role"] != "member" || sess["person"] != false {
		t.Fatalf("session: %d %s", w.Code, w.Body)
	}
	refused := 0
	for p := range f.srv.routes() {
		if memberRoutes[p] || !strings.Contains(p, " ") {
			continue
		}
		method, path := concrete(p)
		w := f.do(method, path, body, token)
		wantError(t, w, http.StatusForbidden, "forbidden")
		if !strings.Contains(w.Body.String(), ownPasswordOnly) {
			t.Errorf("%s: %s", p, w.Body)
		}
		refused++
	}
	// A path no route has is refused before the 404, and reading is refused
	// too: a member sees nothing of the server.
	for _, r := range [][2]string{{"POST", "/api/nothing"}, {"GET", "/api/nothing"}, {"GET", "/api/state"}} {
		wantError(t, f.do(r[0], r[1], body, token), http.StatusForbidden, "forbidden")
	}
	if refused < len(adminOnly) {
		t.Fatalf("only %d routes were tried", refused)
	}
	// What a member may call is not refused that way.
	for p := range memberRoutes {
		if p == "POST /api/logout" {
			continue // it ends the session, so it is tried last
		}
		method, path := concrete(p)
		if w := f.do(method, path, body, token); w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), ownPasswordOnly) {
			t.Errorf("%s: %s", p, w.Body)
		}
	}
	if w := f.do("POST", "/api/logout", "", token); w.Code != http.StatusNoContent {
		t.Fatalf("a member cannot sign out: %d %s", w.Code, w.Body)
	}
	// None of it reached the host.
	if len(f.runner.Calls) != 0 {
		t.Errorf("a member's request reached the host: %q", f.runner.Calls)
	}
}

// Each caller's refusals are counted apart: a script refused over and over
// does not hide another viewer's refusal.
func TestRefusalsCountedPerCaller(t *testing.T) {
	f := newFixture(t, true)
	noisy, _ := f.srv.newSession("sub:noisy", RoleViewer)
	quiet, _ := f.srv.newSession("sub:quiet", RoleViewer)
	for i := 0; i < refusalsLogged*3; i++ {
		f.do("POST", "/api/apply", `{"revision":0}`, noisy)
	}
	f.do("POST", "/api/apply", `{"revision":0}`, quiet)
	entries, err := f.srv.App.AuditEntries(100)
	if err != nil || len(entries) != refusalsLogged+1 || entries[0].Actor != "sub:quiet" {
		t.Fatalf("%+v %v", entries, err)
	}
}

func TestRefusalLog(t *testing.T) {
	var l refusalLog
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < refusalsLogged; i++ {
		if one, sum := l.note(t0); !one || sum != 0 {
			t.Fatalf("refusal %d: %v %d", i, one, sum)
		}
	}
	for i := 0; i < 100; i++ {
		if one, sum := l.note(t0.Add(time.Duration(i) * time.Millisecond)); one || sum != 0 {
			t.Fatalf("over the bound %d: %v %d", i, one, sum)
		}
	}
	// A refusal in a later window, however much later, sums up the rest
	// and is recorded itself.
	if one, sum := l.note(t0.Add(time.Hour)); !one || sum != 100 {
		t.Fatalf("next window: %v %d", one, sum)
	}
	if one, sum := l.note(t0.Add(2 * time.Hour)); !one || sum != 0 {
		t.Fatalf("nothing pending: %v %d", one, sum)
	}
}
