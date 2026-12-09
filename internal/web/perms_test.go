package web

import (
	"net/http"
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
