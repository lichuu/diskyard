//go:build linux

package driver

import (
	"bytes"
	"encoding/base64"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A folder the publish makes carries the source folder's access and default
// ACLs. Across filesystems (ext4 to XFS, where root also sees the ACLs as
// trusted.SGI_ACL_*) test/placement_move_realtools.sh proves it.
func TestPlacementMadeFolderKeepsACLs(t *testing.T) {
	f := newMoveFixture(t)
	acl, _ := base64.StdEncoding.DecodeString("AgAAAAEABwD/////AgAHANIEAAAEAAcA/////xAABwD/////IAAFAP////8=")
	dir := filepath.Join(f.primary, "done/2026")
	for _, name := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
		if err := unix.Setxattr(dir, name, acl, 0); err != nil {
			t.Skipf("this filesystem keeps no ACLs: %v", err)
		}
	}
	if _, err, _ := f.run(nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
		buf := make([]byte, 256)
		n, err := unix.Getxattr(filepath.Join(f.secondary, "done/2026"), name, buf)
		if err != nil || !bytes.Equal(buf[:n], acl) {
			t.Errorf("%s on the made folder: %x %v", name, buf[:max(n, 0)], err)
		}
	}
}
