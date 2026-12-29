package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// leaving is the context of a request whose browser is closed as soon as gone
// says so.
type leaving struct {
	context.Context
	gone func() bool
	once sync.Once
	done chan struct{}
}

func (l *leaving) Done() <-chan struct{} {
	if l.gone() {
		l.once.Do(func() { close(l.done) })
	}
	return l.done
}

func (l *leaving) Err() error {
	select {
	case <-l.done:
		return context.Canceled
	default:
		return nil
	}
}

// New single sign-on rules and a lower role must reach what people hold under
// the old ones, also when the browser is closed right after they were saved.
func TestNewRulesReachEveryoneWhenTheBrowserIsClosed(t *testing.T) {
	const person = "a@example.com"
	ctx := t.Context()
	oidc := func(group string) *domain.OIDCConfig {
		return &domain.OIDCConfig{Enabled: true, Issuer: "https://idp.example.com", ClientID: "diskyard",
			RedirectURL: "https://nas.example.com/api/v1/auth/oidc/callback", AdminGroups: []string{group}}
	}
	for _, tc := range []struct {
		name, actor, saved, method, path string
		body                             func(*store.Store) any
	}{
		{"settings", person, `SELECT count(*) FROM config WHERE key='system' AND json_extract(value_json,'$.oidc.adminGroups[0]')='new'`,
			http.MethodPut, "/api/v1/config", func(st *store.Store) any {
				cfg, _ := st.GetConfig(ctx)
				cfg.OIDC = oidc("new")
				return map[string]any{"config": cfg}
			}},
		{"import", person, `SELECT count(*) FROM config WHERE key='system' AND json_extract(value_json,'$.oidc.adminGroups[0]')='new'`,
			http.MethodPost, "/api/v1/config/import", func(st *store.Store) any {
				b, _ := st.ExportConfigBundle(ctx)
				b.Config.OIDC = oidc("new")
				return b
			}},
		{"role", "bea", `SELECT count(*) FROM accounts WHERE name='bea' AND role='viewer'`,
			http.MethodPut, "/api/v1/accounts/bea", func(*store.Store) any { return map[string]string{"role": "viewer"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			srv, _ := newTestServerIn(t, dir, false)
			admin := setupAdmin(t, srv)
			cfg, err := srv.Store.GetConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cfg.OIDC = oidc("old")
			if err := srv.Store.SaveConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := srv.Auth.CreateAccount(ctx, "bea", "admin", "a long password"); err != nil {
				t.Fatal(err)
			}
			session, err := srv.Auth.IssueSession(ctx, person, "admin", "oidc")
			if err != nil {
				t.Fatal(err)
			}
			assistant, _, err := srv.Auth.ConnectAssistant(ctx, "c", "App", tc.actor, []string{"admin"})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(tc.body(srv.Store))
			if err != nil {
				t.Fatal(err)
			}

			look, err := store.OpenRawForTest(filepath.Join(dir, "db.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer look.Close()
			left := &leaving{Context: ctx, done: make(chan struct{}), gone: func() bool {
				var n int
				return look.QueryRow(tc.saved).Scan(&n) == nil && n > 0
			}}
			req := httptest.NewRequestWithContext(left, tc.method, tc.path, bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(admin)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if !left.gone() {
				t.Fatalf("not saved: %d %s", rec.Code, rec.Body)
			}
			if _, err := srv.Auth.AuthenticateBearer(ctx, assistant.AccessToken); err == nil {
				t.Error("the assistant kept its access")
			}
			if tc.actor == person {
				if _, err := srv.Auth.AuthenticateCookie(ctx, session); err == nil {
					t.Error("the session is still good")
				}
			}
		})
	}
}

// Only the server's start decides whether a file manages the settings: saved
// from the page, it would lock the page for good.
func TestSettingsCannotLockThePage(t *testing.T) {
	srv, _ := newTestServer(t, false)
	admin := setupAdmin(t, srv)
	cfg, err := srv.Store.GetConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Declarative = true
	for range 2 {
		if rec := doJSON(srv.Handler(), http.MethodPut, "/api/v1/config", map[string]any{"config": cfg}, admin, ""); rec.Code != http.StatusOK {
			t.Fatalf("save settings: %d %s", rec.Code, rec.Body)
		}
	}
}

// What was changed is in the audit log, also when the schedules cannot be
// refreshed afterwards. A share managed by a file is a conflict for a restore
// as it is for every other change.
func TestSharesDeletedAndRestoredBesideDamagedSchedules(t *testing.T) {
	ctx := t.Context()
	srv, _ := newTestServer(t, false)
	admin := setupAdmin(t, srv)
	h := srv.Handler()
	rec := doJSON(h, http.MethodPost, "/api/v1/shares", domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}, admin, "")
	var made struct{ Share domain.Share }
	if err := json.Unmarshal(rec.Body.Bytes(), &made); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	for _, id := range []string{"bad", "worse"} {
		if err := srv.Store.UpsertJob(ctx, domain.Job{ID: id, Name: id, Kind: "recycle.prune", Schedule: "never", Enabled: true, Spec: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		method, path string
		body         any
		action       string
		target       string
	}{
		{http.MethodDelete, "/api/v1/shares/media?revision=" + jsonInt(made.Share.Revision) + "&id=" + made.Share.ID, nil, "share.delete", "media"},
		{http.MethodPost, "/api/v1/jobs", map[string]any{"name": "tidy", "kind": "recycle.prune", "schedule": "17 3 * * *", "enabled": true, "spec": map[string]any{"shareName": "docs", "olderThanDays": 3}}, "job.create", "tidy"},
		{http.MethodDelete, "/api/v1/jobs/bad", nil, "job.delete", "bad"},
	} {
		rec = doJSON(h, tc.method, tc.path, tc.body, admin, "")
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "schedules could not be refreshed") {
			t.Fatalf("%s: %d %s", tc.action, rec.Code, rec.Body)
		}
		log, err := srv.Store.ListAudit(ctx, 10)
		if err != nil || !slices.ContainsFunc(log, func(e domain.AuditEntry) bool { return e.Action == tc.action && e.Target == tc.target }) {
			t.Errorf("%s is not in the audit log: %v %+v", tc.action, err, log)
		}
	}

	history, err := srv.Store.ListShareHistory(ctx, "media", 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Store.SetDeclarativeLock(ctx, &store.DeclarativeLock{Source: "/etc/diskyard/diskyard.json", Shares: []string{"media"}}); err != nil {
		t.Fatal(err)
	}
	rec = doJSON(h, http.MethodPost, "/api/v1/shares/media/history/"+jsonInt(history[0].ID)+"/rollback", nil, admin, "")
	if rec.Code != http.StatusConflict {
		t.Errorf("restore a share managed by a file: %d %s", rec.Code, rec.Body)
	}
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
