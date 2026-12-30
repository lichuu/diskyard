package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func (s *Store) migrateShareNoBackup(ctx context.Context) error {
	has, err := s.hasColumn(ctx, "shares", "no_backup")
	if err != nil {
		return err
	}
	if !has {
		sqlBytes, err := migrationsFS.ReadFile("migrations/013_share_no_backup.sql")
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
			return fmt.Errorf("apply 013_share_no_backup.sql: %w", err)
		}
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(13, ?)`, nowUTC())
	return err
}

// SettingsBackupDir is where SnapshotSettings writes, or "" for a store that
// is not on disk.
func (s *Store) SettingsBackupDir() string {
	if s.dbPath == "" || s.dbPath == ":memory:" {
		return ""
	}
	p, err := filepath.Abs(filepath.Dir(s.dbPath))
	if err != nil {
		return ""
	}
	return filepath.Join(p, "settings-backup")
}

// SnapshotSettings writes a consistent copy of Diskyard's database, and the
// key that opens the secrets in it, into a folder only Diskyard can read,
// and returns the folder. Together they restore this Diskyard elsewhere.
func (s *Store) SnapshotSettings(ctx context.Context) (string, error) {
	dir := s.SettingsBackupDir()
	if dir == "" {
		return "", errors.New("Diskyard's settings are not kept on disk")
	}
	var key []byte
	if s.keyPath != "" {
		var err error
		key, err = os.ReadFile(s.keyPath)
		if err != nil {
			return "", fmt.Errorf("read master key: %w", err)
		}
		box, err := boxFromKey(s.keyPath, key)
		if err != nil {
			return "", err
		}
		if err := box.checkDatabase(s.db.DB); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	tmp, tmpKey := filepath.Join(dir, "diskyard.db.new"), filepath.Join(dir, "master.key.new")
	leftovers := func() {
		for _, p := range []string{tmp, tmp + "-journal", tmpKey} {
			_ = os.Remove(p)
		}
	}
	leftovers()
	defer leftovers()
	if err := s.BackupTo(ctx, tmp); err != nil {
		return "", err
	}
	if err := disownRuns(ctx, tmp); err != nil {
		return "", err
	}
	if key != nil {
		if err := os.WriteFile(tmpKey, key, 0o600); err != nil {
			return "", err
		}
		if err := syncPath(tmpKey); err != nil {
			return "", err
		}
	}
	if err := syncPath(tmp); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "diskyard.db")); err != nil {
		return "", err
	}
	if key != nil {
		if err := os.Rename(tmpKey, filepath.Join(dir, "master.key")); err != nil {
			return "", err
		}
	}
	return dir, syncPath(dir)
}

// syncPath writes the file or folder p to the disk.
func syncPath(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// disownRuns takes the owner off the runs still going in a copy of the
// database, such as the backup the copy is made for. No process can finish
// them where the copy is restored, so Diskyard closes them when it starts
// there, instead of refusing to run the job until their heartbeat is old.
func disownRuns(ctx context.Context, dbPath string) error {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE job_runs SET owner = '' WHERE status = 'running'`)
	if err := errors.Join(err, db.Close()); err != nil {
		return fmt.Errorf("mark unfinished runs in the settings copy: %w", err)
	}
	return nil
}
