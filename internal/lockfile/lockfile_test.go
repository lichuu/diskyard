package lockfile_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"diskyard/internal/lockfile"
)

func TestLockRequiresDedicatedRegularFile(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	if err := os.WriteFile(data, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "hardlink")
	if err := os.Link(data, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{pipe, link} {
		if release, err := lockfile.Acquire(path, "diskyard"); err == nil {
			release()
			t.Errorf("accepted %s as a lock", path)
		}
	}
	if got, err := os.ReadFile(data); err != nil || string(got) != "keep" {
		t.Fatalf("lock changed another file: %q, %v", got, err)
	}
}

func TestOnlyOneHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	// A file left by a crashed process does not count as held.
	if err := os.WriteFile(path, []byte("999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := lockfile.Acquire(path, "diskyard")
	if err != nil {
		t.Fatal(err)
	}
	_, err = lockfile.Acquire(path, "diskyard")
	if !errors.Is(err, lockfile.ErrHeld) || !strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("second holder = %v", err)
	}
	release()
	again, err := lockfile.Acquire(path, "diskyard")
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	again()
}
