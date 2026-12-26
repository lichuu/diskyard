package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

// heldHost keeps the first save of the shares under way until it is released:
// the host has its new configuration, the database not yet.
type heldHost struct {
	driver.Host
	once             sync.Once
	entered, release chan struct{}
}

func (h *heldHost) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	res, err := h.Host.ApplyShares(ctx, cfg, shares)
	h.once.Do(func() {
		close(h.entered)
		<-h.release
	})
	return res, err
}

func TestConsoleWorksWhileSharesAreSaved(t *testing.T) {
	srv, st, mock, _, cookie := newRecoveryTestServer(t)
	h := srv.Handler()
	ctx := t.Context()
	host := &heldHost{Host: mock, entered: make(chan struct{}), release: make(chan struct{})}
	srv.Host = web.JudgeStorage(host, st)
	if _, err := st.UpsertShareDirect(ctx, domain.Share{Name: "before", Path: "/srv/documents",
		SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}); err != nil {
		t.Fatal(err)
	}
	spec, err := srv.OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	paths := []string{"/", "/metrics", "/api/health?strict=1", "/api/v1/shares/before/history", "/api/v1/shares/before/snapshots"}
	for p, ops := range doc.Paths {
		if ops["get"] != nil && !strings.Contains(p, "{") {
			paths = append(paths, p)
		}
	}
	// These compare the database with the host, may write, or read a stored
	// password: they keep their place in the queue.
	waits := map[string]bool{
		"/api/v1/status":                true,
		"/api/v1/shares/import/preview": true,
		"/api/v1/config/export":         true, // goes into the audit log
		"/api/v1/oauth/apps":            true, // drops the expired ones
		"/api/v1/push/vapid-public-key": true, // makes the key on first use
		"/api/v1/backups/snapshots":     true,
	}

	saved := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		saved <- doJSON(h, "POST", "/api/v1/shares", domain.Share{Name: "after", Path: "/srv/media",
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}, cookie, "")
	}()
	<-host.entered
	for _, p := range paths {
		if waits[p] {
			continue
		}
		soon, cancel := context.WithTimeout(ctx, 3*time.Second)
		rec := sendJSON(soon, h, "GET", p, nil, cookie, "")
		if soon.Err() != nil || rec.Code == http.StatusUnauthorized {
			t.Errorf("GET %s during a save: %d, %v", p, rec.Code, soon.Err())
		}
		cancel()
		if strings.HasPrefix(p, "/api/v1/shares") && strings.Contains(rec.Body.String(), "/srv/media") {
			t.Errorf("GET %s shows a share that is not saved yet: %s", p, rec.Body.String())
		}
	}

	// Half-way through, the host's files do not match the database. Nobody may
	// be told that the two are out of step.
	status := make(chan string, 1)
	go func() { status <- doJSON(h, "GET", "/api/v1/status", nil, cookie, "").Body.String() }()

	// A request that changes something has its session checked in its turn, so
	// a sign-out waiting before it still counts.
	refused := make(chan int, 1)
	go func() {
		refused <- doJSON(h, "PUT", "/api/v1/me/dismissed-notices", map[string]any{"dismissed": []any{}},
			&http.Cookie{Name: cookie.Name, Value: "unknown"}, "").Code
	}()
	select {
	case code := <-refused:
		t.Errorf("a change was answered during the save: %d", code)
		refused <- code
	case <-time.After(200 * time.Millisecond):
	}

	close(host.release)
	if rec := <-saved; rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	if body := <-status; !strings.Contains(body, `"inSync":true`) || !strings.Contains(body, `"shareCount":2`) {
		t.Errorf("status asked for during a save: %s", body)
	}
	if code := <-refused; code != http.StatusUnauthorized {
		t.Errorf("a change without a session: %d", code)
	}
	if rec := doJSON(h, "GET", "/api/v1/shares", nil, cookie, ""); !strings.Contains(rec.Body.String(), "/srv/media") {
		t.Errorf("the saved share is missing: %s", rec.Body.String())
	}
}

// What another process (the CLI) takes away is gone for the very next
// request, on every connection the console reads with.
func TestAccessTakenAwayElsewhereEndsAtOnce(t *testing.T) {
	srv, st, _, authMgr, admin := newRecoveryTestServer(t)
	h, ctx := srv.Handler(), t.Context()
	dir := filepath.Dir(st.SettingsBackupDir())
	cli, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	code := func(c *http.Cookie, path string) int { return doJSON(h, "GET", path, nil, c, "").Code }
	for round := range 25 {
		for name, end := range map[string]func(hash []byte) error{
			"signed out":      func(hash []byte) error { return cli.DeleteSession(ctx, hash) },
			"account removed": func([]byte) error { return cli.DeleteAccount(ctx, "kid", false) },
			"password changed": func([]byte) error {
				return cli.DeleteSessions(ctx, "kid", "password", nil)
			},
			"made a viewer": func([]byte) error { return cli.SetAccountRole(ctx, "kid", domain.RoleViewer, false) },
		} {
			if err := cli.UpsertAccountPassword(ctx, "kid", domain.RoleAdmin, "x"); err != nil {
				t.Fatal(err)
			}
			if err := cli.SetAccountRole(ctx, "kid", domain.RoleAdmin, false); err != nil {
				t.Fatal(err)
			}
			tok, err := authMgr.IssueSession(ctx, "kid", domain.RoleAdmin, "password")
			if err != nil {
				t.Fatal(err)
			}
			c := &http.Cookie{Name: admin.Name, Value: tok}
			if got := code(c, "/api/v1/accounts"); got != http.StatusOK {
				t.Fatalf("round %d, before %s: %d", round, name, got)
			}
			p, err := authMgr.AuthenticateCookie(ctx, tok)
			if err != nil {
				t.Fatal(err)
			}
			if err := end(p.SessionHash); err != nil {
				t.Fatal(err)
			}
			got := make(chan int)
			for range 8 {
				go func() { got <- code(c, "/api/v1/accounts") }()
			}
			for range 8 {
				if g := <-got; g != http.StatusUnauthorized && g != http.StatusForbidden {
					t.Fatalf("round %d, after %s: %d", round, name, g)
				}
			}
		}
	}
}
