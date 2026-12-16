package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// OAuth 2.0 + PKCE persistence for remote MCP assistants: registered public
// clients and single-use authorization codes. A redeemed code becomes a grant
// (access.go) whose access tokens are short-lived API keys tied to it.

const (
	// OAuthCodeTTL is how long an approved authorization code can be redeemed.
	OAuthCodeTTL = 5 * time.Minute
	// MaxOAuthClients bounds the registered clients. Registration is open to
	// anyone, so past the cap the oldest registrations nobody approved make
	// room (a client whose registration was dropped simply registers again).
	MaxOAuthClients = 200
)

var (
	// ErrOAuthCodeUsed is a code presented a second time.
	ErrOAuthCodeUsed = errors.New("authorization code already used")
	// ErrOAuthCodeExpired is a code presented after OAuthCodeTTL.
	ErrOAuthCodeExpired = errors.New("authorization code expired")
)

// oauthTimeLayout is fixed width so stored timestamps compare as text.
const oauthTimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func oauthTime(t time.Time) string { return t.UTC().Format(oauthTimeLayout) }

// OAuthClient is a client registered by RFC 7591 dynamic registration.
type OAuthClient struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
	CreatedAt    string   `json:"created_at"`
}

// OAuthCode is what an approved authorization request binds a code to.
type OAuthCode struct {
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Scopes        []string
	Actor         string
	ExpiresAt     string
}

// oauthSchemaReady remembers stores whose OAuth tables exist, so the lazy
// check runs once per process rather than on every request.
var oauthSchemaReady sync.Map // *Store -> struct{}

// EnsureOAuthMCPSchema applies 006_oauth_mcp.sql. It is idempotent: safe at
// startup and on first use by the OAuth handlers.
func (s *Store) EnsureOAuthMCPSchema(ctx context.Context) error {
	if _, ok := oauthSchemaReady.Load(s); ok {
		return nil
	}
	sqlBytes, err := migrationsFS.ReadFile("migrations/006_oauth_mcp.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, string(sqlBytes)); err != nil {
		return fmt.Errorf("apply 006_oauth_mcp.sql: %w", err)
	}
	oauthSchemaReady.Store(s, struct{}{})
	return nil
}

// migrateOAuthMCP is the startup hook for the migration chain.
func (s *Store) migrateOAuthMCP(ctx context.Context) error { return s.EnsureOAuthMCPSchema(ctx) }

// CreateOAuthClient registers a public client and returns it with its new
// client_id. Validation of the name and redirect URIs is the caller's.
func (s *Store) CreateOAuthClient(ctx context.Context, name string, redirectURIs []string) (OAuthClient, error) {
	if err := s.EnsureOAuthMCPSchema(ctx); err != nil {
		return OAuthClient{}, err
	}
	if strings.TrimSpace(name) == "" || len(redirectURIs) == 0 {
		return OAuthClient{}, errors.New("oauth client requires a name and at least one redirect URI")
	}
	raw, err := json.Marshal(redirectURIs)
	if err != nil {
		return OAuthClient{}, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return OAuthClient{}, err
	}
	c := OAuthClient{
		ClientID:     "dyc_" + hex.EncodeToString(id),
		ClientName:   name,
		RedirectURIs: append([]string(nil), redirectURIs...),
		CreatedAt:    oauthTime(time.Now()),
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return OAuthClient{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Keep at most MaxOAuthClients-1 unapproved ones before inserting: oldest
	// go first. A connected assistant keeps its registration.
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_clients WHERE client_id IN (
		SELECT client_id FROM oauth_clients WHERE client_id NOT IN (SELECT client_id FROM oauth_grants)
		ORDER BY created_at DESC, client_id LIMIT -1 OFFSET ?)`, MaxOAuthClients-1); err != nil {
		return OAuthClient{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_clients(client_id, client_name, redirect_uris_json, created_at) VALUES(?, ?, ?, ?)`,
		c.ClientID, c.ClientName, string(raw), c.CreatedAt); err != nil {
		return OAuthClient{}, err
	}
	if err := tx.Commit(); err != nil {
		return OAuthClient{}, err
	}
	return c, nil
}

// GetOAuthClient returns a registered client or ErrNotFound.
func (s *Store) GetOAuthClient(ctx context.Context, clientID string) (OAuthClient, error) {
	if err := s.EnsureOAuthMCPSchema(ctx); err != nil {
		return OAuthClient{}, err
	}
	var c OAuthClient
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT client_id, client_name, redirect_uris_json, created_at FROM oauth_clients WHERE client_id = ?`, clientID,
	).Scan(&c.ClientID, &c.ClientName, &raw, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthClient{}, ErrNotFound
	}
	if err != nil {
		return OAuthClient{}, err
	}
	if err := json.Unmarshal([]byte(raw), &c.RedirectURIs); err != nil {
		return OAuthClient{}, fmt.Errorf("oauth client %s: damaged redirect URIs: %w", clientID, err)
	}
	return c, nil
}

func hashOAuthCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// CreateOAuthCode mints a single-use authorization code for an approved
// request. Only its SHA-256 is stored; the code itself is returned once.
// Expired codes are pruned on the way.
func (s *Store) CreateOAuthCode(ctx context.Context, c OAuthCode) (string, error) {
	if err := s.EnsureOAuthMCPSchema(ctx); err != nil {
		return "", err
	}
	if c.ClientID == "" || c.RedirectURI == "" || c.CodeChallenge == "" || c.Actor == "" {
		return "", errors.New("oauth code requires client, redirect URI, challenge and actor")
	}
	scopes := c.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	raw, err := json.Marshal(scopes)
	if err != nil {
		return "", err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	code := base64.RawURLEncoding.EncodeToString(secret)
	now := time.Now()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM oauth_codes WHERE expires_at < ?`, oauthTime(now)); err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO oauth_codes(code_hash, client_id, redirect_uri, code_challenge, scopes_json, actor, expires_at) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		hashOAuthCode(code), c.ClientID, c.RedirectURI, c.CodeChallenge, string(raw), c.Actor, oauthTime(now.Add(OAuthCodeTTL))); err != nil {
		return "", err
	}
	return code, nil
}

