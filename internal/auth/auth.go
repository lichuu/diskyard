package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"diskyard/internal/domain"
	"diskyard/internal/store"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	CookieName      = "diskyard_session"
	SessionLifetime = 12 * time.Hour
	// AdminHashSecret held the single admin password hash before local
	// accounts; the store folds it into the account "admin".
	AdminHashSecret = "admin_password_hash"
	OIDCSecretName  = "oidc_client_secret"
	// DefaultAdmin is the account the first-run setup and `diskyard passwd`
	// create when no name is given.
	DefaultAdmin = "admin"

	setupCodeSecret = "setup_code"
	// SetupCodeLifetime is how long a printed setup code can be used.
	SetupCodeLifetime = time.Hour

	// OAuthAccessLifetime, OAuthRefreshIdle and OAuthGrantLifetime bound a
	// connected assistant: access tokens last an hour, a refresh token lapses
	// after 90 unused days, and every approval ends after a year (as in V1).
	OAuthAccessLifetime = time.Hour
	OAuthRefreshIdle    = 90 * 24 * time.Hour
	OAuthGrantLifetime  = 365 * 24 * time.Hour
	// OAuthRefreshPrefix marks refresh tokens; V1's "dyr_" tokens are
	// accepted for grants carried over by the migration.
	OAuthRefreshPrefix   = "dkr_"
	V1OAuthRefreshPrefix = "dyr_"
)

var (
	// ErrOIDCRefused is an account at the provider that matches no rule.
	ErrOIDCRefused = errors.New("your account is not allowed to sign in here")
	// ErrOIDCBlocked is a person an administrator blocked on this server.
	ErrOIDCBlocked = errors.New("your account is blocked on this server")
	// ErrPasswordDisabled is password sign-in while single sign-on is the
	// only way in.
	ErrPasswordDisabled = errors.New("password sign-in is turned off; sign in with single sign-on")
	// ErrBadCredentials is a wrong name or password.
	ErrBadCredentials = errors.New("invalid name or password")
	// ErrThrottled is too many failures from one address.
	ErrThrottled = errors.New("too many failed login attempts; wait a minute")
	// ErrSetupDone is a setup attempt once an admin exists.
	ErrSetupDone = errors.New("an admin account already exists")
	// ErrBadSetupCode is a missing, wrong or expired setup code.
	ErrBadSetupCode = errors.New("the setup code is wrong or has expired: run 'sudo -u _diskyard diskyard setup-code' on the server for a new one")
)

// Principal is the authenticated caller attached to a request context.
type Principal struct {
	Actor      string
	Role       string // admin | viewer | member
	AuthMethod string // password | oidc | apikey | oauth | stdio
	Scopes     []string
	// SessionHash is the SHA-256 of the session token, for "every session but
	// this one" revocations.
	SessionHash []byte
	// GrantID is the connected-app grant of an assistant access token.
	GrantID string
}

// Can reports whether the principal holds scope. An admin session (no
// scopes) and the admin scope hold everything; read implies monitor.
func (p Principal) Can(scope string) bool {
	if scope == "" {
		return true
	}
	if p.Role == domain.RoleAdmin && len(p.Scopes) == 0 {
		return true
	}
	if slices.Contains(p.Scopes, "admin") {
		return true
	}
	if scope == "monitor" && slices.Contains(p.Scopes, "read") {
		return true
	}
	return slices.Contains(p.Scopes, scope)
}

// scopesForRole are the scopes of a signed-in person: an admin may do
// anything, a viewer may read everything, a member holds no scope and reaches
// only its own share account.
func scopesForRole(role string) []string {
	switch role {
	case domain.RoleAdmin:
		return nil
	case domain.RoleViewer:
		return []string{"read"}
	}
	return []string{}
}

// Manager handles Argon2id local accounts, SQLite sessions, scoped API keys,
// connected assistants, and external OIDC SSO (coreos/go-oidc/v3).
type Manager struct {
	Store   *store.Store
	Limiter *RateLimiter

	oidcKey  []byte // signs the state of a sign-in; see StartOIDC
	oidcMu   sync.Mutex
	oidcUsed map[string]time.Time // states that came back, and when
	// The last provider discovered, its issuer and when.
	oidcProv       *gooidc.Provider
	oidcProvIssuer string
	oidcProvAt     time.Time

	dummyOnce sync.Once
	dummyHash string
}

func NewManager(st *store.Store) *Manager {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &Manager{
		Store:    st,
		Limiter:  NewRateLimiter(5, time.Minute, 4),
		oidcKey:  key,
		oidcUsed: make(map[string]time.Time),
	}
}

func hashToken(tok string) []byte {
	sum := sha256.Sum256([]byte(tok))
	return sum[:]
}

// --- Local accounts ---

// InputError is a request turned down for what it asks. An error that is
// neither this nor one of the named ones means it could not be carried out.
type InputError struct{ error }

