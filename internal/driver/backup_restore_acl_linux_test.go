package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// fakeACLs replaces the xattr calls of a restore. get answers for the
// access ACL with acl (nil: none), set and remove with their errors, and
// lchown records what it was asked.
type fakeACLs struct {
	acl       []byte
	getErr    error
	setErr    error
	removeErr error
	chowned   []string
	sets      int
}

func (f *fakeACLs) install(t *testing.T) {
	t.Helper()
	saved := restoreXattr
	t.Cleanup(func() { restoreXattr = saved })
	restoreXattr.remove = func(string, string) error { return f.removeErr }
	restoreXattr.get = func(_, attr string, dest []byte) (int, error) {
		if f.getErr != nil {
			return 0, f.getErr
		}
		if attr != xattrACLAccess || f.acl == nil {
			return 0, unix.ENODATA
		}
		return copy(dest, f.acl), nil
	}
	restoreXattr.set = func(string, string, []byte, int) error { f.sets++; return f.setErr }
	restoreXattr.lchown = func(p string, uid, gid int) error {
		if uid != 0 || gid != 0 {
			return errors.New("not to root")
		}
		f.chowned = append(f.chowned, p)
		return nil
	}
}

type aclEntry struct {
	tag, perm uint16
	id        uint32
}

func aclBytes(t *testing.T, entries ...aclEntry) []byte {
	t.Helper()
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, posixACLVersion)
	for _, e := range entries {
		_ = binary.Write(&b, binary.LittleEndian, e)
	}
	return b.Bytes()
}

