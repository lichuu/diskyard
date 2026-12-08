// Package fileutil holds the file helpers (the atomic write, the secret-file
// read) shared by packages that must not import internal/system (which
// imports them).
package fileutil

import (
	"fmt"
	"os"
	"path/filepath"
)

// WriteAtomic replaces path with data so a reader sees either the old file or
// the new one, never a partial write.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	// Cleanup only: after a successful rename the temporary name is gone.
	defer func() { _ = os.Remove(tmp.Name()) }()
	write := func() error {
		if _, err := tmp.Write(data); err != nil {
			return err
		}
		if err := tmp.Chmod(perm); err != nil {
			return err
		}
		return tmp.Sync()
	}
	if err := write(); err != nil {
		_ = tmp.Close() // the write error is the one worth reporting
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// The rename is only durable once the directory entry is on disk. If
	// that fails, readers already see the new file, but a crash could bring
	// the old one back, so it is reported rather than ignored.
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("%s was replaced but could not be flushed to disk: %w", path, err)
	}
	syncErr := d.Sync()
	if err := d.Close(); syncErr == nil {
		syncErr = err
	}
	if syncErr != nil {
		return fmt.Errorf("%s was replaced but could not be flushed to disk: %w", path, syncErr)
	}
	return nil
}