func validateAccount(name, role string) error {
	if err := domain.ValidateAccount(name, role); err != nil {
		return InputError{err}
	}
	return nil
}

// HasLocalAdmin reports whether a local admin account exists.
func (m *Manager) HasLocalAdmin(ctx context.Context) (bool, error) {
	n, err := m.Store.CountAdmins(ctx)
	return n > 0, err
}

// SetAdminPassword sets the password of the account "admin", creating it as
// an admin if needed, and signs that account out everywhere (`diskyard
// passwd`, dev seeding).
func (m *Manager) SetAdminPassword(ctx context.Context, password string) error {
	return m.SetAccountPassword(ctx, DefaultAdmin, password, true, nil)
}

// SetAccountPassword sets name's password and revokes its sessions (but
// keep, the caller's own) and the assistants it connected. create makes a
// missing account as an admin.
func (m *Manager) SetAccountPassword(ctx context.Context, name, password string, create bool, keep []byte) error {
	if err := validateAccount(name, domain.RoleAdmin); err != nil {
		return err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	if create {
		return m.Store.UpsertAccountPassword(ctx, name, domain.RoleAdmin, hash, keep)
	}
	return m.Store.SetAccountPassword(ctx, name, hash, keep)
}

// ChangeOwnPassword lets a signed-in account change its password after
// proving the current one. Its other sessions and its assistants are
// revoked; the session keep (the caller's) stays.
func (m *Manager) ChangeOwnPassword(ctx context.Context, clientIP, name, current, next string, keep []byte) error {
	if !m.Limiter.Allow(clientIP) {
		return ErrThrottled
	}
	acct, err := m.Store.GetAccount(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return ErrBadCredentials
	}
	if err != nil {
		return err
	}
	if !m.verify(acct.PasswordHash, current) {
		return InputError{errors.New("the current password is wrong")}
	}
	m.Limiter.Release(clientIP)
	hash, err := HashPassword(next)
	if err != nil {
		return err
	}
	return m.Store.SetAccountPassword(ctx, name, hash, keep)
}

// CreateAccount adds a local admin or viewer.
func (m *Manager) CreateAccount(ctx context.Context, name, role, password string) (domain.Account, error) {
	if err := validateAccount(name, role); err != nil {
		return domain.Account{}, err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return domain.Account{}, err
	}
	if err := m.Store.CreateAccount(ctx, name, role, hash); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return domain.Account{}, fmt.Errorf("an account named %q already exists", name)
		}
		return domain.Account{}, err
	}
	a, err := m.Store.GetAccount(ctx, name)
	return a.Account, err
}

// keepAdmin reports whether the last local admin must stay: unless a single
// sign-on rule can make someone admin, it is the only way in.
func (m *Manager) keepAdmin(ctx context.Context) bool {
	cfg, err := m.Store.GetConfig(ctx)
	if err != nil {
		return true
	}
	return cfg.OIDC == nil || !cfg.OIDC.Enabled || !cfg.OIDC.HasAdminRule()
}

// SetAccountRole changes a local account's role. The new role applies at
// once: to its open sessions, and to its assistants, which are disconnected
// when they hold more than the role allows.
func (m *Manager) SetAccountRole(ctx context.Context, name, role string) error {
	if err := validateAccount(name, role); err != nil {
		return err
	}
	if err := m.Store.SetAccountRole(ctx, name, role, m.keepAdmin(ctx)); err != nil {
		return err
	}
	// The role is saved: its assistants follow even if the caller disconnects.
	return m.revokeExcessGrants(context.WithoutCancel(ctx), name, role)
}

// roleAllows reports whether someone with role may hand out scopes.
func roleAllows(role string, scopes []string) bool {
	p := Principal{Role: role, Scopes: scopesForRole(role)}
	for _, sc := range scopes {
		if !p.Can(sc) {
			return false
		}
	}
	return true
}

// MayHold reports whether the person actor may approve scopes now. After a
// demotion or deletion it is no, also for what was approved before.
func (m *Manager) MayHold(ctx context.Context, actor string, scopes []string) (bool, error) {
	role, err := m.actorRole(ctx, actor)
	return err == nil && role != "" && roleAllows(role, scopes), err
}

