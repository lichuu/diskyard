package web

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/demo"
	"diskyard/internal/storage"
)

// demoServer is the demo as "diskyard demo" serves it, background backup
// check included, with a signed-in visitor's cookie.
func demoServer(t *testing.T) (h http.Handler, cookie, dir string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a, err := demo.Open(app.WithActor(ctx, app.Actor{Name: "demo", Via: "demo-reset"}), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RunBackups(ctx); err != nil {
		t.Fatal(err)
	}
	srv := New(a, "", false, "test", log.New(io.Discard, "", 0))
	srv.Demo = true
	h = srv.Handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/api/login", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("login: %d", w.Code)
	}
	return h, w.Result().Cookies()[0].Value, dir
}

func get(t *testing.T, h http.Handler, path, cookie string) []byte {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
	}
	return w.Body.Bytes()
}

func TestDemoStorage(t *testing.T) {
	h, cookie, dir := demoServer(t)
	body := get(t, h, "/api/storage", cookie)
	if strings.Contains(string(body), dir) {
		t.Fatalf("temp path in %s", body)
	}
	var v app.StorageView
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatal(err)
	}
	want := []string{"Disk sdc (WDC WD80EFZZ-68BTXN0, serial WD-DEMO0003) has reallocated 8 sectors. Replace it if the count keeps growing."}
	if !reflect.DeepEqual(v.Problems, want) {
		t.Errorf("problems: %q", v.Problems)
	}
	health := map[string]string{}
	for _, d := range v.Disks {
		if d.Health == nil {
			t.Fatalf("%s: no health", d.Name)
		}
		health[d.Name] = d.Health.Status
	}
	if w := map[string]string{"sda": "ok", "sdb": "ok", "sdc": "ok", "sdd": "asleep", "nvme0n1": "ok", "nvme1n1": "ok", "sde": "ok", "sdf": "ok", "sdg": "ok",
		"sdh": "ok", "sdi": "ok", "sdj": "ok", "sdk": "ok"}; !reflect.DeepEqual(health, w) {
		t.Errorf("disks: %v", health)
	}
	var names []string
	for _, p := range v.Pools {
		names = append(names, p.Kind+":"+p.Name+":"+p.State)
	}
	if strings.Join(names, " ") != "zfs:tank:healthy mdadm:md0:healthy snapraid:snapraid:healthy btrfs:srv:healthy lvm:vg0:healthy" {
		t.Fatalf("pools: %v", names)
	}
	// Every disk is traced to its pool; sdd and sdk hold nothing and are the
	// disks guidance can offer.
	for _, d := range v.Disks {
		inPool := len(d.Pools) > 0
		if spare := d.Name == "sdd" || d.Name == "sdk"; inPool == spare || (spare && d.Holds != "") || d.ByID == "" {
			t.Errorf("%s: pools %v holds %q byId %q", d.Name, d.Pools, d.Holds, d.ByID)
		}
	}
	if g := v.Pools[0].Guidance; !reflect.DeepEqual(g.Replace, []string{"ata-WDC_WD80EFZZ-68BTXN0_WD-DEMO0003"}) || !g.Add {
		t.Errorf("tank guidance %+v", g)
	}
	// With the report read, each share's folder names its pool: the archive
	// subvolume is on the Btrfs filesystem, the others on tank.
	var vols app.VolumesView
	if err := json.Unmarshal(get(t, h, "/api/volumes", cookie), &vols); err != nil {
		t.Fatal(err)
	}
	for _, vol := range vols.Volumes {
		want := storage.PoolRef{Kind: "zfs", Name: "tank"}
		if vol.Share == "archive" {
			want = storage.PoolRef{Kind: "btrfs", Name: "srv"}
		}
		if vol.Pool == nil || *vol.Pool != want {
			t.Errorf("%s (%s): pool %v", vol.Share, vol.Path, vol.Pool)
		}
	}
	p := v.Pools[0]
	if p.Name != "tank" || p.Kind != "zfs" || p.State != "healthy" || p.Mountpoint != "/mnt" || len(p.Members) != 3 ||
		p.LastCheck == nil || p.LastCheck.FinishedAt == nil {
		t.Fatalf("tank: %+v", p)
	}
	finished, err := time.Parse(time.RFC3339, *p.LastCheck.FinishedAt)
	if age := time.Since(finished); err != nil || age < 6*24*time.Hour || age > 8*24*time.Hour {
		t.Errorf("scrub finished %v ago (%v)", age, err)
	}
	for _, s := range v.Sources {
		if s.Error != "" {
			t.Errorf("source %s: %s", s.Name, s.Error)
		}
	}
	if v.CheckedAt.IsZero() {
		t.Error("no checkedAt")
	}
}

