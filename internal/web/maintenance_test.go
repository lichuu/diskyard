package web

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/demo"
	"diskyard/internal/system"
)

// maintFixture serves the demo's fake host (tank, md0, SnapRAID) as a
// normal, password-protected server, so roles and keys apply.
func maintFixture(t *testing.T) *fixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, err := demo.Open(app.WithActor(context.Background(), app.Actor{Name: "demo", Via: "demo-reset"}), dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{dir: dir, logs: &bytes.Buffer{}, now: time.Now(), runner: a.Sys.Runner.(*system.DevRunner)}
	f.srv = New(a, hash(t), false, "test-version", log.New(f.logs, "", 0))
	f.h = f.srv.Handler()
	return f
}

func poolsOf(t *testing.T, f *fixture, cookie string) map[string]app.PoolView {
	t.Helper()
	var v app.StorageView
	if err := json.Unmarshal(f.do("GET", "/api/storage", "", cookie).Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	out := map[string]app.PoolView{}
	for _, p := range v.Pools {
		out[p.Name] = p
	}
	return out
}

func TestPoolRoutesAuth(t *testing.T) {
	f := maintFixture(t)
	admin := f.login(t)
	viewer, err := f.srv.newSession("sub:viewer-1 <v@example.com>", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	viewerKey := f.newKey(t, "reader", app.KeyRoleViewer)
	monitorKey := f.newKey(t, "prom", app.KeyRoleMonitor)
	for _, tc := range []struct {
		who     string
		cookie  string
		headers []string
		post    int
		get     int
	}{
		{"anonymous", "", nil, 401, 401},
		{"viewer", viewer, nil, 403, 200},
		{"viewer key", "", bearer(viewerKey), 403, 200},
		{"monitor key", "", bearer(monitorKey), 403, 403},
	} {
		for _, p := range []string{"/api/storage/pools/tank/scrub", "/api/storage/pools/tank/stop"} {
			if w := f.do("POST", p, "", tc.cookie, tc.headers...); w.Code != tc.post {
				t.Errorf("%s POST %s: %d, want %d", tc.who, p, w.Code, tc.post)
			}
		}
		for _, p := range []string{"/api/storage/pools/tank/history", "/api/storage/pools/snapraid/log?operation=sync", "/api/storage"} {
			if w := f.do("GET", p, "", tc.cookie, tc.headers...); w.Code != tc.get {
				t.Errorf("%s GET %s: %d, want %d", tc.who, p, w.Code, tc.get)
			}
		}
	}
	// Nothing was started by anyone above.
	if p := poolsOf(t, f, admin)["tank"]; p.Running != nil {
		t.Errorf("running %+v", p.Running)
	}
}

func TestPoolStartStop(t *testing.T) {
	f := maintFixture(t)
	cookie := f.login(t)
	pools := poolsOf(t, f, cookie)
	if len(pools) != 5 || len(pools["snapraid"].Operations) != 2 || pools["md0"].Operations[0].Name != "check" || !pools["md0"].Operations[0].CanStart {
		t.Fatalf("pools %+v", pools)
	}

	wantError(t, f.do("POST", "/api/storage/pools/nope/scrub", "", cookie), http.StatusNotFound, "not_found")
	wantError(t, f.do("POST", "/api/storage/pools/tank/repair", "", cookie), http.StatusNotFound, "not_found")
	wantError(t, f.do("POST", "/api/storage/pools/tank/check", "", cookie), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("POST", "/api/storage/pools/tank/scrub", `{"force":true}`, cookie), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("POST", "/api/storage/pools/tank/scrub", `{"force":"yes"}`, cookie), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("POST", "/api/storage/pools/tank/scrub", `{"other":1}`, cookie), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("POST", "/api/storage/pools/tank/stop", "", cookie), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("GET", "/api/storage/pools/tank/log?operation=sync", "", cookie), http.StatusUnprocessableEntity, "invalid")

	w := f.do("POST", "/api/storage/pools/snapraid/sync", `{"force":true}`, cookie)
	if w.Code != http.StatusAccepted || strings.TrimSpace(w.Body.String()) != `{"pool":"snapraid","kind":"snapraid","operation":"sync","force":true,"unit":""}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// One operation per pool.
	wantError(t, f.do("POST", "/api/storage/pools/snapraid/scrub", "", cookie), http.StatusConflict, "running")
	p := poolsOf(t, f, cookie)["snapraid"]
	if p.Running == nil || p.Running.Operation != "sync" || !p.Running.CanStop || p.Operations[1].CanStart {
		t.Errorf("running %+v", p.Running)
	}
	if w := f.do("POST", "/api/storage/pools/snapraid/stop", "", cookie); w.Code != http.StatusAccepted {
		t.Fatalf("stop: %d %s", w.Code, w.Body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for poolsOf(t, f, cookie)["snapraid"].Running != nil {
		if time.Now().After(deadline) {
			t.Fatal("the pretended sync did not stop")
		}
		time.Sleep(100 * time.Millisecond)
	}
	var h struct {
		Runs []struct {
			Operation, Outcome, By, Result string
			Force                          bool
		} `json:"runs"`
	}
	if err := json.Unmarshal(f.do("GET", "/api/storage/pools/snapraid/history", "", cookie).Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if len(h.Runs) == 0 || h.Runs[0].Outcome != "stopped" || !h.Runs[0].Force || h.Runs[0].By != "admin" {
		t.Errorf("history %+v", h.Runs)
	}
	audit, _ := os.ReadFile(f.srv.App.AuditPath())
	for _, a := range []string{`"action":"pool.sync.force"`, `"action":"pool.stop"`} {
		if !strings.Contains(string(audit), a) {
			t.Errorf("audit lacks %s", a)
		}
	}
	if strings.Contains(f.logs.String(), "internal") {
		t.Errorf("log: %s", f.logs)
	}
}

// The disk guidance route only reads: a viewer may call it, a monitor key
// may not, and nothing it writes out is run.
func TestStorageGuideRoute(t *testing.T) {
	f := maintFixture(t)
	admin := f.login(t)
	viewer, err := f.srv.newSession("sub:viewer-1 <v@example.com>", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	monitorKey := f.newKey(t, "prom", app.KeyRoleMonitor)
	const member = "ata-WDC_WD80EFZZ-68BTXN0_WD-DEMO0003"
	path := "/api/storage/guide?action=replace&kind=zfs&pool=tank&member=" + member
	if w := f.do("GET", path, "", "", bearer(monitorKey)...); w.Code != http.StatusForbidden {
		t.Errorf("monitor: %d", w.Code)
	}
	var v app.GuideView
	if err := json.Unmarshal(f.do("GET", path, "", viewer).Body.Bytes(), &v); err != nil || v.Guide != nil {
		t.Fatalf("%+v %v", v, err)
	}
	offered := map[string]string{}
	for _, c := range v.Candidates {
		offered[c.Name] = c.Reason
		if c.Offered {
			offered[c.Name] = "offered"
		}
	}
	if offered["sdk"] != "offered" || offered["sdd"] != "smaller than the disk it replaces (8.0 TB)" || offered["sda"] != "in ZFS pool tank" {
		t.Errorf("candidates %v", offered)
	}
	if err := json.Unmarshal(f.do("GET", path+"&disk=sdk", "", admin).Body.Bytes(), &v); err != nil || v.Guide == nil {
		t.Fatalf("%+v %v", v, err)
	}
	var cmds []string
	for _, s := range v.Guide.Steps {
		if s.Command != "" {
			cmds = append(cmds, s.Command)
		}
	}
	want := []string{"zpool offline tank " + member, "zpool replace tank " + member + " /dev/disk/by-id/ata-WDC_WD80EFZZ-68BTXN0_WD-DEMO0013", "zpool status tank"}
	if strings.Join(cmds, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands %q", cmds)
	}
	for _, c := range f.runner.CallList() {
		if strings.Contains(c, "replace") || strings.Contains(c, "offline") || strings.Contains(c, "attach") {
			t.Errorf("ran %q", c)
		}
	}
	wantError(t, f.do("GET", path+"&disk=sda", "", admin), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("GET", "/api/storage/guide?action=format&pool=tank", "", admin), http.StatusUnprocessableEntity, "invalid")
	wantError(t, f.do("GET", "/api/storage/guide?action=add&pool=tank&run=1", "", admin), http.StatusUnprocessableEntity, "invalid")
}