// revokeExcessGrants disconnects the assistants actor approved that hold
// more than role allows; with no role, all of them.
func (m *Manager) revokeExcessGrants(ctx context.Context, actor, role string) error {
	grants, err := m.Store.ListOAuthGrants(ctx)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if g.Actor != actor || role != "" && roleAllows(role, g.Scopes) {
			continue
		}
		if err := m.Store.DeleteOAuthGrant(ctx, g.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// RevokeSSO signs everyone out who came in through single sign-on and
// disconnects the assistants they approved: what they may do follows the
// rules in force, which changed.
func (m *Manager) RevokeSSO(ctx context.Context) error {
	if err := m.Store.DeleteSessionsByMethod(ctx, "oidc"); err != nil {
		return err
	}
	grants, err := m.Store.ListOAuthGrants(ctx)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if _, err := m.Store.GetAccount(ctx, g.Actor); err == nil {
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := m.Store.DeleteOAuthGrant(ctx, g.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// actorRole is the role a person holds now: their local account's, or the
// one their last single sign-on gave them. It is empty for someone who may
// not sign in.
func (m *Manager) actorRole(ctx context.Context, actor string) (string, error) {
	acct, err := m.Store.GetAccount(ctx, actor)
	if err == nil {
		return acct.Role, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if blocked, err := m.Store.SSOActorBlocked(ctx, actor); err != nil || blocked {
		return "", err
	}
	users, err := m.Store.ListSSOUsers(ctx)
	if err != nil {
		return "", err
	}
	for _, u := range users { // newest sign-in first
		if u.Name == actor {
			return u.Role, nil
		}
	}
	return "", nil
}

// DeleteAccount removes a local account, its sessions and its assistants.
func (m *Manager) DeleteAccount(ctx context.Context, name string) error {
	return m.Store.DeleteAccount(ctx, name, m.keepAdmin(ctx))
}

func (m *Manager) verify(hash, password string) bool {
	release := m.Limiter.AcquireSlot()
	defer release()
	ok, err := VerifyPassword(hash, password)
	return err == nil && ok
}

// burn spends the time of one verification, so an unknown account name
// answers as slowly as a wrong password.
func (m *Manager) burn(password string) {
	m.dummyOnce.Do(func() { m.dummyHash, _ = HashPassword("diskyard-no-such-account") })
	m.verify(m.dummyHash, password)
}

// passwordDisabled reports whether single sign-on is the only way in.
func (m *Manager) passwordDisabled(ctx context.Context) (bool, error) {
	cfg, err := m.Store.GetConfig(ctx)
	return cfg.OIDC != nil && cfg.OIDC.Enabled && cfg.OIDC.DisablePassword, err
}

// ErrNoAdmin is a sign-in before the first admin account exists.
var ErrNoAdmin = errors.New("no admin account exists yet: finish the first-run setup")

// Refused reports whether err turns a sign-in down. Any other error means the
// sign-in could not be checked or recorded.
func Refused(err error) bool {
	return errors.Is(err, ErrPasswordDisabled) || errors.Is(err, ErrThrottled) || errors.Is(err, ErrBadCredentials) || errors.Is(err, ErrNoAdmin)
}

// LoginPassword authenticates a local account and issues a session token.
// An empty name is "admin", as before accounts had names.
func (m *Manager) LoginPassword(ctx context.Context, clientIP, name, password string) (string, Principal, error) {
	if name == "" {
		name = DefaultAdmin
	}
	if off, err := m.passwordDisabled(ctx); err != nil {
		return "", Principal{}, err
	} else if off {
		return "", Principal{}, ErrPasswordDisabled
	}
	if !m.Limiter.Allow(clientIP) {
		return "", Principal{}, ErrThrottled
	}
	acct, err := m.Store.GetAccount(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		m.burn(password)
		if found, err := m.HasLocalAdmin(ctx); err != nil {
			return "", Principal{}, err
		} else if !found {
			return "", Principal{}, ErrNoAdmin
		}
		return "", Principal{}, ErrBadCredentials
	}
	if err != nil {
		return "", Principal{}, err
	}
	if !m.verify(acct.PasswordHash, password) {
		return "", Principal{}, ErrBadCredentials
	}
	m.Limiter.Release(clientIP)
	tok, sess, err := newSession(acct.Name, acct.Role, "password")
	if err != nil {
		return "", Principal{}, err
	}
	if err := m.Store.CreatePasswordSession(ctx, sess, acct.PasswordHash); errors.Is(err, store.ErrNotFound) {
		return "", Principal{}, ErrBadCredentials // the password changed while it was checked
	} else if err != nil {
		return "", Principal{}, err
	}
	return tok, Principal{Actor: acct.Name, Role: acct.Role, AuthMethod: "password", Scopes: scopesForRole(acct.Role), SessionHash: hashToken(tok)}, nil
}

// --- First-run setup ---

type setupCodeRecord struct {
	Hash      string `json:"hash"`
	ExpiresAt string `json:"expiresAt"`
}

// NewSetupCode makes a one-time code that lets the first admin account be
// created from the web page, replacing any earlier code. Only someone who can
// run `sudo -u _diskyard diskyard setup-code` on the server can read it.
func (m *Manager) NewSetupCode(ctx context.Context) (string, error) {
	if done, err := m.HasLocalAdmin(ctx); err != nil {
		return "", err
	} else if done {
		return "", ErrSetupDone
	}
	raw := make([]byte, 15)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
	code := enc[0:6] + "-" + enc[6:12] + "-" + enc[12:18] + "-" + enc[18:24]
	rec, _ := json.Marshal(setupCodeRecord{
		Hash:      hex.EncodeToString(hashToken(normalizeSetupCode(code))),
		ExpiresAt: time.Now().UTC().Add(SetupCodeLifetime).Format(time.RFC3339),
	})
	if err := m.Store.PutSecret(ctx, setupCodeSecret, rec); err != nil {
		return "", err
	}
	return code, nil
}

func normalizeSetupCode(code string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(code)))
}

// ClaimSetup creates the first admin account with password, if code is the
// current setup code. The code is spent either way once an admin exists.
func (m *Manager) ClaimSetup(ctx context.Context, clientIP, code, name, password string) (string, Principal, error) {
	if name == "" {
		name = DefaultAdmin
	}
	if done, err := m.HasLocalAdmin(ctx); err != nil {
		return "", Principal{}, err
	} else if done {
		return "", Principal{}, ErrSetupDone
	}
	if !m.Limiter.Allow(clientIP) {
		return "", Principal{}, ErrThrottled
	}
	raw, err := m.Store.GetSecret(ctx, setupCodeSecret)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", Principal{}, err
	}
	var rec setupCodeRecord
	if err != nil || json.Unmarshal(raw, &rec) != nil {
		return "", Principal{}, ErrBadSetupCode
	}
	exp, err := time.Parse(time.RFC3339, rec.ExpiresAt)
	got := hex.EncodeToString(hashToken(normalizeSetupCode(code)))
	if err != nil || !time.Now().Before(exp) || subtle.ConstantTimeCompare([]byte(got), []byte(rec.Hash)) != 1 {
		return "", Principal{}, ErrBadSetupCode
	}
	m.Limiter.Release(clientIP)
	if err := validateAccount(name, domain.RoleAdmin); err != nil {
		return "", Principal{}, err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return "", Principal{}, err
	}
	if err := m.Store.CreateFirstAdmin(ctx, name, hash); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return "", Principal{}, ErrSetupDone
		}
		return "", Principal{}, err
	}
	_ = m.Store.DeleteSecret(ctx, setupCodeSecret)
	tok, err := m.IssueSession(ctx, name, domain.RoleAdmin, "password")
	if err != nil {
		return "", Principal{}, err
	}
	return tok, Principal{Actor: name, Role: domain.RoleAdmin, AuthMethod: "password", SessionHash: hashToken(tok)}, nil
}

// --- Sessions ---

// newSession makes a session and the token for its cookie, and stores neither.
func newSession(actor, role, method string) (string, store.Session, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", store.Session{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	return token, store.Session{
		TokenHash:  hashToken(token),
		Actor:      actor,
		Role:       role,
		AuthMethod: method,
		ExpiresAt:  time.Now().UTC().Add(SessionLifetime),
	}, nil
}