func TestDemoBackups(t *testing.T) {
	h, cookie, dir := demoServer(t)
	var v app.BackupsView
	var body []byte
	deadline := time.Now().Add(10 * time.Second)
	for {
		body = get(t, h, "/api/backups", cookie)
		if err := json.Unmarshal(body, &v); err != nil {
			t.Fatal(err)
		}
		if !v.Checking && len(v.Backups) == 2 && v.Backups[0].CheckedAt != nil && v.Backups[1].CheckedAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the background check did not finish: %s", body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strings.Contains(string(body), dir) || strings.Contains(string(body), "cache") {
		t.Fatalf("temp path in %s", body)
	}
	off, local := v.Backups[0], v.Backups[1]
	if off.Name != "offsite" || off.State != "ok" || off.LastSnapshot == nil || !off.CoverageKnown ||
		time.Since(off.LastSnapshot.Time) > 6*time.Hour {
		t.Errorf("offsite: %+v", off)
	}
	if local.Name != "local" || local.State != "stale" || local.CoverageKnown || local.LastSnapshot == nil ||
		time.Since(local.LastSnapshot.Time) < 72*time.Hour {
		t.Errorf("local: %+v", local)
	}
	if len(v.Problems) != 1 || v.Problems[0].Key != "backup:local:stale" ||
		!strings.HasPrefix(v.Problems[0].Message, "Backup local is out of date. Last backup 4 days ago") {
		t.Errorf("problems: %+v", v.Problems)
	}
	cover := map[string]string{}
	for _, s := range v.Shares {
		cover[s.Name] = strings.Join(s.Backups, ",")
		if s.CoverageKnown != (len(s.Backups) > 0) {
			t.Errorf("share %s: %+v", s.Name, s)
		}
	}
	if w := map[string]string{"media": "offsite", "documents": "offsite", "scans": "", "backups": "", "archive": ""}; !reflect.DeepEqual(cover, w) {
		t.Errorf("coverage: %v", cover)
	}

	// A recheck is a request, not a change: 204 and nothing in the audit log.
	req := httptest.NewRequest("POST", "/api/backups/check", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("check: %d", w.Code)
	}
	if strings.Contains(string(get(t, h, "/api/audit", cookie)), "backup") {
		t.Error("the recheck was audited")
	}
	var sess map[string]any
	if err := json.Unmarshal(get(t, h, "/api/session", cookie), &sess); err != nil {
		t.Fatal(err)
	}
	if f, _ := json.Marshal(sess["features"]); string(f) != `{"audit":true,"backupJobs":true,"backups":true,"clients":true,"disconnect":true,"events":true,"folders":true,"import":true,"keys":false,"maintenance":true,"nfsSnapshots":true,"oauth":false,"previousVersions":true,"push":false,"remotes":true,"replication":true,"schedulePreview":true,"serviceStart":true,"shareAudit":true,"smbOptions":true,"smbPresets":true,"snapshots":true,"storage":true,"testSSH":true,"timeMachine":true,"volumes":true}` {
		t.Errorf("features: %s", f)
	}
}
