package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// OpenSecretBox loads (or creates on first run) the 32-byte master key at keyPath.
func OpenSecretBox(keyPath string) (*SecretBox, error) {
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		if err := createMasterKey(keyPath); err != nil {
			return nil, fmt.Errorf("create master key: %w", err)
		}
		key, err = os.ReadFile(keyPath)
	}
	if err != nil {
		return nil, fmt.Errorf("read master key: %w", err)
	}
	return boxFromKey(keyPath, key)
}

func boxFromKey(keyPath string, key []byte) (*SecretBox, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("master key at %s must be 32 bytes (got %d)", keyPath, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &SecretBox{aead: aead}, nil
}

// Publish a complete key without replacing another process's first-run key.
// Both openers then read the same file, even when the CLI and web start together.
func createMasterKey(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".master-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	key := make([]byte, 32)
	rand.Read(key)
	_, err = f.Write(key)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// A missing key is a first start only if the database has no encrypted data.
// Check an existing record before accepting writes under a restored key.
func openDatabaseKey(db *sql.DB, path string) (*SecretBox, error) {
	var exists bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='secrets')").Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return OpenSecretBox(path)
	}
	var populated bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM secrets)").Scan(&populated); err != nil {
		return nil, err
	}
	if !populated {
		return OpenSecretBox(path)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("restore the master key for this database: %w", err)
	}
	box, err := boxFromKey(path, key)
	if err != nil {
		return nil, err
	}
	return box, box.checkDatabase(db)
}

func (box *SecretBox) checkDatabase(db *sql.DB) error {
	var name string
	var nonce, ct []byte
	err := db.QueryRow("SELECT name,nonce,ciphertext FROM secrets LIMIT 1").Scan(&name, &nonce, &ct)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(nonce) != box.aead.NonceSize() {
		return errors.New("invalid encrypted record in database")
	}
	if _, err := box.aead.Open(nil, nonce, ct, []byte(name)); err != nil {
		return errors.New("cannot read an encrypted record with this master key. Check the database and restore its matching key")
	}
	return nil
}
