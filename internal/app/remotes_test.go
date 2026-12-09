package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/sched"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// remoteApp is an App on a fresh fake host.
func remoteApp(t *testing.T) *App {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := sys.Runner.(*system.DevRunner).ResetAccounts("alice", "bob"); err != nil {
		t.Fatal(err)
	}
	return New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)})
}

func pw(s string) *string { return &s }

func smbInput(where, password string) RemoteInput {
	return RemoteInput{Remote: model.Remote{Protocol: model.RemoteSMB, Server: "nas.example.com", Share: "Photos",
		MountPoint: where, User: "alice", Owner: "alice", Group: "users"}, Password: pw(password)}
}

// audit is the audit log's text.
func auditText(t *testing.T, a *App) string {
	t.Helper()
	data, err := os.ReadFile(a.AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// secrets lists the files under secrets/.
func secrets(t *testing.T, a *App) []string {
	t.Helper()
	entries, err := os.ReadDir(a.SecretsPath())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, filepath.Join(a.SecretsPath(), e.Name()))
	}
	return out
}

func TestRemoteAddEditRemove(t *testing.T) {
	a := remoteApp(t)
	v, err := a.AddRemote(ctx, smbInput("/srv/old-photos/", " first password "))
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != `srv-old\x2dphotos` || v.MountPoint != "/srv/old-photos" || v.State != system.RemoteConnected || !v.Secrets["password"] || v.SizeBytes == nil || !v.MadeFolder {
		t.Fatalf("%+v", v)
	}
	sec := secrets(t, a)
	if len(sec) != 1 {
		t.Fatalf("secrets %v", sec)
	}
	if fi, err := os.Stat(sec[0]); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file mode: %v %v", fi, err)
	}
	if data, _ := os.ReadFile(sec[0]); string(data) != "username=alice\npassword= first password \n" {
		t.Errorf("credentials %q", data)
	}
	if got, err := a.RemoteSettings(v.ID); err != nil || got.Share != "Photos" {
		t.Errorf("settings %+v %v", got, err)
	}
	unit, err := os.ReadFile(a.Sys.HostPath(system.RemoteUnitDir + "/" + v.ID + ".mount"))
	if err != nil || !strings.Contains(string(unit), "credentials="+sec[0]+",uid=1001,") || strings.Contains(string(unit), "first password") {
		t.Errorf("unit:\n%s %v", unit, err)
	}

	// Edit, keeping the password: a new credentials file with the same
	// password, the old one gone.
	in := RemoteInput{Remote: v.Remote}
	in.ReadOnly = true
	v2, err := a.SetRemote(ctx, v.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	sec2 := secrets(t, a)
	if !v2.ReadOnly || v2.State != system.RemoteConnected || len(sec2) != 1 || sec2[0] == sec[0] {
		t.Fatalf("%+v %v", v2, sec2)
	}
	if data, _ := os.ReadFile(sec2[0]); !strings.Contains(string(data), "password= first password \n") {
		t.Errorf("the kept password: %q", data)
	}
	// Nothing changed: nothing is rewritten or reconnected.
	if _, err := a.SetRemote(ctx, v.ID, RemoteInput{Remote: v2.Remote}); err != nil {
		t.Fatal(err)
	}
	if s := secrets(t, a); len(s) != 1 || s[0] != sec2[0] {
		t.Errorf("secrets after no change %v", s)
	}
	// Another server needs the password typed again.
	moved := RemoteInput{Remote: v2.Remote}
	moved.Server = "files.example.com"
	_, err = a.SetRemote(ctx, v.ID, moved)
	wantCode(t, err, CodeInvalid, "password must be typed again")
	// A wrong new password: refused with the hint, the old settings stay.
	wrong := RemoteInput{Remote: v2.Remote, Password: pw("a wrong password")}
	wrong.ReadOnly = false
	_, err = a.SetRemote(ctx, v.ID, wrong)
	wantCode(t, err, CodeInvalid, "refused the user name or password")
	if strings.Contains(err.Error(), "a wrong password") {
		t.Errorf("the password is in the error: %v", err)
	}
	if got, _ := a.RemoteSettings(v.ID); !got.ReadOnly {
		t.Errorf("a failed change was recorded: %+v", got)
	}
	if s := secrets(t, a); len(s) != 1 || s[0] != sec2[0] {
		t.Errorf("secrets after a failed change %v", s)
	}
	if v, _ := a.Remotes(ctx, true); v.Remotes[0].State != system.RemoteConnected {
		t.Errorf("not connected again after a failed change: %+v", v.Remotes[0])
	}
	// The mount point and the protocol cannot change.
	other := RemoteInput{Remote: v2.Remote}
	other.MountPoint = "/srv/elsewhere"
	_, err = a.SetRemote(ctx, v.ID, other)
	wantCode(t, err, CodeInvalid, "cannot be changed")

	if err := a.RemoveRemote(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if s := secrets(t, a); len(s) != 0 {
		t.Errorf("secrets left %v", s)
	}
	if _, err := os.Stat(a.Sys.HostPath("/srv/old-photos")); !os.IsNotExist(err) {
		t.Errorf("folder left: %v", err)
	}
	if v, err := a.Remotes(ctx, true); err != nil || len(v.Remotes) != 0 {
		t.Errorf("%+v %v", v, err)
	}
	wantCode(t, a.RemoveRemote(ctx, v.ID), CodeNotFound)

	log := auditText(t, a)
	for _, want := range []string{`"remote.add"`, `"remote.change"`, `"remote.remove"`, `/srv/old-photos: read-only`, "password replaced"} {
		if !strings.Contains(log, want) {
			t.Errorf("audit lacks %s:\n%s", want, log)
		}
	}
	for _, secret := range []string{"first password", "a wrong password", "credentials="} {
		if strings.Contains(log, secret) {
			t.Errorf("audit holds %q:\n%s", secret, log)
		}
	}
}

func TestRemoteAddFailureLeavesNothing(t *testing.T) {
	a := remoteApp(t)
	_, err := a.AddRemote(ctx, smbInput("/srv/new", "a wrong password"))
	wantCode(t, err, CodeInvalid, "It did not connect", "Permission denied", "refused the user name or password")
	if strings.Contains(err.Error(), "a wrong password") {
		t.Errorf("password in %v", err)
	}
	if s := secrets(t, a); len(s) != 0 {
		t.Errorf("credentials left %v", s)
	}
	if _, err := os.Stat(a.Sys.HostPath("/srv/new")); !os.IsNotExist(err) {
		t.Errorf("folder left: %v", err)
	}
	if v, _ := a.Remotes(ctx, true); len(v.Remotes) != 0 {
		t.Errorf("recorded %+v", v.Remotes)
	}
	if log := auditText(t, a); !strings.Contains(log, `"remote.add"`) || strings.Contains(log, "wrong password") {
		t.Errorf("audit:\n%s", log)
	}
}

func TestRemoteAddRefusals(t *testing.T) {
	a := remoteApp(t)
	sh := model.Share{Name: "media", Path: "/srv/media", SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic, Users: map[string]string{}},
		NFS: model.NFS{Clients: []model.NFSClient{}}}
	if err := os.MkdirAll(a.Sys.HostPath("/srv/media/inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		in   RemoteInput
		want string
	}{
		"no password":    {smbInput("/srv/x", ""), "Type the password"},
		"share folder":   {smbInput("/srv/media", "p"), "is the folder of share media"},
		"inside share":   {smbInput("/srv/media/inner/x", "p"), "inside the folder of share media"},
		"holds share":    {smbInput("/srv", "p"), "holds the folder of share media"},
		"root owner":     {func() RemoteInput { i := smbInput("/srv/x", "p"); i.Owner = "root"; return i }(), "never appear to belong to root"},
		"unknown owner":  {func() RemoteInput { i := smbInput("/srv/x", "p"); i.Owner = "carol"; return i }(), `"carol" is not a user`},
		"smb1":           {func() RemoteInput { i := smbInput("/srv/x", "p"); i.Version = "1.0"; return i }(), "SMB1 is never used"},
		"nfs password":   {RemoteInput{Remote: model.Remote{Protocol: model.RemoteNFS, Server: "192.0.2.1", Export: "/x", MountPoint: "/srv/x"}, Password: pw("p")}, "takes no password"},
		"password lines": {smbInput("/srv/x", "a\nb"), "one line"},
		"outside":        {smbInput("/etc/x", "p"), ""},
	} {
		_, err := a.AddRemote(ctx, c.in)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if s := secrets(t, a); len(s) != 0 {
		t.Errorf("credentials left %v", s)
	}
	// A folder holding a share's folder: /srv/media's parent.
	in := smbInput("/srv/media2", "p")
	if _, err := a.AddRemote(ctx, in); err != nil {
		t.Fatal(err)
	}
	inside := smbInput("/srv/media2/x", "p")
	_, err := a.AddRemote(ctx, inside)
	wantCode(t, err, CodeInvalid, "one inside the other")
	// The mount helper missing names the package.
	fake := a.Sys.Remotes.(*system.FakeRemotes)
	data, _ := os.ReadFile(fake.File)
	var m map[string]any
	if err := sched.StrictJSON(data, &m); err != nil {
		t.Fatal(err)
	}
	m["missing"] = []string{"nfs"}
	if err := sched.WriteJSON(fake.File, m); err != nil {
		t.Fatal(err)
	}
	_, err = a.AddRemote(ctx, RemoteInput{Remote: model.Remote{Protocol: model.RemoteNFS, Server: "192.0.2.1", Export: "/x", MountPoint: "/srv/nfs"}})
	wantCode(t, err, CodeInvalid, "cannot mount NFS folders yet", "nfs-")
	if v, _ := a.Remotes(ctx, true); v.Tools["nfs"].Installed || !v.Tools["smb"].Installed {
		t.Errorf("tools %+v", v.Tools)
	}
}

// Shares on remote folders: NFS is refused, SMB warns; a share uses the
// folder, so removing it is refused, naming the share; a folder that goes
// down with a share on it is a failed problem.
func TestRemoteShares(t *testing.T) {
	a := remoteApp(t)
	smb, err := a.AddRemote(ctx, smbInput("/srv/photos", "p"))
	if err != nil {
		t.Fatal(err)
	}
	nfs, err := a.AddRemote(ctx, RemoteInput{Remote: model.Remote{Protocol: model.RemoteNFS, Server: "192.0.2.10", Export: "/archive", MountPoint: "/srv/archive"}})
	if err != nil {
		t.Fatal(err)
	}
	share := func(name, path string, nfsOn bool) model.Share {
		sh := model.Share{Name: name, Path: path, SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic, Users: map[string]string{}},
			NFS: model.NFS{Clients: []model.NFSClient{}}}
		if nfsOn {
			sh.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.0/24", Squash: model.SquashRoot}}}
		}
		return sh
	}
	_, err = a.CreateShare(ctx, 0, share("archive", "/srv/archive", true))
	wantCode(t, err, CodeInvalid, "does not export an NFS mount again over NFS", "exports(5)")
	_, err = a.CreateShare(ctx, 0, share("photos", "/srv/photos", true))
	wantCode(t, err, CodeInvalid, "cannot export an SMB mount")
	res, err := a.CreateShare(ctx, 0, share("photos", "/srv/photos", false))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "every file travels twice") {
		t.Errorf("warnings %v", res.Warnings)
	}
	err = a.RemoveRemote(ctx, smb.ID)
	wantCode(t, err, CodeInUse, "in use by share photos")
	if v, _ := a.Remotes(ctx, true); v.Remotes[1].ID != smb.ID || strings.Join(v.Remotes[1].Shares, ",") != "photos" {
		t.Errorf("shares on it %+v", v.Remotes)
	}

	// The SMB folder goes down: a failed problem naming the share; the NFS
	// one going down is degraded.
	fake := a.Sys.Remotes.(*system.FakeRemotes)
	for _, id := range []string{smb.ID, nfs.ID} {
		if _, err := fake.Systemctl(ctx, "stop", "--", id+".mount"); err != nil {
			t.Fatal(err)
		}
	}
	// The monitor reads them again every minute; here, now.
	if _, err := a.Remotes(ctx, true); err != nil {
		t.Fatal(err)
	}
	h, err := a.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	levels := map[string]string{}
	for _, p := range h.Problems {
		if p.Source == "remotes" {
			levels[p.Key] = p.Level
			if p.Key == "remote:"+smb.ID+":shares-down" && !strings.Contains(p.Message, "Share photos cannot be reached") {
				t.Errorf("message %q", p.Message)
			}
		}
	}
	if levels["remote:"+smb.ID+":shares-down"] != HealthFailed || levels["remote:"+nfs.ID+":down"] != HealthDegraded {
		t.Errorf("levels %v status %s", levels, h.Status)
	}
	if _, err := a.ConnectRemote(ctx, nfs.ID); err != nil {
		t.Fatal(err)
	}
	if v, _ := a.Remotes(ctx, true); v.Remotes[0].State != system.RemoteConnected {
		t.Errorf("after connect %+v", v.Remotes[0])
	}
}

