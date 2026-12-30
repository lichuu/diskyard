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
