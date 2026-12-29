package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"diskyard/internal/store"
	"diskyard/internal/web"
)

// signIn posts a local name and password and returns the session cookie.
func signIn(t *testing.T, h http.Handler, name, password string) *http.Cookie {
	t.Helper()
	rec := doJSON(h, http.MethodPost, "/api/v1/auth/login", map[string]string{"name": name, "password": password}, nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sign in %s: %d %s", name, rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "diskyard_session" {
			return c
		}
	}
	t.Fatalf("sign in %s: no cookie", name)
	return nil
}

func createAccount(t *testing.T, h http.Handler, admin *http.Cookie, name, role, password string) {
	t.Helper()
	rec := doJSON(h, http.MethodPost, "/api/v1/accounts", map[string]string{"name": name, "role": role, "password": password}, admin, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("create account %s: %d %s", name, rec.Code, rec.Body.String())
	}
}

func createKey(t *testing.T, h http.Handler, admin *http.Cookie, name string, scopes ...string) (int, string) {
	t.Helper()
	rec := doJSON(h, http.MethodPost, "/api/v1/keys", map[string]any{"name": name, "scopes": scopes}, admin, "")
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.Token
}

// mutatingRoutes lists every non-GET operation in the OpenAPI document.
func mutatingRoutes(t *testing.T, srv *web.Server) [][2]string {
	t.Helper()
	raw, err := srv.OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	var out [][2]string
	for path, ops := range doc.Paths {
		for method := range ops {
			m := strings.ToUpper(method)
			if m == http.MethodGet || m == http.MethodHead {
				continue
			}
			out = append(out, [2]string{m, param.ReplaceAllString(path, "x")})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][1]+out[i][0] < out[j][1]+out[j][0] })
	return out
}

// What a read-only principal may still POST/PUT/DELETE, and why.
var readOnlyAllowed = map[string]string{
	"POST /api/v1/auth/login":               "signing in as someone else",
	"POST /api/v1/auth/setup":               "answers 409 once an admin exists",
	"POST /api/v1/auth/logout":              "signing out",
	"POST /api/v1/shares/preview":           "renders config text, changes nothing",
	"PUT /api/v1/me/password":               "its own password",
	"PUT /api/v1/me/share-account/password": "its own share account",
	"POST /api/v1/push/subscribe":           "its own browser's alert subscription",
	"DELETE /api/v1/push/subscribe":         "its own browser's alert subscription",
	"POST /api/v1/push/test":                "a test notification to its own devices",
	"PUT /api/v1/me/dismissed-notices":      "the notices it put away in its own bell",
}

func TestViewerSeesEverythingAndChangesNothing(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	createAccount(t, h, admin, "auditor", "viewer", "auditor-pass-123")
	viewer := signIn(t, h, "auditor", "auditor-pass-123")
	if role, actor := sessionRole(t, h, viewer); role != "viewer" || actor != "auditor" {
		t.Fatalf("session: role %q actor %q", role, actor)
	}
	for _, path := range []string{"/api/v1/status", "/api/v1/shares", "/api/v1/users", "/api/v1/storage", "/api/v1/jobs", "/api/v1/config", "/api/v1/audit", "/api/v1/alerts"} {
		if r := doJSON(h, http.MethodGet, path, nil, viewer, ""); r.Code != http.StatusOK {
			t.Errorf("viewer GET %s: %d %s", path, r.Code, r.Body.String())
		}
	}
	before := doJSON(h, http.MethodGet, "/api/v1/shares", nil, admin, "").Body.String()
	code, readKey := createKey(t, h, admin, "ro", "read")
	if code != http.StatusOK {
		t.Fatalf("read key: %d", code)
	}
	routes := mutatingRoutes(t, srv)
	if len(routes) < 40 {
		t.Fatalf("only %d mutating routes found", len(routes))
	}
	for _, rt := range routes {
		key := rt[0] + " " + rt[1]
		if _, ok := readOnlyAllowed[key]; ok {
			continue
		}
		if r := doJSON(h, rt[0], rt[1], map[string]any{}, viewer, ""); r.Code != http.StatusForbidden {
			t.Errorf("viewer %s: %d, want 403", key, r.Code)
		}
		if r := doJSON(h, rt[0], rt[1], map[string]any{}, nil, readKey); r.Code != http.StatusForbidden {
			t.Errorf("read key %s: %d, want 403", key, r.Code)
		}
	}
	// MCP: a viewer lists only read tools and cannot call a write tool.
	list := doJSON(h, http.MethodPost, "/api/v1/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, viewer, "")
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), `"create_share"`) || !strings.Contains(list.Body.String(), `"list_shares"`) {
		t.Fatalf("viewer MCP tools/list: %d %s", list.Code, list.Body.String())
	}
	call := doJSON(h, http.MethodPost, "/api/v1/mcp", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "delete_share", "arguments": map[string]any{"name": "media"}}}, viewer, "")
	if !strings.Contains(call.Body.String(), "missing scope") {
		t.Fatalf("viewer MCP delete_share: %d %s", call.Code, call.Body.String())
	}
	// Nothing changed.
	if after := doJSON(h, http.MethodGet, "/api/v1/shares", nil, admin, "").Body.String(); after != before {
		t.Fatalf("shares changed:\n%s\n%s", before, after)
	}
}

