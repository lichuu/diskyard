package store

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"
)

// SecretBox provides AES-256-GCM envelope encryption for secrets stored in SQLite,
// backed by a root/service-owned 32-byte master key file (mode 0600).
type SecretBox struct {
	aead cipher.AEAD
}

// Secrets is the credential access shared by the store and a job write.
type Secrets interface {
	GetSecret(context.Context, string) ([]byte, error)
	PutSecret(context.Context, string, []byte) error
	DeleteSecret(context.Context, string) error
}

type secretStore struct {
	q interface {
		sqlQueryRower
		sqlExecer
	}
	box *SecretBox
}

// PutSecret encrypts and upserts a named secret into SQLite.
func (s *secretStore) PutSecret(ctx context.Context, name string, plaintext []byte) error {
	if s.box == nil {
		return errors.New("secret box not configured")
	}
	nonce := make([]byte, s.box.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	ct := s.box.aead.Seal(nil, nonce, plaintext, []byte(name))
	_, err := s.q.ExecContext(ctx,
		`INSERT INTO secrets(name, ciphertext, nonce, updated_at) VALUES(?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET ciphertext=excluded.ciphertext, nonce=excluded.nonce, updated_at=excluded.updated_at`,
		name, ct, nonce, nowUTC(),
	)
	return err
}

// GetSecret retrieves and decrypts a named secret. Returns sql.ErrNoRows if absent.
func (s *secretStore) GetSecret(ctx context.Context, name string) ([]byte, error) {
	if s.box == nil {
		return nil, errors.New("secret box not configured")
	}
	var ct, nonce []byte
	err := s.q.QueryRowContext(ctx, `SELECT ciphertext, nonce FROM secrets WHERE name = ?`, name).Scan(&ct, &nonce)
	if err != nil {
		return nil, err
	}
	if len(nonce) != s.box.aead.NonceSize() {
		return nil, errors.New("invalid encrypted record in database")
	}
	pt, err := s.box.aead.Open(nil, nonce, ct, []byte(name))
	if err != nil {
		return nil, fmt.Errorf("decrypt secret %q: %w", name, err)
	}
	return pt, nil
}

// DeleteSecret removes a named secret.
func (s *secretStore) DeleteSecret(ctx context.Context, name string) error {
	_, err := s.q.ExecContext(ctx, `DELETE FROM secrets WHERE name = ?`, name)
	return err
}

// HasSecret reports whether a named secret exists without decrypting it.
func (s *secretStore) HasSecret(ctx context.Context, name string) (bool, error) {
	var exists int
	err := s.q.QueryRowContext(ctx, `SELECT 1 FROM secrets WHERE name = ?`, name).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
