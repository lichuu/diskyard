package main

import (
	"errors"
	"path/filepath"
	"testing"

	"diskyard/internal/lockfile"
)

// One web server per database; a command opens the database beside it.
func TestOneWebServerPerDatabase(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "diskyard.db")
	unlock, err := lockServer(db)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := lockServer(db); !errors.Is(err, lockfile.ErrHeld) {
		t.Fatalf("second server = %v", err)
	}
	_ = openTestStore(t, dir).Close()
}
