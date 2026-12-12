package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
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
		_, err := NewLinux().RunCloudMirror(context.Background(), domain.CloudMirrorRequest{SrcPath: "/srv/media", RemoteName: "remote", DestPath: "dest", Mode: domain.MirrorModeSync, MaxDelete: limit}, &log)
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

// Copy mode runs rclone copy, which never deletes at the destination, and is
// what a mirror without a mode gets. Only sync mode carries the delete limit.
func TestMirrorCopyModeRunsRcloneCopy(t *testing.T) {
	dir := t.TempDir()
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
	if err := os.WriteFile(filepath.Join(dir, "rclone"), []byte("#!/bin/sh\necho \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string]string{"": "copy ", domain.MirrorModeCopy: "copy ", domain.MirrorModeSync: "sync "} {
		var log strings.Builder
		sum, err := NewLinux().RunCloudMirror(context.Background(), domain.CloudMirrorRequest{SrcPath: "/srv/media", RemoteName: "remote", DestPath: "dest", Mode: mode, MaxDelete: 5}, &log)
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		args := log.String()
		if !strings.HasPrefix(args, want) {
			t.Fatalf("mode %q ran rclone %s, want rclone %s...", mode, args, want)
		}
		if hasLimit := strings.Contains(args, "--max-delete"); hasLimit != (want == "sync ") {
			t.Fatalf("mode %q: --max-delete present = %v: %s", mode, hasLimit, args)
		}
		if !strings.Contains(sum, strings.TrimSpace(want)) {
			t.Fatalf("mode %q: summary %q does not name the mode", mode, sum)
		}
	}
	if _, err := NewLinux().RunCloudMirror(context.Background(), domain.CloudMirrorRequest{SrcPath: "/srv/media", RemoteName: "remote", DestPath: "dest", Mode: "move"}, &strings.Builder{}); err == nil {
		t.Fatal("an unknown mode was run")
	}
}
