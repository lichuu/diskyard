package system

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"diskyard/internal/model"
)

func ownersJSON(t *testing.T, sys *System) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sys.Root, "owners.json"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// A file with another name elsewhere (here outside the share root) is left
// as it is unless the change asks for hard links, and is counted and named.
func TestApplyInsideLeavesHardLinks(t *testing.T) {
	sys := permsHost(t)
	outside := sys.HostPath("/outside/secret/key.txt")
	must(t, os.WriteFile(outside, []byte("k"), 0o600))
	must(t, os.Link(outside, sys.HostPath("/mnt/docs/Taxes/linked.txt")))
	c := model.PermChange{Owner: "alice"}
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs/Taxes", c, true, false)
	must(t, err)
	if in := plan.Inside; in.HardLinks != 1 || in.Files != 2 || in.HardLinksIncluded || len(in.HardLinkNames) != 1 || in.HardLinkNames[0] != "/mnt/docs/Taxes/linked.txt" {
		t.Fatalf("counted %+v", in)
	}
	got, err := sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, false, nil)
	must(t, err)
	if got.HardLinks != 1 || got.Changed != 3 || got.Failed != 0 {
		t.Errorf("%+v", got)
	}
	if strings.Contains(ownersJSON(t, sys), "linked.txt") {
		t.Error("a hard-linked file was changed without being asked for")
	}
	// Asked for: changed, under every name.
	plan, err = sys.PlanFolderPerms(bg, "/mnt/docs/Taxes", c, true, true)
	must(t, err)
	if plan.Inside.Files != 3 || !plan.Inside.HardLinksIncluded || plan.Inside.Seen() != 7 {
		t.Errorf("counted with hard links %+v", plan.Inside)
	}
	got, err = sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, true, nil)
	must(t, err)
	if got.Changed != 1 || !strings.Contains(ownersJSON(t, sys), "linked.txt") {
		t.Errorf("asked for, not changed: %+v", got)
	}
}

// Taking an entry out of what new files inherit, on a folder that has no
// such list, writes none: new files go on following the creator's umask.
func TestRevokingFromNoInheritedListWritesNone(t *testing.T) {
	sys := permsHost(t)
	c := model.PermChange{DefaultRevoke: []model.PermRef{{Kind: "user", Name: "bob"}}}
	_, err := sys.SetFolderPerms(bg, "/mnt/docs", "", c)
	must(t, err)
	if p := readPerms(t, sys, "/mnt/docs"); p.Defaults != nil {
		t.Errorf("a list was made: %+v", p.Defaults)
	}
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs", c, true, false)
	must(t, err)
	got, err := sys.ApplyInside(bg, "/mnt/docs", plan.Ident(), c, false, nil)
	must(t, err)
	if got.Changed != 0 {
		t.Errorf("%+v", got)
	}
	for _, p := range []string{"/mnt/docs/Taxes", "/mnt/docs/Taxes/2026"} {
		if readPerms(t, sys, p).Defaults != nil {
			t.Errorf("%s got a list", p)
		}
	}
}

// An entry that cannot be listed or opened is counted, named, and passed;
// the rest is still changed.
func TestWalkInsideGoesOnPastWhatItCannotOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens everything")
	}
	sys := permsHost(t)
	locked := sys.HostPath("/mnt/docs/Taxes/2026/locked")
	must(t, os.Mkdir(locked, 0o755))
	must(t, os.WriteFile(sys.HostPath("/mnt/docs/Taxes/sealed.txt"), []byte("s"), 0))
	must(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	c := model.PermChange{OthersCan: "none"}
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs/Taxes", c, true, false)
	must(t, err)
	if plan.Inside.Failed != 2 || plan.Inside.Files != 2 || plan.Inside.Folders != 1 {
		t.Errorf("counted %+v", plan.Inside)
	}
	got, err := sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, false, nil)
	must(t, err)
	if got.Failed != 2 || got.Changed != 3 {
		t.Errorf("%+v", got)
	}
	f := strings.Join(got.Failures, "\n")
	if !strings.Contains(f, "/mnt/docs/Taxes/2026/locked: could not be opened") || !strings.Contains(f, "/mnt/docs/Taxes/sealed.txt: could not be opened") {
		t.Errorf("failures:\n%s", f)
	}
	if gone(syscall.EACCES) || !gone(syscall.ENOENT) || !gone(syscall.ENOTDIR) {
		t.Error("gone")
	}
}

