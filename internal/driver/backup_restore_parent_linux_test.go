package driver

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A folder the backup holds no owner and rights of gets those of the current one. Where the
// restore does not go back into the folder it came from, the current one is opened by its whole
// path: a parent swapped for a link must not lend the restored folder another folder's owner.
func TestRestoredFolderTakesNothingThroughASwappedParent(t *testing.T) {
	base := t.TempDir()
	for _, p := range []string{"src/parent/private", "attacker/private", "restored"} {
		if err := os.MkdirAll(filepath.Join(base, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(base, "attacker/private")
	if err := os.Chmod(other, 0o777); err != nil {
		t.Fatal(err)
	}
	root := os.Getuid() == 0
	if root {
		if err := os.Chown(other, 1234, 1235); err != nil {
			t.Fatal(err)
		}
	}
	// What somebody who may write in src does between the check and the restore.
	parent := filepath.Join(base, "src/parent")
	if err := os.Rename(parent, parent+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "attacker"), parent); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(base, "restored")
	var log bytes.Buffer
	f := &folderFiller{logOut: &log}
	if err := f.likeCurrentFolder(restored, filepath.Join(parent, "private")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(restored)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	t.Logf("root %v: restored folder is %v, owner %d:%d; log: %s", root, fi.Mode(), st.Uid, st.Gid, log.String())
	if fi.Mode().Perm() != 0o700 || root && (st.Uid != 0 || st.Gid != 0) {
		t.Errorf("the restored folder is %v of %d:%d: taken from the folder the link leads to", fi.Mode(), st.Uid, st.Gid)
	}
}
