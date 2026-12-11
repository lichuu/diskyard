package system

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"diskyard/internal/model"
)

// permsHost is a fake host with share users alice (1001), bob (1002) and
// scanner (1003), group family (alice and bob), and under /mnt/docs:
// a folder Taxes holding a file and a folder 2026, a link to a folder
// outside the share root, a link to a file, and a pipe.
func permsHost(t *testing.T) *System {
	t.Helper()
	sys := folderHost(t)
	if err := sys.Runner.(*DevRunner).ResetAccounts("alice", "bob", "scanner"); err != nil {
		t.Fatal(err)
	}
	root := sys.Root
	for _, d := range []string{"mnt/docs/Taxes/2026", "outside/secret"} {
		must(t, os.MkdirAll(filepath.Join(root, d), 0o755))
	}
	must(t, os.WriteFile(filepath.Join(root, "mnt/docs/Taxes/receipt.pdf"), []byte("x"), 0o644))
	must(t, os.WriteFile(filepath.Join(root, "mnt/docs/Taxes/run.sh"), []byte("x"), 0o755))
	must(t, os.Symlink("../../../outside/secret", filepath.Join(root, "mnt/docs/Taxes/away")))
	must(t, os.Symlink("receipt.pdf", filepath.Join(root, "mnt/docs/Taxes/same")))
	must(t, syscall.Mkfifo(filepath.Join(root, "mnt/docs/Taxes/pipe"), 0o644))
	return sys
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

var bg = context.Background()

func truePtr() *bool { b := true; return &b }

func readPerms(t *testing.T, sys *System, path string) FolderPerms {
	t.Helper()
	r, err := sys.ReadFolderPerms(bg, path)
	if err != nil {
		t.Fatal(err)
	}
	return r.Perms
}

func TestFolderPermsReadDefaults(t *testing.T) {
	sys := permsHost(t)
	p := readPerms(t, sys, "/mnt/docs")
	if p.Owner.Name != "root" || p.Group.Name != "root" || p.Mode != "0755" || p.OwnerCan.Can != "rw" || p.GroupCan.Can != "r" || p.OthersCan.Words != "read-only" {
		t.Errorf("%+v", p)
	}
	if !p.CanChange || !p.ACLs || p.Defaults != nil || len(p.Entries) != 0 || p.Version == "" {
		t.Errorf("%+v", p)
	}
	root := readPerms(t, sys, "/mnt")
	if !root.IsRoot || root.CanChange || !strings.Contains(root.WhyNot, "share root") {
		t.Errorf("root %+v", root)
	}
}

func TestSetFolderPermsGrantAndWords(t *testing.T) {
	sys := permsHost(t)
	before := readPerms(t, sys, "/mnt/docs")
	c := model.PermChange{Group: "family", GroupCan: "rw", OthersCan: "none", NewFilesTakeGroup: truePtr(),
		Grant:        []model.PermEntry{{Kind: "user", Name: "scanner", Can: "r"}},
		DefaultGrant: []model.PermEntry{{Kind: "user", Name: "scanner", Can: "r"}, {Kind: "group", Name: "family", Can: "rw"}}}
	plan, err := sys.SetFolderPerms(bg, "/mnt/docs", before.Version, c)
	if err != nil {
		t.Fatal(err)
	}
	after := readPerms(t, sys, "/mnt/docs")
	if after.Mode != "2770" || after.Group.Name != "family" || after.Mask == nil || after.Mask.Bits != 7 {
		t.Errorf("after %+v", after)
	}
	if len(after.Entries) != 1 || after.Entries[0].Name != "scanner" || after.Entries[0].Effective.Words != "read-only" {
		t.Errorf("entries %+v", after.Entries)
	}
	if after.Defaults == nil || len(after.Defaults.Entries) != 2 || after.Defaults.OthersCan.Can != "none" {
		t.Errorf("defaults %+v", after.Defaults)
	}
	words := strings.Join(ChangeWords(plan.Before, plan.After), "\n")
	for _, want := range []string{
		"The group changes from root to family.",
		"Members of group family will be able to read and write here.",
		"scanner will be able to read here.",
		"Everyone else loses access.",
		"New files and folders made here will take this folder's group, family.",
		"New files and folders made here will give scanner read-only access.",
		"New files and folders made here will give group family read and write access.",
		"The mode changes from 0755 to 2770.",
	} {
		if !strings.Contains(words, want) {
			t.Errorf("words lack %q:\n%s", want, words)
		}
	}
	sum := after.Summary()
	if !strings.Contains(sum, "group family (read and write)") || !strings.Contains(sum, "scanner read-only") || !strings.Contains(sum, "mode 2770") {
		t.Errorf("summary %s", sum)
	}
	// The version the page read is now old.
	if _, err := sys.SetFolderPerms(bg, "/mnt/docs", before.Version, model.PermChange{OthersCan: "r"}); !errors.Is(err, ErrPermsChanged) {
		t.Errorf("stale version: %v", err)
	}
	// Revoking the last named inherited entries drops the inherited list.
	if _, err := sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Revoke: []model.PermRef{{Kind: "user", Name: "scanner"}},
		DefaultRevoke: []model.PermRef{{Kind: "user", Name: "scanner"}, {Kind: "group", Name: "family"}}}); err != nil {
		t.Fatal(err)
	}
	if p := readPerms(t, sys, "/mnt/docs"); p.Defaults != nil || len(p.Entries) != 0 || p.Mask != nil || p.Mode != "2770" {
		t.Errorf("after revoking %+v", p)
	}
}

