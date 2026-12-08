package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// folderHost is a fake host with /mnt/real/sub, a file /mnt/file and links
// /mnt/link -> /mnt/real and /mnt/real/inner -> /mnt/real/sub.
func folderHost(t *testing.T) *System {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sys, err := DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"mnt/real/sub", "outside"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "mnt/file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"mnt/link": "real", "mnt/real/inner": "sub", "mnt/out": "../outside"} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	return sys
}

func wantInput(t *testing.T, err error, want string) {
	t.Helper()
	var in *InputError
	if !errors.As(err, &in) || !strings.Contains(err.Error(), want) {
		t.Errorf("want an InputError containing %q, got %v", want, err)
	}
}

func modeOf(t *testing.T, sys *System, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(sys.HostPath(path))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode()
}

func TestCreateFolder(t *testing.T) {
	sys := folderHost(t)
	ctx := context.Background()
	if err := sys.CreateFolder(ctx, "/mnt/real/new", "users", "2775"); err != nil {
		t.Fatal(err)
	}
	m := modeOf(t, sys, "/mnt/real/new")
	if !m.IsDir() || m.Perm() != 0o775 || m&os.ModeSetgid == 0 {
		t.Errorf("mode %v", m)
	}
	l, err := sys.ListFolders(ctx, "/mnt/real/new")
	if err != nil {
		t.Fatal(err)
	}
	if l.Owner == nil || *l.Owner != (FolderOwner{Owner: "root", Group: "users", Mode: "2775"}) || l.IsRoot {
		t.Errorf("listing %+v %+v", l, l.Owner)
	}
	if n, _ := sys.CreatedFolders(); n != 1 {
		t.Errorf("%d created", n)
	}
	// Directly in a share root is fine; the root itself cannot be made.
	if err := sys.CreateFolder(ctx, "/srv/projects", "users", "0750"); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, sys, "/srv/projects"); m.Perm() != 0o750 || m&os.ModeSetgid != 0 {
		t.Errorf("mode %v", m)
	}
}

func TestCreateFolderRefusals(t *testing.T) {
	sys := folderHost(t)
	ctx := context.Background()
	for _, tt := range []struct{ path, want string }{
		// Traversal and text.
		{"/mnt/../etc/x", "simplest form"},
		{"/mnt/real/../../etc", "simplest form"},
		{"mnt/x", "must be absolute"},
		{"/etc/diskyard", "outside the allowed share roots"},
		{"/mnt", "outside the allowed share roots"}, // its parent is /
		{"/outside/x", "outside the allowed share roots"},
		// A link at each position: the root's child, the middle, the parent.
		{"/mnt/link/new", "/mnt/link is a symbolic link"},
		{"/mnt/link/sub/new", "/mnt/link is a symbolic link"},
		{"/mnt/real/inner/new", "/mnt/real/inner is a symbolic link"},
		{"/mnt/out/new", "/mnt/out is a symbolic link"},
		// The path itself a link, a file, a folder; a parent that is a file
		// or missing.
		{"/mnt/link", "already exists (a symbolic link)"},
		{"/mnt/file", "already exists (a file)"},
		{"/mnt/real", "already exists (a folder)"},
		{"/mnt/file/x", "/mnt/file is not a directory"},
		{"/mnt/nowhere/x", "/mnt/nowhere does not exist"},
	} {
		wantInput(t, sys.CreateFolder(ctx, tt.path, "users", "2775"), tt.want)
	}
	if _, err := os.Lstat(filepath.Join(sys.Root, "outside/new")); err == nil {
		t.Error("a folder was made through a link")
	}
	for _, mode := range []string{"", "0777", "777", "0644", "4755", "02775", "0o755", "2777", "1775", "0700"} {
		wantInput(t, sys.CreateFolder(ctx, "/mnt/m", "users", mode), "is not offered")
	}
	wantInput(t, sys.CreateFolder(ctx, "/mnt/m", "nosuchgroup", "2775"), `group "nosuchgroup" is not a group on this host`)
	wantInput(t, sys.CreateFolder(ctx, "/mnt/m", "Bad Group", "2775"), "not a valid group name")
	if _, err := os.Lstat(filepath.Join(sys.Root, "mnt/m")); err == nil {
		t.Error("a refused folder exists")
	}
	if n, _ := sys.CreatedFolders(); n != 0 {
		t.Errorf("%d recorded", n)
	}
	for _, mode := range FolderModes {
		p := "/mnt/real/m" + mode
		if err := sys.CreateFolder(ctx, p, "users", mode); err != nil {
			t.Errorf("%s: %v", mode, err)
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Lstat(sys.HostPath(p), &st); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%04o", st.Mode&0o7777); got != mode {
			t.Errorf("mode %s gave %s", mode, got)
		}
	}
}

