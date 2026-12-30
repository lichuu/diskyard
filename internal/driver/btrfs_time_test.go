package driver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func TestBtrfsSubvolInfoLayout(t *testing.T) {
	var info btrfsSubvolInfo
	if size, at := unsafe.Sizeof(info), unsafe.Offsetof(info.otime); size != 504 || at != 392 {
		t.Fatalf("size %d, otime at %d; linux/btrfs.h has 504 and 392", size, at)
	}
	if btrfsGetSubvolInfo != 0x81f8943c {
		t.Fatalf("ioctl number %#x, want 0x81f8943c", uint(btrfsGetSubvolInfo))
	}
}

// The kernel answers for some snapshots, the btrfs command for one it does
// not know, and the folder's mtime for one neither knows. Two made in the same
// second sort by name. Retention deletes from the end of this list.
func TestSnapshotTimesAskTheKernelFirst(t *testing.T) {
	share, bin := t.TempDir(), t.TempDir()
	snapDir := filepath.Join(share, ".snapshots")
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{"a-newest", "b-tie", "c-tie", "d-command", "e-mtime"} {
		dir := filepath.Join(snapDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, base, base.Add(-5*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	calls := filepath.Join(bin, "calls.log")
	script := `#!/bin/sh
echo "$3" >> "` + calls + `"
case "$3" in
*/d-command) printf '\tCreation time: \t\t2026-05-01 13:00:00 +0200\n' ;;
*) echo "ERROR: Not a Btrfs subvolume" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "btrfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	savedDirs, savedRead := toolDirs, readBtrfsCreationTime
	t.Cleanup(func() { toolDirs, readBtrfsCreationTime = savedDirs, savedRead })
	toolDirs = []string{bin}
	kernel := map[string]time.Time{"a-newest": base.Add(time.Hour), "b-tie": base, "c-tie": base}
	readBtrfsCreationTime = func(path string) (time.Time, bool) {
		at, ok := kernel[filepath.Base(path)]
		return at, ok
	}

	snaps, err := NewLinux().ListSnapshots(context.Background(), "photos", share)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range snaps {
		got = append(got, s.Name+" "+s.CreatedAt)
	}
	want := []string{
		"a-newest 2026-05-01T13:00:00Z",
		"c-tie 2026-05-01T12:00:00Z",
		"b-tie 2026-05-01T12:00:00Z",
		"d-command 2026-05-01T11:00:00Z",
		"e-mtime 2026-05-01T07:00:00Z",
	}
	if !slices.Equal(got, want) {
		t.Errorf("newest first:\n got %q\nwant %q", got, want)
	}
	oldest := listLocalBtrfsSnapshots(context.Background(), heldForTest(t, snapDir))
	if want := []string{"e-mtime", "d-command", "b-tie", "c-tie", "a-newest"}; !slices.Equal(oldest, want) {
		t.Errorf("oldest first: got %q, want %q", oldest, want)
	}
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a-newest", "b-tie", "c-tie"} {
		if strings.Contains(string(log), name) {
			t.Errorf("btrfs was run for %s, which the kernel had answered", name)
		}
	}
}

func TestPlainFolderHasNoBtrfsCreationTime(t *testing.T) {
	if at, ok := readBtrfsCreationTime(t.TempDir()); ok {
		t.Fatalf("a plain folder was given the creation time %v", at)
	}
}