func TestAdminManagesLocalAccounts(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	admin := setupAdmin(t, srv)
	createAccount(t, h, admin, "second", "admin", "second-pass-123")
	createAccount(t, h, admin, "auditor", "viewer", "auditor-pass-123")
	if r := doJSON(h, http.MethodPost, "/api/v1/accounts", map[string]string{"name": "second", "role": "viewer", "password": "whatever-123"}, admin, ""); r.Code != http.StatusConflict {
		t.Fatalf("duplicate account: %d", r.Code)
	}
	if r := doJSON(h, http.MethodPost, "/api/v1/accounts", map[string]string{"name": "Bad@Name", "role": "viewer", "password": "whatever-123"}, admin, ""); r.Code/100 != 4 {
		t.Fatalf("bad name accepted: %d", r.Code)
	}
	list := doJSON(h, http.MethodGet, "/api/v1/accounts", nil, admin, "")
	for _, want := range []string{`"name":"admin","role":"admin"`, `"name":"second","role":"admin"`, `"name":"auditor","role":"viewer"`} {
		if !strings.Contains(list.Body.String(), want) {
			t.Fatalf("accounts list lacks %s: %s", want, list.Body.String())
		}
	}
	// A viewer cannot manage accounts or see them.
	viewer := signIn(t, h, "auditor", "auditor-pass-123")
	if r := doJSON(h, http.MethodGet, "/api/v1/accounts", nil, viewer, ""); r.Code != http.StatusForbidden {
		t.Fatalf("viewer listed accounts: %d", r.Code)
	}
	// Promoting the viewer applies to its open session at once.
	if r := doJSON(h, http.MethodPut, "/api/v1/accounts/auditor", map[string]string{"role": "admin"}, admin, ""); r.Code != http.StatusOK {
		t.Fatalf("promote: %d %s", r.Code, r.Body.String())
	}
	if role, _ := sessionRole(t, h, viewer); role != "admin" {
		t.Fatalf("promoted session role %q", role)
	}
	// A reset password signs the account out everywhere.
	second := signIn(t, h, "second", "second-pass-123")
	if r := doJSON(h, http.MethodPut, "/api/v1/accounts/second/password", map[string]string{"password": "second-new-456"}, admin, ""); r.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodGet, "/api/v1/shares", nil, second, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("old session after reset: %d, want 401", r.Code)
	}
	signIn(t, h, "second", "second-new-456")
	// Removing an account ends its sessions.
	auditor := signIn(t, h, "auditor", "auditor-pass-123")
	if r := doJSON(h, http.MethodDelete, "/api/v1/accounts/auditor", nil, admin, ""); r.Code != http.StatusOK {
		t.Fatalf("delete: %d", r.Code)
	}
	if r := doJSON(h, http.MethodGet, "/api/v1/shares", nil, auditor, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("removed account still signed in: %d", r.Code)
	}
	// The last admin stays.
	if r := doJSON(h, http.MethodDelete, "/api/v1/accounts/second", nil, admin, ""); r.Code != http.StatusOK {
		t.Fatalf("delete second: %d", r.Code)
	}
	if r := doJSON(h, http.MethodDelete, "/api/v1/accounts/admin", nil, admin, ""); r.Code != http.StatusConflict {
		t.Fatalf("deleting the last admin: %d, want 409", r.Code)
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/accounts/admin", map[string]string{"role": "viewer"}, admin, ""); r.Code != http.StatusConflict {
		t.Fatalf("demoting the last admin: %d, want 409", r.Code)
	}
}

