package store

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// MaxPushSubscriptionsPerActor bounds the devices one actor can register.
const MaxPushSubscriptionsPerActor = 20

// vapidSecretName is the encrypted secrets row holding the PKCS#8 VAPID key.
const vapidSecretName = "webpush:vapid_private_key"

// PushSubscription is one browser/phone Web Push subscription (the JSON a
// browser returns from PushManager.subscribe, bound to the signed-in actor).
type PushSubscription struct {
	ID        string `json:"id"`
	Actor     string `json:"actor"`
	Endpoint  string `json:"endpoint"`
	P256DH    string `json:"p256dh"`
	Auth      string `json:"auth"`
	UserAgent string `json:"userAgent,omitempty"`
	CreatedAt string `json:"createdAt"`
}

// VAPIDKeys is the application server's RFC 8292 identity.
type VAPIDKeys struct {
	// PublicKey is the base64url (no padding) uncompressed P-256 point that
	// browsers take as applicationServerKey and push services see as "k=".
	PublicKey  string
	PrivateKey *ecdsa.PrivateKey
}

// vapidMu serialises first-use key generation inside one process; the
// INSERT ... DO NOTHING below settles races between processes.
var vapidMu sync.Mutex

// ensurePushSchema applies 005_webpush.sql if the table is missing. The SQL is
// idempotent, so the migration chain may also apply it unconditionally.
func (s *Store) ensurePushSchema(ctx context.Context) error {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'push_subscriptions'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	return s.migrateWebPush(ctx)
}

// migrateWebPush applies 005_webpush.sql and records schema version 5.
func (s *Store) migrateWebPush(ctx context.Context) error {
	sqlBytes, err := migrationsFS.ReadFile("migrations/005_webpush.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 005_webpush.sql: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(5, ?)`, nowUTC())
	return err
}

// SavePushSubscription upserts a subscription keyed by its endpoint. A browser
// re-subscribing (or a different user signing in on it) replaces the old keys.
func (s *Store) SavePushSubscription(ctx context.Context, sub PushSubscription) (PushSubscription, error) {
	if strings.TrimSpace(sub.Actor) == "" || sub.Endpoint == "" || sub.P256DH == "" || sub.Auth == "" {
		return PushSubscription{}, errors.New("push subscription requires actor, endpoint, p256dh and auth")
	}
	if err := s.ensurePushSchema(ctx); err != nil {
		return PushSubscription{}, err
	}
	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		return PushSubscription{}, err
	}
	if len(sub.UserAgent) > 256 {
		sub.UserAgent = sub.UserAgent[:256]
	}
	// Every alert is pushed to every subscription sequentially, so an actor
	// registering endless endpoints would stall alert evaluation. Browsers
	// rotate endpoints and leave stale rows behind, so evict the actor's
	// oldest subscriptions rather than refusing the new one.
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM push_subscriptions WHERE id IN (
		   SELECT id FROM push_subscriptions WHERE actor = ? AND endpoint <> ?
		   ORDER BY created_at DESC, id DESC LIMIT -1 OFFSET ?)`,
		sub.Actor, sub.Endpoint, MaxPushSubscriptionsPerActor-1); err != nil {
		return PushSubscription{}, err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO push_subscriptions(id, actor, endpoint, p256dh, auth, user_agent, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(endpoint) DO UPDATE SET actor=excluded.actor, p256dh=excluded.p256dh,
		   auth=excluded.auth, user_agent=excluded.user_agent`,
		"push_"+hex.EncodeToString(idBytes), sub.Actor, sub.Endpoint, sub.P256DH, sub.Auth, sub.UserAgent, nowUTC(),
	)
	if err != nil {
		return PushSubscription{}, err
	}
	var out PushSubscription
	err = s.db.QueryRowContext(ctx,
		`SELECT id, actor, endpoint, p256dh, auth, user_agent, created_at FROM push_subscriptions WHERE endpoint = ?`,
		sub.Endpoint).Scan(&out.ID, &out.Actor, &out.Endpoint, &out.P256DH, &out.Auth, &out.UserAgent, &out.CreatedAt)
	return out, err
}

