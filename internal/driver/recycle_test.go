package driver

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/render"
)

// moveToBinAsSamba does to a file what Samba's vfs_recycle does when a client
// deletes it, going by the options in the generated share section:
// recycle:touch sets the access time to now, recycle:touch_mtime sets the
// access time and the modification time (vfs_recycle(8); seen on Samba 4.17).
func moveToBinAsSamba(t *testing.T, conf, sharePath, name string) string {
	t.Helper()
	bin := filepath.Join(sharePath, ".recycle", "alice")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	src, dst := filepath.Join(sharePath, name), filepath.Join(bin, name)
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(src, dst); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	touch := strings.Contains(conf, "recycle:touch = yes\n")
	touchMtime := strings.Contains(conf, "recycle:touch_mtime = yes\n")
	if touch || touchMtime {
		mtime := info.ModTime()
		if touchMtime {
			mtime = now
		}
		if err := os.Chtimes(dst, now, mtime); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

// The retention period counts from the day a file was deleted, not from the
// day it was last changed: an old file deleted today stays in the bin.
func TestRecycleBinKeepsAnOldFileThatWasDeletedToday(t *testing.T) {
	root := t.TempDir()
	share := filepath.Join(root, "docs")
	if err := os.Mkdir(share, 0o755); err != nil {
		t.Fatal(err)
	}
	conf := render.Samba([]domain.Share{{
		Name: "docs", Path: share,
		SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic, RecycleBin: true},
	}})
	old := time.Now().AddDate(-3, 0, 0)
	if err := os.WriteFile(filepath.Join(share, "old.txt"), []byte("years old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(share, "old.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	binned := moveToBinAsSamba(t, conf, share, "old.txt")

	h := NewLinux()
	n, err := h.PruneRecycleBin(context.Background(), []string{root}, share, 14)
	if err != nil {
		t.Fatalf("PruneRecycleBin: %v", err)
	}
	if _, err := os.Stat(binned); err != nil || n != 0 {
		t.Fatalf("a file deleted today was removed from a bin that keeps files for 14 days (removed %d, stat: %v)", n, err)
	}

	// 15 days on, the same file has outstayed the 14 days.
	longAgo := time.Now().AddDate(0, 0, -15)
	if err := os.Chtimes(binned, longAgo, longAgo); err != nil {
		t.Fatal(err)
	}
	n, err = h.PruneRecycleBin(context.Background(), []string{root}, share, 14)
	if err != nil {
		t.Fatalf("PruneRecycleBin: %v", err)
	}
	if _, err := os.Stat(binned); !os.IsNotExist(err) || n != 1 {
		t.Fatalf("a file deleted 15 days ago is still in a bin that keeps files for 14 days (removed %d, stat: %v)", n, err)
	}
}

// An age too large for the clock to count back removes nothing; it used to
// wrap round and empty the bin.
func TestRecycleBinKeepsEverythingForAVeryLargeAge(t *testing.T) {
	root := t.TempDir()
	share := filepath.Join(root, "docs")
	fresh, old := filepath.Join(share, ".recycle", "fresh.txt"), filepath.Join(share, ".recycle", "old.txt")
	oldFile(t, fresh, 0)
	oldFile(t, old, 3650)
	for _, days := range []int{106751, 106752, 200000, 999999, math.MaxInt} {
		n, err := NewLinux().PruneRecycleBin(context.Background(), []string{root}, share, days)
		if err != nil || n != 0 {
			t.Errorf("%d days: removed %d, %v", days, n, err)
		}
	}
	for _, p := range []string{fresh, old} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
}
