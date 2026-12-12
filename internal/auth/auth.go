package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	CookieName      = "diskyard_session"
	SessionLifetime = 12 * time.Hour
	AdminHashSecret = "admin_password_hash"
	OIDCSecretName  = "oidc_client_secret"
)

// Principal is the authenticated caller attached to a request context.
type Principal struct {
	Actor      string
	Role       string // admin | viewer | member
	AuthMethod string // password | oidc | apikey
	Scopes     []string
}

func (p Principal) Can(scope string) bool {
	if p.Role == "admin" && len(p.Scopes) == 0 {
		return true
	}
	if slices.Contains(p.Scopes, "admin") {
		return true
	}
	return slices.Contains(p.Scopes, scope)
}

// Manager handles Argon2id local auth, SQLite sessions, scoped API keys, and
// external OIDC SSO (using coreos/go-oidc/v3 — no hand-rolled JWT/JWKS or OAuth AS).
type Manager struct {
	Store   *store.Store
	Limiter *RateLimiter

	oidcMu     sync.Mutex
	oidcStates map[string]oidcPending
}

type oidcPending struct {
	verifier  string
	nonce     string
	createdAt time.Time
}

func NewManager(st *store.Store) *Manager {
	return &Manager{
		Store:      st,
		Limiter:    NewRateLimiter(5, time.Minute, 4),
		oidcStates: make(map[string]oidcPending),
	}
}

func (m *Manager) HasAdminPassword(ctx context.Context) bool {
	ok, err := m.Store.HasSecret(ctx, AdminHashSecret)
	return err == nil && ok
}

func (m *Manager) SetAdminPassword(ctx context.Context, password string) error {
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	return m.Store.PutSecret(ctx, AdminHashSecret, []byte(hash))
}

// LoginPassword authenticates with the admin password and issues a session token.
func (m *Manager) LoginPassword(ctx context.Context, clientIP, password string) (string, error) {
	if !m.Limiter.Allow(clientIP) {
		return "", errors.New("too many failed login attempts; wait a minute")
	}
	rawHash, err := m.Store.GetSecret(ctx, AdminHashSecret)
	if err != nil {
		return "", errors.New("admin password is not set yet")
	}
	release := m.Limiter.AcquireSlot()
	ok, err := VerifyPassword(string(rawHash), password)
	release()
	if err != nil || !ok {
		m.Limiter.RecordFailure(clientIP)
		return "", errors.New("invalid password")
	}
	m.Limiter.Reset(clientIP)
	return m.IssueSession(ctx, "admin", "admin", "password")
}

func (m *Manager) IssueSession(ctx context.Context, actor, role, method string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	err := m.Store.CreateSession(ctx, store.Session{
		TokenHash:  sum[:],
		Actor:      actor,
		Role:       role,
		AuthMethod: method,
		ExpiresAt:  time.Now().UTC().Add(SessionLifetime),
	})
	return token, err
}

func (m *Manager) AuthenticateCookie(ctx context.Context, token string) (Principal, error) {
	if token == "" {
		return Principal{}, store.ErrNotFound
	}
	sum := sha256.Sum256([]byte(token))
	sess, err := m.Store.GetSession(ctx, sum[:])
	if err != nil {
		return Principal{}, err
	}
	return Principal{Actor: sess.Actor, Role: sess.Role, AuthMethod: sess.AuthMethod}, nil
}

func (m *Manager) RevokeCookie(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(token))
	return m.Store.DeleteSession(ctx, sum[:])
}

// CreateAPIKey mints a new scoped bearer token (`dky_<random>`) and stores only its SHA-256 hash.
func (m *Manager) CreateAPIKey(ctx context.Context, name string, scopes []string) (domain.APIKey, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return domain.APIKey{}, "", errors.New("key name must be 1-64 characters")
	}
	if len(scopes) == 0 {
		scopes = []string{"read"}
	}
	idBytes := make([]byte, 8)
	secretBytes := make([]byte, 24)
	_, _ = rand.Read(idBytes)
	_, _ = rand.Read(secretBytes)
	token := "dky_" + base64.RawURLEncoding.EncodeToString(secretBytes)
	sum := sha256.Sum256([]byte(token))
	key := domain.APIKey{
		ID:        hex.EncodeToString(idBytes),
		Name:      name,
		Prefix:    token[:12],
		Scopes:    scopes,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := m.Store.CreateAPIKey(ctx, key, sum[:]); err != nil {
		return domain.APIKey{}, "", err
	}
	return key, token, nil
}