func TestMaskCutIsShown(t *testing.T) {
	sys := permsHost(t)
	a := ACL{Owner: 7, Group: 5, HasMask: true, Mask: 5, Users: []ACLID{{1001, 7}}}
	raw, err := a.Encode()
	must(t, err)
	fd, err := sys.openDir("/mnt/docs")
	must(t, err)
	must(t, sys.perms().SetACL(fd, "/mnt/docs", aclXattrAccess, raw))
	must(t, sys.perms().Chmod(fd, "/mnt/docs", 0o750))
	_ = syscall.Close(fd)
	p := readPerms(t, sys, "/mnt/docs")
	if len(p.Entries) != 1 || !p.Entries[0].CutByMask || p.Entries[0].Words != "read and write" || p.Entries[0].Effective.Words != "read-only" {
		t.Fatalf("%+v", p.Entries)
	}
	// A change of owner alone keeps the mask someone set; a change to the
	// list works it out again, and the words say alice gains write.
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs", model.PermChange{Owner: "bob"}, false, false)
	must(t, err)
	if !plan.After.Entries[0].CutByMask {
		t.Error("owner change recalculated the mask")
	}
	plan, err = sys.PlanFolderPerms(bg, "/mnt/docs", model.PermChange{Grant: []model.PermEntry{{Kind: "user", Name: "bob", Can: "r"}}}, false, false)
	must(t, err)
	if w := strings.Join(ChangeWords(plan.Before, plan.After), " "); !strings.Contains(w, "alice will be able to read and write here.") {
		t.Errorf("%s", w)
	}
}

func TestFolderPermsRefusals(t *testing.T) {
	sys := permsHost(t)
	for name, tt := range map[string]struct {
		path string
		c    model.PermChange
		want string
	}{
		"share root":       {"/mnt", model.PermChange{OthersCan: "r"}, "share root"},
		"outside":          {"/outside", model.PermChange{OthersCan: "r"}, "outside the allowed share roots"},
		"through a link":   {"/mnt/link/sub", model.PermChange{OthersCan: "r"}, "symbolic link"},
		"a link itself":    {"/mnt/docs/Taxes/away", model.PermChange{OthersCan: "r"}, "symbolic link"},
		"a file":           {"/mnt/file", model.PermChange{OthersCan: "r"}, "not a directory"},
		"not simplest":     {"/mnt/docs/../etc", model.PermChange{OthersCan: "r"}, "write the path as"},
		"root owner":       {"/mnt/docs", model.PermChange{Owner: "root"}, "root"},
		"root group":       {"/mnt/docs", model.PermChange{Group: "root"}, "root"},
		"root entry":       {"/mnt/docs", model.PermChange{Grant: []model.PermEntry{{Kind: "user", Name: "root", Can: "r"}}}, "root"},
		"unknown user":     {"/mnt/docs", model.PermChange{Owner: "mallory"}, "isn't a share user"},
		"unknown group":    {"/mnt/docs", model.PermChange{Grant: []model.PermEntry{{Kind: "group", Name: "nobody-here", Can: "r"}}}, "not a group on this host"},
		"a number":         {"/mnt/docs", model.PermChange{Owner: "1001"}, "must be up to 32"},
		"nothing":          {"/mnt/docs", model.PermChange{}, "nothing to change"},
		"twice":            {"/mnt/docs", model.PermChange{Grant: []model.PermEntry{{Kind: "user", Name: "bob", Can: "r"}, {Kind: "user", Name: "bob", Can: "rw"}}}, "named twice"},
		"grant and revoke": {"/mnt/docs", model.PermChange{Grant: []model.PermEntry{{Kind: "user", Name: "bob", Can: "r"}}, Revoke: []model.PermRef{{Kind: "user", Name: "bob"}}}, "both"},
		"bad level":        {"/mnt/docs", model.PermChange{OthersCan: "rwx"}, "must be rw, r or none"},
	} {
		_, err := sys.SetFolderPerms(bg, tt.path, "", tt.c)
		t.Run(name, func(t *testing.T) { wantInput(t, err, tt.want) })
	}
	// A snapshot folder, once it exists, is refused as one.
	must(t, os.MkdirAll(filepath.Join(sys.Root, "mnt/docs/.zfs/snapshot/x"), 0o755))
	_, err := sys.SetFolderPerms(bg, "/mnt/docs/.zfs/snapshot/x", "", model.PermChange{OthersCan: "r"})
	wantInput(t, err, "inside a snapshot")
	if p := readPerms(t, sys, "/mnt/docs/.zfs/snapshot/x"); p.CanChange {
		t.Error("a snapshot reads as changeable")
	}
	// Nothing was written for any refusal.
	if p := readPerms(t, sys, "/mnt/docs"); p.Mode != "0755" || p.Owner.Name != "root" {
		t.Errorf("%+v", p)
	}
}

