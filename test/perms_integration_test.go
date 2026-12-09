//go:build integration

package integration

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// Folder permissions against the kernel and the acl tools: getfacl reads
// exactly what diskyard wrote, diskyard reads exactly what setfacl wrote
// (defaults and the mask included), and the walker's refusals hold on real
// links, a pipe and a second filesystem mounted inside.
//
// DISKYARD_INTEGRATION_PERMS names a share root that is a tmpfs of its own,
// with a second tmpfs mounted at tree/other inside it (test/integration.sh
// passes both with --tmpfs). It needs root, the acl tools and accounts it
// may create (DISKYARD_INTEGRATION_ACCOUNTS=1).

func permsHost(t *testing.T) (*system.System, string) {
	t.Helper()
	root := os.Getenv("DISKYARD_INTEGRATION_PERMS")
	if root == "" || os.Getenv("DISKYARD_INTEGRATION_ACCOUNTS") != "1" {
		t.Skip("set DISKYARD_INTEGRATION_PERMS to a tmpfs share root and DISKYARD_INTEGRATION_ACCOUNTS=1 (test/integration.sh)")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	requireTool(t, "getent")
	for _, tool := range []string{"getfacl", "setfacl", "useradd", "groupadd", "userdel", "groupdel", "mkfifo", "stat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is not installed (the acl package has getfacl and setfacl)", tool)
		}
	}
	for _, g := range []string{"dyfam", "dyguests"} {
		sh(t, "groupadd", g)
		t.Cleanup(func() { _ = exec.Command("groupdel", g).Run() })
	}
	for _, u := range []string{"dypa", "dypb"} {
		sh(t, "useradd", "-M", "-N", "-g", "dyfam", "-s", "/bin/false", u)
		t.Cleanup(func() { _ = exec.Command("userdel", u).Run() })
	}
	// A folder is given only to a share user, so dypa is one.
	add := exec.Command("pdbedit", "-a", "-t", "-u", "dypa")
	add.Stdin = strings.NewReader("a good password\na good password\n")
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("pdbedit -a dypa: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("pdbedit", "-x", "-u", "dypa").Run() })
	cfg := system.DefaultConfig()
	cfg.ShareRoots = []string{root}
	return &system.System{Cfg: cfg, Runner: runner}, root
}

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func getfacl(t *testing.T, path string) string {
	t.Helper()
	return strings.TrimSpace(sh(t, "getfacl", "-c", "-p", path))
}

func modeOf(t *testing.T, path string) string {
	t.Helper()
	return strings.TrimSpace(sh(t, "stat", "-c", "%a %U:%G", path))
}

func TestPermsWrittenAsGetfaclReads(t *testing.T) {
	sys, root := permsHost(t)
	docs := filepath.Join(root, "docs")
	must(t, os.Mkdir(docs, 0o755))
	t.Cleanup(func() { _ = os.RemoveAll(docs) })
	yes := true
	_, err := sys.SetFolderPerms(ctx, docs, "", model.PermChange{
		Owner: "dypa", Group: "dyfam", GroupCan: model.CanReadWrite, OthersCan: model.CanNothing, NewFilesTakeGroup: &yes,
		Grant:        []model.PermEntry{{Kind: model.PermUser, Name: "dypb", Can: model.CanRead}, {Kind: model.PermGroup, Name: "dyguests", Can: model.CanReadWrite}},
		DefaultGrant: []model.PermEntry{{Kind: model.PermUser, Name: "dypb", Can: model.CanReadWrite}},
	})
	if err != nil {
		if errors.Is(err, syscall.EOPNOTSUPP) || strings.Contains(err.Error(), "no POSIX access lists") {
			t.Skip("this kernel's tmpfs keeps no access lists")
		}
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"user::rwx", "user:dypb:r-x", "group::rwx", "group:dyguests:rwx", "mask::rwx", "other::---",
		"default:user::rwx", "default:user:dypb:rwx", "default:group::rwx", "default:mask::rwx", "default:other::---",
	}, "\n")
	if got := getfacl(t, docs); got != want {
		t.Errorf("getfacl:\n%s\nwant:\n%s", got, want)
	}
	if got := modeOf(t, docs); got != "2770 dypa:dyfam" {
		t.Errorf("mode %s", got)
	}
	// What diskyard reads back is what it wrote, in words.
	r, err := sys.ReadFolderPerms(ctx, docs)
	must(t, err)
	p := r.Perms
	if p.Owner.Name != "dypa" || p.Group.Name != "dyfam" || p.Mode != "2770" || !p.NewFilesTakeGroup || len(p.Entries) != 2 ||
		p.Entries[0].Name != "dypb" || p.Entries[0].Can != "r" || p.Defaults == nil || len(p.Defaults.Entries) != 1 {
		t.Errorf("read back: %+v", p)
	}
	// Taking the last named default entry out drops the inherited list.
	_, err = sys.SetFolderPerms(ctx, docs, "", model.PermChange{DefaultRevoke: []model.PermRef{{Kind: model.PermUser, Name: "dypb"}}})
	must(t, err)
	if got := getfacl(t, docs); strings.Contains(got, "default:") {
		t.Errorf("defaults left:\n%s", got)
	}
}