func (m *Manager) IssueSession(ctx context.Context, actor, role, method string) (string, error) {
	token, sess, err := newSession(actor, role, method)
	if err != nil {
		return "", err
	}
	return token, m.Store.CreateSession(ctx, sess)
}

// AuthenticateCookie resolves a session. A password session follows its
// account: a removed account is signed out and a changed role applies at
// once.
func (m *Manager) AuthenticateCookie(ctx context.Context, token string) (Principal, error) {
	if token == "" {
		return Principal{}, store.ErrNotFound
	}
	h := hashToken(token)
	sess, err := m.Store.GetSession(ctx, h)
	if err != nil {
		return Principal{}, err
	}
	role := sess.Role
	if sess.AuthMethod == "password" {
		acct, err := m.Store.GetAccount(ctx, sess.Actor)
		if errors.Is(err, store.ErrNotFound) {
			_ = m.Store.DeleteSession(ctx, h)
		}
		if err != nil {
			return Principal{}, err
		}
		role = acct.Role
	}
	if sess.AuthMethod == "oidc" {
		blocked, err := m.Store.SSOActorBlocked(ctx, sess.Actor)
		if err != nil {
			return Principal{}, err
		}
		if blocked {
			_ = m.Store.DeleteSession(ctx, h)
			return Principal{}, store.ErrNotFound
		}
	}
	return Principal{Actor: sess.Actor, Role: role, AuthMethod: sess.AuthMethod, Scopes: scopesForRole(role), SessionHash: h}, nil
}

func (m *Manager) RevokeCookie(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	return m.Store.DeleteSession(ctx, hashToken(token))
}

// --- API keys ---

func newKeyToken() (id, token string) {
	idBytes := make([]byte, 8)
	secretBytes := make([]byte, 24)
	_, _ = rand.Read(idBytes)
	_, _ = rand.Read(secretBytes)
	return hex.EncodeToString(idBytes), "dky_" + base64.RawURLEncoding.EncodeToString(secretBytes)
}

