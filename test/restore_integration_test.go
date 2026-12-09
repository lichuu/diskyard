//go:build integration

package integration

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/system"
)

// Restoring from a snapshot with the distribution's own cp, as root (so
// owners can be kept), on whatever filesystem the container has. The
// snapshot is a plain folder where a ZFS snapshot would be
// (.zfs/snapshot/NAME): what is proved here is cp's behaviour and the
// confinement, not ZFS. TestRestoreBtrfs, run by test/restore-btrfs.sh in
// a privileged container, does the same on a real Btrfs snapshot.

var restoreTaken = time.Date(2026, 3, 1, 2, 0, 0, 0, time.Local)

// restoreTree makes, under share, the files a restore test needs: a folder
// owned by 1234:5678 holding a file (mode 0640, an old time, user.DOSATTRIB
// when the filesystem has user attributes), a link inside it and a link to
// /etc/shadow; a name starting with a dash and one with a newline. It
// reports whether user attributes were set.
func restoreTree(t *testing.T, share string) bool {
	t.Helper()
	proj := filepath.Join(share, "Projects")
	must(t, os.MkdirAll(proj, 0o755))
	must(t, os.WriteFile(filepath.Join(proj, "report.docx"), []byte("march"), 0o640))
	must(t, os.Symlink("report.docx", filepath.Join(proj, "link")))
	must(t, os.Symlink("/etc/shadow", filepath.Join(proj, "shadow")))
	must(t, os.WriteFile(filepath.Join(share, "-rf"), []byte("dash"), 0o644))
	must(t, os.WriteFile(filepath.Join(share, "new\nline"), []byte("nl"), 0o644))
	xattrs := syscall.Setxattr(filepath.Join(proj, "report.docx"), "user.DOSATTRIB", []byte{0x11, 0x00}, 0) == nil
	for _, p := range []string{filepath.Join(proj, "report.docx"), proj} {
		must(t, os.Lchown(p, 1234, 5678))
	}
	must(t, os.Chmod(proj, 0o2750))
	for _, p := range []string{filepath.Join(proj, "report.docx"), proj} {
		must(t, os.Chtimes(p, restoreTaken, restoreTaken))
	}
	return xattrs
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// sameMeta fails unless a and b (not followed) have the same owner, group,
// mode and modification time, and, when attrs, the same user.DOSATTRIB.
func sameMeta(t *testing.T, a, b string, attrs bool) {
	t.Helper()
	var sa, sb syscall.Stat_t
	must(t, syscall.Lstat(a, &sa))
	must(t, syscall.Lstat(b, &sb))
	if sa.Uid != sb.Uid || sa.Gid != sb.Gid || sa.Mode != sb.Mode || sa.Mtim != sb.Mtim {
		t.Errorf("%s: owner %d:%d mode %o time %v, want %d:%d %o %v", b, sb.Uid, sb.Gid, sb.Mode, sb.Mtim, sa.Uid, sa.Gid, sa.Mode, sa.Mtim)
	}
	if !attrs {
		return
	}
	for _, name := range []string{"user.DOSATTRIB", "security.NTACL"} {
		va, ea := getxattr(a, name)
		vb, eb := getxattr(b, name)
		if (ea == nil) != (eb == nil) || !bytes.Equal(va, vb) {
			t.Errorf("%s: %s is %x (%v), want %x (%v)", b, name, vb, eb, va, ea)
		}
	}
}

func getxattr(p, name string) ([]byte, error) {
	buf := make([]byte, 256)
	n, err := syscall.Getxattr(p, name, buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func cpVersion(t *testing.T) {
	out, err := exec.Command(system.RestoreToolPath(), "--version").Output()
	if err != nil {
		t.Fatalf("cp --version: %v", err)
	}
	t.Logf("%s: %s", system.RestoreToolPath(), strings.SplitN(string(out), "\n", 2)[0])
}

// restoreRound restores out of snapshot (the folder top) into the share v:
// a changed file (beside), a deleted folder (its own name, links kept),
// names with a dash and a newline, then the refusals.
func restoreRound(t *testing.T, sys *system.System, v system.Volume, snap, top string, attrs bool) {
	ctx := context.Background()
	share := v.Path
	spec := func(p string) system.RestoreSpec {
		return system.RestoreSpec{Volume: v, Snapshot: snap, Path: p, Taken: &restoreTaken}
	}

	must(t, os.WriteFile(filepath.Join(share, "Projects/report.docx"), []byte("april"), 0o640))
	done, err := sys.Restore(ctx, spec("Projects/report.docx"), nil)
	beside := system.RestoredName("report.docx", &restoreTaken, 1)
	if err != nil || done.Final != beside {
		t.Fatalf("beside: %+v %v", done, err)
	}
	if b, _ := os.ReadFile(filepath.Join(share, "Projects/report.docx")); string(b) != "april" {
		t.Error("the file there now was changed")
	}
	sameMeta(t, filepath.Join(top, "Projects/report.docx"), filepath.Join(share, "Projects", beside), attrs)

	must(t, os.RemoveAll(filepath.Join(share, "Projects")))
	if done, err := sys.Restore(ctx, spec("Projects"), nil); err != nil || done.Final != "Projects" || done.Kind != system.EntryFolder {
		t.Fatalf("folder: %+v %v", done, err)
	}
	sameMeta(t, filepath.Join(top, "Projects"), filepath.Join(share, "Projects"), attrs)
	sameMeta(t, filepath.Join(top, "Projects/report.docx"), filepath.Join(share, "Projects/report.docx"), attrs)
	for link, want := range map[string]string{"link": "report.docx", "shadow": "/etc/shadow"} {
		if got, err := os.Readlink(filepath.Join(share, "Projects", link)); err != nil || got != want {
			t.Errorf("%s: %q %v, want a link to %s", link, got, err, want)
		}
	}

	for _, name := range []string{"-rf", "new\nline"} {
		must(t, os.Remove(filepath.Join(share, name)))
		if done, err := sys.Restore(ctx, spec(name), nil); err != nil || done.Final != name {
			t.Errorf("%q: %+v %v", name, done, err)
		}
	}

	// Refused: climbing out, through a link in the snapshot, into a
	// destination folder that is now a link out of the share, and the
	// snapshots themselves.
	outside := t.TempDir()
	must(t, os.RemoveAll(filepath.Join(share, "Projects")))
	must(t, os.Symlink(outside, filepath.Join(share, "Projects")))
	for path, want := range map[string]string{
		"../../etc/passwd":                    "without . or ..",
		"/etc/passwd":                         "without a leading /",
		"Projects/shadow/x":                   "is a symbolic link",
		"Projects/report.docx":                "is a symbolic link",
		strings.SplitN(snapDir(v), "/", 2)[0]: "holds snapshots",
	} {
		if _, err := sys.Restore(ctx, spec(path), nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", path, err, want)
		}
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("written through the link: %v", left)
	}
	must(t, os.Remove(filepath.Join(share, "Projects")))
	entries, _ := os.ReadDir(share)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), system.RestoreStagingPrefix) {
			t.Errorf("left behind: %s", e.Name())
		}
	}
}

