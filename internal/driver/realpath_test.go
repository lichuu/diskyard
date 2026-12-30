package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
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

func setMountTable(t *testing.T, table string) string {
	t.Helper()
	saved := mountTable
	t.Cleanup(func() { mountTable = saved })
	mountTable = filepath.Join(t.TempDir(), "mounts")
	if err := os.WriteFile(mountTable, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	return mountTable
}

func TestMountsAt(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, dir+"/link"); err != nil {
		t.Fatal(err)
	}
	setMountTable(t, "/dev/sda1 "+dir+" ext4 rw 0 0\n//nas/x "+dir+" cifs rw 0 0\nnas:/y "+dir+`/a\040b nfs4 rw 0 0`+"\n")
	for p, want := range map[string][]string{
		dir: {dir, "ext4", "cifs"}, dir + "/link": {dir, "ext4", "cifs"},
		dir + "/a b": {dir + "/a b", "nfs4"}, dir + "/link/a b": {dir + "/a b", "nfs4"}, dir + "/c": {dir + "/c"},
	} {
		if path, types, err := mountsAt(p); err != nil || !slices.Equal(append([]string{path}, types...), want) {
			t.Errorf("%s: %q %q %v, want %q", p, path, types, err, want)
		}
	}
}

// A share whose server went away answers nobody, so its folder is not looked
// at. This one would be found to be a link.
func TestMountedFolder(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	mustOK(t, err)
	mustOK(t, os.Mkdir(dir+"/up", 0o755))
	mustOK(t, os.Symlink(dir+"/up", dir+"/link"))
	mustOK(t, os.Symlink("nowhere", dir+"/up/off"))
	setMountTable(t, "nas:/y "+dir+"/up/off nfs4 rw 0 0\n")
	for p, want := range map[string]string{"/up/off": "/up/off", "/link/off": "/up/off", "/link": "", "/up": "", "/up/none": ""} {
		if want != "" {
			want = dir + want
		}
		if got := MountedFolder(dir + p); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
}

// umount takes a share off its folder at once, and then waits for the other
// machine for as long as that is off.
func TestUnmountRemoteFromAMachineThatIsOff(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &LinuxHost{}
	if err := h.UnmountRemote(t.Context(), dir+"/no/such/folder"); err != nil {
		t.Errorf("a missing folder: %v", err)
	}
	line := "nas:/y " + dir + " nfs4 rw 0 0\n"
	table := setMountTable(t, line+line)
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
	umount := func(script string) {
		t.Helper()
		if err := os.WriteFile(dir+"/umount", []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	umount("sed -i 1d " + table + "; exec sleep 20")
	began := time.Now()
	if err := h.UnmountRemote(t.Context(), dir); err != nil || time.Since(began) > 10*time.Second {
		t.Errorf("a machine that is off: %v after %s", err, time.Since(began))
	}
	if _, left, _ := mountsAt(dir); len(left) != 1 {
		t.Errorf("mounted after it: %q, want the one below", left)
	}
	umount("echo 'umount: target is busy.' >&2; exit 32")
	if err := h.UnmountRemote(t.Context(), dir); err == nil || err.Error() != "umount failed: umount: target is busy." {
		t.Errorf("a share in use: %v", err)
	}
	umount("exec sleep 20")
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	if err := h.UnmountRemote(ctx, dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a share that stays: %v", err)
	}
}
