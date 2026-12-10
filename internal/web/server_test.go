package web

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

const testPassword = "the admin password"

var (
	hashOnce sync.Once
	testHash string
)

// The hash takes 600,000 rounds; compute it once for the whole package.
func hash(t *testing.T) string {
	hashOnce.Do(func() {
		h, err := HashPassword(testPassword)
		if err != nil {
			t.Fatal(err)
		}
		testHash = h
	})
	return testHash
}

type fixture struct {
	srv    *Server
	h      http.Handler
	runner *system.DevRunner
	dir    string
	logs   *bytes.Buffer
	now    time.Time
}

func newFixture(t *testing.T, secure bool) *fixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"mnt/media", "etc/samba"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := system.NewDevRunner()
	cfg := system.DevConfig(dir)
	if err := os.WriteFile(cfg.SambaMain, []byte("[global]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := app.New(&system.System{Cfg: cfg, Runner: r}, &store.Store{Path: cfg.StateFile})
	f := &fixture{runner: r, dir: dir, logs: &bytes.Buffer{}, now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	f.srv = New(a, hash(t), secure, "test-version", log.New(f.logs, "", 0))
	f.srv.Now = func() time.Time { return f.now }
	f.h = f.srv.Handler()
	return f
}

func (f *fixture) do(method, path, body, cookie string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

func (f *fixture) login(t *testing.T) string {
	t.Helper()
	w := f.do("POST", "/api/login", `{"password":"`+testPassword+`"}`, "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			return c.Value
		}
	}
	t.Fatal("no session cookie")
	return ""
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("error body %q is not JSON: %v", w.Body, err)
	}
	if e.Error == "" {
		t.Fatalf("error body without a sentence: %q", w.Body)
	}
	return e.Code
}

func wantError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
	}
	if got := errCode(t, w); got != code {
		t.Fatalf("code %q, want %q", got, code)
	}
}

var protected = []struct{ method, path, body string }{
	{"POST", "/api/logout", ""},
	{"GET", "/api/state", ""},
	{"POST", "/api/shares", `{"revision":0,"share":{}}`},
	{"PUT", "/api/shares/media", `{"revision":0,"share":{}}`},
	{"DELETE", "/api/shares/media?revision=0", ""},
	{"POST", "/api/apply", `{"revision":0}`},
	{"POST", "/api/preview", `{"share":{},"original":""}`},
	{"POST", "/api/users", `{"name":"alice","password":"a good password"}`},
	{"PUT", "/api/users/alice/password", `{"password":"a good password"}`},
	{"DELETE", "/api/users/alice", ""},
	{"GET", "/api/nonexistent", ""},
	{"GET", "/api/shares", ""},
	{"GET", "/api/audit", ""},
	{"GET", "/api/storage", ""},
	{"GET", "/api/storage?refresh=1", ""},
	{"GET", "/api/backups", ""},
	{"POST", "/api/backups/check", ""},
	{"GET", "/api/clients", ""},
	{"GET", "/api/alerts", ""},
	{"POST", "/api/alerts/test", ""},
	{"GET", "/api/keys", ""},
	{"POST", "/api/keys", `{"name":"x","role":"viewer"}`},
	{"DELETE", "/api/keys/abcdefgh", ""},
	{"GET", "/api/health", ""},
	{"GET", "/api/health?strict=1", ""},
	{"GET", "/metrics", ""},
}

func TestEveryRouteNeedsASession(t *testing.T) {
	f := newFixture(t, true)
	for _, r := range protected {
		for _, cookie := range []string{"", "forged-token"} {
			w := f.do(r.method, r.path, r.body, cookie)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s %s cookie=%q: status %d", r.method, r.path, cookie, w.Code)
				continue
			}
			if code := errCode(t, w); code != "unauthorized" {
				t.Errorf("%s %s: code %q", r.method, r.path, code)
			}
		}
	}
	if _, ok := f.runner.Accounts["alice"]; ok || len(f.runner.Calls) != 0 {
		t.Fatalf("an unauthenticated request reached the host: %q", f.runner.Calls)
	}
}