// ListPushSubscriptions returns the subscriptions of actor, or every
// subscription when actor is empty.
func (s *Store) ListPushSubscriptions(ctx context.Context, actor string) ([]PushSubscription, error) {
	if err := s.ensurePushSchema(ctx); err != nil {
		return nil, err
	}
	q := `SELECT id, actor, endpoint, p256dh, auth, user_agent, created_at FROM push_subscriptions`
	var args []any
	if actor != "" {
		q += ` WHERE actor = ?`
		args = append(args, actor)
	}
	q += ` ORDER BY created_at, id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PushSubscription{}
	for rows.Next() {
		var p PushSubscription
		if err := rows.Scan(&p.ID, &p.Actor, &p.Endpoint, &p.P256DH, &p.Auth, &p.UserAgent, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeletePushSubscription removes the subscription for endpoint. When actor is
// non-empty only that actor's subscription is removed (users cannot drop each
// other's devices); an empty actor is for server-side stale pruning.
func (s *Store) DeletePushSubscription(ctx context.Context, endpoint, actor string) (bool, error) {
	if err := s.ensurePushSchema(ctx); err != nil {
		return false, err
	}
	q := `DELETE FROM push_subscriptions WHERE endpoint = ?`
	args := []any{endpoint}
	if actor != "" {
		q += ` AND actor = ?`
		args = append(args, actor)
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// EnsureVAPIDKeys returns the VAPID P-256 keypair, generating it on first use
// and keeping the private key only as an encrypted row in secrets.
func (s *Store) EnsureVAPIDKeys(ctx context.Context) (VAPIDKeys, error) {
	if s.box == nil {
		return VAPIDKeys{}, errors.New("secret box not configured")
	}
	vapidMu.Lock()
	defer vapidMu.Unlock()
	der, err := s.GetSecret(ctx, vapidSecretName)
	if errors.Is(err, sql.ErrNoRows) {
		priv, gerr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if gerr != nil {
			return VAPIDKeys{}, fmt.Errorf("generate VAPID key: %w", gerr)
		}
		raw, merr := x509.MarshalPKCS8PrivateKey(priv)
		if merr != nil {
			return VAPIDKeys{}, merr
		}
		if err := s.putSecretIfAbsent(ctx, vapidSecretName, raw); err != nil {
			return VAPIDKeys{}, err
		}
		// Another process may have won the insert; always use the stored key.
		der, err = s.GetSecret(ctx, vapidSecretName)
	}
	if err != nil {
		return VAPIDKeys{}, err
	}
	return parseVAPIDKey(der)
}

func parseVAPIDKey(der []byte) (VAPIDKeys, error) {
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return VAPIDKeys{}, fmt.Errorf("decode VAPID key: %w", err)
	}
	priv, ok := k.(*ecdsa.PrivateKey)
	if !ok || priv.Curve != elliptic.P256() {
		return VAPIDKeys{}, errors.New("stored VAPID key is not a P-256 ECDSA key")
	}
	pub, err := priv.PublicKey.ECDH()
	if err != nil {
		return VAPIDKeys{}, err
	}
	return VAPIDKeys{
		PublicKey:  base64.RawURLEncoding.EncodeToString(pub.Bytes()),
		PrivateKey: priv,
	}, nil
}

// putSecretIfAbsent encrypts and inserts a secret unless the name already exists.
func (s *Store) putSecretIfAbsent(ctx context.Context, name string, plaintext []byte) error {
	nonce := make([]byte, s.box.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	ct := s.box.aead.Seal(nil, nonce, plaintext, []byte(name))
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO secrets(name, ciphertext, nonce, updated_at) VALUES(?, ?, ?, ?)
		 ON CONFLICT(name) DO NOTHING`,
		name, ct, nonce, nowUTC(),
	)
	return err
}
