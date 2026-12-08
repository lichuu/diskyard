package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

func folderFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.app.Sys.Owners = &system.FakeOwners{File: filepath.Join(f.dir, "owners.json")}
	return f
}

func TestFolderChangesAreAudited(t *testing.T) {
	f := folderFixture(t)
	p := filepath.Join(f.dir, "mnt", "projects")
	if err := f.app.CreateFolder(ctx, p, "", ""); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode()&os.ModeSetgid == 0 || fi.Mode().Perm() != 0o775 {
		t.Fatalf("default mode: %v %v", fi.Mode(), err)
	}
	if err := f.app.SetFolderPermissions(ctx, p, "users", "0750"); err != nil {
		t.Fatal(err)
	}
	err := f.app.CreateFolder(ctx, p, "users", "0777")
	var ae *Error
	if !errors.As(err, &ae) || ae.Code != CodeInvalid {
		t.Fatalf("%v", err)
	}
	entries, err := f.app.AuditEntries(10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Action+" "+e.Outcome)
		if e.Target != p {
			t.Errorf("target %q", e.Target)
		}
	}
	if strings.Join(got, ", ") != "folder.create invalid, folder.permissions ok, folder.create ok" {
		t.Errorf("audit: %v", got)
	}
}

func TestFolderLimit(t *testing.T) {
	f := folderFixture(t)
	f.app.Limits.Folders = 2
	for _, n := range []string{"a", "b"} {
		if err := f.app.CreateFolder(ctx, filepath.Join(f.dir, "mnt", n), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	err := f.app.CreateFolder(ctx, filepath.Join(f.dir, "mnt", "c"), "", "")
	if err == nil || !strings.Contains(err.Error(), "at most 2 new folders") {
		t.Fatalf("%v", err)
	}
}

// A share whose folder is missing says so, with the path as a hint the UI
// can offer to create; preview says the same.
func TestMissingFolderDetail(t *testing.T) {
	f := folderFixture(t)
	sh := f.share("new", "new")
	check := func(err error) {
		t.Helper()
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != CodeInvalid || !strings.Contains(ae.Msg, "does not exist; create it first") {
			t.Fatalf("%v", err)
		}
		d, ok := ae.Detail.(map[string]string)
		if !ok || d["missingFolder"] != sh.Path {
			t.Errorf("detail %#v", ae.Detail)
		}
	}
	_, err := f.app.CreateShare(ctx, 0, sh)
	check(err)
	_, err = f.app.Preview(ctx, sh, "")
	check(err)
	if err := f.app.CreateFolder(ctx, sh.Path, "", ""); err != nil {
		t.Fatal(err)
	}
	sh.SMB.Access, sh.SMB.TimeMachine, sh.SMB.RecycleBin = model.AccessPrivate, true, true
	sh.SMB.Users = map[string]string{"alice": model.PermRW}
	f.addUser(t, "alice")
	// Both extras on one share are refused, whatever else is right.
	var ae *Error
	if _, err := f.app.CreateShare(ctx, 0, sh); !errors.As(err, &ae) || ae.Code != CodeInvalid || !strings.Contains(ae.Msg, model.TimeMachineRecycleBinMsg) {
		t.Fatalf("time machine with a recycle bin: %v", err)
	}
	sh.SMB.RecycleBin = false
	if _, err := f.app.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(f.app.Sys.Cfg.SambaInclude)
	if err != nil || !strings.Contains(string(data), "vfs objects = catia fruit streams_xattr\n") {
		t.Errorf("%s %v", data, err)
	}
}
