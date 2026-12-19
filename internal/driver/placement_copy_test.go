//go:build linux

package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func openDirFd(t *testing.T, path string) int {
	t.Helper()
	fd, err := openDirNoFollow(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

func mustStat(t *testing.T, path string) unix.Stat_t {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return st
}

func stageDirEmpty(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		names := []string{}
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("staging directory left with %v", names)
	}
}

func withCopyHook(t *testing.T, hook func() error) {
	t.Helper()
	placementCopyHook = hook
	t.Cleanup(func() { placementCopyHook = nil })
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestPlacementCopyPreservesContentAndMetadata(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	content := bytes.Repeat([]byte("safe movement "), 500)
	path := filepath.Join(srcDir, "report.bin")
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Unix(1000000000, 987654321), time.Unix(1234567890, 123456789)); err != nil {
		t.Fatal(err)
	}

	res, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "report.bin", openDirFd(t, stageDir), "stage.bin")
	if err != nil {
		t.Fatal(err)
	}
	stagePath := filepath.Join(stageDir, "stage.bin")
	if res.Size != int64(len(content)) {
		t.Errorf("size = %d, want %d", res.Size, len(content))
	}

	// Stat before reading anything: a read would legitimately move the
	// staged atime again.
	sum := sha256.Sum256(content)
	if res.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("sha256 = %s, want %s", res.SHA256, hex.EncodeToString(sum[:]))
	}
	srcSt, stageSt := mustStat(t, path), mustStat(t, stagePath)
	if stageSt.Mode&^uint32(unix.S_IFMT) != 0640 {
		t.Errorf("staged mode = %04o, want 0640", stageSt.Mode&^uint32(unix.S_IFMT))
	}
	if stageSt.Uid != srcSt.Uid || stageSt.Gid != srcSt.Gid {
		t.Errorf("staged owner = %d:%d, want %d:%d", stageSt.Uid, stageSt.Gid, srcSt.Uid, srcSt.Gid)
	}
	if stageSt.Size != srcSt.Size {
		t.Errorf("staged size = %d, want %d", stageSt.Size, srcSt.Size)
	}
	if want := (unix.Timespec{Sec: 1234567890, Nsec: 123456789}); stageSt.Mtim != want {
		t.Errorf("staged mtime = %+v, want %+v", stageSt.Mtim, want)
	}
	if want := (unix.Timespec{Sec: 1000000000, Nsec: 987654321}); stageSt.Atim != want {
		t.Errorf("staged atime = %+v, want %+v", stageSt.Atim, want)
	}
	if res.Source.Dev != uint64(srcSt.Dev) || res.Source.Ino != srcSt.Ino || res.Source.Mtime != srcSt.Mtim || res.Source.Ctime != srcSt.Ctim {
		t.Errorf("result source identity %+v does not match %+v", res.Source, srcSt)
	}
	if res.Staged.Dev != uint64(stageSt.Dev) || res.Staged.Ino != stageSt.Ino || res.Staged.Size != stageSt.Size {
		t.Errorf("result staged identity %+v does not match %+v", res.Staged, stageSt)
	}
	if got, err := os.ReadFile(stagePath); err != nil {
		t.Fatal(err)
	} else if !bytes.Equal(got, content) {
		t.Error("staged content differs")
	}
}

func TestPlacementCopyEmptyFile(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "empty")
	if err := os.WriteFile(path, nil, 0400); err != nil {
		t.Fatal(err)
	}
	res, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "empty", openDirFd(t, stageDir), "stage")
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA256 != emptySHA256 {
		t.Errorf("sha256 = %s, want empty hash", res.SHA256)
	}
	st := mustStat(t, filepath.Join(stageDir, "stage"))
	if st.Size != 0 || st.Mode&^uint32(unix.S_IFMT) != 0400 {
		t.Errorf("staged = size %d mode %04o", st.Size, st.Mode&^uint32(unix.S_IFMT))
	}
}

func TestPlacementCopyKeepsSparseness(t *testing.T) {
	const size = 1 << 30
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "sparse.bin")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	block := bytes.Repeat([]byte{0xAB}, 4096)
	if _, err := f.WriteAt(block, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(block, size-4096); err != nil {
		t.Fatal(err)
	}
	f.Close()

	srcSt := mustStat(t, path)
	if srcSt.Blocks > 64 {
		t.Fatalf("fixture is not sparse (%d blocks), the test filesystem defeats it", srcSt.Blocks)
	}

	res, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "sparse.bin", openDirFd(t, stageDir), "stage.bin")
	if err != nil {
		t.Fatal(err)
	}
	stagePath := filepath.Join(stageDir, "stage.bin")
	if res.SHA256 != fileSHA256(t, path) {
		t.Error("staged content differs from the source")
	}
	stageSt := mustStat(t, stagePath)
	if stageSt.Size != size {
		t.Errorf("staged size = %d, want %d", stageSt.Size, size)
	}
	if stageSt.Blocks > 128 {
		t.Errorf("staged file occupies %d blocks, the copy filled the hole", stageSt.Blocks)
	}
}

