package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBackupRootsAreReadOnlySources(t *testing.T) {
	dir := t.TempDir()
	etc, srv, other := filepath.Join(dir, "etc"), filepath.Join(dir, "srv"), filepath.Join(dir, "other")
	for _, d := range []string{filepath.Join(etc, "pve"), srv, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(other, filepath.Join(etc, "link")); err != nil {
		t.Fatal(err)
	}
	s := &Server{Policy: Policy{ShareRoots: []string{srv}, BackupRoots: []string{etc}}}
	for p, ok := range map[string]bool{
		srv: true, etc: true, filepath.Join(etc, "pve"): true,
		other: false, filepath.Join(etc, "link"): false, etc + "2": false, etc + "/../other": false,
	} {
		if err := s.checkBackupSource(p); (err == nil) != ok {
			t.Errorf("%s: %v", p, err)
		}
	}
	if s.checkPathInsidePolicy(etc) == nil {
		t.Error("a backup root must not become a share root")
	}
}
