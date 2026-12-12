package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// SecretBox provides AES-256-GCM envelope encryption for secrets stored in SQLite,
// backed by a root/service-owned 32-byte master key file (mode 0600).
type SecretBox struct {
	aead cipher.AEAD
}

// OpenSecretBox loads (or creates on first run) the 32-byte master key at keyPath.
func OpenSecretBox(keyPath string) (*SecretBox, error) {
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
			return nil, fmt.Errorf("create key dir: %w", err)
		}
		key = make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, key); err != nil {
			return nil, fmt.Errorf("generate master key: %w", err)
		}
		if err := os.WriteFile(keyPath, key, 0o600); err != nil {
			return nil, fmt.Errorf("write master key: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("read master key: %w", err)
	}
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

// PutSecret encrypts and upserts a named secret into SQLite.
func (s *Store) PutSecret(ctx context.Context, name string, plaintext []byte) error {
	if s.box == nil {
		return errors.New("secret box not configured")
	}
	nonce := make([]byte, s.box.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	ct := s.box.aead.Seal(nil, nonce, plaintext, []byte(name))
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO secrets(name, ciphertext, nonce, updated_at) VALUES(?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET ciphertext=excluded.ciphertext, nonce=excluded.nonce, updated_at=excluded.updated_at`,
		name, ct, nonce, nowUTC(),
	)
	return err
}

// GetSecret retrieves and decrypts a named secret. Returns sql.ErrNoRows if absent.
func (s *Store) GetSecret(ctx context.Context, name string) ([]byte, error) {
	if s.box == nil {
		return nil, errors.New("secret box not configured")
	}
	var ct, nonce []byte
	err := s.db.QueryRowContext(ctx, `SELECT ciphertext, nonce FROM secrets WHERE name = ?`, name).Scan(&ct, &nonce)
	if err != nil {
		return nil, err
	}
	pt, err := s.box.aead.Open(nil, nonce, ct, []byte(name))
	if err != nil {
		return nil, fmt.Errorf("decrypt secret %q: %w", name, err)
	}
	return pt, nil
}

// DeleteSecret removes a named secret.
func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM secrets WHERE name = ?`, name)
	return err
}

// HasSecret reports whether a named secret exists without decrypting it.
func (s *Store) HasSecret(ctx context.Context, name string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM secrets WHERE name = ?`, name).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
