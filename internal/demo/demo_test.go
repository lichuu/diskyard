package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/web"
)

var ctx = context.Background()

func open(t *testing.T) (*app.App, string) {
	t.Helper()
	dir := t.TempDir()
	a, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	return a, dir
}

// The demo opens with the sample data and nothing to warn about.
func TestSeed(t *testing.T) {
	a, _ := open(t)
	v, err := a.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st := v.Status
	if v.Revision != 1 || !st.InSync || !st.IncludePresent || st.Samba.Active != "active" || st.NFS.Active != "active" || v.UsersError != "" {
		t.Fatalf("revision %d status %+v usersError %q", v.Revision, st, v.UsersError)
	}
	var names []string
	for _, sh := range v.Shares {
		names = append(names, sh.Name)
	}
	if strings.Join(names, ",") != "archive,backups,documents,media,scans" {
		t.Fatalf("shares %v", names)
	}
	var users []string
	for _, u := range v.Users {
		if !u.Managed {
			t.Errorf("%s is not shown as created by diskyard", u.Name)
		}
		users = append(users, u.Name)
	}
	if strings.Join(users, ",") != "alice,bob,scanner" {
		t.Fatalf("users %v", users)
	}
	for _, d := range Folders {
		if fi, err := os.Stat(a.Sys.HostPath(filepath.Join(a.Sys.Cfg.ShareRoots[0], d))); err != nil || !fi.IsDir() {
			t.Errorf("folder %s: %v", d, err)
		}
	}
}

func TestResetRestoresSeed(t *testing.T) {
	a, dir := open(t)
	if _, err := a.DeleteShare(ctx, 1, "media"); err != nil {
		t.Fatal(err)
	}
	if err := a.AddUser(ctx, "mallory", "a visitor password"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services.json"), []byte(`{"smbd":"inactive"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rev, err := Reset(ctx, a)
	if err != nil || rev != 3 {
		t.Fatalf("reset: %d %v", rev, err)
	}
	v, err := a.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.Revision != 3 || len(v.Shares) != 5 || len(v.Users) != 3 || !v.Status.InSync || v.Status.Samba.Active != "active" {
		t.Fatalf("after reset: %+v", v)
	}
	// A page loaded before the reset is refused, not allowed to overwrite.
	_, err = a.DeleteShare(ctx, 2, "documents")
	var ae *app.Error
	if !errors.As(err, &ae) || ae.Code != app.CodeStale {
		t.Fatalf("old revision after reset: %v", err)
	}
}

func TestLimits(t *testing.T) {
	a, _ := open(t)
	root := a.Sys.Cfg.ShareRoots[0]
	rev := 1
	for i := 0; len(Shares(root))+i < MaxShares; i++ {
		sh := Shares(root)[0]
		sh.Name = "extra" + string(rune('a'+i))
		sh.NFS.Enabled = false
		res, err := a.CreateShare(ctx, rev, sh)
		if err != nil {
			t.Fatal(err)
		}
		rev = res.Revision
	}
	sh := Shares(root)[0]
	sh.Name, sh.NFS.Enabled = "onemore", false
	_, err := a.CreateShare(ctx, rev, sh)
	var ae *app.Error
	if !errors.As(err, &ae) || ae.Code != app.CodeInvalid || !strings.Contains(ae.Msg, "at most 12 shares") {
		t.Fatalf("13th share: %v", err)
	}
	for i := len(Users); i < MaxUsers; i++ {
		if err := a.AddUser(ctx, "user"+string(rune('a'+i)), "a visitor password"); err != nil {
			t.Fatal(err)
		}
	}
	err = a.AddUser(ctx, "onemore", "a visitor password")
	if !errors.As(err, &ae) || ae.Code != app.CodeInvalid || !strings.Contains(ae.Msg, "at most 12 share users") {
		t.Fatalf("13th user: %v", err)
	}
}

// Visitors will type real passwords. Through the whole web flow, none may
// reach a file in the demo directory or the log, in any form we can grep for.
func TestPasswordNeverStored(t *testing.T) {
	a, dir := open(t)
	var logs bytes.Buffer
	srv := web.New(a, "", false, "test", log.New(&logs, "", 0))
	srv.Demo = true
	h := srv.Handler()
	do := func(method, path, body, cookie string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "diskyard_session", Value: cookie})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	w := do("POST", "/api/login", `{"password":"login-secret-Xq7"}`, "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("login: %d", w.Code)
	}
	cookie := w.Result().Cookies()[0].Value
	passwords := []string{"login-secret-Xq7", "first-secret-Zp4", "second-secret-Wk9"}
	if w := do("POST", "/api/users", `{"name":"visitor","password":"first-secret-Zp4"}`, cookie); w.Code != http.StatusNoContent {
		t.Fatalf("add user: %d %s", w.Code, w.Body)
	}
	if w := do("PUT", "/api/users/visitor/password", `{"password":"second-secret-Wk9"}`, cookie); w.Code != http.StatusNoContent {
		t.Fatalf("change password: %d %s", w.Code, w.Body)
	}
	if w := do("PUT", "/api/users/alice/password", `{"password":"second-secret-Wk9"}`, cookie); w.Code != http.StatusNoContent {
		t.Fatalf("change seed password: %d %s", w.Code, w.Body)
	}
	grep := func(when string) {
		files := 0
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			files++
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, pw := range passwords {
				if bytes.Contains(data, []byte(pw)) {
					t.Errorf("%s: %s holds a password", when, path)
				}
			}
			return nil
		})
		if err != nil || files == 0 {
			t.Fatalf("%s: walk: %d files, %v", when, files, err)
		}
	}
	grep("after the changes")
	if _, err := Reset(ctx, a); err != nil {
		t.Fatal(err)
	}
	grep("after a reset")
	for _, pw := range passwords {
		if strings.Contains(logs.String(), pw) {
			t.Errorf("log holds a password:\n%s", logs.String())
		}
	}
	// What the fake host records for a user is the same whatever the
	// password, so nothing can be derived from it.
	data, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var accounts map[string]map[string]any
	if err := json.Unmarshal(data, &accounts); err != nil {
		t.Fatal(err)
	}
	for name, acc := range accounts {
		for k := range acc {
			if k != "uid" && k != "comment" && k != "samba" {
				t.Errorf("%s: unexpected field %q", name, k)
			}
		}
	}
}