func TestRestoredFolderWithoutACLSupport(t *testing.T) {
	none := ^uint32(0)
	// The owning group may only read; a named user may write. The mode's
	// group bits are the mask: rwx.
	strict := aclBytes(t, aclEntry{aclTagUserObj, 7, none}, aclEntry{aclTagUser, 7, 1234}, aclEntry{aclTagGroupObj, 4, none},
		aclEntry{aclTagMask, 7, none}, aclEntry{aclTagOther, 0, none})
	// The mode says all the ACL does for the owner, group and others.
	plain := aclBytes(t, aclEntry{aclTagUserObj, 7, none}, aclEntry{aclTagUser, 5, 1234}, aclEntry{aclTagGroupObj, 5, none},
		aclEntry{aclTagMask, 5, none}, aclEntry{aclTagOther, 0, none})
	for _, tc := range []struct {
		name     string
		fake     fakeACLs
		mode     os.FileMode
		wantMode os.FileMode
		wantRoot bool
		wantErr  bool
		wantLog  []string
	}{
		{name: "mergerfs xattr=nosys", fake: fakeACLs{removeErr: unix.ENOSYS, getErr: unix.ENOSYS}, mode: 0o750, wantMode: 0o750,
			wantLog: []string{"those of the current one"}},
		{name: "ENOTSUP from the destination", fake: fakeACLs{removeErr: unix.ENOTSUP, acl: plain, setErr: unix.ENOTSUP}, mode: 0o750, wantMode: 0o750,
			wantLog: []string{"cannot hold ACLs", "those of the current one"}},
		{name: "EOPNOTSUPP from the destination", fake: fakeACLs{acl: plain, setErr: unix.EOPNOTSUPP}, mode: 0o750, wantMode: 0o750,
			wantLog: []string{"cannot hold ACLs"}},
		{name: "ENOSYS from the destination", fake: fakeACLs{acl: plain, setErr: unix.ENOSYS}, mode: 0o750, wantMode: 0o750,
			wantLog: []string{"cannot hold ACLs"}},
		{name: "the mode alone would let the group write", fake: fakeACLs{acl: strict, setErr: unix.EOPNOTSUPP}, mode: 0o770, wantMode: 0o700, wantRoot: true,
			wantLog: []string{"cannot hold ACLs", "only root can open"}},
		{name: "named user has fewer rights than the owning group", fake: fakeACLs{acl: aclBytes(t,
			aclEntry{aclTagUserObj, 7, none}, aclEntry{aclTagUser, 0, 1234}, aclEntry{aclTagGroupObj, 5, none},
			aclEntry{aclTagMask, 5, none}, aclEntry{aclTagOther, 0, none}), setErr: unix.ENOTSUP}, mode: 0o750, wantMode: 0o700, wantRoot: true},
		{name: "named group has fewer rights than others", fake: fakeACLs{acl: aclBytes(t,
			aclEntry{aclTagUserObj, 7, none}, aclEntry{aclTagGroupObj, 5, none}, aclEntry{aclTagGroup, 0, 1234},
			aclEntry{aclTagMask, 5, none}, aclEntry{aclTagOther, 5, none}), setErr: unix.ENOTSUP}, mode: 0o755, wantMode: 0o700, wantRoot: true},
		{name: "named group can still be dropped safely", fake: fakeACLs{acl: aclBytes(t,
			aclEntry{aclTagUserObj, 7, none}, aclEntry{aclTagGroupObj, 7, none}, aclEntry{aclTagGroup, 5, 1234},
			aclEntry{aclTagMask, 7, none}, aclEntry{aclTagOther, 5, none}), setErr: unix.ENOTSUP}, mode: 0o775, wantMode: 0o775},
		{name: "an ACL Diskyard cannot read", fake: fakeACLs{acl: []byte{1, 2, 3}, setErr: unix.EOPNOTSUPP}, mode: 0o750, wantMode: 0o700, wantRoot: true},
		{name: "another error", fake: fakeACLs{acl: plain, setErr: unix.EIO}, mode: 0o750, wantErr: true},
		{name: "ACL kept", fake: fakeACLs{acl: strict}, mode: 0o770, wantMode: 0o770},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fake
			f.install(t)
			root := t.TempDir()
			current, restored := filepath.Join(root, "current"), filepath.Join(root, "restored")
			for _, d := range []string{current, restored} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(current, tc.mode); err != nil {
				t.Fatal(err)
			}
			var log strings.Builder
			fill := &folderFiller{logOut: &log}
			err := fill.likeCurrentFolder(restored, current)
			if tc.wantErr {
				if !errors.Is(err, unix.EIO) {
					t.Fatalf("err %v, want EIO", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat(restored)
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != tc.wantMode {
				t.Errorf("mode %v, want %v", got, tc.wantMode)
			}
			if got := len(f.chowned) > 0; got != tc.wantRoot {
				t.Errorf("closed to root: %v, want %v", got, tc.wantRoot)
			}
			for _, w := range tc.wantLog {
				if !strings.Contains(log.String(), w) {
					t.Errorf("the log does not say %q: %s", w, log.String())
				}
			}
			// Said once, however many folders.
			if err := fill.likeCurrentFolder(restored, current); err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(log.String(), "cannot hold ACLs"); n > 1 {
				t.Errorf("said %d times: %s", n, log.String())
			}
		})
	}
}

// A restore to a pool that answers ENOSYS for every xattr finishes, and
// keeps what it restored.
func TestRestoreToAPoolWithoutXattrs(t *testing.T) {
	f := fakeACLs{removeErr: unix.ENOSYS, getErr: unix.ENOSYS, setErr: unix.ENOSYS}
	f.install(t)
	repo := fakeResticRepo(t)
	share := t.TempDir()
	priv := share + "/private"
	put(t, priv+"/now.txt", "now")
	put(t, repo+priv+"/a.txt", "a")
	put(t, repo+priv+"/.unrecorded", "")
	if err := os.Chmod(priv, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
		Repo: repo, SnapshotID: "a1b2c3d4", Path: priv, TargetDir: share,
	}, testCreds, nil); err != nil {
		t.Fatal(err)
	}
	found, _ := filepath.Glob(share + "/diskyard-restore-*/private/a.txt")
	if len(found) != 1 {
		t.Fatalf("restored: %v", found)
	}
	fi, err := os.Stat(filepath.Dir(found[0]))
	if err != nil || fi.Mode().Perm() != 0o750 {
		t.Errorf("restored folder %v %v, want mode 0750", fi.Mode(), err)
	}
}