func (m *Manager) AuthenticateBearer(ctx context.Context, token string) (Principal, error) {
	if !strings.HasPrefix(token, "dky_") {
		return Principal{}, store.ErrNotFound
	}
	sum := sha256.Sum256([]byte(token))
	k, err := m.Store.LookupAPIKey(ctx, sum[:])
	if err != nil {
		return Principal{}, err
	}
	role := "viewer"
	if slices.Contains(k.Scopes, "admin") {
		role = "admin"
	}
	return Principal{
		Actor:      "key:" + k.Name,
		Role:       role,
		AuthMethod: "apikey",
		Scopes:     k.Scopes,
	}, nil
}

// --- External OIDC SSO (coreos/go-oidc/v3) ---

func (m *Manager) StartOIDC(ctx context.Context) (string, error) {
	cfg, oauthCfg, _, err := m.loadOIDC(ctx)
	if err != nil {
		return "", err
	}
	_ = cfg
	state := randomToken(18)
	nonce := randomToken(18)
	verifier := oauth2.GenerateVerifier()

	m.oidcMu.Lock()
	now := time.Now()
	for k, v := range m.oidcStates {
		if now.Sub(v.createdAt) > 10*time.Minute {
			delete(m.oidcStates, k)
		}
	}
	m.oidcStates[state] = oidcPending{verifier: verifier, nonce: nonce, createdAt: now}
	m.oidcMu.Unlock()

	authURL := oauthCfg.AuthCodeURL(
		state,
		oauth2.S256ChallengeOption(verifier),
		gooidc.Nonce(nonce),
	)
	return authURL, nil
}

func (m *Manager) CompleteOIDC(ctx context.Context, state, code string) (string, string, error) {
	m.oidcMu.Lock()
	pending, ok := m.oidcStates[state]
	delete(m.oidcStates, state)
	m.oidcMu.Unlock()
	if !ok || time.Since(pending.createdAt) > 10*time.Minute {
		return "", "", errors.New("invalid or expired OIDC state")
	}
	cfg, oauthCfg, provider, err := m.loadOIDC(ctx)
	if err != nil {
		return "", "", err
	}
	tok, err := oauthCfg.Exchange(ctx, code, oauth2.VerifierOption(pending.verifier))
	if err != nil {
		return "", "", fmt.Errorf("oidc token exchange: %w", err)
	}
	rawID, ok := tok.Extra("id_token").(string)
	if !ok || rawID == "" {
		return "", "", errors.New("oidc provider returned no id_token")
	}
	verifier := provider.Verifier(&gooidc.Config{ClientID: cfg.ClientID})
	idToken, err := verifier.Verify(ctx, rawID)
	if err != nil {
		return "", "", fmt.Errorf("verify id_token: %w", err)
	}
	if idToken.Nonce != pending.nonce {
		return "", "", errors.New("oidc nonce mismatch")
	}
	var claims struct {
		Email  string   `json:"email"`
		Sub    string   `json:"sub"`
		Groups []string `json:"groups"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return "", "", err
	}
	// Fallback to userinfo if groups/email absent in ID token.
	if claims.Email == "" || len(claims.Groups) == 0 {
		if ui, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(tok)); err == nil {
			var uiClaims struct {
				Email  string   `json:"email"`
				Groups []string `json:"groups"`
			}
			if ui.Claims(&uiClaims) == nil {
				if claims.Email == "" {
					claims.Email = uiClaims.Email
				}
				if len(claims.Groups) == 0 {
					claims.Groups = uiClaims.Groups
				}
			}
		}
	}
	actor := claims.Email
	if actor == "" {
		actor = claims.Sub
	}
	role := "viewer"
	if len(cfg.AdminGroups) == 0 {
		role = "admin"
	} else {
		for _, g := range claims.Groups {
			if slices.Contains(cfg.AdminGroups, g) {
				role = "admin"
				break
			}
		}
	}
	sessionToken, err := m.IssueSession(ctx, actor, role, "oidc")
	return sessionToken, actor, err
}

func (m *Manager) loadOIDC(ctx context.Context) (*domain.OIDCConfig, *oauth2.Config, *gooidc.Provider, error) {
	sysCfg, err := m.Store.GetConfig(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if sysCfg.OIDC == nil || !sysCfg.OIDC.Enabled || sysCfg.OIDC.Issuer == "" {
		return nil, nil, nil, errors.New("OIDC is not enabled")
	}
	secretBytes, _ := m.Store.GetSecret(ctx, OIDCSecretName)
	provider, err := gooidc.NewProvider(ctx, sysCfg.OIDC.Issuer)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("oidc discovery: %w", err)
	}
	oauthCfg := &oauth2.Config{
		ClientID:     sysCfg.OIDC.ClientID,
		ClientSecret: string(secretBytes),
		RedirectURL:  sysCfg.OIDC.RedirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       []string{gooidc.ScopeOpenID, "profile", "email", "groups"},
	}
	return sysCfg.OIDC, oauthCfg, provider, nil
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