// The web service hands every change to diskyard-remote@.service; the
// helper takes the request, checks it against the record and makes it.
func TestRemoteHelperRun(t *testing.T) {
	a := remoteApp(t)
	v, err := a.AddRemote(ctx, smbInput("/srv/photos", "p"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := a.loadRemotes()
	if err != nil {
		t.Fatal(err)
	}
	req, err := a.remoteRequestOf(ctx, list[0])
	if err != nil {
		t.Fatal(err)
	}
	dir := a.remoteReqDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id := "abcdefghijklmnop"
	run := func(r remoteRequest) remoteResult {
		t.Helper()
		if err := sched.WriteJSON(filepath.Join(dir, id+".json"), r); err != nil {
			t.Fatal(err)
		}
		if err := a.RemoteHelperRun(ctx, id); err != nil {
			t.Fatal(err)
		}
		var res remoteResult
		data, _ := os.ReadFile(filepath.Join(dir, id+".result.json"))
		if err := sched.StrictJSON(data, &res); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, id+".json")); !os.IsNotExist(err) {
			t.Error("the request was left behind")
		}
		return res
	}
	// A folder that is not the one the record lists is refused.
	forged := req
	forged.Remote.Server = "evil.example.com"
	if res := run(remoteRequest{Op: opRemoteRemove, Old: &forged}); res.OK || !strings.Contains(res.Message, "not the one diskyard's record lists") {
		t.Errorf("forged: %+v", res)
	}
	forged = req
	forged.Spec.Credentials = "/etc/shadow"
	if res := run(remoteRequest{Op: opRemoteConnect, Old: &forged}); res.OK || !strings.Contains(res.Message, "credentials file") {
		t.Errorf("other credentials: %+v", res)
	}
	add := req
	add.Remote.MountPoint, add.Spec.Credentials = "/srv/other", "/etc/shadow"
	if res := run(remoteRequest{Op: opRemoteAdd, New: &add}); res.OK || !strings.Contains(res.Message, "not one diskyard made") {
		t.Errorf("add with any file: %+v", res)
	}
	if res := run(remoteRequest{Op: "format", Old: &req}); res.OK || res.Code != CodeInvalid {
		t.Errorf("unknown op: %+v", res)
	}
	// The real one works.
	if res := run(remoteRequest{Op: opRemoteConnect, Old: &req}); !res.OK {
		t.Errorf("connect: %+v", res)
	}
	if err := a.RemoteHelperRun(ctx, "../../etc/passwd"); err == nil {
		t.Error("a path as the id")
	}
	_ = v
}

// The demo's refusal, and a record that cannot be read is an error, never
// an empty list.
func TestRemoteRecord(t *testing.T) {
	a := remoteApp(t)
	if err := os.WriteFile(a.remotesPath(), []byte(`{"version":1,"remotes":[{"protocol":"smb"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Remotes(ctx, true); err == nil || !strings.Contains(err.Error(), "is damaged") {
		t.Errorf("%v", err)
	}
	_, err := a.AddRemote(ctx, smbInput("/srv/x", "p"))
	wantCode(t, err, CodeInternal, "is damaged")
	h, err := a.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range h.Problems {
		found = found || p.Key == "remote:unreadable"
	}
	if !found {
		t.Errorf("problems %+v", h.Problems)
	}
	if err := os.Remove(a.remotesPath()); err != nil {
		t.Fatal(err)
	}
	a.NoOutbound = true
	_, err = a.AddRemote(ctx, smbInput("/srv/x", "p"))
	wantCode(t, err, CodeInvalid, "This demo connects to no other server")
}