// Nothing a visitor can see names the demo's temporary directory.
func TestNoTempPathShown(t *testing.T) {
	a, dir := open(t)
	srv := web.New(a, "", false, "test", log.New(io.Discard, "", 0))
	srv.Demo = true
	h := srv.Handler()
	do := func(method, path, body, cookie string) string {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "diskyard_session", Value: cookie})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if strings.Contains(w.Body.String(), dir) {
			t.Errorf("%s %s shows the demo directory: %s", method, path, w.Body)
		}
		for _, c := range w.Result().Cookies() {
			if c.Name == "diskyard_session" {
				return c.Value
			}
		}
		return w.Body.String()
	}
	do("GET", "/api/session", "", "")
	cookie := do("POST", "/api/login", "", "")
	state := do("GET", "/api/state", "", cookie)
	for _, want := range []string{`"path":"/mnt/media"`, `"shareRoots":["/mnt","/srv"]`, `"path":"/etc/samba/diskyard.conf"`, `include = /etc/samba/diskyard.conf`} {
		if !strings.Contains(state, want) {
			t.Errorf("state lacks %s", want)
		}
	}
	share := func(path string) string {
		return `{"name":"x","path":"` + path + `","smb":{"enabled":true,"browseable":true,"access":"public","users":{}},"nfs":{"enabled":false,"clients":[]}}`
	}
	if out := do("POST", "/api/preview", `{"share":`+share("/mnt/photos")+`,"original":""}`, cookie); !strings.Contains(out, "path = /mnt/photos") {
		t.Errorf("preview: %s", out)
	}
	for path, want := range map[string]string{
		"/mnt/nowhere": "/mnt/nowhere doesn't exist",
		"/mnt/../etc":  "write the path as /etc",
		"/etc":         "outside the allowed share roots",
	} {
		if out := do("POST", "/api/shares", `{"revision":1,"share":`+share(path)+`}`, cookie); !strings.Contains(out, want) {
			t.Errorf("%s: %s", path, out)
		}
	}
	do("GET", "/api/audit", "", cookie)
}

