package driver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func heldForTest(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := holdDir(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// standInKernel lets the test's btrfs command make and remove subvolumes in
// place of the kernel, in the folders the kernel would be given.
func standInKernel(t *testing.T) {
	t.Helper()
	destroy, snapshot := destroySubvolume, snapshotSubvolume
	t.Cleanup(func() { destroySubvolume, snapshotSubvolume = destroy, snapshot })
	run := func(args []string, held ...*os.File) error {
		_, stderr, code, err := runToolHeld(context.Background(), "btrfs", args, "", held...)
		if err == nil && code != 0 {
			err = errors.New(stderr)
		}
		return err
	}
	destroySubvolume = func(dir *os.File, name string) error {
		return run([]string{"subvolume", "delete", filepath.Join(heldArg(0), name)}, dir)
	}
	snapshotSubvolume = func(share, dir *os.File, name string) error {
		return run([]string{"subvolume", "snapshot", "-r", heldArg(0), filepath.Join(heldArg(1), name)}, share, dir)
	}
}

func TestBtrfsIoctlNumbers(t *testing.T) {
	if btrfsSnapDestroy != 0x5000940f || btrfsSnapCreateV2 != 0x50009417 {
		t.Fatalf("ioctl numbers %#x and %#x, want 0x5000940f and 0x50009417", uint(btrfsSnapDestroy), uint(btrfsSnapCreateV2))
	}
}

// A folder that is not on Btrfs is left alone, and the message names it.
func TestSnapshotsOffBtrfs(t *testing.T) {
	share := t.TempDir()
	snap := filepath.Join(share, ".snapshots", "s1")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	if at := heldForTest(t, share); destroySubvolume(at, "none") == nil {
		t.Fatal("removed a subvolume that is not there")
	}
	fakeTool(t, "btrfs", "exit 0")
	if _, err := NewLinux().CreateSnapshot(context.Background(), "share", share, "s2"); err == nil || !strings.Contains(err.Error(), "not a Btrfs filesystem") {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	err := NewLinux().DeleteSnapshot(context.Background(), "share", share, "s1")
	if err == nil || !strings.Contains(err.Error(), snap) || strings.Contains(err.Error(), "/proc/") {
		t.Fatalf("want an error that names %s, got %v", snap, err)
	}
	if _, err := os.Stat(snap); err != nil {
		t.Fatal(err)
	}
}

func fakeTool(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
}

// What a command says about a held folder names the folder's own path.
func TestHeldFolderNamesInMessages(t *testing.T) {
	share := t.TempDir()
	fakeTool(t, "btrfs", `echo "ERROR: cannot show '$3'" >&2; exit 1`)
	_, stderr, _, _ := runToolHeld(context.Background(), "btrfs", []string{"subvolume", "show", filepath.Join(heldArg(0), "s1")}, "", heldForTest(t, share))
	if want := "ERROR: cannot show '" + filepath.Join(share, "s1") + "'\n"; stderr != want {
		t.Fatalf("got %q, want %q", stderr, want)
	}

	var out bytes.Buffer
	w := &heldNamesWriter{w: &out, names: heldNames([]*os.File{heldForTest(t, share)})}
	for _, part := range []string{"At subvol /proc/se", "lf/fd/3/s1\nhalf ", "/proc/self/fd/3"} {
		if n, err := w.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	w.flush()
	if want := "At subvol " + share + "/s1\nhalf " + share; out.String() != want {
		t.Fatalf("got %q, want %q", out.String(), want)
	}
}

// The share roots are checked again for the folder that is opened: the share
// or the target may have become a link since the agent looked.
func TestSnapshotFoldersStayInShareRoots(t *testing.T) {
	base := t.TempDir()
	root, outside := filepath.Join(base, "srv"), filepath.Join(base, "outside")
	share := filepath.Join(root, "share")
	for _, d := range []string{share, filepath.Join(outside, ".snapshots", "s1")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	fakeBtrfs(t, filepath.Join(base, "never"))
	h, ctx := NewLinux(), context.Background()
	h.ShareRoots = []string{root}
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "outside allowed share roots") {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, err := h.CreateSnapshot(ctx, "link", link, "s2")
	refused("CreateSnapshot", err)
	refused("DeleteSnapshot", h.DeleteSnapshot(ctx, "link", link, "s1"))
	_, err = h.RunReplication(ctx, "job", link, filepath.Join(root, "copy"), "", 0, nil)
	refused("replication from", err)
	_, err = h.RunReplication(ctx, "job", share, filepath.Join(link, "copy"), "", 0, nil)
	refused("replication to", err)
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("made something outside the roots: %v", entries)
	}
	if _, err := h.RunReplication(ctx, "job", share, filepath.Join(root, "new", "copy"), "", 0, nil); err != nil {
		t.Errorf("replication inside the roots: %v", err)
	}
	if _, err := h.CreateSnapshot(ctx, "root", root, "s1"); err != nil {
		t.Errorf("a share that is a root itself: %v", err)
	}
}