// failingPerms fails the mode change, after the owner and list were set.
type failingPerms struct {
	PermOps
	failChmod bool
}

func (f *failingPerms) Chmod(fd int, path string, mode uint32) error {
	if f.failChmod {
		f.failChmod = false
		return syscall.EIO
	}
	return f.PermOps.Chmod(fd, path, mode)
}

func TestSetFolderPermsRollsBack(t *testing.T) {
	sys := permsHost(t)
	fp := &failingPerms{PermOps: sys.perms(), failChmod: true}
	sys.Perms = fp
	before := readPerms(t, sys, "/mnt/docs")
	_, err := sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Owner: "alice", Grant: []model.PermEntry{{Kind: "user", Name: "bob", Can: "rw"}}})
	if err == nil || !strings.Contains(err.Error(), "The old permissions were restored") {
		t.Fatalf("%v", err)
	}
	after := readPerms(t, sys, "/mnt/docs")
	if after.Version != before.Version || after.Owner.Name != "root" || len(after.Entries) != 0 {
		t.Errorf("not put back: %+v", after)
	}
}

func TestApplyInsideSkipsLinksAndSpecialFiles(t *testing.T) {
	sys := permsHost(t)
	c := model.PermChange{Owner: "alice", GroupCan: "r", OthersCan: "none", Grant: []model.PermEntry{{Kind: "user", Name: "bob", Can: "rw"}}}
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs/Taxes", c, true, false)
	must(t, err)
	if plan.Inside == nil || plan.Inside.Folders != 1 || plan.Inside.Files != 2 || plan.Inside.Skipped != 3 {
		t.Fatalf("counted %+v", plan.Inside)
	}
	sk := strings.Join(plan.Inside.SkippedNames, "\n")
	for _, want := range []string{"/mnt/docs/Taxes/away (a symbolic link, never followed)", "/mnt/docs/Taxes/pipe (a device, pipe or socket)"} {
		if !strings.Contains(sk, want) {
			t.Errorf("skipped names lack %q:\n%s", want, sk)
		}
	}
	var seen []int
	got, err := sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, false, func(p InsideProgress) { seen = append(seen, p.Done) })
	must(t, err)
	if got.Done != 3 || got.Changed != 3 || got.Failed != 0 || got.Skipped != 3 || len(seen) != 3 {
		t.Errorf("%+v %v", got, seen)
	}
	file := func(p string) permState {
		fd, err := syscall.Open(sys.HostPath(p), syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
		must(t, err)
		defer func() { _ = syscall.Close(fd) }()
		st, err := sys.readPerms(fd, p)
		must(t, err)
		return st
	}
	// A file keeps execute only where it had it (chmod's X).
	// With a named entry the mode's group bits are the mask.
	if r := file("/mnt/docs/Taxes/receipt.pdf"); r.st.UID != 1001 || r.st.Mode != 0o660 || r.access.Group != 4 || len(r.access.Users) != 1 || r.access.Users[0].Perm != 6 {
		t.Errorf("receipt %+v", r)
	}
	if r := file("/mnt/docs/Taxes/run.sh"); r.st.Mode != 0o770 || r.access.Group != 5 || r.access.Users[0].Perm != 7 {
		t.Errorf("run.sh %+v", r)
	}
	if p := readPerms(t, sys, "/mnt/docs/Taxes/2026"); p.Owner.Name != "alice" || p.Mode != "0770" || p.GroupCan.Can != "r" {
		t.Errorf("2026 %+v", p)
	}
	// What the links point to was never touched, and neither was the top
	// folder (ApplyInside changes only what is inside).
	if fi, err := os.Stat(sys.HostPath("/outside/secret")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("followed a link: %v %v", fi.Mode(), err)
	}
	data, _ := os.ReadFile(filepath.Join(sys.Root, "owners.json"))
	for _, never := range []string{"/outside", "/mnt/docs/Taxes/away", "/mnt/docs/Taxes/same", "/mnt/docs/Taxes/pipe", `"/mnt/docs/Taxes"`} {
		if strings.Contains(string(data), never) {
			t.Errorf("%s was changed:\n%s", never, data)
		}
	}
}