func TestSession(t *testing.T) {
	f := newFixture(t, true)
	var got map[string]any
	w := f.do("GET", "/api/session", "", "")
	decodeBody(t, w, &got)
	if w.Code != 200 || got["authenticated"] != false || got["setupNeeded"] != false || got["version"] != "test-version" {
		t.Fatalf("%d %v", w.Code, got)
	}
	cookie := f.login(t)
	w = f.do("GET", "/api/session", "", cookie)
	decodeBody(t, w, &got)
	if got["authenticated"] != true {
		t.Fatalf("%v", got)
	}

	f.srv.PasswordHash = ""
	w = f.do("GET", "/api/session", "", "")
	decodeBody(t, w, &got)
	if got["setupNeeded"] != true {
		t.Fatalf("%v", got)
	}
	wantError(t, f.do("POST", "/api/login", `{"password":""}`, ""), 401, "unauthorized")
}

func TestLoginCookieAndLogout(t *testing.T) {
	for _, secure := range []bool{true, false} {
		f := newFixture(t, secure)
		w := f.do("POST", "/api/login", `{"password":"`+testPassword+`"}`, "")
		if w.Code != http.StatusNoContent {
			t.Fatalf("login %d", w.Code)
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("cookies %v", cookies)
		}
		c := cookies[0]
		if c.Name != cookieName || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" ||
			c.Secure != secure || c.MaxAge != 12*60*60 || len(c.Value) < 43 {
			t.Fatalf("cookie %+v", c)
		}
		if w := f.do("GET", "/api/state", "", c.Value); w.Code != 200 {
			t.Fatalf("state with session: %d %s", w.Code, w.Body)
		}
		w = f.do("POST", "/api/logout", "", c.Value)
		if w.Code != http.StatusNoContent {
			t.Fatalf("logout %d", w.Code)
		}
		if gone := w.Result().Cookies(); len(gone) != 1 || gone[0].MaxAge >= 0 {
			t.Fatalf("logout cookie %+v", gone)
		}
		wantError(t, f.do("GET", "/api/state", "", c.Value), 401, "unauthorized")
	}
}

func TestSessionExpires(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	f.now = f.now.Add(12*time.Hour - time.Second)
	if w := f.do("GET", "/api/state", "", cookie); w.Code != 200 {
		t.Fatalf("before expiry: %d", w.Code)
	}
	f.now = f.now.Add(time.Second)
	wantError(t, f.do("GET", "/api/state", "", cookie), 401, "unauthorized")
}

func TestLoginThrottle(t *testing.T) {
	f := newFixture(t, true)
	for i := 0; i < 4; i++ {
		wantError(t, f.do("POST", "/api/login", `{"password":"wrong"}`, ""), 401, "unauthorized")
	}
	// Failures older than a minute do not count.
	f.now = f.now.Add(61 * time.Second)
	for i := 0; i < 4; i++ {
		wantError(t, f.do("POST", "/api/login", `{"password":"wrong"}`, ""), 401, "unauthorized")
	}
	wantError(t, f.do("POST", "/api/login", `{"password":"wrong"}`, ""), 401, "unauthorized")
	// Five in a minute: locked, even for the right password.
	w := f.do("POST", "/api/login", `{"password":"`+testPassword+`"}`, "")
	wantError(t, w, 429, "rate_limited")
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	f.now = f.now.Add(59 * time.Second)
	wantError(t, f.do("POST", "/api/login", `{"password":"`+testPassword+`"}`, ""), 429, "rate_limited")
	f.now = f.now.Add(2 * time.Second)
	f.login(t)
}

func TestCrossOriginRefused(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	body := `{"name":"alice","password":"a good password"}`
	wantError(t, f.do("POST", "/api/users", body, cookie, "Sec-Fetch-Site", "cross-site"), 403, "forbidden")
	wantError(t, f.do("POST", "/api/users", body, cookie, "Origin", "https://evil.example"), 403, "forbidden")
	wantError(t, f.do("POST", "/api/login", `{"password":"`+testPassword+`"}`, "", "Sec-Fetch-Site", "cross-site"), 403, "forbidden")
	if _, ok := f.runner.Accounts["alice"]; ok {
		t.Fatal("cross-origin request created a user")
	}
	// Same-origin requests from the browser pass.
	w := f.do("POST", "/api/users", body, cookie, "Sec-Fetch-Site", "same-origin", "Origin", "http://example.com")
	if w.Code != http.StatusNoContent {
		t.Fatalf("same-origin: %d %s", w.Code, w.Body)
	}
}