func TestPermsReadAsSetfaclWrote(t *testing.T) {
	sys, root := permsHost(t)
	f := filepath.Join(root, "fromsetfacl")
	must(t, os.Mkdir(f, 0o755))
	t.Cleanup(func() { _ = os.RemoveAll(f) })
	sh(t, "setfacl", "-m", "u:dypb:rx,g:dyguests:rwx,o::-", f)
	sh(t, "setfacl", "-m", "m::rx", f)
	sh(t, "setfacl", "-d", "-m", "u:dypb:rwx", f)
	r, err := sys.ReadFolderPerms(ctx, f)
	must(t, err)
	p := r.Perms
	byName := map[string]system.NamedPerm{}
	for _, e := range p.Entries {
		byName[e.Name] = e
	}
	if b := byName["dypb"]; b.Kind != "user" || b.Can != "r" || b.CutByMask {
		t.Errorf("dypb %+v", b)
	}
	if g := byName["dyguests"]; g.Kind != "group" || g.Can != "rw" || !g.CutByMask || g.Effective.Can != "r" {
		t.Errorf("dyguests %+v", g)
	}
	if p.Mask == nil || p.Mask.Can != "r" || p.OthersCan.Can != "none" || p.Mode != "0755" && p.Mode != "0750" {
		t.Errorf("mask, others, mode: %+v %+v %s", p.Mask, p.OthersCan, p.Mode)
	}
	if p.Defaults == nil || len(p.Defaults.Entries) != 1 || p.Defaults.Entries[0].Name != "dypb" || p.Defaults.Entries[0].Can != "rw" {
		t.Errorf("defaults %+v", p.Defaults)
	}
	// A change of owner alone keeps the narrower mask someone set.
	_, err = sys.SetFolderPerms(ctx, f, p.Version, model.PermChange{Owner: "dypa"})
	must(t, err)
	if got := getfacl(t, f); !strings.Contains(got, "mask::r-x") || !strings.Contains(got, "group:dyguests:rwx") {
		t.Errorf("owner change moved the mask:\n%s", got)
	}
	// Editing the list works the mask out again.
	_, err = sys.SetFolderPerms(ctx, f, "", model.PermChange{Grant: []model.PermEntry{{Kind: model.PermUser, Name: "dypb", Can: model.CanReadWrite}}})
	must(t, err)
	if got := getfacl(t, f); !strings.Contains(got, "mask::rwx") || !strings.Contains(got, "user:dypb:rwx") {
		t.Errorf("after grant:\n%s", got)
	}
	// The version read before is stale now.
	if _, err := sys.SetFolderPerms(ctx, f, p.Version, model.PermChange{OthersCan: model.CanRead}); !errors.Is(err, system.ErrPermsChanged) {
		t.Errorf("stale version: %v", err)
	}
}

