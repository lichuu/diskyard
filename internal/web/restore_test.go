package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
)

// TestDemoRestore browses the demo's pretend snapshot and restores from it
// through the API: a file to a free name, a file beside the one there now,
// and the paths that must be refused.
func TestDemoRestore(t *testing.T) {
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
	var list app.SnapshotsView
	if err := json.Unmarshal(get(t, h, "/api/shares/archive/snapshots", cookie), &list); err != nil || len(list.Snapshots) == 0 {
		t.Fatalf("snapshots: %v %+v", err, list)
	}
	snap := list.Snapshots[0].Name
	base := "/api/shares/archive/snapshots/" + url.PathEscape(snap)

	body := get(t, h, base+"/files", cookie)
	if strings.Contains(string(body), dir) {
		t.Fatalf("temp path in %s", body)
	}
	var top app.SnapshotFilesView
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range top.Entries {
		names = append(names, e.Kind+":"+e.Name)
	}
	if got := strings.Join(names, ","); got != "folder:Garden shed,folder:Kitchen 2024,file:report.docx" || top.Taken == nil {
		t.Errorf("top: %s %+v", got, top)
	}
	var shed app.SnapshotFilesView
	if err := json.Unmarshal(get(t, h, base+"/files?path="+url.QueryEscape("Garden shed/Receipts"), cookie), &shed); err != nil ||
		len(shed.Entries) != 1 || shed.Entries[0].Name != "Timber.pdf" || !shed.Entries[0].CanRestore {
		t.Errorf("Garden shed/Receipts: %v %+v", err, shed)
	}

	// wait for the restore that runs in the background to finish
	wait := func() app.RestoreRecord {
		t.Helper()
		for range 100 {
			var r struct{ Restore *app.RestoreRecord }
			if err := json.Unmarshal(get(t, h, "/api/shares/archive/restore", cookie), &r); err != nil {
				t.Fatal(err)
			}
			if r.Restore != nil && r.Restore.Outcome != app.RestoreRunning {
				return *r.Restore
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("the restore is still running")
		return app.RestoreRecord{}
	}
	restore := func(path string) app.RestoreRecord {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"path": path})
		w := do("POST", base+"/restore", string(b))
		var rec app.RestoreRecord
		if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &rec) != nil || rec.Outcome != app.RestoreRunning {
			t.Fatalf("restore %s: %d %s", path, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "staging") || strings.Contains(w.Body.String(), dir) {
			t.Errorf("the record shows too much: %s", w.Body)
		}
		return wait()
	}

	if r := restore("Garden shed/Receipts/Timber.pdf"); r.Outcome != app.RestoreOK || r.Name != "Timber.pdf" || r.Into != "Garden shed/Receipts" || r.By == "" {
		t.Errorf("free name: %+v", r)
	}
	if r := restore("report.docx"); r.Outcome != app.RestoreOK || !strings.HasPrefix(r.Name, "report (from ") || !strings.HasSuffix(r.Name, ").docx") ||
		!strings.Contains(r.Result, "next to the existing one") {
		t.Errorf("beside: %+v", r)
	}

	wantError(t, do("POST", base+"/restore", `{"path":"../etc/passwd"}`), http.StatusUnprocessableEntity, "invalid")
	wantError(t, do("POST", base+"/restore", `{"path":"/etc/passwd"}`), http.StatusUnprocessableEntity, "invalid")
	wantError(t, do("POST", base+"/restore", `{"path":""}`), http.StatusUnprocessableEntity, "invalid")
	wantError(t, do("POST", base+"/restore", `{"path":".snapshots"}`), http.StatusUnprocessableEntity, "invalid")
	wantError(t, do("POST", base+"/restore", `{"path":"report.docx","extra":1}`), http.StatusUnprocessableEntity, "invalid")
	wantError(t, do("POST", base+"/restore", `{"path":"nosuch.txt"}`), http.StatusNotFound, "not_found")
	wantError(t, do("GET", base+"/files?path=..", ""), http.StatusUnprocessableEntity, "invalid")
	wantError(t, do("GET", base+"/files?path=nosuch", ""), http.StatusNotFound, "not_found")
	wantError(t, do("GET", "/api/shares/archive/snapshots/nosuch/files", ""), http.StatusNotFound, "not_found")
	wantError(t, do("GET", "/api/shares/documents/snapshots/x/files", ""), http.StatusUnprocessableEntity, "invalid")
}
