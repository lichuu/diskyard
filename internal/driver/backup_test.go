package driver

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"diskyard/internal/domain"
)

func TestRestoreReservesSeparateDirectories(t *testing.T) {
	dir := t.TempDir()
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
	if err := os.WriteFile(filepath.Join(dir, "restic"), []byte("#!/bin/sh\nset -C\n[ \"$1\" = restore ] || exit 0\necho restored > \"$4/marker\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "out")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{Repo: "/repo", TargetDir: target, SnapshotID: "a1b2c3d4"}, domain.RepoCredentials{Password: "pw"}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	matches, err := filepath.Glob(filepath.Join(target, "diskyard-restore-*", "marker"))
	if err != nil || len(matches) != 3 {
		t.Fatalf("want 3 independent restores, got %v (%v)", matches, err)
	}
}