// A folder named like a snapshot or restore folder is passed over only
// when root owns it; a folder too deep to enter is a failure.
func TestSkipsByNameOnlyForRoot(t *testing.T) {
	sys := permsHost(t)
	must(t, os.MkdirAll(sys.HostPath("/mnt/docs/Taxes/.snapshots/1"), 0o755))
	must(t, os.MkdirAll(sys.HostPath("/mnt/docs/Taxes/.zfs"), 0o755))
	must(t, os.WriteFile(sys.HostPath("/mnt/docs/Taxes/.zfs/kept.txt"), []byte("x"), 0o644))
	must(t, os.MkdirAll(sys.HostPath("/mnt/docs/Taxes/"+RestoreStagingPrefix+"x"), 0o755))
	fd, err := sys.openDir("/mnt/docs/Taxes/.zfs")
	must(t, err)
	must(t, sys.perms().Chown(fd, "/mnt/docs/Taxes/.zfs", 1001, -1)) // alice made it
	_ = syscall.Close(fd)
	deep := "/mnt/docs/Taxes/deep" + strings.Repeat("/d", maxPermDepth+2)
	must(t, os.MkdirAll(sys.HostPath(deep), 0o755))
	c := model.PermChange{OthersCan: "none"}
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs/Taxes", c, true, false)
	must(t, err)
	got, err := sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, false, nil)
	must(t, err)
	sk := strings.Join(got.SkippedNames, "\n")
	for _, want := range []string{"/mnt/docs/Taxes/.snapshots (a snapshot folder)", "/mnt/docs/Taxes/" + RestoreStagingPrefix + "x (diskyard's own folder for a restore)"} {
		if !strings.Contains(sk, want) {
			t.Errorf("skipped lack %q:\n%s", want, sk)
		}
	}
	if strings.Contains(sk, ".zfs") || !strings.Contains(ownersJSON(t, sys), "/mnt/docs/Taxes/.zfs/kept.txt") {
		t.Errorf("a share user's .zfs folder was passed over:\n%s", sk)
	}
	if got.Failed != 1 || !strings.Contains(got.Failures[0], "more than 128 folders deep") {
		t.Errorf("too deep: %+v", got.Failures)
	}
}

// The change to everything inside goes only into the folder that was
// changed, and is refused where the folder itself would be.
func TestApplyInsideChecksTheFolderAgain(t *testing.T) {
	sys := permsHost(t)
	c := model.PermChange{OthersCan: "none"}
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs/Taxes", c, true, false)
	must(t, err)
	must(t, os.Rename(sys.HostPath("/mnt/docs/Taxes"), sys.HostPath("/mnt/docs/Taxes-old")))
	must(t, os.Mkdir(sys.HostPath("/mnt/docs/Taxes"), 0o755))
	must(t, os.WriteFile(sys.HostPath("/mnt/docs/Taxes/other.txt"), []byte("x"), 0o644))
	_, err = sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, false, nil)
	wantInput(t, err, "no longer the folder that was just changed")
	if strings.Contains(ownersJSON(t, sys), "other.txt") {
		t.Error("changed the folder moved into its place")
	}
	must(t, os.MkdirAll(sys.HostPath("/mnt/docs/.zfs/snapshot/x"), 0o755))
	_, err = sys.ApplyInside(bg, "/mnt/docs/.zfs/snapshot/x", FolderIdent{}, c, false, nil)
	wantInput(t, err, "inside a snapshot")
}