// The status samples are written relative to the time of each reset, so the
// demo does not age into a stale backup or an overdue scrub.
func TestResetRewritesHealthSamples(t *testing.T) {
	a, _ := open(t)
	old := time.Now().Add(-90 * 24 * time.Hour)
	if err := writeHealth(a.Sys.Root, old); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(a.Sys.Root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	oldScrub := old.Add(-7 * 24 * time.Hour).Local().Format("Mon Jan _2 15:04:05 2006")
	if !strings.Contains(read("fake/zpool-status.txt"), oldScrub) {
		t.Fatal("old sample not written")
	}
	oldRestic := read("fake/restic-offsite.json")
	if _, err := Reset(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read("fake/zpool-status.txt"), oldScrub) || read("fake/restic-offsite.json") == oldRestic {
		t.Fatal("reset did not write the samples again")
	}
}

// The demo's clients page shows exactly the seeded sessions, read by the
// real parser through the fake host, without the demo directory.
func TestDemoClients(t *testing.T) {
	a, dir := open(t)
	srv := web.New(a, "", false, "test", log.New(io.Discard, "", 0))
	srv.Demo = true
	h := srv.Handler()
	get := func(path, cookie string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.AddCookie(&http.Cookie{Name: "diskyard_session", Value: cookie})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	login := httptest.NewRecorder()
	h.ServeHTTP(login, httptest.NewRequest("POST", "/api/login", nil))
	cookie := login.Result().Cookies()[0].Value

	w := get("/api/clients", cookie)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), dir) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var v struct {
		SMB []struct {
			User, Address, ClientName, Protocol string
			Encrypted, Signed                   bool
			Shares                              []struct{ Name, Since string }
			OpenFiles                           int
		}
		NFS []struct {
			Address, Name, State string
			MinorVersion         *int
		}
		Sources []struct {
			Name      string
			Available bool
			Error     string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range v.SMB {
		var shares []string
		for _, sh := range s.Shares {
			since, err := time.Parse(time.RFC3339, sh.Since)
			if err != nil || time.Since(since) > 3*time.Hour || time.Since(since) < 0 {
				t.Errorf("%s %s since %q", s.User, sh.Name, sh.Since)
			}
			shares = append(shares, sh.Name)
		}
		got = append(got, fmt.Sprintf("%s %s %q %s enc=%v sign=%v %s files=%d", s.User, s.Address, s.ClientName, s.Protocol, s.Encrypted, s.Signed, strings.Join(shares, ","), s.OpenFiles))
	}
	for _, n := range v.NFS {
		got = append(got, fmt.Sprintf("nfs %s %q %s 4.%d", n.Address, n.Name, n.State, *n.MinorVersion))
	}
	sort.Strings(got)
	want := []string{
		`alice 192.0.2.21 "" SMB3_11 enc=true sign=false documents,media files=3`,
		`bob 192.0.2.34 "" SMB3_11 enc=false sign=true documents files=0`,
		`nfs 192.0.2.52 "Linux NFSv4.2 media-player" confirmed 4.2`,
		`scanner 192.0.2.40 "SCANNER" NT1 enc=false sign=true scans files=0`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, s := range v.Sources {
		if !s.Available || s.Error != "" {
			t.Errorf("source %+v", s)
		}
	}
}

// The demo never configures alerts, never builds a Notifier (so it cannot
// send anything anywhere), and lists the demo's problems as they stand.
func TestDemoAlertsNeverSend(t *testing.T) {
	a, dir := open(t)
	if a.Sys.Cfg.Alerts != nil {
		t.Fatal("the demo has an alerts block")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := a.RunBackups(runCtx); err != nil {
		t.Fatal(err)
	}
	a.RunAlerts(runCtx) // returns at once without an alerts block
	srv := web.New(a, "", false, "test", log.New(io.Discard, "", 0))
	srv.Demo = true
	h := srv.Handler()
	login := httptest.NewRecorder()
	h.ServeHTTP(login, httptest.NewRequest("POST", "/api/login", nil))
	cookie := login.Result().Cookies()[0].Value
	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.AddCookie(&http.Cookie{Name: "diskyard_session", Value: cookie})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if strings.Contains(w.Body.String(), dir) {
			t.Errorf("%s shows the demo directory: %s", path, w.Body)
		}
		return w
	}
	var body string
	deadline := time.Now().Add(10 * time.Second)
	for {
		w := do("GET", "/api/alerts")
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		body = w.Body.String()
		if strings.Contains(body, "backup:local:stale") || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	var v app.AlertsView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, c := range v.Current {
		keys = append(keys, c.Key)
		if c.Since != nil || c.Announced {
			t.Errorf("%s: since %v announced %v", c.Key, c.Since, c.Announced)
		}
	}
	if v.Configured || len(v.Destinations) != 0 || strings.Join(keys, ",") != `disk:WD-DEMO0003:reallocated,backup:local:stale,remote:mnt-archive\x2dserver:down` {
		t.Errorf("alerts view: %s", body)
	}
	if w := do("POST", "/api/alerts/test"); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "aren't set up") {
		t.Errorf("test in the demo: %d %s", w.Code, w.Body)
	}
	// Visitors cannot set where alerts go, a heartbeat, or test either.
	for _, p := range []string{
		`POST /api/settings/alerts/destinations {"kind":"json","name":"phone","secrets":{"url":"https://hooks.example.com/x"}}`,
		`PUT /api/settings/heartbeat {"kind":"uptime-kuma","secrets":{"url":"https://status.example.com/api/push/x"}}`,
		`PUT /api/settings/alerts/remind {"remindHours":2}`,
		`POST /api/settings/alerts/destinations/webhook:phone/test {}`,
		`POST /api/settings/heartbeat/test {}`,
	} {
		mp, body, _ := strings.Cut(p, " {")
		method, path, _ := strings.Cut(mp, " ")
		req := httptest.NewRequest(method, path, strings.NewReader("{"+body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "diskyard_session", Value: cookie})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "demo sends nothing") {
			t.Errorf("%s in the demo: %d %s", mp, w.Code, w.Body)
		}
	}
	if _, err := os.Stat(a.SecretsPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the demo made a secrets directory: %v", err)
	}
	if _, err := os.Stat(a.SettingsPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the demo wrote settings: %v", err)
	}
	if n := app.NotifiersMade(); n != 0 {
		t.Errorf("the demo built %d alert Notifiers", n)
	}
	if _, err := os.Stat(a.AlertsPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the demo wrote alert state: %v", err)
	}
}

// Visitors may create at most MaxFolders folders; a reset removes them and
// puts back the mode of a sample folder a visitor changed.
func TestDemoFolders(t *testing.T) {
	a, _ := open(t)
	for i := range MaxFolders {
		if err := a.CreateFolder(ctx, fmt.Sprintf("/mnt/photos/v%02d", i), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.CreateFolder(ctx, "/mnt/extra", "", ""); err == nil || !strings.Contains(err.Error(), "at most 24 new folders") {
		t.Fatalf("%v", err)
	}
	if err := a.SetFolderPermissions(ctx, "/mnt/media", "users", "0700"); err == nil {
		t.Fatal("0700 is not an offered mode")
	}
	if err := a.SetFolderPermissions(ctx, "/mnt/media", "users", "0770"); err != nil {
		t.Fatal(err)
	}
	if _, err := Reset(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.Sys.HostPath("/mnt/photos/v00")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a visitor's folder survived the reset: %v", err)
	}
	if fi, err := os.Stat(a.Sys.HostPath("/mnt/media")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("media after reset: %v %v", fi.Mode(), err)
	}
	if n, _ := a.Sys.CreatedFolders(); n != 0 {
		t.Errorf("%d created after reset", n)
	}
	l, err := a.Folders(ctx, "/mnt/media")
	if err != nil || l.Owner.Group == "users" && l.Owner.Owner == "root" {
		t.Errorf("recorded owner survived the reset: %+v %v", l.Owner, err)
	}
	if err := a.CreateFolder(ctx, "/mnt/again", "", ""); err != nil {
		t.Errorf("after reset: %v", err)
	}
}

// The sample folders have plausible permissions, a visitor's change to
// them and to everything inside is pretended, and a reset puts them back.
func TestDemoFolderPermissions(t *testing.T) {
	a, _ := open(t)
	v, err := a.FolderPermissions(ctx, "/mnt/documents")
	if err != nil {
		t.Fatal(err)
	}
	if v.Owner.Name != "alice" || v.Group.Name != "family" || v.Mode != "2770" || !v.NewFilesTakeGroup ||
		len(v.Entries) != 1 || v.Entries[0].Who.Name != "bob" || v.Entries[0].Level.Can != "r" || v.Defaults == nil || !v.CanChange {
		t.Fatalf("documents: %+v", v)
	}
	if len(v.Notes) == 0 || !strings.Contains(strings.Join(v.Notes, " "), "Windows permissions") {
		t.Errorf("notes %q", v.Notes)
	}
	s, err := a.FolderPermissions(ctx, "/mnt/scans")
	if err != nil || s.Owner.Name != "scanner" || len(s.Entries) != 1 || s.Entries[0].Who.Name != "alice" {
		t.Fatalf("scans: %+v %v", s, err)
	}
	res, err := a.ChangeFolderPermissions(ctx, app.PermRequest{Path: "/mnt/documents", Version: v.Version, Recursive: true,
		Change: model.PermChange{Grant: []model.PermEntry{{Kind: model.PermUser, Name: "bob", Can: model.CanReadWrite}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.WaitPermRun(ctx); err != nil {
		t.Fatal(err)
	}
	if res.Run == nil || res.Run.Total != 7 { // Taxes, Letters and 2026, and the four files in them and beside them
		t.Fatalf("%+v", res.Run)
	}
	if tx, err := a.FolderPermissions(ctx, "/mnt/documents/Taxes"); err != nil || tx.Entries[0].Level.Can != "rw" {
		t.Fatalf("taxes: %+v %v", tx.Entries, err)
	}
	if _, err := Reset(ctx, a); err != nil {
		t.Fatal(err)
	}
	if tx, err := a.FolderPermissions(ctx, "/mnt/documents/Taxes"); err != nil || tx.Entries[0].Level.Can != "r" || tx.Mode != "2750" {
		t.Errorf("after reset: %+v %v", tx, err)
	}
}

// The demo's pools offer their operations, with schedules and a history
// that holds one refused sync and the forced sync after it, and no problem
// comes of them.
func TestDemoMaintenance(t *testing.T) {
	a, _ := open(t)
	v, err := a.Storage(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	pools := map[string]app.PoolView{}
	for _, p := range v.Pools {
		pools[p.Name] = p
	}
	tank, md, sr := pools["tank"], pools["md0"], pools["snapraid"]
	if len(tank.Operations) != 1 || tank.Operations[0].Schedule == nil || tank.Operations[0].LastRun == nil || tank.Operations[0].LastRun.Outcome != "ok" || !tank.Operations[0].CanStart {
		t.Errorf("tank %+v", tank.Operations)
	}
	if len(md.Operations) != 1 || md.Operations[0].Name != "check" || !md.Operations[0].CanStart || md.Operations[0].Schedule != nil || md.Operations[0].LastRun == nil {
		t.Errorf("md0 %+v", md.Operations)
	}
	if len(sr.Operations) != 2 || sr.Operations[0].Schedule == nil || sr.Operations[1].Schedule == nil || sr.State != "healthy" {
		t.Errorf("snapraid %s %+v", sr.State, sr.Operations)
	}
	h, err := a.PoolHistory(ctx, "tank")
	if err != nil || len(h) != 4 {
		t.Errorf("tank history %d %v", len(h), err)
	}
	h, err = a.PoolHistory(ctx, "snapraid")
	if err != nil {
		t.Fatal(err)
	}
	refused, forced := 0, 0
	for _, r := range h {
		if r.Outcome == "refused" && strings.Contains(r.Result, "212 files would be removed") {
			refused++
		}
		if r.Force && r.Outcome == "ok" && r.By != "" {
			forced++
		}
	}
	if refused != 1 || forced != 1 {
		t.Errorf("refused %d forced %d in %d runs", refused, forced, len(h))
	}
	for _, p := range v.Problems {
		if strings.Contains(p, "maintenance") || strings.Contains(p, "refused") {
			t.Errorf("problem %q", p)
		}
	}
	if lg, err := a.PoolLog(ctx, "snapraid", "sync"); err != nil || lg.Text == "" {
		t.Errorf("log %+v %v", lg, err)
	}
}

// The demo has hand-written shares to import: projects maps cleanly (with
// its NFS export), photos-old cannot be imported; importing projects
// leaves the notice to remove the lines, and a reset brings the files back.
func TestDemoImport(t *testing.T) {
	a, _ := open(t)
	v, err := a.ImportPreview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]app.ImportItem{}
	for _, it := range v.Items {
		status[it.Name] = it
	}
	p, old := status["projects"], status["photos-old"]
	if len(v.Items) != 2 || p.Status != "ready" || p.NFS == nil || p.Share.SMB.Extra["veto files"] == "" || p.Share.SMB.Extra["hosts allow"] != "192.0.2.0/24" ||
		old.Status != "blocked" || !strings.Contains(strings.Join(old.Problems, " "), "root preexec") || len(v.Errors) != 0 {
		t.Fatalf("%+v", v)
	}
	res, err := a.Import(ctx, v.Revision, []string{"projects"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Imported) != 1 || len(res.Imported[0].RemoveFrom) != 2 {
		t.Fatalf("%+v", res)
	}
	st, _ := a.Read(ctx)
	if len(st.Status.Duplicates) != 2 {
		t.Errorf("duplicates %+v", st.Status.Duplicates)
	}
	if _, err := Reset(ctx, a); err != nil {
		t.Fatal(err)
	}
	if v, err := a.ImportPreview(ctx); err != nil || len(v.Items) != 2 || v.Items[0].Status == "blocked" && v.Items[1].Status == "blocked" {
		t.Errorf("after reset %+v %v", v, err)
	}
}

// The demo's other host operations answer without touching anything.
func TestDemoHostOperations(t *testing.T) {
	a, _ := open(t)
	got, err := a.TestSSH(ctx, "offsite")
	if err != nil || len(got.Results) == 0 || !got.Results[0].OK {
		t.Fatalf("test-ssh %+v %v", got, err)
	}
	au, err := a.ShareAudit(ctx, "documents", 100)
	if err != nil || !au.Enabled || len(au.Lines) != 4 || au.Lines[0].Operation != "mkdirat" || au.Lines[0].Path != "Taxes/2026" ||
		au.Lines[1].Path != "Scan 0412.pdf|Taxes/2026/Receipts.pdf" {
		t.Fatalf("audit %+v %v", au, err)
	}
	if s, err := a.StartService(ctx, "smb"); err != nil || s.Active != "active" {
		t.Errorf("start %+v %v", s, err)
	}
	opts := a.SMBOptions()
	if len(opts.Options) == 0 {
		t.Error("no options")
	}
}
