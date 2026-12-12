package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMirrorDeletionLimits(t *testing.T) {
	dir := t.TempDir()
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
	if err := os.WriteFile(filepath.Join(dir, "rclone"), []byte("#!/bin/sh\necho \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, 2, -1} {
		var log strings.Builder
		_, err := NewLinux().RunCloudMirror(context.Background(), "/srv/media", "remote", "dest", limit, false, &log)
		if limit < 0 {
			if err == nil || log.Len() != 0 {
				t.Fatal("negative guard started rclone")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		want := map[int]string{0: "--max-delete 0 ", 2: "--max-delete 2 "}[limit]
		if !strings.Contains(log.String(), want) {
			t.Errorf("expected %s in %s", want, log.String())
		}
	}
}