func fileAttrs(t *testing.T, path string) map[string]string {
	t.Helper()
	sz, err := unix.Listxattr(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, sz)
	n, err := unix.Listxattr(path, buf)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, raw := range bytes.Split(buf[:n], []byte{0}) {
		name := string(raw)
		if name == "" {
			continue
		}
		vsz, err := unix.Getxattr(path, name, nil)
		if err != nil {
			t.Fatal(err)
		}
		val := make([]byte, vsz)
		vn, err := unix.Getxattr(path, name, val)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = string(val[:vn])
	}
	return out
}

func TestPlacementCopyPreservesXattrsAndACLs(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "attr.bin")
	if err := os.WriteFile(path, []byte("attrs"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(path, "user.foo", []byte("bar"), 0); err != nil {
		t.Skipf("filesystem without user extended attributes: %v", err)
	}
	if err := unix.Setxattr(path, "user.empty", nil, 0); err != nil {
		t.Fatal(err)
	}
	acl := encodeACL(aclList{userObj: 6, groupObj: 4, other: 0, mask: 6, hasMask: true, named: []aclNamed{{tag: aclTagUser, id: 4242, perm: 4}}})
	if err := unix.Setxattr(path, xattrACLAccess, acl, 0); err != nil {
		t.Skipf("filesystem without POSIX ACLs: %v", err)
	}

	if _, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "attr.bin", openDirFd(t, stageDir), "stage.bin"); err != nil {
		t.Fatal(err)
	}
	stageAttrs := fileAttrs(t, filepath.Join(stageDir, "stage.bin"))
	srcAttrs := fileAttrs(t, path)
	if !maps.Equal(stageAttrs, srcAttrs) {
		t.Errorf("staged xattrs %+v, want %+v", stageAttrs, srcAttrs)
	}
}

func TestPlacementCopyRefusesUnmovableSources(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "real.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", filepath.Join(srcDir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(srcDir, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "linked.txt"), []byte("y"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(srcDir, "linked.txt"), filepath.Join(srcDir, "alias.txt")); err != nil {
		t.Fatal(err)
	}

	srcFd, stageFd := openDirFd(t, srcDir), openDirFd(t, stageDir)
	cases := []struct {
		name   string
		wantIs error
		wantIn string
	}{
		{"link.txt", unix.ELOOP, ""},
		{"dir", nil, "not a regular file"},
		{"linked.txt", nil, "has 2 links"},
	}
	for _, tc := range cases {
		_, err := PlacementCopy(context.Background(), srcFd, tc.name, stageFd, "stage")
		if err == nil {
			t.Fatalf("%s: accepted", tc.name)
		}
		if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
			t.Errorf("%s: error %v does not wrap %v", tc.name, err, tc.wantIs)
		}
		if tc.wantIn != "" && !strings.Contains(err.Error(), tc.wantIn) {
			t.Errorf("%s: error %q lacks %q", tc.name, err, tc.wantIn)
		}
		stageDirEmpty(t, stageDir)
	}
}

func TestPlacementCopyRejectsSourceChangedDuringCopy(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "moving.txt")
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 100<<10), 0644); err != nil {
		t.Fatal(err)
	}
	withCopyHook(t, func() error {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write([]byte("Z")) // same size, new mtime and ctime
		return err
	})

	_, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "moving.txt", openDirFd(t, stageDir), "stage")
	if !errors.Is(err, ErrPlacementSourceChanged) {
		t.Fatalf("error = %v, want ErrPlacementSourceChanged", err)
	}
	stageDirEmpty(t, stageDir)
}

func TestPlacementCopyCancellationLeavesNothingBehind(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "big.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte{7}, 3<<20), 0644); err != nil {
		t.Fatal(err)
	}
	srcFd, stageFd := openDirFd(t, srcDir), openDirFd(t, stageDir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PlacementCopy(ctx, srcFd, "big.bin", stageFd, "stage"); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled error = %v, want context.Canceled", err)
	}
	stageDirEmpty(t, stageDir)

	ctx, cancel = context.WithCancel(context.Background())
	withCopyHook(t, func() error {
		cancel()
		return nil
	})
	if _, err := PlacementCopy(ctx, srcFd, "big.bin", stageFd, "stage"); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-copy error = %v, want context.Canceled", err)
	}
	stageDirEmpty(t, stageDir)
}

func TestPlacementCopyRemovesStagedOnWriteFailure(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "f.bin"), bytes.Repeat([]byte{1}, 2<<20), 0644); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected write failure")
	withCopyHook(t, func() error { return injected })

	_, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "f.bin", openDirFd(t, stageDir), "stage")
	if !errors.Is(err, injected) {
		t.Fatalf("error = %v, want %v", err, injected)
	}
	stageDirEmpty(t, stageDir)
}

