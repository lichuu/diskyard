//go:build linux

package driver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

// These tests use real syscalls on the test's temporary directory. Run as
// root in a container (see the commit message) they also cover ownership
// and a second filesystem; the ACL tests skip on a filesystem without
// POSIX ACLs.

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return os.FileMode(st.Mode & 0o7777)
}

func mustWrite(t *testing.T, p string, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, []byte("x"), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		t.Fatal(err)
	}
}

// permTree makes <root>/share with a photo (0644), a script (0755), a
// subfolder, a link to a file outside the share and a file with a second
// name outside the share. As root the tree is given to nobody first, since
// diskyard refuses set-group-ID folders of the root group.
func permTree(t *testing.T) (root, share, outside string) {
	t.Helper()
	root = t.TempDir()
	share = filepath.Join(root, "share")
	outside = filepath.Join(root, "outside.txt")
	for _, d := range []string{share, filepath.Join(share, "sub")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(share, "photo.jpg"), 0o644)
	mustWrite(t, filepath.Join(share, "run.sh"), 0o755)
	mustWrite(t, filepath.Join(share, "sub", "doc.txt"), 0o600)
	mustWrite(t, outside, 0o600)
	if err := os.Symlink(outside, filepath.Join(share, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(share, "linked.txt")); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		_ = filepath.Walk(root, func(p string, _ os.FileInfo, _ error) error { return os.Lchown(p, 65534, 65534) })
	}
	return root, share, outside
}