// CreateAPIKey mints a new scoped bearer token (`dky_<random>`) and stores
// only its SHA-256 hash. Scopes must be from domain.APIScopes.
func (m *Manager) CreateAPIKey(ctx context.Context, name string, scopes []string) (domain.APIKey, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return domain.APIKey{}, "", errors.New("key name must be 1-64 characters")
	}
	if strings.HasPrefix(strings.ToLower(name), "oauth:") {
		return domain.APIKey{}, "", errors.New("key names starting with oauth: are kept for connected assistants")
	}
	scopes, err := domain.NormalizeAPIScopes(scopes)
	if err != nil {
		return domain.APIKey{}, "", err
	}
	return m.createKey(ctx, domain.APIKey{Name: name, Scopes: scopes})
}

func (m *Manager) createKey(ctx context.Context, key domain.APIKey) (domain.APIKey, string, error) {
	id, token := newKeyToken()
	key.ID = id
	key.Prefix = token[:12]
	key.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := m.Store.CreateAPIKey(ctx, key, hashToken(token)); err != nil {
		return domain.APIKey{}, "", err
	}
	return key, token, nil
}

func (m *Manager) AuthenticateBearer(ctx context.Context, token string) (Principal, error) {
	if !strings.HasPrefix(token, "dky_") {
		return Principal{}, store.ErrNotFound
	}
	k, err := m.Store.LookupAPIKey(ctx, hashToken(token))
	if err != nil {
		return Principal{}, err
	}
	role := domain.RoleViewer
	if slices.Contains(k.Scopes, "admin") {
		role = domain.RoleAdmin
	}
	p := Principal{Actor: "key:" + k.Name, Role: role, AuthMethod: "apikey", Scopes: k.Scopes}
	if k.GrantID != "" {
		p.AuthMethod = "oauth"
		p.GrantID = k.GrantID
		m.Store.TouchOAuthGrant(ctx, k.GrantID)
	}
	return p, nil
}

// --- Connected assistants (OAuth grants) ---

// OAuthTokens is what the token endpoint returns.
type OAuthTokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int
	Scopes       []string
	KeyName      string
}

func newRefreshToken() (string, string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := OAuthRefreshPrefix + base64.RawURLEncoding.EncodeToString(b)
	return tok, hex.EncodeToString(hashToken(tok))
}

// ConnectAssistant records an approved assistant and issues its first
// tokens: an access token valid for an hour on MCP only, and a refresh
// token.
func (m *Manager) ConnectAssistant(ctx context.Context, clientID, clientName, actor string, scopes []string) (OAuthTokens, string, error) {
	now := time.Now().UTC()
	idb := make([]byte, 8)
	_, _ = rand.Read(idb)
	refresh, refreshHash := newRefreshToken()
	g := store.OAuthGrant{
		ID:               "grt_" + hex.EncodeToString(idb),
		ClientID:         clientID,
		ClientName:       clientName,
		Actor:            actor,
		Scopes:           scopes,
		CreatedAt:        store.OAuthTime(now),
		ExpiresAt:        store.OAuthTime(now.Add(OAuthGrantLifetime)),
		RefreshExpiresAt: store.OAuthTime(now.Add(OAuthRefreshIdle)),
	}
	if err := m.Store.CreateOAuthGrant(ctx, g, refreshHash); err != nil {
		return OAuthTokens{}, "", err
	}
	t, err := m.issueAccess(ctx, g)
	if err != nil {
		_ = m.Store.DeleteOAuthGrant(ctx, g.ID)
		return OAuthTokens{}, "", err
	}
	t.RefreshToken = refresh
	return t, g.ID, nil
}

// grantKeyName names a grant's access token: "oauth:<client> [<grant>]",
// unique per grant (a grant holds one access token at a time), with the
// client name cut to fit the 64 bytes key names allow.
func grantKeyName(clientName, grantID string) string {
	suffix := " [" + grantID + "]"
	name := "oauth:" + clientName
	for len(name)+len(suffix) > 64 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimSpace(name) + suffix
}

func (m *Manager) issueAccess(ctx context.Context, g store.OAuthGrant) (OAuthTokens, error) {
	life := OAuthAccessLifetime
	if end, err := time.Parse(store.OAuthTimeLayout, g.ExpiresAt); err == nil && time.Until(end) < life {
		life = time.Until(end)
	}
	key, token, err := m.createKey(ctx, domain.APIKey{
		Name:      grantKeyName(g.ClientName, g.ID),
		Scopes:    g.Scopes,
		ExpiresAt: time.Now().UTC().Add(life).Format(time.RFC3339Nano),
		GrantID:   g.ID,
	})
	if err != nil {
		return OAuthTokens{}, err
	}
	return OAuthTokens{AccessToken: token, ExpiresIn: int(life.Seconds()), Scopes: key.Scopes, KeyName: key.Name}, nil
}