func TestBodyRules(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	tests := []struct{ name, body, want string }{
		{"unknown field", `{"revision":0,"share":{"name":"x"},"extra":1}`, "unknown field"},
		{"unknown nested field", `{"revision":0,"share":{"name":"x","pwned":true}}`, "unknown field"},
		{"trailing data", `{"revision":0,"share":{}} {"x":1}`, "after the JSON"},
		{"not json", `revision=0`, "isn't valid"},
		{"empty", ``, "isn't valid"},
		{"oversized", `{"revision":0,"share":{"comment":"` + strings.Repeat("a", 70<<10) + `"}}`, "64 KiB"},
		{"missing revision", `{"share":{"name":"x"}}`, "revision is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := f.do("POST", "/api/shares", tt.body, cookie)
			wantError(t, w, 422, "invalid")
			if !strings.Contains(w.Body.String(), tt.want) {
				t.Fatalf("body %s does not mention %q", w.Body, tt.want)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(f.dir, "state.json")); !os.IsNotExist(err) {
		t.Fatal("a refused body saved state")
	}
}

func TestSecurityHeaders(t *testing.T) {
	f := newFixture(t, true)
	for _, path := range []string{"/", "/app.js", "/api/session", "/api/state"} {
		w := f.do("GET", path, "", "")
		h := w.Header()
		csp := h.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("%s: CSP %q", path, csp)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: headers %v", path, h)
		}
		api := strings.HasPrefix(path, "/api/")
		if api != (h.Get("Cache-Control") == "no-store") {
			t.Errorf("%s: Cache-Control %q", path, h.Get("Cache-Control"))
		}
	}
}

func TestServesEmbeddedUI(t *testing.T) {
	f := newFixture(t, true)
	want, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	w := f.do("GET", "/", "", "")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || w.Body.String() != string(want) {
		t.Fatalf("GET /: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w := f.do("GET", "/does-not-exist.js", "", ""); w.Code != 404 {
		t.Fatalf("missing static file: %d", w.Code)
	}
}

func TestErrorMapping(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	share := func(name string) string {
		return `{"revision":%d,"share":{"name":"` + name + `","path":"` + filepath.Join(f.dir, "mnt/media") +
			`","smb":{"enabled":true,"access":"public"}}}`
	}
	post := func(rev int, name string) *httptest.ResponseRecorder {
		return f.do("POST", "/api/shares", strings.Replace(share(name), "%d", itoa(rev), 1), cookie)
	}

	w := post(0, "media")
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var res struct {
		Revision int      `json:"revision"`
		Warnings []string `json:"warnings"`
	}
	decodeBody(t, w, &res)
	if res.Revision != 1 || res.Warnings == nil {
		t.Fatalf("result %s", w.Body)
	}

	wantError(t, post(0, "photos"), 409, "stale")
	wantError(t, post(1, "bad name!"), 422, "invalid")
	wantError(t, f.do("DELETE", "/api/shares/nope?revision=1", "", cookie), 404, "not_found")
	wantError(t, f.do("DELETE", "/api/shares/media", "", cookie), 422, "invalid")
	wantError(t, f.do("PUT", "/api/users/nobody-here/password", `{"password":"a good password"}`, cookie), 404, "not_found")
	wantError(t, f.do("GET", "/api/nonexistent", "", cookie), 404, "not_found")
	w = f.do("POST", "/api/users", `{"name":"Bad Name","password":"a good password"}`, cookie)
	wantError(t, w, 422, "invalid")
	if !strings.Contains(w.Body.String(), "user name must be 1-32 characters") || strings.Contains(w.Body.String(), "smbpasswd") {
		t.Fatalf("bad user name message: %s", w.Body)
	}

	if w := f.do("POST", "/api/users", `{"name":"alice","password":"a good password"}`, cookie); w.Code != 204 {
		t.Fatalf("add user: %d %s", w.Code, w.Body)
	}
	upd := `{"revision":1,"share":{"name":"media","path":"` + filepath.Join(f.dir, "mnt/media") +
		`","smb":{"enabled":true,"access":"secure","users":{"alice":"rw"}}}}`
	if w := f.do("PUT", "/api/shares/media", upd, cookie); w.Code != 200 {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	w = f.do("DELETE", "/api/users/alice", "", cookie)
	wantError(t, w, 409, "in_use")
	if !strings.Contains(w.Body.String(), "media") {
		t.Fatalf("in_use does not name the share: %s", w.Body)
	}

	f.runner.Fail = map[string]string{"testparm": "Error loading services."}
	wantError(t, f.do("POST", "/api/apply", `{"revision":2}`, cookie), 500, "internal")
	f.runner.Fail = nil
	if w := f.do("POST", "/api/apply", `{"revision":2}`, cookie); w.Code != 200 {
		t.Fatalf("apply: %d %s", w.Code, w.Body)
	}

	w = f.do("POST", "/api/preview", `{"share":{"name":"films","path":"`+filepath.Join(f.dir, "mnt/media")+
		`","smb":{"enabled":true,"access":"public"}},"original":"media"}`, cookie)
	var prev struct {
		Samba, NFS string
		Warnings   []string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &prev) != nil || !strings.Contains(prev.Samba, "[films]") || prev.NFS == "" || prev.Warnings == nil {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
}

func TestStateShape(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	w := f.do("GET", "/api/state", "", cookie)
	var got map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"revision", "shares", "users", "usersError", "status", "shareRoots", "rendered"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing %q in %s", k, w.Body)
		}
	}
	if string(got["shares"]) != "[]" || string(got["users"]) != "[]" {
		t.Fatalf("empty lists must be [], got shares=%s users=%s", got["shares"], got["users"])
	}
	f.runner.Missing = map[string]bool{"pdbedit": true}
	w = f.do("GET", "/api/state", "", cookie)
	decodeBody(t, w, &got)
	if string(got["users"]) != "null" || string(got["usersError"]) == `""` {
		t.Fatalf("users=%s usersError=%s", got["users"], got["usersError"])
	}
}

func TestLogsOneLinePerMutationAndNoSecrets(t *testing.T) {
	f := newFixture(t, true)
	f.do("POST", "/api/login", `{"password":"wrong-secret-1"}`, "")
	cookie := f.login(t)
	f.logs.Reset()
	f.do("POST", "/api/users", `{"name":"alice","password":"user-secret-2"}`, cookie)
	f.do("PUT", "/api/users/alice/password", `{"password": user-secret-3}`, cookie)
	f.do("PUT", "/api/users/alice/password", `{"password":"user-secret-4"}`, cookie)
	f.do("POST", "/api/users", `{"name":"evil\nINJECTED","password":"user-secret-5"}`, cookie)
	lines := strings.Split(strings.TrimSpace(f.logs.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("want 4 log lines, got %d:\n%s", len(lines), f.logs)
	}
	all := f.logs.String()
	for _, secret := range []string{"secret", testPassword, `"password"`} {
		if strings.Contains(all, secret) {
			t.Fatalf("log contains %q:\n%s", secret, all)
		}
	}
	if !strings.Contains(lines[0], `user add "alice": ok`) || !strings.Contains(lines[1], "invalid") {
		t.Fatalf("log:\n%s", all)
	}
}

func TestPasswordHash(t *testing.T) {
	h := hash(t)
	if !strings.HasPrefix(h, "pbkdf2-sha256$600000$") || strings.Count(h, "$") != 3 {
		t.Fatalf("hash format %q", h)
	}
	if ok, err := CheckPassword(h, testPassword); !ok || err != nil {
		t.Fatalf("right password: %v %v", ok, err)
	}
	if ok, err := CheckPassword(h, testPassword+"x"); ok || err != nil {
		t.Fatalf("wrong password: %v %v", ok, err)
	}
	for _, bad := range []string{"", "plain", "pbkdf2-sha256$10$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA", "md5$600000$a$b", "pbkdf2-sha256$600000$!!$!!"} {
		if _, err := CheckPassword(bad, "x"); err == nil {
			t.Errorf("malformed hash %q accepted", bad)
		}
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestPreviewReportsHostProblems(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	w := f.do("POST", "/api/preview", `{"share":{"name":"films","path":"`+filepath.Join(f.dir, "mnt/missing")+
		`","smb":{"enabled":true,"access":"public"}},"original":""}`, cookie)
	wantError(t, w, 422, "invalid")
	if !strings.Contains(w.Body.String(), "doesn't exist") {
		t.Fatalf("body %s", w.Body)
	}
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("body %q is not JSON: %v", w.Body, err)
	}
}

func TestInstallableAppFiles(t *testing.T) {
	f := newFixture(t, true)
	tests := []struct{ path, typ string }{
		{"/manifest.json", "application/json"},
		{"/sw.js", "javascript"},
		{"/favicon.svg", "image/svg+xml"},
		{"/icons/icon-192.png", "image/png"},
	}
	for _, tt := range tests {
		w := f.do("GET", tt.path, "", "")
		if w.Code != 200 {
			t.Errorf("%s without a session: %d", tt.path, w.Code)
			continue
		}
		if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, tt.typ) {
			t.Errorf("%s: Content-Type %q, want %s", tt.path, ct, tt.typ)
		}
		want, err := os.ReadFile("static" + tt.path)
		if err != nil {
			t.Fatal(err)
		}
		if w.Body.String() != string(want) {
			t.Errorf("%s: body differs from the embedded file", tt.path)
		}
		if got := w.Header().Get("Content-Security-Policy"); got != csp {
			t.Errorf("%s: CSP %q", tt.path, got)
		}
		cache := w.Header().Get("Cache-Control")
		if tt.path == "/sw.js" && cache != "no-cache" {
			t.Errorf("/sw.js: Cache-Control %q, want no-cache", cache)
		}
		if tt.path != "/sw.js" && cache != "" {
			t.Errorf("%s: unexpected Cache-Control %q", tt.path, cache)
		}
	}
	// The CSP is exactly as designed: default-src 'self' already covers the
	// manifest and the worker.
	if csp != "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'" {
		t.Fatalf("CSP changed: %q", csp)
	}
}

func TestUnsupportedUserListedAndRefused(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	f.runner.Accounts["Dan"] = system.DevAccount{UID: 1004, Comment: "Dan", Samba: true}
	w := f.do("GET", "/api/state", "", cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `{"name":"Dan","uid":1004,"managed":false,"unsupported":true}`) {
		t.Fatalf("state: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("DELETE", "/api/users/Dan", "", cookie), 422, "invalid")
	wantError(t, f.do("PUT", "/api/users/Dan/password", `{"password":"a good password"}`, cookie), 422, "invalid")
	if !f.runner.Accounts["Dan"].Samba {
		t.Fatal("unsupported account changed")
	}
}

// Another process (the command line) changes the state file under the lock;
// the web server sees the change on its next read and refuses the old
// revision, and answers busy while the other process holds the lock.
func TestChangesFromAnotherProcess(t *testing.T) {
	f := newFixture(t, false)
	cookie := f.login(t)
	other := app.New(f.srv.App.Sys, &store.Store{Path: f.srv.App.Store.Path})
	sh := model.Share{Name: "media", Path: filepath.Join(f.dir, "mnt", "media"), SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic}}
	if _, err := other.CreateShareLatest(context.Background(), sh); err != nil {
		t.Fatal(err)
	}
	w := f.do("GET", "/api/state", "", cookie)
	var v struct {
		Revision int
		Shares   []model.Share
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Revision != 1 || len(v.Shares) != 1 {
		t.Fatalf("state: %s", w.Body)
	}
	wantError(t, f.do("POST", "/api/apply", `{"revision":0}`, cookie), 409, "stale")

	old := store.LockWait
	store.LockWait = 100 * time.Millisecond
	defer func() { store.LockWait = old }()
	unlock, err := other.Store.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, f.do("POST", "/api/apply", `{"revision":1}`, cookie), 409, "busy")
	unlock()
	if w := f.do("POST", "/api/apply", `{"revision":1}`, cookie); w.Code != 200 {
		t.Fatalf("after release: %d %s", w.Code, w.Body)
	}
}

func TestDemoSession(t *testing.T) {
	f := newFixture(t, false)
	var plain map[string]any
	if err := json.Unmarshal(f.do("GET", "/api/session", "", "").Body.Bytes(), &plain); err != nil {
		t.Fatal(err)
	}
	if _, ok := plain["demo"]; ok {
		t.Fatalf("demo fields outside demo mode: %v", plain)
	}

	f.srv.Demo, f.srv.DemoResetMinutes = true, 30
	f.srv.PasswordHash = ""
	f.h = f.srv.Handler()
	var got map[string]any
	if err := json.Unmarshal(f.do("GET", "/api/session", "", "").Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := `{"authenticated":false,"demo":true,"demoResetMinutes":30,"features":{"audit":true,"backupJobs":false,"backups":false,"clients":true,"disconnect":true,"events":true,"folders":true,"import":true,"keys":false,"maintenance":true,"nfsSnapshots":true,"oauth":false,"previousVersions":true,"push":false,"remotes":true,"replication":true,"schedulePreview":true,"serviceStart":true,"shareAudit":true,"smbOptions":true,"smbPresets":true,"snapshots":true,"storage":true,"testSSH":false,"timeMachine":true,"volumes":true},"methods":{"oidc":false,"oidcName":"","password":false},"person":false,"role":"","setupNeeded":false,"version":"test-version"}`
	if b, _ := json.Marshal(got); string(b) != want {
		t.Fatalf("session:\n%s\nwant\n%s", b, want)
	}

	// Any body, or none, signs in; the body is never logged.
	for _, body := range []string{"", `{"password":"my real password 123"}`, "not json"} {
		w := f.do("POST", "/api/login", body, "")
		if w.Code != http.StatusNoContent || len(w.Result().Cookies()) == 0 {
			t.Fatalf("demo login with %q: %d %s", body, w.Code, w.Body)
		}
	}
	if strings.Contains(f.logs.String(), "my real password") {
		t.Fatal("login body logged")
	}
	cookie := f.login(t)
	if w := f.do("GET", "/api/state", "", cookie); w.Code != 200 {
		t.Fatalf("state: %d", w.Code)
	}
	// Still refused cross-origin.
	w := f.do("POST", "/api/login", "", "", "Origin", "https://attacker.example.com", "Sec-Fetch-Site", "cross-site")
	wantError(t, w, http.StatusForbidden, "forbidden")
	// No single sign-on routes: they need a session like any unknown path.
	wantError(t, f.do("GET", "/api/oidc/login", "", ""), http.StatusUnauthorized, "unauthorized")
}

func TestDemoSessionCap(t *testing.T) {
	f := newFixture(t, false)
	f.srv.Demo = true
	f.h = f.srv.Handler()
	first := f.login(t)
	for i := 0; i < maxDemoSessions; i++ {
		f.now = f.now.Add(time.Second)
		f.login(t)
	}
	if n := len(f.srv.sessions); n != maxDemoSessions {
		t.Fatalf("%d sessions", n)
	}
	wantError(t, f.do("GET", "/api/state", "", first), http.StatusUnauthorized, "unauthorized")
}

func auditOf(t *testing.T, f *fixture, cookie string) []app.AuditEntry {
	t.Helper()
	w := f.do("GET", "/api/audit?limit=500", "", cookie)
	var body struct{ Entries []app.AuditEntry }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("audit: %d %s", w.Code, w.Body)
	}
	return body.Entries
}

func TestAuditThroughWeb(t *testing.T) {
	f := newFixture(t, false)
	wantError(t, f.do("GET", "/api/audit", "", ""), http.StatusUnauthorized, "unauthorized")
	f.do("POST", "/api/login", `{"password":"wrong password here"}`, "")
	cookie := f.login(t)
	f.do("POST", "/api/users", `{"name":"alice","password":"a secret password"}`, cookie)
	f.do("PUT", "/api/users/alice/password", `{"password":"another secret password"}`, cookie)
	share := `{"name":"media","path":"` + filepath.Join(f.dir, "mnt", "media") + `","smb":{"enabled":true,"browseable":true,"access":"public","users":{}},"nfs":{"enabled":false,"clients":[]}}`
	f.do("POST", "/api/shares", `{"revision":0,"share":`+share+`}`, cookie)
	f.do("POST", "/api/shares", `{"revision":0,"share":`+share+`}`, cookie)
	f.do("POST", "/api/logout", "", cookie)
	cookie = f.login(t)
	got := auditOf(t, f, cookie)
	want := []string{"login ok", "logout ok", "share.create stale", "share.create ok", "user.password ok", "user.add ok", "login ok", "login.failed unauthorized"}
	if len(got) != len(want) {
		t.Fatalf("%d entries: %+v", len(got), got)
	}
	for i, e := range got {
		if e.Action+" "+e.Outcome != want[i] || e.Actor != "admin" || e.Via != "web" {
			t.Errorf("entry %d: %+v, want %s by admin", i, e, want[i])
		}
	}
	if got[3].Revision == nil || *got[3].Revision != 1 || got[3].Target != "media" {
		t.Errorf("share.create: %+v", got[3])
	}
	wantError(t, f.do("GET", "/api/audit?limit=501", "", cookie), 422, "invalid")
	wantError(t, f.do("GET", "/api/audit?limit=x", "", cookie), 422, "invalid")

	f.srv.Demo = true
	f.h = f.srv.Handler()
	visitor := f.login(t)
	f.do("DELETE", "/api/users/alice", "", visitor)
	got = auditOf(t, f, visitor)
	// A demo sign-in and sign-out are not logged; changes are.
	if got[0].Action != "user.delete" || got[0].Actor != "visitor" || got[1].Actor == "visitor" {
		t.Fatalf("demo: %+v", got[:2])
	}
	f.do("POST", "/api/logout", "", visitor)
	if got := auditOf(t, f, f.login(t)); got[0].Action != "user.delete" {
		t.Fatalf("demo sign-out logged: %+v", got[0])
	}
	data, _ := os.ReadFile(f.srv.App.AuditPath())
	if strings.Contains(string(data), "secret password") || strings.Contains(string(data), "wrong password") {
		t.Fatal("a password reached the audit log")
	}
}

func TestOIDCActor(t *testing.T) {
	if got := oidcActor("abc123", "a@example.com"); got != "sub:abc123 <a@example.com>" {
		t.Fatal(got)
	}
	if got := oidcActor("abc123", ""); got != "sub:abc123" {
		t.Fatal(got)
	}
}

// Refused sign-ins while throttled: the first is one line, then at most one
// summary a minute, so a flood of attempts writes a handful of lines.
func TestThrottledSignInsSummarised(t *testing.T) {
	f := newFixture(t, false)
	for i := 0; i < maxFailures; i++ {
		f.do("POST", "/api/login", `{"password":"wrong"}`, "")
	}
	before := len(auditOf(t, f, f.forceSession(t)))
	for i := 0; i < 200; i++ {
		f.now = f.now.Add(100 * time.Millisecond)
		if w := f.do("POST", "/api/login", `{"password":"wrong"}`, ""); w.Code != http.StatusTooManyRequests {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	got := auditOf(t, f, f.forceSession(t))
	added := got[:len(got)-before]
	// 20 seconds of attempts: the first line only.
	if len(added) != 1 || added[0].Outcome != "rate_limited" || added[0].Target != "" {
		t.Fatalf("after 200 attempts: %+v", added)
	}
	// The rest are summed up when the throttle lets go.
	f.now = f.now.Add(lockout)
	f.do("POST", "/api/login", `{"password":"wrong"}`, "")
	f.do("POST", "/api/login", `{"password":"wrong"}`, "")
	got = auditOf(t, f, f.forceSession(t))
	if got[2].Action != "login.failed" || got[2].Outcome != "rate_limited" || got[2].Target != "199 attempts" {
		t.Fatalf("summary: %+v", got[2])
	}
	// Wrong passwords below the throttle stay one line each.
	if got[0].Outcome != "unauthorized" || got[1].Outcome != "unauthorized" || len(got) != before+4 {
		t.Fatalf("below the throttle: %+v", got[:4])
	}
	if strings.Count(f.logs.String(), "throttled") > 3 {
		t.Fatalf("server log flooded:\n%s", f.logs)
	}
}

// forceSession signs in without the login endpoint, which may be throttled.
func (f *fixture) forceSession(t *testing.T) string {
	t.Helper()
	token, err := f.srv.newSession("admin", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Clients and alerts answer with a session; the alert test is in the audit
// log even when it is refused.
func TestClientsAndAlertsRoutes(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	w := f.do("GET", "/api/clients", "", cookie)
	var c struct {
		SMB     []any `json:"smb"`
		NFS     []any `json:"nfs"`
		Sources []struct {
			Name      string `json:"name"`
			Available bool   `json:"available"`
		} `json:"sources"`
		CheckedAt string `json:"checkedAt"`
	}
	decodeBody(t, w, &c)
	if w.Code != 200 || c.SMB == nil || c.NFS == nil || len(c.Sources) != 2 || c.CheckedAt == "" {
		t.Fatalf("clients: %d %s", w.Code, w.Body)
	}
	w = f.do("GET", "/api/alerts", "", cookie)
	var a struct {
		Configured   bool  `json:"configured"`
		Destinations []any `json:"destinations"`
		Current      []any `json:"current"`
	}
	decodeBody(t, w, &a)
	if w.Code != 200 || a.Configured || a.Destinations == nil || a.Current == nil {
		t.Fatalf("alerts: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/api/alerts/test", "", cookie), http.StatusUnprocessableEntity, "invalid")
	data, _ := os.ReadFile(f.srv.App.AuditPath())
	if !strings.Contains(string(data), `"action":"alerts.test"`) {
		t.Errorf("alerts.test not in the audit log: %s", data)
	}
}

// A share whose folder is missing is refused with a hint the UI can act on.
func TestMissingFolderHint(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	p := filepath.Join(f.dir, "mnt", "new")
	share := `{"name":"new","path":"` + p + `","smb":{"enabled":true,"browseable":true,"access":"public","users":{}},"nfs":{"enabled":false,"clients":[]}}`
	for _, req := range [][2]string{{"/api/shares", `{"revision":0,"share":` + share + `}`}, {"/api/preview", `{"share":` + share + `,"original":""}`}} {
		w := f.do("POST", req[0], req[1], cookie)
		var body struct {
			Code   string            `json:"code"`
			Error  string            `json:"error"`
			Detail map[string]string `json:"detail"`
		}
		decodeBody(t, w, &body)
		if w.Code != http.StatusUnprocessableEntity || body.Code != "invalid" || body.Detail["missingFolder"] != p {
			t.Errorf("%s: %d %s", req[0], w.Code, w.Body)
		}
	}
	// Other errors carry no detail.
	w := f.do("POST", "/api/shares", `{"revision":0,"share":{}}`, cookie)
	if strings.Contains(w.Body.String(), "detail") {
		t.Errorf("%s", w.Body)
	}
}

func TestFolderRoutes(t *testing.T) {
	f := newFixture(t, true)
	f.srv.App.Sys.Owners = &system.FakeOwners{File: filepath.Join(f.dir, "owners.json")}
	cookie := f.login(t)
	root := filepath.Join(f.dir, "mnt")
	p := filepath.Join(root, "projects")
	if w := f.do("POST", "/api/folders", `{"path":"`+p+`","group":"users","mode":"2770"}`, cookie); w.Code != http.StatusNoContent {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/api/folders", `{"path":"`+p+`"}`, cookie), http.StatusUnprocessableEntity, "invalid")
	if w := f.do("PUT", "/api/folders", `{"path":"`+p+`","mode":"0755"}`, cookie); w.Code != http.StatusNoContent {
		t.Fatalf("set: %d %s", w.Code, w.Body)
	}
	var l system.FolderList
	decodeBody(t, f.do("GET", "/api/folders?path="+url.QueryEscape(root), "", cookie), &l)
	if !l.IsRoot || l.Owner != nil || len(l.Entries) != 2 || l.Entries[1].Name != "projects" {
		t.Errorf("root: %+v", l)
	}
	decodeBody(t, f.do("GET", "/api/folders?path="+url.QueryEscape(p), "", cookie), &l)
	if l.Owner == nil || *l.Owner != (system.FolderOwner{Owner: "root", Group: "users", Mode: "0755"}) {
		t.Errorf("owner: %+v", l.Owner)
	}
	decodeBody(t, f.do("GET", "/api/folders", "", cookie), &l)
	if len(l.Roots) != 1 || l.Roots[0] != root {
		t.Errorf("roots: %+v", l)
	}
	wantError(t, f.do("GET", "/api/folders?path=/etc", "", cookie), http.StatusUnprocessableEntity, "invalid")
	data, _ := os.ReadFile(f.srv.App.AuditPath())
	for _, want := range []string{`"action":"folder.create","target":"` + p + `","outcome":"ok"`, `"action":"folder.create","target":"` + p + `","outcome":"invalid"`, `"action":"folder.permissions","target":"` + p + `","outcome":"ok"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("audit lacks %s:\n%s", want, data)
		}
	}
}
