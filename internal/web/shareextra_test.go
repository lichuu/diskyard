package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShareExtraRoutes(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)

	var opts struct {
		Options []struct {
			Name, Kind, Description, Group string
			Values                         []string
		} `json:"options"`
		AuditOperations []string `json:"auditOperations"`
	}
	w := f.do("GET", "/api/smb/options", "", cookie)
	decodeBody(t, w, &opts)
	if w.Code != 200 || len(opts.Options) < 30 || opts.Options[0].Name == "" || opts.Options[0].Kind == "" || len(opts.AuditOperations) == 0 {
		t.Fatalf("options: %d %s", w.Code, w.Body)
	}

	var imp struct {
		Revision   *int  `json:"revision"`
		Items      []any `json:"items"`
		Skipped    []any `json:"skipped"`
		Errors     []any `json:"errors"`
		ShareRoots []any `json:"shareRoots"`
	}
	w = f.do("GET", "/api/import", "", cookie)
	decodeBody(t, w, &imp)
	if w.Code != 200 || imp.Revision == nil || imp.Items == nil || imp.Skipped == nil || imp.Errors == nil || imp.ShareRoots == nil {
		t.Fatalf("import preview: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/api/import", `{"names":["x"]}`, cookie), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("POST", "/api/import", `{"revision":7,"names":["x"]}`, cookie), http.StatusConflict, "stale")
	wantError(t, f.do("POST", "/api/import", `{"revision":0,"names":["x"]}`, cookie), http.StatusNotFound, "not_found")

	share := `{"name":"media","path":"` + f.dir + `/mnt/media","smb":{"enabled":true,"browseable":true,"access":"public","users":{},"extra":{"veto files":"/*.tmp/"}},"nfs":{"enabled":false,"clients":[]}}`
	if w := f.do("POST", "/api/shares", `{"revision":0,"share":`+share+`}`, cookie); w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	bad := strings.Replace(share, `"veto files":"/*.tmp/"`, `"root preexec":"/bin/sh"`, 1)
	wantError(t, f.do("POST", "/api/shares", `{"revision":1,"share":`+bad+`}`, cookie), http.StatusUnprocessableEntity, "invalid")

	var cl struct {
		Share        string   `json:"share"`
		Sessions     *int     `json:"sessions"`
		Users        []string `json:"users"`
		SMBAvailable bool     `json:"smbAvailable"`
		CheckedAt    string   `json:"checkedAt"`
	}
	w = f.do("GET", "/api/shares/media/clients", "", cookie)
	decodeBody(t, w, &cl)
	if w.Code != 200 || cl.Share != "media" || cl.Sessions == nil || cl.Users == nil || cl.CheckedAt == "" {
		t.Fatalf("clients: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("GET", "/api/shares/nosuch/clients", "", cookie), http.StatusNotFound, "not_found")

	wantError(t, f.do("GET", "/api/shares/media/audit", "", cookie), http.StatusInternalServerError, "internal") // no journalctl
	f.runner.FakeDir = filepath.Join(f.dir, "fake")
	if err := os.MkdirAll(f.runner.FakeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.runner.FakeDir, "journal-smbd_audit.json"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w = f.do("GET", "/api/shares/media/audit?lines=10", "", cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) || !strings.Contains(w.Body.String(), `"lines":[]`) {
		t.Fatalf("audit: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("GET", "/api/shares/media/audit?lines=x", "", cookie), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("GET", "/api/shares/media/audit?lines=501", "", cookie), http.StatusUnprocessableEntity, "invalid")

	// disconnect is on or off, nothing else.
	wantError(t, f.do("DELETE", "/api/shares/media?revision=1&disconnect=maybe", "", cookie), http.StatusUnprocessableEntity, "invalid")
	w = f.do("DELETE", "/api/shares/media?revision=1&disconnect=1", "", cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"disconnect":{`) {
		t.Fatalf("delete with disconnect: %d %s", w.Code, w.Body)
	}

	f.runner.Units["smbd"] = "inactive"
	w = f.do("POST", "/api/services/smb/start", "", cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"service":"smb"`) || !strings.Contains(w.Body.String(), `"active":"active"`) {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/api/services/ftp/start", "", cookie), http.StatusNotFound, "not_found")

	var sp struct {
		Schedule struct {
			Text string `json:"text"`
		} `json:"schedule"`
		Runs []string `json:"runs"`
		Zone string   `json:"zone"`
	}
	w = f.do("GET", "/api/schedule/preview?at=02:30&days=mon,thu&count=4", "", cookie)
	decodeBody(t, w, &sp)
	if w.Code != 200 || sp.Schedule.Text != "02:30 on mon, thu" || len(sp.Runs) != 4 || sp.Zone == "" {
		t.Fatalf("schedule: %d %s", w.Code, w.Body)
	}
	for _, q := range []string{"at=2am", "at=02:00&day_of_month=31", "at=02:00&day_of_month=x", "at=02:00&count=11", "at=02:00&count=x", "at=02:00&days=mon&day_of_month=2"} {
		wantError(t, f.do("GET", "/api/schedule/preview?"+q, "", cookie), http.StatusUnprocessableEntity, "invalid")
	}

	wantError(t, f.do("POST", "/api/backups/nosuch/test-ssh", "", cookie), http.StatusNotFound, "not_found")

	audit := auditOf(t, f, cookie)
	seen := map[string]bool{}
	for _, e := range audit {
		seen[e.Action] = true
	}
	for _, a := range []string{"share.import", "share.disconnect", "service.start", "backup.test-ssh"} {
		if !seen[a] {
			t.Errorf("no %s in the audit log", a)
		}
	}
}