// failingOwners fails SetGroup, or runs during it.
type failingOwners struct {
	*FakeOwners
	during func(fd int, path string)
	fail   bool
}

func (f *failingOwners) SetGroup(fd int, path string, uid, gid int, group string, created bool) error {
	if f.during != nil {
		f.during(fd, path)
	}
	if f.fail {
		return errors.New("operation not permitted")
	}
	return f.FakeOwners.SetGroup(fd, path, uid, gid, group, created)
}

func TestCreateFolderRollsBack(t *testing.T) {
	sys := folderHost(t)
	sys.Owners = &failingOwners{FakeOwners: sys.Owners.(*FakeOwners), fail: true}
	err := sys.CreateFolder(context.Background(), "/mnt/real/new", "users", "2775")
	if err == nil || !strings.Contains(err.Error(), "could not give /mnt/real/new the group users: operation not permitted; the new folder was removed again") {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), sys.Root) {
		t.Errorf("the error shows the fake host's directory: %v", err)
	}
	if _, err := os.Lstat(sys.HostPath("/mnt/real/new")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder is still there: %v", err)
	}
}

// The change is made on the descriptor that was checked: a folder swapped
// for a link between the check and the change is not followed, and the
// folder that was opened is the one changed.
func TestSetFolderPermissionsUsesTheDescriptor(t *testing.T) {
	sys := folderHost(t)
	ctx := context.Background()
	if err := os.MkdirAll(sys.HostPath("/mnt/victim"), 0o755); err != nil {
		t.Fatal(err)
	}
	sys.Owners = &failingOwners{FakeOwners: sys.Owners.(*FakeOwners), during: func(fd int, path string) {
		// Move the checked folder away and put a link to another in its place.
		if err := os.Rename(sys.HostPath(path), sys.HostPath("/mnt/moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("victim", sys.HostPath(path)); err != nil {
			t.Fatal(err)
		}
	}}
	if err := os.MkdirAll(sys.HostPath("/mnt/target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sys.SetFolderPermissions(ctx, "/mnt/target", "users", "0770"); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, sys, "/mnt/victim"); m.Perm() != 0o755 {
		t.Errorf("the link's target was changed: %v", m)
	}
	if m := modeOf(t, sys, "/mnt/moved"); m.Perm() != 0o770 {
		t.Errorf("the opened folder was not changed: %v", m)
	}
}

func TestSetFolderPermissions(t *testing.T) {
	sys := folderHost(t)
	ctx := context.Background()
	if err := sys.SetFolderPermissions(ctx, "/mnt/real/sub", "users", "2770"); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, sys, "/mnt/real/sub"); m.Perm() != 0o770 || m&os.ModeSetgid == 0 {
		t.Errorf("mode %v", m)
	}
	// Not recursive: the parent is untouched.
	if m := modeOf(t, sys, "/mnt/real"); m.Perm() != 0o755 {
		t.Errorf("parent mode %v", m)
	}
	l, err := sys.ListFolders(ctx, "/mnt/real/sub")
	if err != nil || l.Owner.Group != "users" || l.Owner.Mode != "2770" {
		t.Errorf("%+v %v", l.Owner, err)
	}
	for _, tt := range []struct{ path, want string }{
		{"/mnt", "a share root itself"},
		{"/mnt/link", "/mnt/link is a symbolic link"},
		{"/mnt/link/sub", "/mnt/link is a symbolic link"},
		{"/mnt/real/inner", "/mnt/real/inner is a symbolic link"},
		{"/mnt/file", "/mnt/file is not a directory"},
		{"/mnt/none", "/mnt/none does not exist"},
		{"/outside", "outside the allowed share roots"},
	} {
		wantInput(t, sys.SetFolderPermissions(ctx, tt.path, "users", "0755"), tt.want)
	}
	if m := modeOf(t, sys, "/mnt/real/sub"); m.Perm() != 0o770 {
		t.Errorf("a refused change went through the link: %v", m)
	}
	wantInput(t, sys.SetFolderPermissions(ctx, "/mnt/real/sub", "users", "0777"), "is not offered")
}

func TestListFolders(t *testing.T) {
	sys := folderHost(t)
	ctx := context.Background()
	l, err := sys.ListFolders(ctx, "")
	if err != nil || l.Path != "" || len(l.Entries) != 2 || l.Entries[0].Name != "/mnt" || l.Owner != nil {
		t.Fatalf("%+v %v", l, err)
	}
	l, err = sys.ListFolders(ctx, "/mnt")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range l.Entries {
		got = append(got, fmt.Sprintf("%s:%v", e.Name, e.Link))
	}
	// Directories and links, sorted; the file is left out.
	if strings.Join(got, " ") != "documents:false link:true media:false out:true photos:false real:false scans:false" || !l.IsRoot || l.Owner != nil {
		t.Errorf("%s %+v", got, l)
	}
	for _, tt := range []struct{ path, want string }{
		{"/mnt/link", "/mnt/link is a symbolic link"},
		{"/mnt/file", "is not a directory"},
		{"/etc", "outside the allowed share roots"},
		{"/mnt/../etc", "simplest form"},
	} {
		_, err := sys.ListFolders(ctx, tt.path)
		wantInput(t, err, tt.want)
	}
	for i := range MaxFolderEntries + 5 {
		if err := os.Mkdir(sys.HostPath(fmt.Sprintf("/mnt/real/sub/d%04d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	l, err = sys.ListFolders(ctx, "/mnt/real/sub")
	if err != nil || len(l.Entries) != MaxFolderEntries || !l.Truncated || l.Entries[0].Name != "d0000" {
		t.Errorf("%d entries, truncated %v, %v", len(l.Entries), l.Truncated, err)
	}
	if l.Owner == nil || l.Owner.Mode != "0755" {
		t.Errorf("owner %+v", l.Owner)
	}
}

func TestMissingVFSModules(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"usr/lib/x86_64-linux-gnu/samba/vfs", "usr/lib/samba/vfs"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"usr/lib/x86_64-linux-gnu/samba/vfs/fruit.so", "usr/lib/samba/vfs/recycle.so"} {
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	missing, dirs := missingVFSModules(root, vfsDirGlobs, []string{"catia", "fruit", "streams_xattr", "recycle"})
	if strings.Join(missing, ",") != "catia,streams_xattr" || strings.Join(dirs, ",") != "/usr/lib/x86_64-linux-gnu/samba/vfs,/usr/lib/samba/vfs" {
		t.Errorf("missing %v dirs %v", missing, dirs)
	}
	sys := &System{Root: root, Runner: ExecRunner{}}
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/os-release"), []byte("ID=ubuntu\nID_LIKE=debian\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := sys.CheckVFSModules([]string{"catia", "fruit", "streams_xattr"})
	wantInput(t, err, "Samba's modules catia.so, streams_xattr.so needed for this share (they are not in /usr/lib/x86_64-linux-gnu/samba/vfs or /usr/lib/samba/vfs). Install the samba-vfs-modules package")
	if err := sys.CheckVFSModules([]string{"fruit", "recycle"}); err != nil {
		t.Error(err)
	}
	if err := (&System{Root: root, Runner: NewDevRunner()}).CheckVFSModules([]string{"catia"}); err != nil {
		t.Errorf("the fake host has every module: %v", err)
	}
}

// The advice for missing modules fits the host: only the Debian family
// keeps them in a package of their own. With no module directory at all,
// the sentence says so.
func TestVFSModuleAdvice(t *testing.T) {
	debian := "Install the samba-vfs-modules package (apt install samba-vfs-modules)"
	arch := "These modules normally come with Samba itself; reinstall the samba package (pacman -S samba)."
	other := "These modules normally come with Samba itself; reinstall Samba, or check that its package includes them."
	for _, tt := range []struct {
		osRelease string // "" for no file
		want      string
	}{
		{"ID=debian\n", debian},
		{"ID=ubuntu\nID_LIKE=debian\n", debian},
		{"ID=linuxmint\nID_LIKE=\"ubuntu debian\"\n", debian},
		{"ID=arch\n", arch},
		{"ID=manjaro\nID_LIKE=arch\n", arch},
		{"ID=fedora\n", other},
		{"ID=archer-debianish\n", other},
		{"", other},
	} {
		root := t.TempDir()
		if tt.osRelease != "" {
			if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "etc/os-release"), []byte(tt.osRelease), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		err := (&System{Root: root, Runner: ExecRunner{}}).CheckVFSModules([]string{"recycle"})
		wantInput(t, err, "Samba's module recycle.so needed for this share (no Samba module directory was found). "+tt.want)
		if (tt.want == debian) != strings.Contains(err.Error(), "apt") {
			t.Errorf("%q: %v", tt.osRelease, err)
		}
	}
}