func TestRecursivePermsTreatFilesAndFoldersApart(t *testing.T) {
	root, share, outside := permTree(t)
	h := NewLinux()
	req := domain.SetFolderPermsRequest{Path: share, Mode: "2775", Recursive: true, DryRun: true}

	preview, err := h.SetFolderPerms(context.Background(), []string{root}, req)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if mode(t, filepath.Join(share, "photo.jpg")) != 0o644 {
		t.Fatal("a preview changed a file")
	}
	// share, sub; photo, run.sh, doc.txt, linked.txt (hard link, left alone).
	if preview.Folders != 2 || preview.Files != 4 || preview.HardLinks != 1 || preview.Skipped != 2 {
		t.Fatalf("preview counts = %+v", preview)
	}
	if preview.ChangedFolders != 2 || preview.ChangedFiles != 3 || len(preview.Changes) != 5 {
		t.Fatalf("preview changes = %+v", preview)
	}

	req.DryRun = false
	rep, err := h.SetFolderPerms(context.Background(), []string{root}, req)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if rep.ChangedFolders != 2 || rep.ChangedFiles != 3 || rep.Failed != 0 {
		t.Fatalf("report = %+v", rep)
	}
	for p, want := range map[string]os.FileMode{
		share:                               0o2775,
		filepath.Join(share, "sub"):         0o2775,
		filepath.Join(share, "photo.jpg"):   0o664, // never executable, never set-group-ID
		filepath.Join(share, "run.sh"):      0o775, // execute kept where it was
		filepath.Join(share, "sub/doc.txt"): 0o664,
		outside:                             0o600, // hard link and symlink target left alone
	} {
		if got := mode(t, p); got != want {
			t.Errorf("%s = %04o, want %04o", p, got, want)
		}
	}

	again, err := h.SetFolderPerms(context.Background(), []string{root}, domain.SetFolderPermsRequest{Path: share, Mode: "2775", Recursive: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if again.ChangedFolders+again.ChangedFiles != 0 {
		t.Fatalf("applying the same change twice changes things again: %+v", again)
	}

	req.IncludeHardLinks = true
	if _, err := h.SetFolderPerms(context.Background(), []string{root}, req); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, outside); got != 0o664 {
		t.Fatalf("with includeHardLinks the linked file is changed under every name: %04o", got)
	}
}

func TestFolderPermsRefusesUnsafeRequests(t *testing.T) {
	root, share, _ := permTree(t)
	h := NewLinux()
	for _, req := range []domain.SetFolderPermsRequest{
		{Path: share, Mode: "4775"},
		{Path: share, Mode: "6777", Recursive: true},
		{Path: share, Owner: "root", Recursive: true},
		{Path: share, Owner: "root", Mode: "0777"},
		{Path: root, Mode: "0755"},                                    // a share root itself
		{Path: filepath.Join(share, ".snapshots", "x"), Mode: "0755"}, // inside a snapshot
		{Path: share, Owner: "4242"},                                  // a typed number
	} {
		if _, err := h.SetFolderPerms(context.Background(), []string{root}, req); err == nil {
			t.Errorf("%+v was accepted", req)
		}
	}
}

func TestRecursivePermsStayOutOfSnapshotsAndOtherFilesystems(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: a root-owned .snapshots folder and a tmpfs mount")
	}
	root, share, _ := permTree(t)
	snaps := filepath.Join(share, ".snapshots")
	if err := os.Mkdir(snaps, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(snaps, "old.jpg"), 0o644)
	mnt := filepath.Join(share, "mnt")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	mounted := unix.Mount("tmpfs", mnt, "tmpfs", 0, "mode=0755") == nil
	if mounted {
		defer unix.Unmount(mnt, unix.MNT_DETACH)
		mustWrite(t, filepath.Join(mnt, "other.txt"), 0o600)
	}
	rep, err := NewLinux().SetFolderPerms(context.Background(), []string{root}, domain.SetFolderPermsRequest{Path: share, Mode: "2770", Group: "nogroup", Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := mode(t, filepath.Join(snaps, "old.jpg")); got != 0o644 {
		t.Fatalf("a file in .snapshots was changed to %04o", got)
	}
	if mounted {
		if got := mode(t, filepath.Join(mnt, "other.txt")); got != 0o600 {
			t.Fatalf("a file on another filesystem was changed to %04o", got)
		}
	} else {
		t.Log("tmpfs mount not permitted here; other-filesystem case not covered")
	}
	var reasons []string
	for _, s := range rep.SkippedPaths {
		reasons = append(reasons, s.Reason)
	}
	if !strings.Contains(strings.Join(reasons, ";"), "snapshot folder") {
		t.Fatalf("skips = %+v", rep.SkippedPaths)
	}
}

func aclXattr(t *testing.T, p string) []byte {
	t.Helper()
	buf := make([]byte, 1024)
	n, err := unix.Getxattr(p, xattrACLAccess, buf)
	if errors.Is(err, unix.ENODATA) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf[:n]
}

// Audit finding 2: with a named entry the mode bits hold the mask. Reading
// that as the group's permission and saving it back gave the group rwx.
func TestACLReSaveIsANoOpAndRemovingAnEntryRestoresTheGroup(t *testing.T) {
	root := t.TempDir()
	share := filepath.Join(root, "private")
	if err := os.Mkdir(share, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(share, 0o750); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		_ = os.Chown(share, 65534, 65534)
	}
	h := NewLinux()
	ctx := context.Background()
	grant := domain.SetFolderPermsRequest{Path: share, Mode: "0750", ACL: []domain.ACLEntry{{Kind: "user", Name: "nobody", Perm: "rwx"}}}
	if _, err := h.SetFolderPerms(ctx, []string{root}, grant); err != nil {
		if strings.Contains(err.Error(), "keeps no POSIX ACLs") || errors.Is(err, unix.EOPNOTSUPP) {
			t.Skipf("filesystem without POSIX ACLs: %v", err)
		}
		t.Fatal(err)
	}
	fp, err := h.GetFolderPerms(ctx, []string{root}, share)
	if err != nil {
		t.Fatal(err)
	}
	if fp.Mode != "0750" || fp.Mask != "rwx" {
		t.Fatalf("read back mode %s mask %s, want the group's own 0750 and mask rwx", fp.Mode, fp.Mask)
	}
	before := aclXattr(t, share)

	// Save exactly what was read: nothing changes.
	resave := domain.SetFolderPermsRequest{Path: share, Owner: fp.Owner, Group: fp.Group, Mode: fp.Mode, ACL: fp.ACL, DefaultACL: fp.DefaultACL}
	resave.DryRun = true
	rep, err := h.SetFolderPerms(ctx, []string{root}, resave)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ChangedFolders != 0 {
		t.Fatalf("re-saving an unchanged ACL would change it: %+v", rep.Changes)
	}
	resave.DryRun = false
	if _, err := h.SetFolderPerms(ctx, []string{root}, resave); err != nil {
		t.Fatal(err)
	}
	if after := aclXattr(t, share); !bytes.Equal(before, after) {
		t.Fatalf("re-save changed the ACL xattr:\n%x\n%x", before, after)
	}

	// Take the entry out: the group is back to r-x, not the mask's rwx.
	revoke := domain.SetFolderPermsRequest{Path: share, Mode: fp.Mode, ACL: []domain.ACLEntry{}}
	if _, err := h.SetFolderPerms(ctx, []string{root}, revoke); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, share); got != 0o750 {
		t.Fatalf("after removing the entry the folder is %04o, want 0750", got)
	}
}

// A folder whose owner has no passwd entry (copied from another machine)
// reads back as the number and can be saved as it was.
func TestFolderPermsKeepABareNumericOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to give a folder to an id with no account")
	}
	root := t.TempDir()
	share := filepath.Join(root, "copied")
	if err := os.Mkdir(share, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(share, 54321, 54321); err != nil {
		t.Fatal(err)
	}
	h := NewLinux()
	fp, err := h.GetFolderPerms(context.Background(), []string{root}, share)
	if err != nil {
		t.Fatal(err)
	}
	if fp.Owner != "54321" || fp.Group != "54321" {
		t.Fatalf("owner %s group %s", fp.Owner, fp.Group)
	}
	if _, err := h.SetFolderPerms(context.Background(), []string{root}, domain.SetFolderPermsRequest{Path: share, Owner: fp.Owner, Group: fp.Group, Mode: "0775"}); err != nil {
		t.Fatalf("re-saving a numeric owner: %v", err)
	}
	if got := mode(t, share); got != 0o775 {
		t.Fatalf("mode %04o", got)
	}
}
