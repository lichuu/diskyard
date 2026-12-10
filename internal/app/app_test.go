package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

var ctx = context.Background()

type fixture struct {
	app    *App
	runner *system.DevRunner
	dir    string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"mnt/media", "mnt/photos", "etc/samba"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := system.NewDevRunner()
	cfg := system.DevConfig(dir)
	if err := os.WriteFile(cfg.SambaMain, []byte("[global]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := New(&system.System{Cfg: cfg, Runner: r}, &store.Store{Path: cfg.StateFile})
	return &fixture{app: a, runner: r, dir: dir}
}

func (f *fixture) share(name, sub string) model.Share {
	return model.Share{
		Name: name, Path: filepath.Join(f.dir, "mnt", sub),
		SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic},
	}
}

func (f *fixture) addUser(t *testing.T, name string) {
	t.Helper()
	if err := f.app.AddUser(ctx, name, "a good password"); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) state(t *testing.T) model.State {
	t.Helper()
	st, err := f.app.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func fileOrEmpty(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func wantCode(t *testing.T, err error, code string, contains ...string) {
	t.Helper()
	var ae *Error
	if !errors.As(err, &ae) || ae.Code != code {
		t.Fatalf("want %s error, got %v", code, err)
	}
	for _, c := range contains {
		if !strings.Contains(ae.Msg, c) {
			t.Fatalf("error %q does not mention %q", ae.Msg, c)
		}
	}
}

func TestCreateShare(t *testing.T) {
	f := newFixture(t)
	res, err := f.app.CreateShare(ctx, 0, f.share("media", "media"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Revision != 1 || res.Warnings == nil {
		t.Fatalf("result %+v", res)
	}
	st := f.state(t)
	if st.Revision != 1 || len(st.Shares) != 1 || st.Shares[0].Name != "media" {
		t.Fatalf("stored %+v", st)
	}
	if !strings.Contains(fileOrEmpty(f.app.Sys.Cfg.SambaInclude), "[media]") {
		t.Fatal("include file not written")
	}
	fi, err := os.Stat(f.app.Sys.Cfg.StateFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode: %v %v", fi.Mode(), err)
	}

	_, err = f.app.CreateShare(ctx, 1, f.share("MEDIA", "photos"))
	wantCode(t, err, CodeInvalid, "already exists")
}

func TestStaleRevisionWritesNothing(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	stateBefore := fileOrEmpty(f.app.Sys.Cfg.StateFile)
	includeBefore := fileOrEmpty(f.app.Sys.Cfg.SambaInclude)
	calls := len(f.runner.Calls)

	checks := map[string]func() error{
		"create": func() error { _, err := f.app.CreateShare(ctx, 0, f.share("photos", "photos")); return err },
		"update": func() error { _, err := f.app.UpdateShare(ctx, 0, "media", f.share("films", "media")); return err },
		"delete": func() error { _, err := f.app.DeleteShare(ctx, 7, "media"); return err },
		"apply":  func() error { _, err := f.app.Reapply(ctx, 0); return err },
	}
	for name, run := range checks {
		t.Run(name, func(t *testing.T) {
			wantCode(t, run(), CodeStale)
		})
	}
	if fileOrEmpty(f.app.Sys.Cfg.StateFile) != stateBefore || fileOrEmpty(f.app.Sys.Cfg.SambaInclude) != includeBefore {
		t.Fatal("a stale request changed a file")
	}
	if len(f.runner.Calls) != calls {
		t.Fatalf("a stale request ran commands: %q", f.runner.Calls[calls:])
	}
}

func TestRename(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShare(ctx, 1, f.share("photos", "photos")); err != nil {
		t.Fatal(err)
	}
	res, err := f.app.UpdateShare(ctx, 2, "MEDIA", f.share("films", "media"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Revision != 3 {
		t.Fatalf("revision %d", res.Revision)
	}
	st := f.state(t)
	if st.Find("media") >= 0 || st.Find("films") < 0 || len(st.Shares) != 2 {
		t.Fatalf("stored %+v", st.Shares)
	}
	inc := fileOrEmpty(f.app.Sys.Cfg.SambaInclude)
	if strings.Contains(inc, "[media]") || !strings.Contains(inc, "[films]") {
		t.Fatalf("include:\n%s", inc)
	}

	_, err = f.app.UpdateShare(ctx, 3, "films", f.share("Photos", "media"))
	wantCode(t, err, CodeInvalid, "already exists")
	_, err = f.app.UpdateShare(ctx, 3, "nope", f.share("nope", "media"))
	wantCode(t, err, CodeNotFound)
	// Changing only the case of a name is a rename to itself, not a clash.
	if _, err := f.app.UpdateShare(ctx, 3, "films", f.share("Films", "media")); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteShare(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShare(ctx, 1, f.share("photos", "photos")); err != nil {
		t.Fatal(err)
	}
	res, err := f.app.DeleteShare(ctx, 2, "media")
	if err != nil {
		t.Fatal(err)
	}
	st := f.state(t)
	if res.Revision != 3 || st.Revision != 3 || len(st.Shares) != 1 || st.Shares[0].Name != "photos" {
		t.Fatalf("stored %+v", st)
	}
	if strings.Contains(fileOrEmpty(f.app.Sys.Cfg.SambaInclude), "[media]") {
		t.Fatal("deleted share still in the include file")
	}
	_, err = f.app.DeleteShare(ctx, 3, "media")
	wantCode(t, err, CodeNotFound)
}

func TestUnknownUserOnShare(t *testing.T) {
	f := newFixture(t)
	f.addUser(t, "alice")
	sh := f.share("media", "media")
	sh.SMB.Access = model.AccessPrivate
	sh.SMB.Users = map[string]string{"alice": model.PermRW, "mallory": model.PermRO}
	_, err := f.app.CreateShare(ctx, 0, sh)
	wantCode(t, err, CodeInvalid, `"mallory"`, "isn't a share user")
	if _, statErr := os.Stat(f.app.Sys.Cfg.StateFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("state saved after a refused change")
	}

	delete(sh.SMB.Users, "mallory")
	if _, err := f.app.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
}

func TestUsersCheckWithoutSamba(t *testing.T) {
	f := newFixture(t)
	f.runner.Missing = map[string]bool{"pdbedit": true}
	// No users listed: the users check is skipped and the share is created.
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	sh := f.share("photos", "photos")
	sh.SMB.Access = model.AccessSecure
	sh.SMB.Users = map[string]string{"alice": model.PermRW}
	_, err := f.app.CreateShare(ctx, 1, sh)
	wantCode(t, err, CodeInvalid, "Samba isn't installed")
}

func TestPathChecked(t *testing.T) {
	f := newFixture(t)
	sh := f.share("media", "missing")
	_, err := f.app.CreateShare(ctx, 0, sh)
	wantCode(t, err, CodeInvalid, "doesn't exist")
	sh.Path = "/etc"
	_, err = f.app.CreateShare(ctx, 0, sh)
	wantCode(t, err, CodeInvalid, "outside the allowed share roots")
	sh.Path = "relative"
	_, err = f.app.CreateShare(ctx, 0, sh)
	wantCode(t, err, CodeInvalid, "must start with /")
}

func TestDeleteUserInUse(t *testing.T) {
	f := newFixture(t)
	f.addUser(t, "alice")
	f.addUser(t, "bob")
	for i, name := range []string{"photos", "media"} {
		sh := f.share(name, name)
		sh.SMB.Access = model.AccessSecure
		sh.SMB.Users = map[string]string{"alice": model.PermRW}
		if _, err := f.app.CreateShare(ctx, i, sh); err != nil {
			t.Fatal(err)
		}
	}
	err := f.app.DeleteUser(ctx, "alice")
	wantCode(t, err, CodeInUse, "media, photos")
	if _, ok := f.runner.Accounts["alice"]; !ok {
		t.Fatal("user deleted although in use")
	}
	if err := f.app.DeleteUser(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.app.DeleteUser(ctx, "bob"), CodeNotFound)
}

func TestFailedApplyKeepsState(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	stateBefore := fileOrEmpty(f.app.Sys.Cfg.StateFile)
	includeBefore := fileOrEmpty(f.app.Sys.Cfg.SambaInclude)
	f.runner.Fail = map[string]string{"testparm": "Error loading services."}

	_, err := f.app.CreateShare(ctx, 1, f.share("photos", "photos"))
	wantCode(t, err, CodeInternal, "Samba rejected")
	if fileOrEmpty(f.app.Sys.Cfg.StateFile) != stateBefore {
		t.Fatal("state changed after a failed apply")
	}
	if fileOrEmpty(f.app.Sys.Cfg.SambaInclude) != includeBefore {
		t.Fatal("include changed after a failed apply")
	}
	if f.state(t).Revision != 1 {
		t.Fatal("revision changed after a failed apply")
	}
}

func TestReapply(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	want := fileOrEmpty(f.app.Sys.Cfg.SambaInclude)
	if err := os.WriteFile(f.app.Sys.Cfg.SambaInclude, []byte("# drifted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, err := f.app.Read(ctx)
	if err != nil || v.Status.InSync {
		t.Fatalf("drift not reported: %+v %v", v.Status, err)
	}
	res, err := f.app.Reapply(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Revision != 1 {
		t.Fatalf("re-apply changed the revision to %d", res.Revision)
	}
	if fileOrEmpty(f.app.Sys.Cfg.SambaInclude) != want {
		t.Fatal("re-apply did not rewrite the file")
	}
}

func TestPreview(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	stateBefore := fileOrEmpty(f.app.Sys.Cfg.StateFile)
	includeBefore := fileOrEmpty(f.app.Sys.Cfg.SambaInclude)
	calls := len(f.runner.Calls)

	out, err := f.app.Preview(ctx, f.share("films", "media"), "media")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Samba.Content, "[films]") || strings.Contains(out.Samba.Content, "[media]") {
		t.Fatalf("rename preview:\n%s", out.Samba.Content)
	}
	out, err = f.app.Preview(ctx, f.share("photos", "photos"), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Samba.Content, "[photos]") || !strings.Contains(out.Samba.Content, "[media]") {
		t.Fatalf("add preview:\n%s", out.Samba.Content)
	}
	bad := f.share("x", "x")
	bad.Path = "/mnt/x\n[global]"
	_, err = f.app.Preview(ctx, bad, "")
	wantCode(t, err, CodeInvalid)
	_, err = f.app.Preview(ctx, f.share("x", "x"), "nope")
	wantCode(t, err, CodeNotFound)

	if fileOrEmpty(f.app.Sys.Cfg.StateFile) != stateBefore || fileOrEmpty(f.app.Sys.Cfg.SambaInclude) != includeBefore || len(f.runner.Calls) != calls {
		t.Fatal("preview changed something")
	}
}

func TestRead(t *testing.T) {
	f := newFixture(t)
	v, err := f.app.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.Shares == nil || v.Users == nil || v.UsersError != "" || len(v.ShareRoots) != 1 {
		t.Fatalf("view %+v", v)
	}
	if v.Rendered.Samba.Path != f.app.Sys.Cfg.SambaInclude || v.Rendered.NFS.Path != f.app.Sys.Cfg.NFSExports {
		t.Fatalf("rendered paths %+v", v.Rendered)
	}
	f.runner.Missing = map[string]bool{"pdbedit": true}
	v, err = f.app.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v.Users != nil || v.UsersError == "" {
		t.Fatalf("users not reported as unreadable: %+v %q", v.Users, v.UsersError)
	}
}

func TestCorruptStateIsAnError(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(f.app.Sys.Cfg.StateFile, []byte(`{"revision": 3, "shares": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := f.app.Read(ctx)
	wantCode(t, err, CodeInternal, "Couldn't read the stored shares")
	_, err = f.app.CreateShare(ctx, 3, f.share("media", "media"))
	wantCode(t, err, CodeInternal)
	if fileOrEmpty(f.app.Sys.Cfg.StateFile) != `{"revision": 3, "shares": [` {
		t.Fatal("corrupt state file overwritten")
	}
}

func TestPreviewRunsHostChecks(t *testing.T) {
	f := newFixture(t)
	calls := len(f.runner.Calls)
	_, err := f.app.Preview(ctx, f.share("films", "missing"), "")
	wantCode(t, err, CodeInvalid, "doesn't exist")

	sh := f.share("films", "media")
	sh.SMB.Access = model.AccessSecure
	sh.SMB.Users = map[string]string{"mallory": model.PermRW}
	_, err = f.app.Preview(ctx, sh, "")
	wantCode(t, err, CodeInvalid, `"mallory"`, "isn't a share user")

	sh = f.share("films", "media")
	sh.SMB.ForceUser = "ghost"
	_, err = f.app.Preview(ctx, sh, "")
	wantCode(t, err, CodeInvalid, `force user "ghost"`)

	if _, err := os.Stat(f.app.Sys.Cfg.SambaInclude); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview wrote a file")
	}
	for _, c := range f.runner.Calls[calls:] {
		if !strings.HasPrefix(c, "pdbedit -L") && !strings.HasPrefix(c, "getent ") {
			t.Fatalf("preview ran a command that is not a read: %q", c)
		}
	}
}

func TestForceUserAndGroupMustExist(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		user, group string
		want        string
	}{
		{"ghost", "", `force user "ghost" isn't an account`},
		{"", "ghosts", `force group "ghosts" isn't a group`},
		{"nobody", "users", ""},
		{"root", "nogroup", ""},
	}
	rev := 0
	for _, tt := range tests {
		sh := f.share("media", "media")
		sh.SMB.ForceUser, sh.SMB.ForceGroup = tt.user, tt.group
		var err error
		if rev == 0 {
			_, err = f.app.CreateShare(ctx, rev, sh)
		} else {
			_, err = f.app.UpdateShare(ctx, rev, "media", sh)
		}
		if tt.want != "" {
			wantCode(t, err, CodeInvalid, tt.want)
			continue
		}
		if err != nil {
			t.Fatalf("%s/%s: %v", tt.user, tt.group, err)
		}
		rev++
	}
	// The checks are for SMB only: a disabled SMB section is not rendered.
	sh := f.share("media", "media")
	sh.SMB.Enabled, sh.SMB.ForceUser = false, "ghost"
	sh.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "*", Squash: model.SquashRoot}}}
	if _, err := f.app.UpdateShare(ctx, rev, "media", sh); err != nil {
		t.Fatal(err)
	}

	f.runner.Fail = map[string]string{"getent": "nss broken"}
	sh = f.share("photos", "photos")
	sh.SMB.ForceUser = "nobody"
	_, err := f.app.CreateShare(ctx, rev+1, sh)
	wantCode(t, err, CodeInternal, "could not look up")
}

func TestHandWrittenSectionClash(t *testing.T) {
	f := newFixture(t)
	conf := "[global]\n\tworkgroup = X\n# [photos] commented out\n; [photos] also\n  [ Media ]  \n\tpath = /srv/old\n"
	if err := os.WriteFile(f.app.Sys.Cfg.SambaMain, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.app.CreateShare(ctx, 0, f.share("MEDIA", "media"))
	wantCode(t, err, CodeInvalid, "already has a section [Media] that diskyard didn't write")
	if _, err := f.app.CreateShare(ctx, 0, f.share("photos", "photos")); err != nil {
		t.Fatalf("commented-out section counted as a clash: %v", err)
	}
	// NFS-only shares never appear in Samba, so they cannot clash.
	nfs := f.share("media", "media")
	nfs.SMB = model.SMB{}
	nfs.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "*", Squash: model.SquashRoot}}}
	if _, err := f.app.CreateShare(ctx, 1, nfs); err != nil {
		t.Fatal(err)
	}

	// Unreadable smb.conf: an error, not "no clash".
	if err := os.Remove(f.app.Sys.Cfg.SambaMain); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.app.Sys.Cfg.SambaMain, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = f.app.CreateShare(ctx, 2, f.share("other", "photos"))
	wantCode(t, err, CodeInternal, "couldn't read")
	// Missing smb.conf: no clashes.
	if err := os.Remove(f.app.Sys.Cfg.SambaMain); err != nil {
		t.Fatal(err)
	}
	if clash, err := f.app.Sys.HandWrittenSection("media"); clash != "" || err != nil {
		t.Fatalf("missing smb.conf: %q %v", clash, err)
	}
}

// Two App values over one state file stand for the web server and a command
// line: they share only the file lock.
func TestLockAcrossProcesses(t *testing.T) {
	f := newFixture(t)
	other := New(f.app.Sys, &store.Store{Path: f.app.Store.Path})

	unlock, err := f.app.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, err = other.CreateShare(short, 0, f.share("media", "media"))
	wantCode(t, err, CodeBusy, "Another change is in progress")
	err = other.AddUser(short, "alice", "a good password")
	wantCode(t, err, CodeBusy)
	if st := f.state(t); len(st.Shares) != 0 {
		t.Fatalf("busy change saved: %+v", st)
	}
	// Reads take no lock.
	if _, err := other.Shares(); err != nil {
		t.Fatal(err)
	}

	unlock()
	res, err := other.CreateShare(ctx, 0, f.share("media", "media"))
	if err != nil || res.Revision != 1 {
		t.Fatalf("after release: %+v %v", res, err)
	}
	// The first App sees the change at once: nothing is cached.
	if sh, err := f.app.Shares(); err != nil || len(sh) != 1 {
		t.Fatalf("other app's view: %+v %v", sh, err)
	}
	_, err = f.app.CreateShare(ctx, 0, f.share("photos", "photos"))
	wantCode(t, err, CodeStale)
}

func TestLatestRevision(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.CreateShareLatest(ctx, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	// A client cannot send the internal "latest" value to skip the check.
	for _, rev := range []int{-1, -2} {
		_, err := f.app.CreateShare(ctx, rev, f.share("photos", "photos"))
		wantCode(t, err, CodeStale)
		_, err = f.app.Reapply(ctx, rev)
		wantCode(t, err, CodeStale)
		_, err = f.app.DeleteShare(ctx, rev, "media")
		wantCode(t, err, CodeStale)
	}
	res, err := f.app.EditShare(ctx, "media", func(cur model.Share) (model.Share, error) {
		cur.Comment = "Films"
		return cur, nil
	})
	if err != nil || res.Revision != 2 {
		t.Fatalf("edit: %+v %v", res, err)
	}
	if sh, _ := f.app.Share("MEDIA"); sh.Comment != "Films" || sh.SMB.Access != model.AccessPublic {
		t.Fatalf("edit kept the rest? %+v", sh)
	}
	if _, err := f.app.Share("nope"); err == nil {
		t.Fatal("missing share found")
	} else {
		wantCode(t, err, CodeNotFound)
	}
	if _, err := f.app.ReapplyLatest(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.DeleteShareLatest(ctx, "media"); err != nil {
		t.Fatal(err)
	}
	sum, err := f.app.Summary(ctx)
	if err != nil || sum.Revision != 3 || sum.ShareCount != 0 || sum.UserCount == nil || !sum.Status.InSync {
		t.Fatalf("summary: %+v %v", sum, err)
	}
}

func TestLimits(t *testing.T) {
	f := newFixture(t)
	f.app.Limits = Limits{Shares: 1, Users: 1}
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	_, err := f.app.CreateShare(ctx, 1, f.share("photos", "photos"))
	wantCode(t, err, CodeInvalid, "at most 1 shares")
	// Changing a share is not adding one.
	if _, err := f.app.EditShare(ctx, "media", func(sh model.Share) (model.Share, error) { sh.Comment = "x"; return sh, nil }); err != nil {
		t.Fatal(err)
	}
	f.addUser(t, "alice")
	wantCode(t, f.app.AddUser(ctx, "bob", "a good password"), CodeInvalid, "at most 1 share users")
	if err := f.app.SetPassword(ctx, "alice", "another good password"); err != nil {
		t.Fatal(err)
	}
}

func TestRestore(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.CreateShare(ctx, 0, f.share("media", "media")); err != nil {
		t.Fatal(err)
	}
	rev, err := f.app.Restore(ctx, func(_ context.Context, revision int) error {
		return f.app.Store.Save(model.State{Revision: revision, Shares: []model.Share{}})
	})
	if err != nil || rev != 2 || f.state(t).Revision != 2 {
		t.Fatalf("restore: %d %v", rev, err)
	}
	_, err = f.app.DeleteShare(ctx, 1, "media")
	wantCode(t, err, CodeStale)
	_, err = f.app.Restore(ctx, func(context.Context, int) error { return errors.New("disk full") })
	wantCode(t, err, CodeInternal, "disk full")
}
