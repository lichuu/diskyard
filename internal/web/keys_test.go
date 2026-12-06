package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
)

func bearer(key string) []string { return []string{"Authorization", "Bearer " + key} }

// newKey makes a key directly through the app, as "diskyard key add" does.
func (f *fixture) newKey(t *testing.T, name, role string) string {
	t.Helper()
	key, _, err := f.srv.App.CreateKey(app.WithActor(context.Background(), app.Actor{Name: "test", Via: "cli"}), name, role)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestBearerKeyOnTheAPI(t *testing.T) {
	f := newFixture(t, true)
	viewer := f.newKey(t, "reader", app.KeyRoleViewer)
	admin := f.newKey(t, "robot", app.KeyRoleAdmin)

	if w := f.do("GET", "/api/state", "", "", bearer(viewer)...); w.Code != 200 {
		t.Fatalf("viewer key reads: %d %s", w.Code, w.Body)
	}
	w := f.do("POST", "/api/apply", `{"revision":0}`, "", bearer(viewer)...)
	wantError(t, w, http.StatusForbidden, "forbidden")
	if !strings.Contains(w.Body.String(), "This key can look but not change anything.") {
		t.Fatalf("%s", w.Body)
	}
	if w := f.do("POST", "/api/preview", `{"share":{"name":"x","path":"/nowhere","smb":{"enabled":false},"nfs":{"enabled":false}},"original":""}`, "", bearer(viewer)...); w.Code == http.StatusForbidden {
		t.Fatal("a viewer key may preview")
	}
	if w := f.do("POST", "/api/apply", `{"revision":0}`, "", bearer(admin)...); w.Code != 200 {
		t.Fatalf("admin key applies: %d %s", w.Code, w.Body)
	}
	// The scheme is case-insensitive.
	if w := f.do("GET", "/api/state", "", "", "Authorization", "bearer "+viewer); w.Code != 200 {
		t.Fatalf("lower-case scheme: %d", w.Code)
	}
	// The cross-origin check is for cookies; a bearer key is not sent by a
	// browser on its own.
	if w := f.do("POST", "/api/apply", `{"revision":0}`, "", append(bearer(admin), "Origin", "https://elsewhere.example.com", "Sec-Fetch-Site", "cross-site")...); w.Code != 200 {
		t.Fatalf("cross-origin with a key: %d %s", w.Code, w.Body)
	}
	// A key ends no session.
	if w := f.do("POST", "/api/logout", "", "", bearer(admin)...); w.Code != http.StatusNoContent {
		t.Fatalf("logout with a key: %d", w.Code)
	}

	var sess map[string]any
	decodeBody(t, f.do("GET", "/api/session", "", "", bearer(viewer)...), &sess)
	if sess["authenticated"] != true || sess["role"] != RoleViewer || sess["features"].(map[string]any)["keys"] != true {
		t.Fatalf("session with a viewer key: %v", sess)
	}
	decodeBody(t, f.do("GET", "/api/session", "", "", bearer(admin)...), &sess)
	if sess["role"] != RoleAdmin {
		t.Fatalf("session with an admin key: %v", sess)
	}

	cookie := f.login(t)
	var got []string
	for _, e := range auditOf(t, f, cookie) {
		if strings.HasPrefix(e.Actor, "key:") {
			got = append(got, e.Actor+" "+e.Via+" "+e.Action+" "+e.Outcome)
		}
	}
	want := "key:robot api apply ok,key:robot api apply ok,key:reader api request forbidden"
	if strings.Join(got, ",") != want {
		t.Fatalf("audit %q, want %q", strings.Join(got, ","), want)
	}
}

// A bearer header is the whole of a request's credentials: one that matches
// no key is refused even with a good session cookie beside it.
func TestBearerNeverFallsBackToTheCookie(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	for _, h := range [][]string{bearer("dy_nope"), {"Authorization", "Bearer"}, {"Authorization", "Bearer   "}} {
		f.now = f.now.Add(2 * time.Minute) // past the lockout for bad keys
		wantError(t, f.do("GET", "/api/state", "", cookie, h...), http.StatusUnauthorized, "unauthorized")
		wantError(t, f.do("GET", "/api/session", "", cookie, h...), http.StatusUnauthorized, "unauthorized")
		// Skipping the cross-origin check for bearer requests lets nothing
		// through on the cookie.
		w := f.do("POST", "/api/apply", `{"revision":0}`, cookie, append(h, "Origin", "https://elsewhere.example.com", "Sec-Fetch-Site", "cross-site")...)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("cross-origin with a bad key and a cookie: %d", w.Code)
		}
	}
	if w := f.do("GET", "/api/state", "", "", bearer("dy_nope")...); w.Header().Get("WWW-Authenticate") == "" {
		t.Error("no WWW-Authenticate on a refused key")
	}
	// Another scheme, such as a reverse proxy's Basic sign-in, is not a key.
	if w := f.do("GET", "/api/state", "", cookie, "Authorization", "Basic dXNlcjpwYXNz"); w.Code != 200 {
		t.Fatalf("Basic beside the cookie: %d", w.Code)
	}
	// And the cookie still needs the cross-origin check without a key.
	wantError(t, f.do("POST", "/api/apply", `{"revision":0}`, cookie, "Origin", "https://elsewhere.example.com", "Sec-Fetch-Site", "cross-site"), http.StatusForbidden, "forbidden")
}

