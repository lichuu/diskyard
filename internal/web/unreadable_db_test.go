package web_test

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/store"
)

// A database that cannot be read is reported as such. It does not make the
// signed-in admin nobody, the server a new one, or a kept log a missing one.
func TestUnreadableDatabaseIsNotAMissingAccount(t *testing.T) {
	dir := t.TempDir()
	srv, _ := newTestServerIn(t, dir, false)
	h := srv.Handler()
	setup := setupBody(t, srv)
	cookie := setupAdmin(t, srv)
	_, key, err := srv.Auth.CreateAPIKey(context.Background(), "monitor", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenRawForTest(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := srv.Store.SetUserLink(t.Context(), "alice", "alice@example.com"); err != nil {
		t.Fatal(err)
	}

	login := map[string]string{"password": "admin-password-123"}
	own := map[string]string{"currentPassword": "admin-password-123", "password": "another-password-1"}
	type call struct {
		method, path string
		body         any
		cookie       *http.Cookie
		bearer       string
		want         int
		text         string
	}
	unchecked := "could not check your sign-in"
	for _, tc := range []struct {
		name, breakIt, mend string
		calls               []call
	}{
		{"accounts", `ALTER TABLE accounts RENAME TO away`, `ALTER TABLE away RENAME TO accounts`, []call{
			{"GET", "/api/v1/session", nil, cookie, "", 500, unchecked},
			{"GET", "/api/v1/session", nil, nil, "", 200, `"setupRequired":false`},
			{"GET", "/api/v1/shares", nil, cookie, "", 500, unchecked},
			{"GET", "/api/v1/shares", nil, nil, "", 401, ""},
			{"GET", "/api/v1/events", nil, cookie, "", 500, unchecked},
			{"GET", "/oauth/authorize", nil, cookie, "", 500, unchecked},
			{"POST", "/api/v1/auth/login", login, nil, "", 500, unchecked},
			{"POST", "/api/v1/auth/setup", setup, nil, "", 500, unchecked},
			{"GET", "/", nil, cookie, "", 200, ""},
			{"GET", "/api/health", nil, nil, "", 200, `"live":true`},
		}},
		{"sessions", `ALTER TABLE sessions RENAME TO away`, `ALTER TABLE away RENAME TO sessions`, []call{
			{"GET", "/api/v1/session", nil, cookie, "", 500, unchecked},
			{"POST", "/api/v1/auth/login", login, nil, "", 500, unchecked},
			{"POST", "/api/v1/auth/login", map[string]string{"password": "wrong"}, nil, "", 401, "invalid name or password"},
			{"POST", "/api/v1/auth/logout", nil, cookie, "", 200, ""},
			{"GET", "/api/v1/shares", nil, nil, key, 200, ""},
		}},
		{"API keys", `ALTER TABLE api_keys RENAME TO away`, `ALTER TABLE away RENAME TO api_keys`, []call{
			{"GET", "/api/v1/shares", nil, nil, key, 500, unchecked},
			{"GET", "/api/health?strict=1", nil, nil, key, 500, unchecked},
			{"GET", "/metrics", nil, nil, key, 500, unchecked},
			{"POST", "/mcp", map[string]any{}, nil, key, 500, unchecked},
			{"GET", "/api/v1/session", nil, cookie, "", 200, `"authenticated":true`},
		}},
		{"job runs", `ALTER TABLE job_runs RENAME TO away`, `ALTER TABLE away RENAME TO job_runs`, []call{
			{"GET", "/api/v1/jobs/runs/x/log", nil, cookie, "", 500, ""},
		}},
		{"jobs", `ALTER TABLE jobs RENAME TO away`, `ALTER TABLE away RENAME TO jobs`, []call{
			{"GET", "/api/v1/status", nil, cookie, "", 500, "jobs"},
		}},
		{"runs", `ALTER TABLE job_runs RENAME TO away`, `ALTER TABLE away RENAME TO job_runs`, []call{
			{"GET", "/api/v1/jobs", nil, cookie, "", 500, "job_runs"},
		}},
		{"settings", `UPDATE config SET value_json = '{' || value_json; INSERT INTO config(key, value_json, updated_at) VALUES('alert_settings', '{', ''), ('system', '{', '') ON CONFLICT DO NOTHING`,
			`UPDATE config SET value_json = substr(value_json, 2) WHERE value_json != '{'; DELETE FROM config WHERE value_json = '{'`, []call{
				{"GET", "/api/v1/alerts", nil, cookie, "", 500, "decode alert settings"},
				{"GET", "/api/v1/folders", nil, cookie, "", 500, "decode system config"},
				{"POST", "/api/v1/folders", map[string]string{"path": "/srv/nas/new"}, cookie, "", 500, "decode system config"},
				{"GET", "/api/v1/folders/perms?path=/srv/nas", nil, cookie, "", 500, "decode system config"},
				{"PUT", "/api/v1/folders/perms", map[string]any{"path": "/srv/nas", "recursive": false, "dryRun": true}, cookie, "", 500, "decode system config"},
				{"GET", "/api/v1/shares/import/preview", nil, cookie, "", 500, "decode system config"},
				{"POST", "/api/v1/config/import", map[string]any{}, cookie, "", 500, "decode system config"},
				{"POST", "/api/v1/shares/x/history/1/rollback", nil, cookie, "", 500, "decode system config"},
			}},
		{"shares", `ALTER TABLE shares RENAME TO away`, `ALTER TABLE away RENAME TO shares`, []call{
			{"DELETE", "/api/v1/users/alice", nil, cookie, "", 500, "shares"},
			{"GET", "/api/v1/shares/import/preview", nil, cookie, "", 500, "shares"},
			{"GET", "/api/v1/users", nil, cookie, "", 200, `"alice"`},
		}},
		{"links", `ALTER TABLE user_links RENAME TO away`, `ALTER TABLE away RENAME TO user_links`, []call{
			{"DELETE", "/api/v1/users/alice", nil, cookie, "", 500, "user_links"},
			{"GET", "/api/v1/users", nil, cookie, "", 500, "user_links"},
		}},
		{"writing links", `CREATE TRIGGER full_disk BEFORE DELETE ON user_links BEGIN SELECT RAISE(ABORT, 'no space'); END`, `DROP TRIGGER full_disk`, []call{
			{"DELETE", "/api/v1/users/alice", nil, cookie, "", 500, "no space"},
			{"GET", "/api/v1/users", nil, cookie, "", 200, `"linkedEmail":"alice@example.com"`},
		}},
		{"writing accounts", `CREATE TRIGGER full_disk BEFORE UPDATE ON accounts BEGIN SELECT RAISE(ABORT, 'no space'); END;
			CREATE TRIGGER full_disk2 BEFORE DELETE ON accounts BEGIN SELECT RAISE(ABORT, 'no space'); END;
			CREATE TRIGGER full_disk3 BEFORE INSERT ON accounts BEGIN SELECT RAISE(ABORT, 'no space'); END`,
			`DROP TRIGGER full_disk; DROP TRIGGER full_disk2; DROP TRIGGER full_disk3`, []call{
				{"POST", "/api/v1/accounts", map[string]string{"name": "eve", "role": "viewer", "password": "eve-password-1"}, cookie, "", 500, "no space"},
				{"PUT", "/api/v1/accounts/bob", map[string]string{"role": "admin"}, cookie, "", 500, "no space"},
				{"PUT", "/api/v1/accounts/bob/password", login, cookie, "", 500, "no space"},
				{"DELETE", "/api/v1/accounts/bob", nil, cookie, "", 500, "no space"},
				{"PUT", "/api/v1/me/password", own, cookie, "", 500, "no space"},
			}},
		{"nothing", `SELECT 1`, `SELECT 1`, []call{
			{"GET", "/api/v1/session", nil, cookie, "", 200, `"authenticated":true`},
			{"GET", "/api/v1/jobs/runs/x/log", nil, cookie, "", 404, "run not found"},
			{"GET", "/api/v1/status", nil, cookie, "", 200, ""},
			{"GET", "/api/v1/jobs", nil, cookie, "", 200, ""},
			{"GET", "/api/v1/alerts", nil, cookie, "", 200, ""},
			{"GET", "/api/v1/folders", nil, cookie, "", 200, ""},
			{"DELETE", "/api/v1/users/nobody", nil, cookie, "", 400, "not found"},
			{"DELETE", "/api/v1/users/alice", nil, cookie, "", 200, ""},
			{"POST", "/api/v1/accounts", map[string]string{"name": "Not A Name", "role": "viewer", "password": "eve-password-1"}, cookie, "", 400, "account name must be"},
			{"POST", "/api/v1/accounts", map[string]string{"name": "bob", "role": "viewer", "password": "bob-password-1"}, cookie, "", 409, "already exists"},
			{"PUT", "/api/v1/accounts/nobody", map[string]string{"role": "admin"}, cookie, "", 404, "account not found"},
			{"PUT", "/api/v1/accounts/bob/password", map[string]string{"password": strings.Repeat("é", 200)}, cookie, "", 400, "8-256 bytes"},
			{"PUT", "/api/v1/me/password", map[string]string{"currentPassword": "wrong", "password": "another-password-1"}, cookie, "", 400, "current password is wrong"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "writing accounts" {
				if _, err := srv.Auth.CreateAccount(t.Context(), "bob", "viewer", "bob-password-1"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(tc.breakIt); err != nil {
				t.Fatal(err)
			}
			for _, c := range tc.calls {
				rec := doJSON(h, c.method, c.path, c.body, c.cookie, c.bearer)
				if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.text) {
					t.Errorf("%s %s: %d %.200s, want %d with %q", c.method, c.path, rec.Code, rec.Body.String(), c.want, c.text)
				}
			}
			if _, err := db.Exec(tc.mend); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Before the first admin exists, sign-in says so and a used-up or unknown
// code is refused; neither is a server fault.
func TestFreshServerAsksForItsSetup(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	if rec := doJSON(h, "GET", "/api/v1/session", nil, nil, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"setupRequired":true`) {
		t.Errorf("session: %d %s", rec.Code, rec.Body)
	}
	if rec := doJSON(h, "POST", "/api/v1/auth/login", map[string]string{"password": "whatever-1"}, nil, ""); rec.Code != 401 || !strings.Contains(rec.Body.String(), "no admin account exists yet") {
		t.Errorf("sign-in: %d %s", rec.Code, rec.Body)
	}
	if rec := doJSON(h, "POST", "/api/v1/auth/setup", map[string]string{"setupCode": "AAAA", "password": "whatever-1"}, nil, ""); rec.Code != 403 {
		t.Errorf("setup without a code: %d %s", rec.Code, rec.Body)
	}
	body := setupBody(t, srv)
	body["name"] = "Not A Name"
	if rec := doJSON(h, "POST", "/api/v1/auth/setup", body, nil, ""); rec.Code != 400 {
		t.Errorf("setup with a bad name: %d %s", rec.Code, rec.Body)
	}
}