// RefreshAssistant exchanges a refresh token for new tokens (rotation: the
// old refresh token is spent, and presenting it again revokes the grant).
func (m *Manager) RefreshAssistant(ctx context.Context, clientID, refreshToken string) (OAuthTokens, store.OAuthGrant, error) {
	if (!strings.HasPrefix(refreshToken, OAuthRefreshPrefix) && !strings.HasPrefix(refreshToken, V1OAuthRefreshPrefix)) || len(refreshToken) > 200 {
		return OAuthTokens{}, store.OAuthGrant{}, store.ErrNotFound
	}
	next, nextHash := newRefreshToken()
	g, err := m.Store.RotateOAuthRefresh(ctx, hex.EncodeToString(hashToken(refreshToken)), nextHash, time.Now().Add(OAuthRefreshIdle))
	if err != nil {
		return OAuthTokens{}, store.OAuthGrant{}, err
	}
	if g.ClientID != clientID {
		// A token presented by another client is treated as stolen.
		return OAuthTokens{}, store.OAuthGrant{}, m.Store.EndOAuthGrant(ctx, g.ID, store.ErrOAuthRefreshReused)
	}
	allowed, err := m.MayHold(ctx, g.Actor, g.Scopes)
	if err != nil {
		return OAuthTokens{}, store.OAuthGrant{}, err
	}
	if !allowed {
		return OAuthTokens{}, store.OAuthGrant{}, m.Store.EndOAuthGrant(ctx, g.ID, store.ErrNotFound)
	}
	t, err := m.issueAccess(ctx, g)
	if err != nil {
		return OAuthTokens{}, store.OAuthGrant{}, err
	}
	t.RefreshToken = next
	return t, g, nil
}

// --- External OIDC SSO (coreos/go-oidc/v3) ---

// CheckOIDC refuses a configuration under which single sign-on would let
// nobody administer the server.
func (m *Manager) CheckOIDC(ctx context.Context, cfg *domain.OIDCConfig) error {
	found, err := m.HasLocalAdmin(ctx)
	if err != nil {
		return err
	}
	return cfg.Validate(found)
}

// ssoRulesFlag holds a hash of the single sign-on rules people signed in
// under.
const ssoRulesFlag = "sso_rules"

// ApplySSORules signs out everyone who came in through single sign-on, with
// their assistants, when its rules are not the ones they came in under,
// whichever way the settings changed: the page, an import or the declarative
// file.
func (m *Manager) ApplySSORules(ctx context.Context) error {
	now, err := m.ssoRules(ctx)
	if err != nil {
		return err
	}
	before, err := m.Store.GetMetaFlag(ctx, ssoRulesFlag)
	if err != nil || before == now {
		return err
	}
	if before != "" {
		if err := m.RevokeSSO(ctx); err != nil {
			return err
		}
	}
	return m.Store.SetMetaFlag(ctx, ssoRulesFlag, now)
}

// ssoRules is a hash of the single sign-on rules in force.
func (m *Manager) ssoRules(ctx context.Context) (string, error) {
	cfg, err := m.Store.GetConfig(ctx)
	if err != nil {
		return "", err
	}
	var rules domain.OIDCConfig
	if cfg.OIDC != nil && cfg.OIDC.Enabled {
		rules = *cfg.OIDC
		rules.Name, rules.HasSecret = "", false
	}
	raw, err := json.Marshal(rules)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hashToken(string(raw))), nil
}

const (
	// oidcSignInTime is how long a person may take at the provider.
	oidcSignInTime = 10 * time.Minute
	// maxOIDCUsed bounds the remembered states. Past it the oldest makes
	// room: it could come back a second time then, but the provider takes
	// its code only once.
	maxOIDCUsed = 1024
)

// oidcMAC derives a value from a state that only this process can make.
func (m *Manager) oidcMAC(use, state string) []byte {
	h := hmac.New(sha256.New, m.oidcKey)
	h.Write([]byte(use + ":" + state))
	return h.Sum(nil)
}

// newOIDCState makes the state of a sign-in: random bytes, the time and a
// signature.
func (m *Manager) newOIDCState(now time.Time) string {
	b := make([]byte, 18, 26)
	_, _ = rand.Read(b)
	body := base64.RawURLEncoding.EncodeToString(binary.BigEndian.AppendUint64(b, uint64(now.Unix())))
	return body + "." + base64.RawURLEncoding.EncodeToString(m.oidcMAC("state", body)[:16])
}

