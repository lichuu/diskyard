package driver

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Samba and NFS follow a share folder that is a link, as root.
func TestShareFolderLinkOutOfRootsIsRefused(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, outside := filepath.Join(base, "srv"), filepath.Join(base, "private")
	for _, d := range []string{filepath.Join(root, "media"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	f := linuxShareFacts(context.Background(), []string{root})
	if err := f.folder(filepath.Join(root, "media")); err != nil {
		t.Error(err)
	}
	if f.folder(filepath.Join(root, "link")) == nil {
		t.Error("a link out of the share roots was accepted")
	}
}
