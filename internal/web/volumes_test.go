package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"diskyard/internal/app"
)

func TestDemoVolumesAndSnapshots(t *testing.T) {
	h, cookie, dir := demoServer(t)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	body := get(t, h, "/api/volumes?refresh=1", cookie)
	if strings.Contains(string(body), dir) {
		t.Fatalf("temp path in %s", body)
	}
	var vols app.VolumesView
	if err := json.Unmarshal(body, &vols); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]app.VolumeView{}
	for _, v := range vols.Volumes {
		kinds[v.Share] = v
	}
	media, archive, docs := kinds["media"], kinds["archive"], kinds["documents"]
	if media.Kind != "dataset" || media.LimitBytes == nil || media.Snapshots.Schedule == nil || media.Snapshots.Count < 10 ||
		!media.PreviousVersions.Enabled || !media.NFSSnapshots.Enabled || media.NFSSnapshots.Path != ".zfs/snapshot" {
		t.Errorf("media %+v", media)
	}
	if archive.Kind != "subvolume" || archive.CanSetLimit || !archive.NFSSnapshots.AlwaysVisible || archive.SnapshotDir != ".snapshots" {
		t.Errorf("archive %+v", archive)
	}
	if docs.Kind != "directory" || docs.Snapshots.CanSnapshot || docs.Snapshots.Reason == "" || docs.PreviousVersions.CanEnable ||
		docs.NFSSnapshots.CanEnable || docs.NFSSnapshots.Reason == "" {
		t.Errorf("documents %+v", docs)
	}

	var list app.SnapshotsView
	if err := json.Unmarshal(get(t, h, "/api/shares/media/snapshots", cookie), &list); err != nil {
		t.Fatal(err)
	}
	origins := map[string]int{}
	for _, s := range list.Snapshots {
		origins[s.Origin]++
	}
	if origins[app.OriginScheduled] == 0 || origins[app.OriginManual] == 0 || origins[app.OriginOther] == 0 {
		t.Errorf("origins %v", origins)
	}

	w := do("POST", "/api/shares/media/snapshots", "")
	var made app.SnapshotCreated
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &made) != nil || !strings.HasPrefix(made.Snapshot, "diskyard-manual_") {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := do("DELETE", "/api/shares/media/snapshots/"+made.Snapshot, ""); w.Code != http.StatusNoContent {
		t.Errorf("delete: %d %s", w.Code, w.Body)
	}
	for _, s := range list.Snapshots {
		if s.Origin == app.OriginOther {
			wantError(t, do("DELETE", "/api/shares/media/snapshots/"+s.Name, ""), http.StatusUnprocessableEntity, "invalid")
			break
		}
	}
	wantError(t, do("POST", "/api/shares/documents/snapshots", ""), http.StatusUnprocessableEntity, "invalid")

	wantError(t, do("PUT", "/api/shares/media/limit", `{}`), http.StatusUnprocessableEntity, "invalid")
	wantError(t, do("PUT", "/api/shares/media/limit", `{"limitBytes":"1G"}`), http.StatusUnprocessableEntity, "invalid")
	wantError(t, do("PUT", "/api/shares/archive/limit", `{"limitBytes":1073741824}`), http.StatusUnprocessableEntity, "invalid")
	w = do("PUT", "/api/shares/media/limit", `{"limitBytes":2199023255552}`)
	var v app.VolumeView
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.LimitBytes == nil || *v.LimitBytes != 2199023255552 {
		t.Errorf("limit: %d %s", w.Code, w.Body)
	}

	var opts app.FolderOptionsView
	if err := json.Unmarshal(get(t, h, "/api/folders/options?path=/srv/archive/new", cookie), &opts); err != nil {
		t.Fatal(err)
	}
	if len(opts.Options) != 3 || opts.Options[2].Kind != "subvolume" || !opts.Options[2].Available {
		t.Errorf("options %+v", opts)
	}
	if w := do("GET", "/api/shares/nosuch/snapshots", ""); w.Code != http.StatusNotFound {
		t.Errorf("unknown share: %d", w.Code)
	}
	get(t, h, "/api/shares/media/snapshots/history", cookie)
	get(t, h, "/api/shares/media/snapshots/log", cookie)
}
