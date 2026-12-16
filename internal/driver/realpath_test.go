package driver

import (
	"os"
	"path/filepath"
	"testing"
)

// linkedRoots is a share root holding a folder, a link inside, a link out and
// a link to nothing outside.
func linkedRoots(t *testing.T) (root, outside string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, outside = filepath.Join(dir, "srv"), filepath.Join(dir, "outside")
	for _, d := range []string{filepath.Join(root, "docs"), filepath.Join(outside, "secret")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, to := range map[string]string{"in": filepath.Join(root, "docs"), "out": outside, "nowhere": filepath.Join(dir, "missing")} {
		if err := os.Symlink(to, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	return root, outside
}

func TestRealPath(t *testing.T) {
	root, outside := linkedRoots(t)
	for in, want := range map[string]string{
		"docs": root + "/docs", "in": root + "/docs", "out": outside,
		"new/deep": root + "/new/deep", "out/new/deep": outside + "/new/deep", "in/new": root + "/docs/new",
	} {
		if got, err := RealPath(filepath.Join(root, in)); err != nil || got != want {
			t.Errorf("%s: %s, %v; want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"nowhere", "nowhere/new"} {
		if got, err := RealPath(filepath.Join(root, in)); err == nil {
			t.Errorf("%s: %s, want an error", in, got)
		}
	}
}

func TestEnsureInsideRootsFollowsEveryLink(t *testing.T) {
	root, _ := linkedRoots(t)
	alias := root + "-alias"
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for _, roots := range [][]string{{root}, {alias}} {
		for in, ok := range map[string]bool{
			"docs": true, "in": true, "new/deep": true,
			"": false, "out": false, "out/secret": false, "out/new/deep": false, "nowhere": false,
		} {
			if err := ensureInsideRoots(roots, filepath.Join(roots[0], in)); (err == nil) != ok {
				t.Errorf("%s in %v: %v", in, roots, err)
			}
		}
	}
}

func TestListFoldersStaysInsideRoots(t *testing.T) {
	root, _ := linkedRoots(t)
	h := &LinuxHost{}
	if got, err := h.ListFolders(t.Context(), []string{root}, root); err != nil || len(got) != 1 || got[0].Path != root+"/docs" {
		t.Errorf("the root: %+v, %v", got, err)
	}
	if got, err := h.ListFolders(t.Context(), []string{root}, root+"/out"); err == nil {
		t.Errorf("listed a folder outside the roots through a link: %+v", got)
	}
}

func TestUnmountRemoteLeavesLocalFilesystems(t *testing.T) {
	if err := (&LinuxHost{}).UnmountRemote(t.Context(), "/proc"); err == nil {
		t.Error("unmounted a filesystem that is not a remote mount")
	}
}

func TestShareUsersAreNeverSystemAccounts(t *testing.T) {
	for _, name := range []string{"root", "daemon", "nobody"} {
		if refuseNewShareUser(name) == nil {
			t.Errorf("%s was accepted as a new share user", name)
		}
	}
	if err := refuseNewShareUser("no-such-person"); err != nil {
		t.Error(err)
	}
	h := &LinuxHost{}
	for what, err := range map[string]error{
		"password": h.SetUserPassword(t.Context(), "root", "long-enough-password"),
		"delete":   h.DeleteUser(t.Context(), "root"),
	} {
		if err == nil || err.Error() != "root cannot be a share user" {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestMountedFSType(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mounts := "/dev/sda1 " + dir + " ext4 rw 0 0\n//nas/x " + dir + " cifs rw 0 0\nnas:/y " + dir + `/a\040b nfs4 rw 0 0` + "\n"
	for p, want := range map[string]string{dir: "cifs", dir + "/a b": "nfs4", dir + "/c": ""} {
		if got := mountedFSType(mounts, p); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
}
