//go:build linux

package driver

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// md keeps a failed disk for a moment when a check or a rebuild was running.
func TestRemoveMDMemberWaitsForTheArray(t *testing.T) {
	bin := t.TempDir()
	savedDirs, savedWait := toolDirs, mdReleaseWait
	toolDirs, mdReleaseWait = []string{bin}, time.Second
	t.Cleanup(func() { toolDirs, mdReleaseWait = savedDirs, savedWait })
	script := `#!/bin/sh
cd "${0%/*}"
echo "$*" >> calls
[ "$(wc -l < calls)" -gt "$(cat busy)" ] || { echo "mdadm: hot remove failed for /dev/sdb: $(cat why)" >&2; exit 1; }
echo "mdadm: hot removed /dev/sdb from /dev/md0" >&2
`
	if err := os.WriteFile(filepath.Join(bin, "mdadm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	const busy = "Device or resource busy"
	run := func(ctx context.Context, refusals, why string, args ...string) (calls int, log string, err error) {
		t.Helper()
		_ = os.Remove(filepath.Join(bin, "calls"))
		for name, text := range map[string]string{"busy": refusals, "why": why} {
			if err := os.WriteFile(filepath.Join(bin, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		err = runStorageStep(ctx, domain.StorageStep{Description: "Remove", Program: "mdadm", Args: args}, &out)
		raw, _ := os.ReadFile(filepath.Join(bin, "calls"))
		return strings.Count(string(raw), "\n"), out.String(), err
	}
	remove := []string{"/dev/md0", "--remove", "/dev/sdb"}
	if n, log, err := run(t.Context(), "2", busy, remove...); err != nil || n != 3 || strings.Contains(log, "failed") || !strings.Contains(log, "hot removed") {
		t.Errorf("busy twice: %d calls, %v, log %q", n, err, log)
	}
	if n, log, err := run(t.Context(), "99", busy, remove...); err == nil || !strings.Contains(err.Error(), busy) || n < 3 || strings.Count(log, busy) != 1 {
		t.Errorf("always busy: %d calls, %v, log %q", n, err, log)
	}
	if n, _, err := run(t.Context(), "1", "No such device", remove...); err == nil || n != 1 {
		t.Errorf("another refusal: %d calls, %v", n, err)
	}
	if n, _, err := run(t.Context(), "1", busy, "/dev/md0", "--fail", "/dev/sdb"); err == nil || n != 1 {
		t.Errorf("another command: %d calls, %v", n, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := run(ctx, "99", busy, remove...); err == nil || err != ctx.Err() {
		t.Errorf("stopped: %v", err)
	}
}

func TestRefuseNonEmptyDirDoesNotWaitForAPipe(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- refuseNonEmptyDir(pipe, "") }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a pipe counts as an empty folder")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waits for somebody to write into the pipe")
	}
}