func TestKeyRoutes(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)

	w := f.do("POST", "/api/keys", `{"name":"assistant","role":"viewer"}`, cookie)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var created struct {
		Key   string         `json:"key"`
		Entry map[string]any `json:"entry"`
	}
	decodeBody(t, w, &created)
	if !strings.HasPrefix(created.Key, "dy_") || created.Entry["name"] != "assistant" || created.Entry["role"] != "viewer" ||
		created.Entry["lastUsedAt"] != nil || !strings.HasPrefix(created.Key, created.Entry["prefix"].(string)) {
		t.Fatalf("created %+v", created)
	}
	id := created.Entry["id"].(string)
	keys := func() []map[string]any {
		t.Helper()
		var body struct{ Keys []map[string]any }
		w := f.do("GET", "/api/keys", "", cookie)
		decodeBody(t, w, &body)
		if w.Code != 200 || strings.Contains(w.Body.String(), "hash") || strings.Contains(w.Body.String(), created.Key) {
			t.Fatalf("list: %d %s", w.Code, w.Body)
		}
		return body.Keys
	}
	list := keys()
	if len(list) != 1 {
		t.Fatalf("list %v", list)
	}
	var fields []string
	for k := range list[0] {
		fields = append(fields, k)
	}
	if len(fields) != 6 || list[0]["lastUsedAt"] != nil {
		t.Fatalf("fields %v", list[0])
	}
	if _, ok := list[0]["lastUsedAt"]; !ok {
		t.Fatal("lastUsedAt is missing instead of null")
	}

	// Using the key records when.
	f.do("GET", "/api/state", "", "", bearer(created.Key)...)
	if used, _ := keys()[0]["lastUsedAt"].(string); used != f.now.Format(time.RFC3339) {
		t.Fatalf("lastUsedAt %q", used)
	}

	wantError(t, f.do("POST", "/api/keys", `{"name":"assistant","role":"admin"}`, cookie), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("POST", "/api/keys", `{"name":"x","role":"viewer","key":"dy_mine"}`, cookie), http.StatusUnprocessableEntity, "invalid")

	// No key may manage keys, whatever its role; nor may a viewer session.
	admin := f.newKey(t, "robot", app.KeyRoleAdmin)
	viewerSession, err := f.srv.newSession("sub:v", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ method, path, body string }{
		{"GET", "/api/keys", ""},
		{"POST", "/api/keys", `{"name":"minted","role":"admin"}`},
		{"DELETE", "/api/keys/" + id, ""},
	} {
		for who, h := range map[string][]string{"admin key": bearer(admin), "viewer key": bearer(created.Key)} {
			if w := f.do(r.method, r.path, r.body, "", h...); w.Code != http.StatusForbidden {
				t.Errorf("%s %s with an %s: %d", r.method, r.path, who, w.Code)
			}
		}
		// Not even with an admin cookie beside the key.
		if w := f.do(r.method, r.path, r.body, cookie, bearer(admin)...); w.Code != http.StatusForbidden {
			t.Errorf("%s %s with a key and a cookie: %d", r.method, r.path, w.Code)
		}
		wantError(t, f.do(r.method, r.path, r.body, viewerSession), http.StatusForbidden, "forbidden")
	}
	if len(keys()) != 2 {
		t.Fatal("a refused request changed the keys")
	}

	if w := f.do("DELETE", "/api/keys/"+id, "", cookie); w.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("DELETE", "/api/keys/"+id, "", cookie), http.StatusNotFound, "not_found")
	wantError(t, f.do("GET", "/api/state", "", "", bearer(created.Key)...), http.StatusUnauthorized, "unauthorized")

	var got []string
	for _, e := range auditOf(t, f, cookie) {
		if strings.HasPrefix(e.Action, "key.") {
			got = append(got, e.Action+" "+e.Target+" "+e.Outcome+" "+e.Via)
		}
	}
	want := []string{
		"key.failed  unauthorized api",
		"key.revoke " + id + " not_found web",
		"key.revoke assistant (viewer) ok web",
		"key.create robot (admin) ok cli",
		"key.create assistant (admin) invalid web",
		"key.create assistant (viewer) ok web",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("audit:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestBadKeysThrottled(t *testing.T) {
	f := newFixture(t, true)
	good := f.newKey(t, "good", app.KeyRoleViewer)
	for i := 0; i < maxFailures; i++ {
		wantError(t, f.do("GET", "/api/state", "", "", bearer("dy_guess")...), http.StatusUnauthorized, "unauthorized")
	}
	w := f.do("GET", "/api/state", "", "", bearer("dy_guess")...)
	wantError(t, w, http.StatusTooManyRequests, "rate_limited")
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	// A key that works is not locked out, and nor is the password.
	if w := f.do("GET", "/api/state", "", "", bearer(good)...); w.Code != 200 {
		t.Fatalf("good key during the lockout: %d", w.Code)
	}
	cookie := f.login(t)
	for i := 0; i < 20; i++ {
		f.now = f.now.Add(time.Second)
		f.do("GET", "/api/state", "", "", bearer("dy_guess")...)
	}
	f.now = f.now.Add(time.Minute)
	wantError(t, f.do("GET", "/api/state", "", "", bearer("dy_guess")...), http.StatusUnauthorized, "unauthorized")

	var got []string
	for _, e := range auditOf(t, f, cookie) {
		if e.Action == "key.failed" {
			got = append(got, e.Target+"/"+e.Outcome+"/"+e.Actor)
		}
	}
	// Newest first: the one let through after the lockout, the summary of
	// the refusals, the first refusal, the five failures.
	want := "/unauthorized/unknown key,20 attempts/rate_limited/unknown key,/rate_limited/unknown key," +
		strings.Repeat("/unauthorized/unknown key,", maxFailures)
	if strings.Join(got, ",")+"," != want {
		t.Fatalf("audit %q\nwant %q", strings.Join(got, ",")+",", want)
	}
	if strings.Contains(f.logs.String(), "dy_guess") || strings.Contains(f.logs.String(), good) {
		t.Fatal("a key reached the log")
	}
}

func TestKeysOffInDemo(t *testing.T) {
	f := newFixture(t, false)
	key := f.newKey(t, "k", app.KeyRoleAdmin)
	f.srv.Demo = true
	f.h = f.srv.Handler()
	cookie := f.login(t)
	for _, r := range []struct{ method, path, body string }{
		{"GET", "/api/keys", ""}, {"POST", "/api/keys", `{"name":"x","role":"viewer"}`}, {"DELETE", "/api/keys/abcdefgh", ""},
	} {
		wantError(t, f.do(r.method, r.path, r.body, cookie), http.StatusForbidden, "forbidden")
	}
	wantError(t, f.do("GET", "/api/state", "", "", bearer(key)...), http.StatusUnauthorized, "unauthorized")
	wantError(t, f.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "", bearer(key)...), http.StatusNotFound, "not_found")
	if keys, _ := f.srv.App.Keys(); len(keys) != 1 {
		t.Fatalf("keys %v", keys)
	}
}

