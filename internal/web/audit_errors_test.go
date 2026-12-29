package web_test

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

type refusingHost struct{ *driver.MockHost }

var errRefused = errors.New("refused")

func (refusingHost) DeleteSnapshot(context.Context, string, string, string) error { return errRefused }
func (refusingHost) DisconnectShareClients(context.Context, string) error         { return errRefused }
func (refusingHost) ApplyShares(context.Context, domain.SystemConfig, []domain.Share) (domain.ApplyResult, error) {
	return domain.ApplyResult{}, errRefused
}

// A change that fails can have done part of its work on the host, so it is in
// the audit log too.
func TestFailedChangesAreInTheAuditLog(t *testing.T) {
	t.Parallel()
	_, st, mgr, h, _, _ := setupSnapshotFilesTestServer(t, refusingHost{driver.NewMock()})
	ctx := t.Context()
	_, tok, err := mgr.CreateAPIKey(ctx, "all", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	media, err := st.UpsertShareDirect(ctx, domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}})
	if err != nil {
		t.Fatal(err)
	}
	last := func() domain.AuditEntry {
		list, err := st.ListAudit(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) == 0 {
			return domain.AuditEntry{}
		}
		return list[0]
	}
	type m = map[string]any
	for _, tc := range []struct {
		action, target, method, path string
		body                         any
	}{
		{"share.delete", "media", http.MethodDelete, "/api/v1/shares/media?revision=99&id=" + media.ID, nil},
		{"shares.apply", "", http.MethodPost, "/api/v1/shares/apply", nil},
		{"share.disconnect", "media", http.MethodPost, "/api/v1/shares/media/disconnect", nil},
		{"user.create", "Not a name", http.MethodPost, "/api/v1/users", m{"name": "Not a name", "password": "long enough"}},
		{"user.passwd", "nobody-here", http.MethodPut, "/api/v1/users/nobody-here/password", m{"password": "long enough"}},
		{"user.delete", "nobody-here", http.MethodDelete, "/api/v1/users/nobody-here", nil},
		{"folder.create", "/etc/x", http.MethodPost, "/api/v1/folders", m{"path": "/etc/x"}},
		{"folder.perms", "/etc/x", http.MethodPut, "/api/v1/folders/perms", m{"path": "/etc/x", "mode": "0755", "recursive": false}},
		{"snapshot.create", "media@bad/name", http.MethodPost, "/api/v1/shares/media/snapshots", m{"snapName": "bad/name"}},
		{"snapshot.delete", "media@none", http.MethodDelete, "/api/v1/shares/media/snapshots/none", nil},
		{"remote.mount", "", http.MethodPost, "/api/v1/remotes", m{"mount": domain.RemoteMount{}}},
		{"cloud.remote.save", "Bad name!", http.MethodPost, "/api/v1/cloud/remotes", m{"remote": domain.CloudRemote{Name: "Bad name!", Provider: "s3"}}},
		{"cloud.remote.delete", "none", http.MethodDelete, "/api/v1/cloud/remotes/none", nil},
		{"cloud.remote.import", "none", http.MethodPost, "/api/v1/cloud/remotes/import", m{"names": []string{"none"}}},
	} {
		before := last().ID
		rec := doJSON(h, tc.method, tc.path, tc.body, nil, tok)
		got := last()
		if rec.Code < 400 || got.ID == before || got.Action != tc.action || got.Target != tc.target || got.Outcome != "error" || got.Detail == "" {
			t.Errorf("%s: %d %s, last entry %+v", tc.action, rec.Code, rec.Body, got)
		}
	}

	// Nothing is changed by a dry run.
	before := last().ID
	if rec := doJSON(h, http.MethodPut, "/api/v1/folders/perms", m{"path": "/etc/x", "mode": "0755", "recursive": false, "dryRun": true}, nil, tok); rec.Code != http.StatusBadRequest || last().ID != before {
		t.Errorf("dry run: %d, last entry %+v", rec.Code, last())
	}
}

// Only a share that is not there is "not found".
func TestAnUnreadableShareIsNotMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv, mgr := newTestServerIn(t, dir, false)
	h := srv.Handler()
	_, tok, err := mgr.CreateAPIKey(t.Context(), "reader", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Store.UpsertShareDirect(t.Context(), domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenRawForTest(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE shares SET smb_json='{no'`); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{
		"/api/v1/shares/media/snapshots":         http.StatusInternalServerError,
		"/api/v1/shares/media/snapshots/a/files": http.StatusInternalServerError,
		"/api/v1/shares/media/perm-warnings":     http.StatusInternalServerError,
		"/api/v1/shares/none/snapshots":          http.StatusNotFound,
	} {
		if rec := doJSON(h, http.MethodGet, path, nil, nil, tok); rec.Code != want {
			t.Errorf("%s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
	}
}