// A list the kernel took with named entries out of order, and an id twice,
// reads and changes.
func TestUnsortedListReadsAndChanges(t *testing.T) {
	sys := permsHost(t)
	raw := rawACL(entry(aclUserObj, 7, aclUndefinedID), entry(aclUser, 4, 1002), entry(aclUser, 6, 1001), entry(aclUser, 7, 1002),
		entry(aclGroupObj, 5, aclUndefinedID), entry(aclMask, 7, aclUndefinedID), entry(aclOther, 5, aclUndefinedID))
	fd, err := sys.openDir("/mnt/docs")
	must(t, err)
	must(t, sys.perms().SetACL(fd, "/mnt/docs", aclXattrAccess, raw))
	_ = syscall.Close(fd)
	p := readPerms(t, sys, "/mnt/docs")
	if len(p.Entries) != 2 || p.Entries[0].Name != "alice" || p.Entries[1].Name != "bob" || p.Entries[1].Bits != 4 {
		t.Fatalf("%+v", p.Entries)
	}
	_, err = sys.SetFolderPerms(bg, "/mnt/docs", p.Version, model.PermChange{Grant: []model.PermEntry{{Kind: "user", Name: "scanner", Can: "r"}}})
	must(t, err)
	if p := readPerms(t, sys, "/mnt/docs"); len(p.Entries) != 3 {
		t.Errorf("%+v", p.Entries)
	}
}

// Every entry looked at counts towards the limit, links included, and a
// run cut by it says how far it got.
func TestLimitCountsWhatIsLeftAlone(t *testing.T) {
	sys := permsHost(t)
	defer func(n int) { permLimit = n }(permLimit)
	permLimit = 2
	must(t, os.Mkdir(sys.HostPath("/mnt/docs/links"), 0o755))
	for _, n := range []string{"a", "b", "c"} {
		must(t, os.Symlink("/etc", sys.HostPath("/mnt/docs/links/"+n)))
	}
	must(t, os.WriteFile(sys.HostPath("/mnt/docs/links/f.txt"), []byte("x"), 0o644))
	c := model.PermChange{OthersCan: "none"}
	_, err := sys.PlanFolderPerms(bg, "/mnt/docs/links", c, true, false)
	wantInput(t, err, "holds more than 2 files, folders and other entries")
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs/Taxes", c, false, false)
	must(t, err)
	got, err := sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, false, nil)
	wantInput(t, err, "stopped after looking at 2 of them, of which")
	if got.Seen() != 2 || !got.More {
		t.Errorf("%+v", got)
	}
}

// pathFailPerms fails the mode change of one path: times times, or always
// when times is negative.
type pathFailPerms struct {
	PermOps
	path  string
	times int
}

func (f *pathFailPerms) Chmod(fd int, path string, mode uint32) error {
	if path == f.path && f.times != 0 {
		f.times--
		return syscall.EIO
	}
	return f.PermOps.Chmod(fd, path, mode)
}

// An entry whose change fails half way is put back; when that fails too it
// is counted as partly changed.
func TestApplyInsidePutsBackAFailedEntry(t *testing.T) {
	sys := permsHost(t)
	fp := &pathFailPerms{PermOps: sys.perms(), path: "/mnt/docs/Taxes/receipt.pdf", times: 1}
	sys.Perms = fp
	c := model.PermChange{Owner: "alice"}
	plan, err := sys.PlanFolderPerms(bg, "/mnt/docs/Taxes", c, true, false)
	must(t, err)
	got, err := sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, false, nil)
	must(t, err)
	if got.Failed != 1 || got.Partly != 0 || got.Changed != 2 {
		t.Errorf("%+v", got)
	}
	file := func() PermStat {
		fd, err := syscall.Open(sys.HostPath("/mnt/docs/Taxes/receipt.pdf"), syscall.O_RDONLY, 0)
		must(t, err)
		defer func() { _ = syscall.Close(fd) }()
		st, err := sys.perms().Stat(fd, "/mnt/docs/Taxes/receipt.pdf")
		must(t, err)
		return st
	}
	if st := file(); st.UID != 0 {
		t.Errorf("not put back: owner %d", st.UID)
	}
	fp.times = -1
	got, err = sys.ApplyInside(bg, "/mnt/docs/Taxes", plan.Ident(), c, false, nil)
	must(t, err)
	if got.Failed != 1 || got.Partly != 1 || !strings.Contains(got.Failures[0], "partly changed") {
		t.Errorf("%+v", got)
	}
}