// --- MCP over HTTP ---

type rpcReply struct {
	ID     any            `json:"id"`
	Result map[string]any `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (f *fixture) rpc(t *testing.T, key, body string, headers ...string) (*httptest.ResponseRecorder, rpcReply) {
	t.Helper()
	w := f.do("POST", "/mcp", body, "", append(bearer(key), headers...)...)
	var r rpcReply
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
			t.Fatalf("reply %q: %v", w.Body, err)
		}
	}
	return w, r
}

func toolNames(t *testing.T, f *fixture, key string) string {
	t.Helper()
	w, r := f.rpc(t, key, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if w.Code != 200 || r.Error != nil || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("tools/list: %d %s", w.Code, w.Body)
	}
	return w.Body.String()
}

func TestMCPOverHTTP(t *testing.T) {
	f := newFixture(t, true)
	viewer := f.newKey(t, "reader", app.KeyRoleViewer)
	admin := f.newKey(t, "assistant", app.KeyRoleAdmin)
	cookie := f.login(t)
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	// A key, never the cookie.
	w := f.do("POST", "/mcp", ping, cookie)
	wantError(t, w, http.StatusUnauthorized, "unauthorized")
	if w.Header().Get("WWW-Authenticate") == "" {
		t.Error("no WWW-Authenticate")
	}
	wantError(t, f.do("POST", "/mcp", ping, cookie, bearer("dy_nope")...), http.StatusUnauthorized, "unauthorized")
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		w := f.do(m, "/mcp", "", "", bearer(viewer)...)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
			t.Errorf("%s /mcp: %d", m, w.Code)
		}
	}

	// DNS rebinding: an Origin that is not this host is refused, key or not.
	for _, o := range []string{"https://evil.example.com", "null", "http://example.com:8480"} {
		wantError(t, f.do("POST", "/mcp", ping, "", append(bearer(admin), "Origin", o)...), http.StatusForbidden, "forbidden")
	}
	if w, r := f.rpc(t, viewer, ping, "Origin", "http://example.com"); w.Code != 200 || r.Error != nil {
		t.Fatalf("same-origin ping: %d %s", w.Code, w.Body)
	}

	w, r := f.rpc(t, viewer, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if w.Code != 200 || r.Result["protocolVersion"] != "2025-03-26" || !strings.Contains(r.Result["instructions"].(string), "viewer key") {
		t.Fatalf("initialize: %d %s", w.Code, w.Body)
	}
	if w, _ := f.rpc(t, viewer, ping, "MCP-Protocol-Version", "2025-06-18"); w.Code != 200 {
		t.Fatalf("a supported version header: %d", w.Code)
	}
	if w, r := f.rpc(t, viewer, ping, "MCP-Protocol-Version", "1999-01-01"); w.Code != http.StatusBadRequest || r.Error == nil {
		t.Fatalf("an unsupported version header: %d %s", w.Code, w.Body)
	}

	// A notification or a response is accepted with no body.
	for _, msg := range []string{`{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","id":7,"result":{}}`} {
		if w, _ := f.rpc(t, viewer, msg); w.Code != http.StatusAccepted || w.Body.Len() != 0 {
			t.Errorf("%s: %d %q", msg, w.Code, w.Body)
		}
	}
	if w, r := f.rpc(t, viewer, `{"jsonrpc":`); w.Code != http.StatusBadRequest || r.Error == nil || r.Error.Code != -32700 {
		t.Fatalf("bad JSON: %d %s", w.Code, w.Body)
	}
	if w, r := f.rpc(t, viewer, `{"jsonrpc":"2.0","id":3,"method":"nope"}`); w.Code != 200 || r.Error == nil || r.Error.Code != -32601 || r.ID != float64(3) {
		t.Fatalf("unknown method: %d %s", w.Code, w.Body)
	}
	if w, _ := f.rpc(t, viewer, `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"`+strings.Repeat("x", 1<<20)+`"}}`); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large: %d", w.Code)
	}

	// Changing tools need an admin key and mcp_allow_changes.
	share := `{"name":"media","path":"` + filepath.Join(f.dir, "mnt", "media") + `","comment":"","smb":{"enabled":true,"browseable":true,"access":"public","users":{}},"nfs":{"enabled":false,"clients":[]}}`
	create := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"create_share","arguments":{"revision":0,"share":` + share + `}}}`
	for _, tt := range []struct {
		name  string
		key   string
		allow bool
		hint  string
	}{
		{"viewer key", viewer, false, "viewer key"},
		{"viewer key, changes allowed", viewer, true, "viewer key"},
		{"admin key, changes off", admin, false, "mcp_allow_changes"},
	} {
		f.srv.App.Sys.Cfg.MCPAllowChanges = tt.allow
		names := toolNames(t, f, tt.key)
		if !strings.Contains(names, `"name":"get_status"`) || strings.Contains(names, `"name":"create_share"`) {
			t.Errorf("%s: tools %s", tt.name, names)
		}
		_, r := f.rpc(t, tt.key, create)
		if r.Error == nil || r.Error.Code != -32602 || !strings.Contains(r.Error.Message, tt.hint) {
			t.Errorf("%s: create_share %+v", tt.name, r)
		}
	}
	f.srv.App.Sys.Cfg.MCPAllowChanges = true
	if names := toolNames(t, f, admin); !strings.Contains(names, `"name":"create_share"`) {
		t.Fatalf("admin key, changes allowed: %s", names)
	}
	// No tool, even with every change allowed, touches a key or a password.
	var list struct {
		Result struct{ Tools []struct{ Name string } }
	}
	if err := json.Unmarshal([]byte(toolNames(t, f, admin)), &list); err != nil || len(list.Result.Tools) == 0 {
		t.Fatalf("tools: %v", err)
	}
	for _, tool := range list.Result.Tools {
		if strings.Contains(tool.Name, "key") || strings.Contains(tool.Name, "password") || strings.Contains(tool.Name, "user") && tool.Name != "list_users" {
			t.Errorf("tool %s", tool.Name)
		}
	}
	w, r = f.rpc(t, admin, create)
	if w.Code != 200 || r.Error != nil || r.Result["isError"] != false {
		t.Fatalf("create_share: %d %s", w.Code, w.Body)
	}

	var got []string
	for _, e := range auditOf(t, f, cookie) {
		if e.Action == "share.create" {
			got = append(got, e.Actor+" "+e.Via+" "+e.Outcome)
		}
	}
	if strings.Join(got, ",") != "key:assistant mcp ok" {
		t.Fatalf("audit %q", got)
	}
}