// A real ACL, on a file system that holds them, comes along.
func TestRestoreOverTheOriginalKeepsTheACL(t *testing.T) {
	none := ^uint32(0)
	acl := aclBytes(t, aclEntry{aclTagUserObj, 7, none}, aclEntry{aclTagUser, 5, 1234}, aclEntry{aclTagGroupObj, 0, none},
		aclEntry{aclTagMask, 5, none}, aclEntry{aclTagOther, 0, none})
	repo, share := fakeResticRepo(t), t.TempDir()
	priv := share + "/private"
	put(t, priv+"/now.txt", "now")
	put(t, repo+priv+"/a.txt", "a")
	put(t, repo+priv+"/.unrecorded", "")
	for _, attr := range []string{xattrACLAccess, xattrACLDefault} {
		if err := unix.Setxattr(priv, attr, acl, 0); noACLs(err) {
			t.Skip("no ACLs here")
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
		Repo: repo, SnapshotID: "a1b2c3d4", Path: priv, TargetDir: share, InPlace: true,
	}, testCreds, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(priv + "/a.txt"); err != nil {
		t.Fatal(err)
	}
	for _, attr := range []string{xattrACLAccess, xattrACLDefault} {
		buf := make([]byte, 1024)
		n, err := unix.Getxattr(priv, attr, buf)
		if err != nil || !bytes.Equal(buf[:n], acl) {
			t.Errorf("%s is %x, %v; want %x", attr, buf[:max(n, 0)], err, acl)
		}
	}
}

// namedUserACL lets in uid with perm, and the owning group with group.
func namedUserACL(t *testing.T, uid uint32, perm, group uint16) []byte {
	t.Helper()
	none := ^uint32(0)
	return aclBytes(t, aclEntry{aclTagUserObj, 7, none}, aclEntry{aclTagUser, perm, uid}, aclEntry{aclTagGroupObj, group, none},
		aclEntry{aclTagMask, perm | group, none}, aclEntry{aclTagOther, 0, none})
}

func aclOf(t *testing.T, dir, attr string) []byte {
	t.Helper()
	buf := make([]byte, 1024)
	n, err := unix.Getxattr(dir, attr, buf)
	if errors.Is(err, unix.ENODATA) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf[:n]
}

// aclFolder is a folder on a disk with ACLs.
func aclFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := unix.Setxattr(dir, xattrACLDefault, namedUserACL(t, 4321, 7, 7), 0); err != nil {
		t.Skipf("no ACLs here: %v", err)
	}
	return dir
}