// An entry shown by number (its account gone), or for id 0, can be taken
// out by that number; nothing is given to a number.
func TestRevokeByNumber(t *testing.T) {
	sys := permsHost(t)
	raw := rawACL(entry(aclUserObj, 7, aclUndefinedID), entry(aclUser, 4, 0), entry(aclUser, 6, 4242),
		entry(aclGroupObj, 5, aclUndefinedID), entry(aclMask, 7, aclUndefinedID), entry(aclOther, 5, aclUndefinedID))
	fd, err := sys.openDir("/mnt/docs")
	must(t, err)
	must(t, sys.perms().SetACL(fd, "/mnt/docs", aclXattrAccess, raw))
	_ = syscall.Close(fd)
	p := readPerms(t, sys, "/mnt/docs")
	if len(p.Entries) != 2 || p.Entries[1].Name != "4242" || p.Entries[1].Known {
		t.Fatalf("%+v", p.Entries)
	}
	_, err = sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Grant: []model.PermEntry{{Kind: "user", Name: "4242", Can: "r"}}})
	wantInput(t, err, "not a valid name")
	_, err = sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Revoke: []model.PermRef{{Kind: "user", Name: "4242"}, {Kind: "user", Name: "0"}}})
	must(t, err)
	if p := readPerms(t, sys, "/mnt/docs"); len(p.Entries) != 0 {
		t.Errorf("%+v", p.Entries)
	}
}

// Owner and group are the ones the page offers: share users, and users or
// an ordinary group.
func TestOwnerAndGroupAreOnesThePageOffers(t *testing.T) {
	sys := permsHost(t)
	_, err := sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Owner: "nobody"})
	wantInput(t, err, "nobody is not a share user")
	_, err = sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Group: "nogroup"})
	wantInput(t, err, "group nogroup is not one a folder can be given")
	_, err = sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Owner: "alice", Group: "family"})
	must(t, err)
	// An ordinary account that is not a share user may own a folder too, so
	// a host that serves NFS only can set an owner; a system account may not.
	r := sys.Runner.(*DevRunner)
	r.Accounts["carol"] = DevAccount{UID: 1500}
	r.Accounts["daemon9"] = DevAccount{UID: 90}
	must(t, r.save())
	_, err = sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Owner: "carol"})
	must(t, err)
	_, err = sys.SetFolderPerms(bg, "/mnt/docs", "", model.PermChange{Owner: "daemon9"})
	wantInput(t, err, "daemon9 is not a share user or an ordinary account")
	names, _, err := sys.PermOwners(bg)
	must(t, err)
	if got := strings.Join(names, " "); !strings.Contains(got, "carol") || strings.Contains(got, "daemon9") || strings.Contains(got, "root") {
		t.Errorf("owners offered: %s", got)
	}
}

// When who may get in cannot be read, the warnings say so.
func TestReachWarningsSayWhenTheyCannotCheck(t *testing.T) {
	sys := permsHost(t)
	r, err := sys.ReadFolderPerms(bg, "/mnt/docs/Taxes")
	must(t, err)
	sys.Runner.(*DevRunner).Fail = map[string]string{"getent": "boom"}
	got := strings.Join(sys.ReachWarnings(bg, "docs", "/mnt/docs", "/mnt/docs/Taxes", r, map[string]string{"alice": "rw"}), "\n")
	if !strings.Contains(got, "Whether alice, whom share docs lets in, can open this folder could not be checked") {
		t.Errorf("%q", got)
	}
}
