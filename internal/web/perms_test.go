package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/app"
	"diskyard/internal/system"
)

func TestFolderPermsRoutes(t *testing.T) {
	f := newFixture(t, true)
	f.srv.App.Sys.Owners = &system.FakeOwners{File: filepath.Join(f.dir, "owners.json")}
	cookie := f.login(t)
	p := filepath.Join(f.dir, "mnt", "projects")
	if err := os.MkdirAll(filepath.Join(p, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	var v app.FolderPermsView
	decodeBody(t, f.do("GET", "/api/folders/permissions?path="+url.QueryEscape(p), "", cookie), &v)
	if v.Owner.Name != "root" || v.Mode != "0755" || !v.CanChange || v.Version == "" || v.Limit != system.PermLimit {
		t.Fatalf("%+v", v)
	}
	var pre app.PermPreview
	decodeBody(t, f.do("POST", "/api/folders/permissions/preview", `{"path":"`+p+`","change":{"group":"users","groupCan":"rw"},"recursive":true}`, cookie), &pre)
	if pre.Inside == nil || pre.Inside.Folders != 1 || pre.Undo == "" || len(pre.Changes) == 0 {
		t.Errorf("%+v", pre)
	}
	wantError(t, f.do("POST", "/api/folders/permissions/preview", `{"path":"`+p+`","change":{"owner":"root"}}`, cookie), http.StatusUnprocessableEntity, "invalid")
	var res app.PermResult
	decodeBody(t, f.do("PUT", "/api/folders/permissions", `{"path":"`+p+`","version":"`+v.Version+`","change":{"group":"users","groupCan":"rw"}}`, cookie), &res)
	if res.After.Group.Name != "users" || res.After.GroupCan.Can != "rw" || res.Run != nil {
		t.Errorf("%+v", res)
	}
	// The page's reading is old now.
	wantError(t, f.do("PUT", "/api/folders/permissions", `{"path":"`+p+`","version":"`+v.Version+`","change":{"othersCan":"none"}}`, cookie), http.StatusConflict, "stale")
	res = app.PermResult{}
	decodeBody(t, f.do("PUT", "/api/folders/permissions", `{"path":"`+p+`","change":{"othersCan":"none"},"recursive":true}`, cookie), &res)
	if res.Run == nil || res.Run.Total != 1 {
		t.Fatalf("%+v", res.Run)
	}
	if err := f.srv.App.WaitPermRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got struct{ Run *app.PermRun }
	decodeBody(t, f.do("GET", "/api/folders/permissions/run", "", cookie), &got)
	if got.Run == nil || got.Run.Path != p || got.Run.Outcome != app.PermDone {
		t.Errorf("%+v", got.Run)
	}
	wantError(t, f.do("POST", "/api/folders/permissions/run/stop", "", cookie), http.StatusNotFound, "not_found")
	data, _ := os.ReadFile(f.srv.App.AuditPath())
	for _, want := range []string{`"action":"folder.perms","target":"` + p + `","outcome":"ok"`, `"action":"folder.perms.inside"`, `before: owner root`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("audit lacks %s:\n%s", want, data)
		}
	}
}

// A viewer, by session or key, gets the counts of a change to everything
// inside but never the names of files in it; an admin gets both.
func TestFolderPermsHideFileNamesFromViewers(t *testing.T) {
	f := newFixture(t, true)
	f.srv.App.Sys.Owners = &system.FakeOwners{File: filepath.Join(f.dir, "owners.json")}
	admin := f.login(t)
	p := filepath.Join(f.dir, "mnt", "projects")
	if err := os.MkdirAll(filepath.Join(p, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(p, "inside", "salaries-2026.txt")
	if err := os.WriteFile(secret, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(f.dir, "mnt", "elsewhere.txt")); err != nil {
		t.Fatal(err)
	}
	var res app.PermResult
	decodeBody(t, f.do("PUT", "/api/folders/permissions", `{"path":"`+p+`","change":{"othersCan":"none"},"recursive":true}`, admin), &res)
	if err := f.srv.App.WaitPermRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	viewer, err := f.srv.newSession("sub:viewer-1 <v@example.com>", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := f.srv.App.CreateKey(t.Context(), "reader", app.KeyRoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	routes := []string{"/api/folders/permissions?path=" + url.QueryEscape(p), "/api/folders/permissions/run", "/api/audit?limit=20"}
	for _, r := range routes {
		for who, w := range map[string]*httptest.ResponseRecorder{
			"viewer session": f.do("GET", r, "", viewer),
			"viewer key":     f.do("GET", r, "", "", bearer(key)...),
		} {
			if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "salaries") {
				t.Errorf("%s GET %s: %d %s", who, r, w.Code, w.Body)
			}
		}
		if w := f.do("GET", r, "", admin); !strings.Contains(w.Body.String(), "salaries-2026.txt") {
			t.Errorf("admin GET %s lacks the name: %s", r, w.Body)
		}
	}
	// The counts stay.
	var got struct{ Run *app.PermRun }
	decodeBody(t, f.do("GET", "/api/folders/permissions/run", "", viewer), &got)
	if got.Run == nil || got.Run.Progress.HardLinks != 1 {
		t.Errorf("%+v", got.Run)
	}
}