// Needs a filesystem that really runs out of space; DISKYARD_ENOSPC_DIR
// names a directory on a small tmpfs, as set up in the privileged
// container run. The injected-write-failure test above covers the same
// cleanup path everywhere else.
func TestPlacementCopyNoSpaceOnDestination(t *testing.T) {
	base := os.Getenv("DISKYARD_ENOSPC_DIR")
	if base == "" {
		t.Skip("DISKYARD_ENOSPC_DIR not set (needs a small tmpfs mount)")
	}
	srcDir := t.TempDir()
	stageDir, err := os.MkdirTemp(base, "stage")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(stageDir)

	path := filepath.Join(srcDir, "dense.bin")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 64<<20)); err != nil {
		t.Fatal(err)
	}
	f.Close()

	_, err = PlacementCopy(context.Background(), openDirFd(t, srcDir), "dense.bin", openDirFd(t, stageDir), "stage")
	if !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("error = %v, want ENOSPC", err)
	}
	stageDirEmpty(t, stageDir)
}

func TestPlacementCopyPreservesForeignOwnerAndSpecialMode(t *testing.T) {
	if unix.Geteuid() != 0 {
		t.Skip("needs root: chown to ids the caller does not own")
	}
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "suid.bin")
	if err := os.WriteFile(path, []byte("bin"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chown(path, 12345, 54321); err != nil {
		t.Fatal(err)
	}
	wantMode := uint32(unix.S_ISUID | unix.S_ISGID | unix.S_ISVTX | 0755)
	if err := unix.Chmod(path, wantMode); err != nil {
		t.Fatal(err)
	}

	if _, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "suid.bin", openDirFd(t, stageDir), "stage"); err != nil {
		t.Fatal(err)
	}
	st := mustStat(t, filepath.Join(stageDir, "stage"))
	if st.Uid != 12345 || st.Gid != 54321 {
		t.Errorf("staged owner = %d:%d, want 12345:54321", st.Uid, st.Gid)
	}
	if got := st.Mode &^ uint32(unix.S_IFMT); got != wantMode {
		t.Errorf("staged mode = %05o, want %05o", got, wantMode)
	}
}

// A new file put under the source's name while it is copied is a different
// source, although the file that was opened never changed.
func TestPlacementCopyRejectsSourceNameReplacedDuringCopy(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "report.txt")
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 100<<10), 0644); err != nil {
		t.Fatal(err)
	}
	done := false
	withCopyHook(t, func() error {
		if done {
			return nil
		}
		done = true
		if err := os.Rename(path, path+".old"); err != nil {
			return err
		}
		return os.WriteFile(path, []byte("newer"), 0644)
	})

	_, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "report.txt", openDirFd(t, stageDir), "stage")
	if !errors.Is(err, ErrPlacementSourceChanged) {
		t.Fatalf("error = %v, want ErrPlacementSourceChanged", err)
	}
	stageDirEmpty(t, stageDir)
	if got, _ := os.ReadFile(path); string(got) != "newer" {
		t.Fatalf("the replacement was touched: %q", got)
	}
}

// Copying leaves the source's access time alone.
func TestPlacementCopyKeepsSourceAccessTime(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "a.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 64<<10), 0644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	before := mustStat(t, path)
	if _, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "a.bin", openDirFd(t, stageDir), "stage"); err != nil {
		t.Fatal(err)
	}
	if after := mustStat(t, path); after.Atim != before.Atim {
		t.Fatalf("source access time moved from %v to %v", before.Atim, after.Atim)
	}
}

func TestPlacementCopyDoesNotInheritStagingACL(t *testing.T) {
	srcDir, stageDir := t.TempDir(), t.TempDir()
	path := filepath.Join(srcDir, "report")
	if err := os.WriteFile(path, []byte("private"), 0640); err != nil {
		t.Fatal(err)
	}
	acl := encodeACL(aclList{userObj: 7, groupObj: 0, other: 0, mask: 7, hasMask: true, named: []aclNamed{{tag: aclTagUser, id: 4242, perm: 7}}})
	if err := unix.Setxattr(stageDir, xattrACLDefault, acl, 0); err != nil {
		t.Skipf("filesystem without POSIX ACLs: %v", err)
	}
	if _, err := PlacementCopy(context.Background(), openDirFd(t, srcDir), "report", openDirFd(t, stageDir), "copy"); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(fileAttrs(t, path), fileAttrs(t, filepath.Join(stageDir, "copy"))) {
		t.Fatal("copy inherited extra permissions from staging")
	}
}

// A path can change after the scan. A FIFO with no writer must not keep
// the folder closed waiting for open to return.
func TestPlacementCopyRefusesIdlePipe(t *testing.T) {
	src, stage := t.TempDir(), t.TempDir()
	srcFd, stageFd := openDirFd(t, src), openDirFd(t, stage)
	checkIdlePipe(t, filepath.Join(src, "pipe"), func() error {
		_, err := PlacementCopy(context.Background(), srcFd, "pipe", stageFd, "copy")
		return err
	})
}

func checkIdlePipe(t *testing.T, path string, read func() error) {
	t.Helper()
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- read() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("FIFO: %v", err)
		}
	case <-time.After(time.Second):
		// Let a blocked reader exit before cleaning up the fixture.
		if fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK, 0); err == nil {
			defer unix.Close(fd)
			<-done
		}
		t.Fatal("opening a non-regular file waited for a writer")
	}
}