// takeOIDCState reports whether state is one of newOIDCState's, still in
// time and back for the first time.
func (m *Manager) takeOIDCState(state string, now time.Time) bool {
	body, sig, _ := strings.Cut(state, ".")
	if subtle.ConstantTimeCompare([]byte(sig), []byte(base64.RawURLEncoding.EncodeToString(m.oidcMAC("state", body)[:16]))) != 1 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(raw) != 26 || now.Sub(time.Unix(int64(binary.BigEndian.Uint64(raw[18:])), 0)) > oidcSignInTime {
		return false
	}
	m.oidcMu.Lock()
	defer m.oidcMu.Unlock()
	if _, used := m.oidcUsed[state]; used {
		return false
	}
	oldest := ""
	for k, at := range m.oidcUsed {
		if now.Sub(at) > oidcSignInTime {
			delete(m.oidcUsed, k)
		} else if oldest == "" || at.Before(m.oidcUsed[oldest]) {
			oldest = k
		}
	}
	if len(m.oidcUsed) >= maxOIDCUsed {
		delete(m.oidcUsed, oldest)
	}
	m.oidcUsed[state] = now
	return true
}

// oidcSecrets are the PKCE verifier and the nonce that belong to state.
func (m *Manager) oidcSecrets(state string) (verifier, nonce string) {
	return base64.RawURLEncoding.EncodeToString(m.oidcMAC("verifier", state)), base64.RawURLEncoding.EncodeToString(m.oidcMAC("nonce", state))
}

// StartOIDC begins a sign-in. It returns the provider's address to send the
// browser to and the state the same browser must come back with. Nothing is
// kept meanwhile: anyone can start one, and a list of them could be filled to
// push out everybody else's.
func (m *Manager) StartOIDC(ctx context.Context) (authURL, state string, err error) {
	_, oauthCfg, _, err := m.loadOIDC(ctx)
	if err != nil {
		return "", "", err
	}
	state = m.newOIDCState(time.Now())
	verifier, nonce := m.oidcSecrets(state)
	authURL = oauthCfg.AuthCodeURL(
		state,
		oauth2.S256ChallengeOption(verifier),
		gooidc.Nonce(nonce),
	)
	return authURL, state, nil
}

// flexBool reads a claim providers send as true or "true".
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	switch t := v.(type) {
	case bool:
		*b = flexBool(t)
	case string:
		*b = flexBool(strings.EqualFold(t, "true"))
	}
	return nil
}

// flexStrings reads a claim providers send as a list or a single string.
type flexStrings []string

func (s *flexStrings) UnmarshalJSON(data []byte) error {
	var list []string
	if err := json.Unmarshal(data, &list); err == nil {
		*s = list
		return nil
	}
	var one string
	if err := json.Unmarshal(data, &one); err == nil && one != "" {
		*s = []string{one}
	}
	return nil
}

type rawClaims struct {
	Sub           string      `json:"sub"`
	Email         string      `json:"email"`
	EmailVerified flexBool    `json:"email_verified"`
	Groups        flexStrings `json:"groups"`
}

// OIDCResult is a finished sign-in: the session, or why there is none.
type OIDCResult struct {
	Token string
	Actor string
	Role  string
}

// oidcActor names a provider account: its verified email, which share
// accounts can be linked to, or else its subject.
func oidcActor(c domain.OIDCClaims) string {
	if e := c.VerifiedEmail(); e != "" {
		return strings.ToLower(e)
	}
	return "sub:" + c.Subject
}

// discoveryError is why the provider could not be asked for its settings, for
// whoever signs in: without its address, which can hold a login, and without
// the page it sent.
func discoveryError(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) && failed.Op != "parse" {
		return fmt.Errorf("oidc discovery: the identity provider cannot be reached: %w", failed.Err)
	}
	return errors.New("oidc discovery: the address of the identity provider is wrong, or it gave no valid answer")
}

// exchangeError is why the provider gave no token. It is shown to whoever signs
// in and stands in the audit log, so it has neither the page the provider sent
// nor the secrets of the request, which a provider may repeat.
func exchangeError(err error, secrets ...string) string {
	text := err.Error()
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) && refused.ErrorCode == "" && refused.Response != nil {
		text = "oauth2: cannot fetch token: " + refused.Response.Status
	}
	for _, s := range secrets {
		if len(s) < 4 {
			continue
		}
		for _, form := range []string{s, url.QueryEscape(s), url.PathEscape(s)} {
			text = strings.ReplaceAll(text, form, "[hidden]")
		}
	}
	return text
}