func TestApplyingSharesNeedsTheSharesScope(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h, admin := srv.Handler(), setupAdmin(t, srv)
	_, tok := createKey(t, h, admin, "reader", "read")
	if r := doJSON(h, http.MethodPost, "/api/v1/shares/apply", nil, nil, tok); r.Code != http.StatusForbidden {
		t.Fatalf("a key that only reads applied the shares: %d %s", r.Code, r.Body.String())
	}
}

func TestTakenNamesAreExplained(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h, admin := srv.Handler(), setupAdmin(t, srv)
	route := func(id, name string) map[string]any {
		return map[string]any{"route": map[string]any{
			"id": id, "name": name, "kind": "webhook", "enabled": true, "endpoint": "https://example.invalid/hook", "minLevel": "warning",
		}}
	}
	job := func(name string) map[string]any {
		return map[string]any{"name": name, "kind": "backup.restic", "schedule": "0 2 * * *", "enabled": true,
			"spec": map[string]any{"repo": "/backup/repo", "paths": []string{"/srv/media"}}, "secret": "repo-password"}
	}
	createKey(t, h, admin, "backup", "read")
	if r := doJSON(h, http.MethodPost, "/api/v1/jobs", job("nightly"), admin, ""); r.Code != http.StatusOK {
		t.Fatalf("first job: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", route("", "phone"), admin, ""); r.Code != http.StatusOK {
		t.Fatalf("first destination: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodPost, "/api/v1/alerts/routes", route("other", "chat"), admin, ""); r.Code != http.StatusOK {
		t.Fatalf("second destination: %d %s", r.Code, r.Body.String())
	}
	for _, tc := range []struct {
		name, path string
		body       any
		want       string
	}{
		{"key", "/api/v1/keys", map[string]any{"name": "Backup", "scopes": []string{"read"}}, `an API key named "Backup" already exists`},
		{"job", "/api/v1/jobs", job("Nightly"), `a job named "Nightly" already exists`},
		{"new destination", "/api/v1/alerts/routes", route("", "Phone"), `an alert destination named "Phone" already exists`},
		{"renamed destination", "/api/v1/alerts/routes", route("other", "phone"), `an alert destination named "phone" already exists`},
	} {
		r := doJSON(h, http.MethodPost, tc.path, tc.body, admin, "")
		var got struct {
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(r.Body.Bytes(), &got)
		if r.Code != http.StatusConflict || got.Detail != tc.want {
			t.Errorf("%s: %d %q, want 409 %q", tc.name, r.Code, got.Detail, tc.want)
		}
	}
}

func TestRevokingAKeySaysWhenItFailed(t *testing.T) {
	dir := t.TempDir()
	srv, _ := newTestServerIn(t, dir, false)
	h, admin := srv.Handler(), setupAdmin(t, srv)
	if r := doJSON(h, http.MethodDelete, "/api/v1/keys/nope", nil, admin, ""); r.Code != http.StatusNotFound {
		t.Fatalf("unknown key: %d %s", r.Code, r.Body.String())
	}
	createKey(t, h, admin, "ci", "read")
	keys, err := srv.Store.ListAPIKeys(context.Background())
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys: %v %v", keys, err)
	}
	raw, err := store.OpenRawForTest(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER stop BEFORE DELETE ON api_keys BEGIN SELECT RAISE(ABORT, 'disk trouble'); END`); err != nil {
		t.Fatal(err)
	}
	if r := doJSON(h, http.MethodDelete, "/api/v1/keys/"+keys[0].ID, nil, admin, ""); r.Code != http.StatusInternalServerError {
		t.Fatalf("a key that is still valid was reported as %d %s", r.Code, r.Body.String())
	}
}