func snapDir(v system.Volume) string {
	if v.Kind == system.KindSubvolume {
		return ".snapshots"
	}
	return ".zfs/snapshot"
}

func TestRestoreWithCP(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, to give files an owner")
	}
	cpVersion(t)
	dir := t.TempDir()
	share := filepath.Join(dir, "media")
	snap := "diskyard-manual_2026-03-01_02.00.00Z"
	top := filepath.Join(share, ".zfs/snapshot", snap)
	must(t, os.MkdirAll(top, 0o755))
	attrs := restoreTree(t, top)
	restoreTree(t, share) // the share now: the same files
	if !attrs {
		t.Log("this filesystem has no user extended attributes; they are not checked")
	}
	sys := &system.System{Runner: runner}
	v := system.Volume{Path: share, Kind: system.KindDataset}
	restoreRound(t, sys, v, snap, top, attrs)
}

// TestRestoreBtrfs needs DISKYARD_INTEGRATION_BTRFS: a Btrfs filesystem's
// mount point, in a disposable privileged container (test/restore-btrfs.sh).
// The share is a subvolume with a read-only snapshot in .snapshots; its
// file also has security.NTACL, the Windows ACL Samba keeps, which only
// CAP_SYS_ADMIN may write.
func TestRestoreBtrfs(t *testing.T) {
	mnt := os.Getenv("DISKYARD_INTEGRATION_BTRFS")
	if mnt == "" {
		t.Skip("DISKYARD_INTEGRATION_BTRFS is not set")
	}
	cpVersion(t)
	share := filepath.Join(mnt, "archive")
	btrfs := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("btrfs", args...).CombinedOutput(); err != nil {
			t.Fatalf("btrfs %v: %v %s", args, err, out)
		}
	}
	btrfs("subvolume", "create", share)
	restoreTree(t, share)
	report := filepath.Join(share, "Projects/report.docx")
	// A large file, so that sharing its blocks shows.
	must(t, os.WriteFile(filepath.Join(share, "big.bin"), bytes.Repeat([]byte("diskyard"), 4<<20/8), 0o644))
	for _, p := range []string{report, filepath.Join(share, "Projects")} {
		must(t, syscall.Setxattr(p, "security.NTACL", []byte{4, 0, 4, 0, 0, 0, 2, 0}, 0))
	}
	must(t, os.Chtimes(filepath.Join(share, "Projects"), restoreTaken, restoreTaken))
	must(t, os.MkdirAll(filepath.Join(share, ".snapshots"), 0o755))
	snap := "diskyard-manual_2026-03-01_02.00.00Z"
	top := filepath.Join(share, ".snapshots", snap)
	btrfs("subvolume", "snapshot", "-r", share, top)

	sys := &system.System{Runner: runner}
	v := system.Volume{Path: share, Kind: system.KindSubvolume, Filesystem: "btrfs"}
	must(t, os.Remove(filepath.Join(share, "big.bin")))
	done, err := sys.Restore(context.Background(), system.RestoreSpec{Volume: v, Snapshot: snap, Path: "big.bin"}, nil)
	if err != nil || !done.Reflinked {
		t.Fatalf("big.bin: %+v %v", done, err)
	}
	out, err := exec.Command("btrfs", "filesystem", "du", "--raw", "-s", filepath.Join(share, "big.bin")).CombinedOutput()
	t.Logf("btrfs filesystem du big.bin:\n%s", out)
	if f := strings.Fields(strings.TrimSpace(string(out))); err != nil || len(f) < 8 || f[len(f)-3] != "0" {
		t.Errorf("the restored file does not share its blocks with the snapshot (Exclusive is not 0)")
	}
	restoreRound(t, sys, v, snap, top, true)
}