// Rustic leaves alone the folder it restores into: Diskyard sets its ACLs.
func TestRusticFolderGetsItsACLsBack(t *testing.T) {
	dir := aclFolder(t)
	access, deflt := namedUserACL(t, 1002, 7, 5), namedUserACL(t, 1002, 5, 5)
	n := rusticNode{Type: "dir", Mode: uint32(os.ModeDir | os.ModeSetgid | 0o770), Mtime: "2020-01-02T03:04:05Z",
		Xattrs: []rusticXattr{{xattrACLDefault, deflt}, {"user.note", []byte("kept")}, {"no.such.kind", []byte("x")}, {xattrACLAccess, access}}}
	var log bytes.Buffer
	if err := applyRusticMeta(dir, "/srv/a", n, &log); err != nil {
		t.Fatal(err)
	}
	if got := aclOf(t, dir, xattrACLAccess); !bytes.Equal(got, access) {
		t.Errorf("access ACL %x, want %x", got, access)
	}
	if got := aclOf(t, dir, xattrACLDefault); !bytes.Equal(got, deflt) {
		t.Errorf("default ACL %x, want %x", got, deflt)
	}
	if got := aclOf(t, dir, "user.note"); string(got) != "kept" {
		t.Errorf("attribute %q", got)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode() != os.ModeDir|os.ModeSetgid|0o770 || fi.ModTime().Year() != 2020 {
		t.Errorf("%v %v", fi, err)
	}
	if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"no.such.kind"`) {
		t.Errorf("log %q", got)
	}
}

func TestRusticFolderWhereNoACLsAreHeld(t *testing.T) {
	for _, tc := range []struct {
		name        string
		group       uint16 // what the owning group may do; its mode says rwx
		mode        os.FileMode
		wantMode    os.FileMode
		wantRoot    bool
		wantLog     string
		dropDefault bool
	}{
		{"the mode lets in no more", 7, 0o770, 0o770, false, "has its owner and mode only", false},
		{"the mode would let in more", 5, 0o770, 0o700, true, "only root can open", false},
		{"a default ACL alone closes nothing", 5, 0o770, 0o770, false, "has its owner and mode only", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeACLs{setErr: unix.EOPNOTSUPP}
			fake.install(t)
			attr := xattrACLAccess
			if tc.dropDefault {
				attr = xattrACLDefault
			}
			dir := t.TempDir()
			n := rusticNode{Type: "dir", Mode: uint32(os.ModeDir | tc.mode), Xattrs: []rusticXattr{{attr, namedUserACL(t, 1002, 7, tc.group)}}}
			var log bytes.Buffer
			if err := applyRusticMeta(dir, "/srv/a", n, &log); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != tc.wantMode {
				t.Errorf("mode %v %v, want %v", fi.Mode(), err, tc.wantMode)
			}
			if (len(fake.chowned) == 1) != tc.wantRoot || !strings.Contains(log.String(), tc.wantLog) {
				t.Errorf("given to root %q, log %q", fake.chowned, log.String())
			}
		})
	}
	(&fakeACLs{setErr: unix.EIO}).install(t)
	n := rusticNode{Type: "dir", Mode: uint32(os.ModeDir | 0o750), Xattrs: []rusticXattr{{xattrACLAccess, namedUserACL(t, 1, 5, 5)}}}
	if err := applyRusticMeta(t.TempDir(), "/srv/a", n, &bytes.Buffer{}); !errors.Is(err, unix.EIO) {
		t.Errorf("a disk error: %v", err)
	}
}

// The restore folder must hand nothing on that it inherited itself, and has it
// again when it is done.
func TestRestoreFolderHandsNoACLOn(t *testing.T) {
	dir := aclFolder(t)
	dest, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()
	info, _ := dest.Stat()
	work, err := makeRestoreFolder(dest, "diskyard-restore-")
	if err != nil {
		t.Fatal(err)
	}
	defer work.Close()
	if aclOf(t, work.Name(), xattrACLDefault) == nil {
		t.Fatal("the new folder inherited nothing: this test shows nothing")
	}
	had, err := takeACLs(work)
	if err != nil {
		t.Fatal(err)
	}
	below := filepath.Join(work.Name(), "private")
	if err := os.Mkdir(below, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{work.Name(), below} {
		if a, b := aclOf(t, d, xattrACLAccess), aclOf(t, d, xattrACLDefault); a != nil || b != nil {
			t.Errorf("%s has ACLs: %x %x", d, a, b)
		}
	}
	if err := had.likeDest(work, info); err != nil {
		t.Fatal(err)
	}
	if got, want := aclOf(t, work.Name(), xattrACLDefault), aclOf(t, dir, xattrACLDefault); !bytes.Equal(got, want) {
		t.Errorf("the finished folder's default ACL is %x, want %x", got, want)
	}
	if fi, _ := work.Stat(); fi.Mode() != info.Mode() {
		t.Errorf("mode %v, want %v", fi.Mode(), info.Mode())
	}
}
