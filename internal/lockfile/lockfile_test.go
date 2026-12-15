package lockfile_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"diskyard/internal/lockfile"
)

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