// CompleteOIDC verifies the provider's answer and applies the configured
// rules. An account matching no rule gets ErrOIDCRefused and no session; the
// returned actor still names it for the audit log.
func (m *Manager) CompleteOIDC(ctx context.Context, state, code string) (OIDCResult, error) {
	if !m.takeOIDCState(state, time.Now()) {
		return OIDCResult{}, errors.New("invalid or expired OIDC state")
	}
	pkce, nonce := m.oidcSecrets(state)
	rules, err := m.ssoRules(ctx)
	if err != nil {
		return OIDCResult{}, err
	}
	cfg, oauthCfg, provider, err := m.loadOIDC(ctx)
	if err != nil {
		return OIDCResult{}, err
	}
	tok, err := oauthCfg.Exchange(ctx, code, oauth2.VerifierOption(pkce))
	if err != nil {
		return OIDCResult{}, errors.New("oidc token exchange: " + exchangeError(err, code, pkce, oauthCfg.ClientSecret))
	}
	rawID, ok := tok.Extra("id_token").(string)
	if !ok || rawID == "" {
		return OIDCResult{}, errors.New("oidc provider returned no id_token")
	}
	verifier := provider.Verifier(&gooidc.Config{ClientID: cfg.ClientID})
	idToken, err := verifier.Verify(ctx, rawID)
	if err != nil {
		return OIDCResult{}, fmt.Errorf("verify id_token: %w", err)
	}
	if idToken.Nonce != nonce {
		return OIDCResult{}, errors.New("oidc nonce mismatch")
	}
	var rc rawClaims
	if err := idToken.Claims(&rc); err != nil {
		return OIDCResult{}, err
	}
	claims := domain.OIDCClaims{Subject: idToken.Subject, Email: rc.Email, EmailVerified: bool(rc.EmailVerified), Groups: rc.Groups}
	// Fill email or groups from userinfo when the ID token lacks them. Its
	// answer counts only for the same subject (OIDC Core 5.3.2).
	if claims.Email == "" || len(claims.Groups) == 0 {
		if ui, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(tok)); err == nil && ui.Subject == idToken.Subject {
			var uc rawClaims
			if ui.Claims(&uc) == nil {
				if claims.Email == "" {
					claims.Email = uc.Email
					claims.EmailVerified = bool(uc.EmailVerified)
				}
				if len(claims.Groups) == 0 {
					claims.Groups = uc.Groups
				}
			}
		}
	}
	actor := oidcActor(claims)
	role := cfg.RoleFor(claims)
	if err := m.revokeExcessGrants(ctx, actor, role); err != nil {
		return OIDCResult{}, err
	}
	if role == "" {
		return OIDCResult{Actor: actor}, ErrOIDCRefused
	}
	if err := m.Store.RecordSSOSignIn(ctx, cfg.Issuer, claims.Subject, actor, role); err != nil {
		if errors.Is(err, store.ErrBlocked) {
			return OIDCResult{Actor: actor}, ErrOIDCBlocked
		}
		return OIDCResult{}, err
	}
	sessionToken, err := m.IssueSession(ctx, actor, role, "oidc")
	if err != nil {
		return OIDCResult{}, err
	}
	// The provider takes a while to answer. Whoever changed the rules meanwhile
	// may have signed everyone out before this session was there.
	if now, err := m.ssoRules(ctx); err != nil || now != rules {
		_ = m.RevokeCookie(ctx, sessionToken)
		return OIDCResult{Actor: actor}, errors.New("the single sign-on settings changed during this sign-in; sign in again")
	}
	return OIDCResult{Token: sessionToken, Actor: actor, Role: role}, nil
}

// oidcProvider returns the issuer's discovery answer, kept for a while so
// that starting sign-ins does not make this server flood the provider. Its
// keys are fetched again by the library when they change.
func (m *Manager) oidcProvider(ctx context.Context, issuer string) (*gooidc.Provider, error) {
	m.oidcMu.Lock()
	p, fresh := m.oidcProv, m.oidcProvIssuer == issuer && time.Since(m.oidcProvAt) < 10*time.Minute
	m.oidcMu.Unlock()
	if fresh && p != nil {
		return p, nil
	}
	// The provider outlives this request, so it keeps none of its deadline.
	p, err := gooidc.NewProvider(gooidc.ClientContext(context.WithoutCancel(ctx), &http.Client{Timeout: 15 * time.Second}), issuer)
	if err != nil {
		return nil, err
	}
	m.oidcMu.Lock()
	m.oidcProv, m.oidcProvIssuer, m.oidcProvAt = p, issuer, time.Now()
	m.oidcMu.Unlock()
	return p, nil
}

func (m *Manager) loadOIDC(ctx context.Context) (*domain.OIDCConfig, *oauth2.Config, *gooidc.Provider, error) {
	sysCfg, err := m.Store.GetConfig(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if sysCfg.OIDC == nil || !sysCfg.OIDC.Enabled || sysCfg.OIDC.Issuer == "" {
		return nil, nil, nil, errors.New("OIDC is not enabled")
	}
	secretBytes, err := m.Store.GetSecret(ctx, OIDCSecretName)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, err
	}
	provider, err := m.oidcProvider(ctx, sysCfg.OIDC.Issuer)
	if err != nil {
		return nil, nil, nil, discoveryError(err)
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