// ConsumeOAuthCode redeems a code exactly once. The single UPDATE ... WHERE
// used = 0 is the atomic claim: of two concurrent redemptions only one sees a
// row affected. A code presented again returns ErrOAuthCodeUsed and revokes
// the API key the first redemption minted (RFC 6749 §4.1.2); an unknown code
// returns ErrNotFound and an expired one ErrOAuthCodeExpired.
func (s *Store) ConsumeOAuthCode(ctx context.Context, code string) (OAuthCode, error) {
	if err := s.EnsureOAuthMCPSchema(ctx); err != nil {
		return OAuthCode{}, err
	}
	h := hashOAuthCode(code)
	now := oauthTime(time.Now())
	res, err := s.db.ExecContext(ctx,
		`UPDATE oauth_codes SET used = 1 WHERE code_hash = ? AND used = 0 AND expires_at > ?`, h, now)
	if err != nil {
		return OAuthCode{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return OAuthCode{}, err
	}
	var c OAuthCode
	var scopesRaw, keyID string
	var used int
	err = s.db.QueryRowContext(ctx,
		`SELECT client_id, redirect_uri, code_challenge, scopes_json, actor, expires_at, used, api_key_id FROM oauth_codes WHERE code_hash = ?`, h,
	).Scan(&c.ClientID, &c.RedirectURI, &c.CodeChallenge, &scopesRaw, &c.Actor, &c.ExpiresAt, &used, &keyID)
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthCode{}, ErrNotFound
	}
	if err != nil {
		return OAuthCode{}, err
	}
	if n != 1 {
		if used != 0 {
			// used = 2 marks a replay, so a key bound after this point is
			// revoked by BindOAuthCodeKey instead.
			_, _ = s.db.ExecContext(ctx, `UPDATE oauth_codes SET used = 2 WHERE code_hash = ?`, h)
			if keyID != "" {
				s.revokeIssued(ctx, keyID)
			}
			return OAuthCode{}, ErrOAuthCodeUsed
		}
		return OAuthCode{}, ErrOAuthCodeExpired
	}
	if err := json.Unmarshal([]byte(scopesRaw), &c.Scopes); err != nil {
		return OAuthCode{}, fmt.Errorf("oauth code: damaged scopes: %w", err)
	}
	return c, nil
}

// BindOAuthCodeKey records the API key minted for a redeemed code, so a later
// replay of the code revokes it. If the code was replayed in the meantime the
// key is revoked at once and ErrOAuthCodeUsed returned.
func (s *Store) BindOAuthCodeKey(ctx context.Context, code, apiKeyID string) error {
	if err := s.EnsureOAuthMCPSchema(ctx); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE oauth_codes SET api_key_id = ? WHERE code_hash = ? AND used = 1`, apiKeyID, hashOAuthCode(code))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	s.revokeIssued(ctx, apiKeyID)
	return ErrOAuthCodeUsed
}

// revokeIssued revokes what a code was exchanged for: a connected-app grant
// (with its tokens), or an API key from before grants existed.
func (s *Store) revokeIssued(ctx context.Context, id string) {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ?`, id)
	_ = s.DeleteOAuthGrant(ctx, id)
}
