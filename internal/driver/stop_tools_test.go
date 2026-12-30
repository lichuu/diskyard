package driver

import (
	"context"
	"errors"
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
	// restic unlocks the repository before it backs up: the fake lets that
	// pass, so the command stopped below is the backup itself.
	script := `#!/bin/sh
case "$(basename "$0") $1" in
"restic unlock") echo unlock >>"$0.unlocks"; exit 0 ;;
"restic backup" | rclone\ *) ;;
*) exit 1 ;;
esac
trap 'echo interrupted >"$0.stopped"; exit 130' INT
touch "$0.started"
while :; do sleep 0.05; done
`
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
			_, err := NewLinux().RunBackup(ctx, domain.BackupRequest{JobID: "job", Repo: "/repo", Creds: domain.RepoCredentials{Password: "pw"}, Paths: []string{src}}, io.Discard)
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
			if tool == "restic" {
				// Before 0.17, restic stopped while taking its lock leaves
				// it behind: the stale lock is cleared before the run ends.
				b, _ := os.ReadFile(filepath.Join(dir, "restic.unlocks"))
				if n := strings.Count(string(b), "unlock"); n != 2 {
					t.Fatalf("restic unlock ran %d times, want before the backup and after it stopped", n)
				}
			}
		})
	}
}

// The unlock after a stopped backup runs after the run's own context has
// ended, so it has its own limit: a stuck repository cannot hold the run
// (and the service stopping it) open.
func TestUnlockAfterStoppedBackupIsBounded(t *testing.T) {
	dir := t.TempDir()
	saved, savedLimit := toolDirs, resticUnlockAfterStop
	toolDirs, resticUnlockAfterStop = []string{dir}, 300*time.Millisecond
	t.Cleanup(func() { toolDirs, resticUnlockAfterStop = saved, savedLimit })
	// The first unlock passes; the one after the stop never returns.
	script := `#!/bin/sh
case "$1" in
unlock) [ -e "$0.stopped" ] && exec sleep 60; exit 0 ;;
backup) trap 'touch "$0.stopped"; exit 130' INT; touch "$0.started"; while :; do sleep 0.05; done ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "restic"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := NewLinux().RunBackup(ctx, domain.BackupRequest{JobID: "job", Repo: "/repo", Creds: domain.RepoCredentials{Password: "pw"}, Paths: []string{t.TempDir()}}, io.Discard)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "restic.started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("restic never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stopped backup reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the unlock after the stop held the run open")
	}
}

func TestToolFailureTexts(t *testing.T) {
	fakeTool(t, "zfs", `case $1 in say) echo "cannot do it" >&2; exit 1 ;; quiet) exit 3 ;; killed) kill -9 $$ ;; esac`)
	for _, tc := range []struct{ tool, arg, want string }{
		{"zfs", "say", "cannot do it"},
		{"zfs", "quiet", "exit status 3"},
		{"zfs", "killed", "it gave no answer within 30 s, or was stopped"},
		{"btrfs", "say", "btrfs is not installed"},
	} {
		_, stderr, code, err := runTool(t.Context(), tc.tool, []string{tc.arg}, "")
		if got := toolFailure(stderr, code, err); got != tc.want {
			t.Errorf("%s %s: got %q, want %q", tc.tool, tc.arg, got, tc.want)
		}
	}
	if got := toolFailure("half a line\n", 1, errors.New("broken")); got != "half a line: broken" {
		t.Errorf("got %q", got)
	}
}

func TestToolDoesNotWaitForAnInheritedOutputPipe(t *testing.T) {
	fakeTool(t, "zfs", "echo answer; sleep 10 &")
	grace := toolPipeGrace
	toolPipeGrace = 500 * time.Millisecond
	defer func() { toolPipeGrace = grace }()
	start := time.Now()
	out, _, code, err := runToolHeld(context.Background(), "zfs", nil, "")
	if out != "answer\n" || code != 0 || err != nil || time.Since(start) > 8*time.Second {
		t.Fatalf("got %q, code %d after %s: %v", out, code, time.Since(start), err)
	}
}

func TestStoppedToolLeavesNoWriter(t *testing.T) {
	dir := fakeTools(t, map[string]string{"zfs": `
(sleep 0.5; touch "$0.wrote") </dev/null >/dev/null 2>&1 &
touch "$0.ready"
exec sleep 2`})
	for _, long := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		if long {
			_, _, _, _ = runLongTool(ctx, "zfs", nil, nil)
		} else {
			_, _, _, _ = runTool(ctx, "zfs", nil, "")
		}
		cancel()
		if err := os.Remove(filepath.Join(dir, "zfs.ready")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(600 * time.Millisecond)
		if _, err := os.Stat(filepath.Join(dir, "zfs.wrote")); !os.IsNotExist(err) {
			t.Errorf("stopped tool left a writer running (long=%t)", long)
			_ = os.Remove(filepath.Join(dir, "zfs.wrote"))
		}
	}
}
