package driver

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// oldFile writes a file whose time in the bin started days ago.
func oldFile(t *testing.T, p string, days int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(0, 0, -days)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

// Emptying a recycle bin deletes only inside <share>/.recycle: never through
// a link that leads out of it, whether the bin itself or a folder in it is
// the link.
func TestRecycleBinPruneStaysInsideTheBin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	keep := filepath.Join(outside, "precious.txt")
	oldFile(t, keep, 100)

	// A folder inside the bin is a link to a folder outside it.
	share := filepath.Join(root, "docs")
	oldFile(t, filepath.Join(share, ".recycle", "alice", "gone.txt"), 100)
	if err := os.Symlink(outside, filepath.Join(share, ".recycle", "alice", "escape")); err != nil {
		t.Fatal(err)
	}
	// The bin itself is a link out of the share.
	share2 := filepath.Join(root, "media")
	if err := os.MkdirAll(share2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(share2, ".recycle")); err != nil {
		t.Fatal(err)
	}

	h := NewLinux()
	n, err := h.PruneRecycleBin(context.Background(), []string{root}, share, 14)
	if err != nil || n != 1 {
		t.Fatalf("prune docs: %d %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(share, ".recycle", "alice", "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("the old file in the bin is still there: %v", err)
	}
	if n, err := h.PruneRecycleBin(context.Background(), []string{root}, share2, 14); n != 0 {
		t.Fatalf("prune through a linked bin: %d %v", n, err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("a file outside the bin was deleted: %v", err)
	}
	// An emptied folder that was in the bin for longer than the retention
	// goes too; the bin itself stays.
	oldFile(t, filepath.Join(share, ".recycle", "bob", "old", "a.txt"), 100)
	old := time.Now().AddDate(0, 0, -100)
	_ = os.Chtimes(filepath.Join(share, ".recycle", "bob", "old"), old, old)
	if _, err := h.PruneRecycleBin(context.Background(), []string{root}, share, 14); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(share, ".recycle", "bob", "old")); !os.IsNotExist(err) {
		t.Fatalf("an emptied old folder is left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(share, ".recycle")); err != nil {
		t.Fatalf("the bin itself was removed: %v", err)
	}
}