func TestWalkInsideStaysOnOneFilesystemAndStops(t *testing.T) {
	sys := permsHost(t)
	fd, err := sys.openDir("/mnt/docs")
	must(t, err)
	defer func() { _ = syscall.Close(fd) }()
	var st syscall.Stat_t
	must(t, syscall.Fstat(fd, &st))
	var visited []string
	visit := func(_ int, p string) { visited = append(visited, p) }
	var n InsideCount
	must(t, sys.walkInside(bg, fd, "/mnt/docs", st.Dev, walkOpts{limit: 100, visit: visit}, &n))
	if n.Folders != 2 || n.Files != 2 || n.More {
		t.Errorf("%+v %v", n, visited)
	}
	// Seen from another device, every folder inside is on another
	// filesystem: skipped and not entered.
	visited, n = nil, InsideCount{}
	must(t, sys.walkInside(bg, fd, "/mnt/docs", st.Dev+1, walkOpts{limit: 100, visit: visit}, &n))
	if n.Folders != 0 || n.Files != 0 || n.Skipped != 1 || len(visited) != 0 {
		t.Errorf("crossed: %+v %v", n, visited)
	}
	// The limit stops the count.
	n = InsideCount{}
	must(t, sys.walkInside(bg, fd, "/mnt/docs", st.Dev, walkOpts{limit: 2}, &n))
	if !n.More || n.Seen() > 2 {
		t.Errorf("limit %+v", n)
	}
	// So does a stop.
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if err := sys.walkInside(ctx, fd, "/mnt/docs", st.Dev, walkOpts{limit: 100}, &InsideCount{}); !errors.Is(err, context.Canceled) {
		t.Errorf("stop: %v", err)
	}
}

func TestReachWarnings(t *testing.T) {
	sys := permsHost(t)
	users := map[string]string{"alice": "rw", "bob": "ro", "scanner": "rw"}
	// root:root 0755: nobody listed can write; everyone may read.
	r, err := sys.ReadFolderPerms(bg, "/mnt/docs/Taxes")
	must(t, err)
	got := strings.Join(sys.ReachWarnings(bg, "docs", "/mnt/docs", "/mnt/docs/Taxes", r, users), "\n")
	for _, want := range []string{"alice may write in share docs, but this folder does not let alice write.", "scanner may write"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "bob") {
		t.Errorf("bob may read: %s", got)
	}
	// Group family writes, everyone else nothing: alice and bob through
	// the group, scanner shut out; and shut out of the folder on the way.
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs", model.PermChange{Group: "family", GroupCan: "rw", OthersCan: "none"}, false, false)
	must(t, err)
	got = strings.Join(sys.ReachWarnings(bg, "docs", "/mnt/docs", "/mnt/docs", plan, users), "\n")
	if got != "scanner is allowed into share docs, but this folder does not let scanner in." {
		t.Errorf("%s", got)
	}
	_, err = sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Group: "family", GroupCan: "rw", OthersCan: "none"})
	must(t, err)
	r, err = sys.ReadFolderPerms(bg, "/mnt/docs/Taxes")
	must(t, err)
	got = strings.Join(sys.ReachWarnings(bg, "docs", "/mnt/docs", "/mnt/docs/Taxes", r, map[string]string{"scanner": "ro"}), "\n")
	if got != "scanner is allowed into share docs, but the folder /mnt/docs on the way does not let scanner in." {
		t.Errorf("%s", got)
	}
	// A user the host does not have is left out, not guessed at.
	if w := sys.ReachWarnings(bg, "docs", "/mnt/docs", "/mnt/docs", r, map[string]string{"ghost": "rw"}); len(w) != 0 {
		t.Errorf("%v", w)
	}
}

func TestPermGroups(t *testing.T) {
	sys := permsHost(t)
	g, err := sys.PermGroups(bg)
	must(t, err)
	if strings.Join(g, ",") != "family,users" {
		t.Errorf("%v", g)
	}
	sys.Runner.(*DevRunner).Fail = map[string]string{"getent": "boom"}
	if _, err := sys.PermGroups(bg); err == nil {
		t.Error("a failed read is an empty list")
	}
}