// TestRestoreWithoutSysAdmin is run by test/restore-btrfs.sh after
// TestRestoreBtrfs, with CAP_SYS_ADMIN dropped: cp cannot write
// security.NTACL, and the restore must fail and leave nothing, rather than
// put the file back without its Windows ACL.
func TestRestoreWithoutSysAdmin(t *testing.T) {
	share := os.Getenv("DISKYARD_INTEGRATION_NO_SYS_ADMIN")
	if share == "" {
		t.Skip("DISKYARD_INTEGRATION_NO_SYS_ADMIN is not set")
	}
	snap := "diskyard-manual_2026-03-01_02.00.00Z"
	if _, err := getxattr(filepath.Join(share, ".snapshots", snap, "Projects/report.docx"), "security.NTACL"); err != nil {
		t.Fatalf("the snapshot's file has no security.NTACL: %v", err)
	}
	if err := syscall.Setxattr(filepath.Join(share, "-rf"), "security.NTACL", []byte{1}, 0); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("CAP_SYS_ADMIN is not dropped: setting security.NTACL gave %v", err)
	}
	into := filepath.Join(share, "Projects")
	must(t, os.MkdirAll(into, 0o755))
	sys := &system.System{Runner: runner}
	v := system.Volume{Path: share, Kind: system.KindSubvolume, Filesystem: "btrfs"}
	_, err := sys.Restore(context.Background(), system.RestoreSpec{Volume: v, Snapshot: snap, Path: "Projects/report.docx", Taken: &restoreTaken}, nil)
	t.Logf("restore without CAP_SYS_ADMIN: %v", err)
	if err == nil {
		t.Fatal("the restore worked without CAP_SYS_ADMIN, so the Windows ACL was dropped")
	}
	if left, _ := os.ReadDir(into); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}
