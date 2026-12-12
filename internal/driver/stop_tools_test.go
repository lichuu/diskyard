package driver

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// A tool that is still copying when its run is stopped (the web service
// stops, the run is canceled, the requester went away) is asked to stop
// the way Ctrl-C asks it, so restic and rclone remove their locks and
// partial files, instead of being killed outright.
func TestStoppedToolsAreInterruptedNotKilled(t *testing.T) {
	dir := t.TempDir()
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
	script := "#!/bin/sh\n" +
		"trap 'echo interrupted > " + dir + "/$(basename $0).stopped; exit 130' INT\n" +
		"touch " + dir + "/$(basename $0).started\n" +
		"while :; do sleep 0.05; done\n"
	for _, tool := range []string{"rclone", "restic"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	src := t.TempDir()
	cases := map[string]func(ctx context.Context) error{
		"rclone": func(ctx context.Context) error {
			_, err := NewLinux().RunCloudMirror(ctx, domain.CloudMirrorRequest{SrcPath: src, RemoteName: "offsite", DestPath: "nas"}, io.Discard)
			return err
		},
		"restic": func(ctx context.Context) error {
			_, err := NewLinux().RunResticBackup(ctx, "job", "/repo", domain.RepoCredentials{Password: "pw"}, []string{src}, 0, 0, io.Discard)
			return err
		},
	}
	for tool, run := range cases {
		t.Run(tool, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- run(ctx) }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(dir, tool+".started")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s never started", tool)
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("a stopped %s reported success", tool)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not stop", tool)
			}
			b, err := os.ReadFile(filepath.Join(dir, tool+".stopped"))
			if err != nil || !strings.Contains(string(b), "interrupted") {
				t.Fatalf("%s was killed instead of interrupted (%v)", tool, err)
			}
		})
	}
}