func TestPermsInsideStayInside(t *testing.T) {
	sys, root := permsHost(t)
	tree := filepath.Join(root, "tree")
	other := filepath.Join(tree, "other")
	var st, ost syscall.Stat_t
	must(t, syscall.Stat(tree, &st))
	if err := syscall.Stat(other, &ost); err != nil || ost.Dev == st.Dev {
		t.Skip("no second filesystem mounted at tree/other (test/integration.sh mounts one)")
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	must(t, os.WriteFile(secret, []byte("x"), 0o644))
	must(t, os.MkdirAll(filepath.Join(tree, "sub"), 0o755))
	must(t, os.WriteFile(filepath.Join(tree, "sub", "file.txt"), []byte("x"), 0o644))
	must(t, os.WriteFile(filepath.Join(tree, "run.sh"), []byte("x"), 0o755))
	must(t, os.WriteFile(filepath.Join(other, "in-other.txt"), []byte("x"), 0o644))
	must(t, os.Symlink(secret, filepath.Join(tree, "out")))
	must(t, os.Symlink(outside, filepath.Join(tree, "dirlink")))
	sh(t, "mkfifo", filepath.Join(tree, "pipe"))
	// A file with a second name outside the folder (same filesystem).
	elsewhere := filepath.Join(root, "elsewhere.txt")
	must(t, os.WriteFile(elsewhere, []byte("x"), 0o644))
	must(t, os.Link(elsewhere, filepath.Join(tree, "sub", "linked.txt")))
	t.Cleanup(func() {
		for _, n := range []string{"sub", "run.sh", "out", "dirlink", "pipe", "other/in-other.txt"} {
			_ = os.RemoveAll(filepath.Join(tree, n))
		}
		_ = os.Remove(elsewhere)
	})
	c := model.PermChange{Group: "dyfam", GroupCan: model.CanReadWrite, Grant: []model.PermEntry{{Kind: model.PermUser, Name: "dypa", Can: model.CanRead}}}
	plan, err := sys.PlanFolderPerms(ctx, tree, c, true, false)
	must(t, err)
	if plan.Inside == nil || plan.Inside.Folders != 1 || plan.Inside.Files != 2 || plan.Inside.Skipped != 4 || plan.Inside.HardLinks != 1 {
		t.Fatalf("count %+v", plan.Inside)
	}
	got, err := sys.ApplyInside(ctx, tree, plan.Ident(), c, false, nil)
	must(t, err)
	if got.Done != 3 || got.Changed != 3 || got.Failed != 0 || got.Skipped != 4 || got.HardLinks != 1 {
		t.Errorf("progress %+v", got)
	}
	for p, want := range map[string]string{
		"sub": "775 root:dyfam", "sub/file.txt": "664 root:dyfam", "run.sh": "775 root:dyfam",
		"other": "1777 root:root", "other/in-other.txt": "644 root:root",
	} {
		if m := modeOf(t, filepath.Join(tree, p)); m != want {
			t.Errorf("%s: %s, want %s", p, m, want)
		}
	}
	if a := getfacl(t, filepath.Join(tree, "sub", "file.txt")); !strings.Contains(a, "user:dypa:r--") {
		t.Errorf("file.txt:\n%s", a)
	}
	// Nothing a link points to, and no pipe, was touched.
	for _, p := range []string{secret, outside, filepath.Join(tree, "pipe"), elsewhere} {
		var s syscall.Stat_t
		must(t, syscall.Lstat(p, &s))
		if s.Gid != 0 {
			t.Errorf("%s was changed: gid %d", p, s.Gid)
		}
		if a := getfacl(t, p); strings.Contains(a, "dypa") {
			t.Errorf("%s has an entry:\n%s", p, a)
		}
	}
}

func TestPermsRefuseLinksAndRoots(t *testing.T) {
	sys, root := permsHost(t)
	must(t, os.MkdirAll(filepath.Join(root, "real", "inner"), 0o755))
	must(t, os.Symlink("real", filepath.Join(root, "alias")))
	must(t, os.Symlink("/etc", filepath.Join(root, "etc")))
	t.Cleanup(func() {
		for _, n := range []string{"real", "alias", "etc"} {
			_ = os.RemoveAll(filepath.Join(root, n))
		}
	})
	c := model.PermChange{OthersCan: model.CanNothing}
	for _, p := range []string{filepath.Join(root, "alias"), filepath.Join(root, "alias", "inner"), filepath.Join(root, "etc"), "/etc", root + "/../etc"} {
		if _, err := sys.ReadFolderPerms(ctx, p); err == nil {
			t.Errorf("%s was read", p)
		}
		if _, err := sys.SetFolderPerms(ctx, p, "", c); err == nil {
			t.Errorf("%s was changed", p)
		}
	}
	if _, err := sys.SetFolderPerms(ctx, root, "", c); err == nil || !strings.Contains(err.Error(), "share root") {
		t.Errorf("the share root: %v", err)
	}
	var s syscall.Stat_t
	must(t, syscall.Stat("/etc", &s))
	if s.Mode&0o007 == 0 {
		t.Error("/etc lost what everyone may do")
	}
	// Root is never given anything, by name or by number.
	for _, bad := range []model.PermChange{{Owner: "root"}, {Group: "root"}, {Grant: []model.PermEntry{{Kind: model.PermUser, Name: "0", Can: "rw"}}}} {
		if _, err := sys.SetFolderPerms(ctx, filepath.Join(root, "real"), "", bad); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
}
