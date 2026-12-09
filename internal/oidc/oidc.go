// Package oidc is the relying-party side of OpenID Connect that diskyard
// needs: authorization code flow with PKCE, and verification of the ID token.
// It is deliberately narrow: two signature algorithms, one flow, no refresh
// tokens, no userinfo endpoint.
package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	maxBody    = 1 << 20
	leeway     = 60 * time.Second
	minRefetch = time.Minute
	scopes     = "openid profile email groups"
)

// Config is what the relying party needs to know about itself and the
// provider.
type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string // empty for a public client
	RedirectURL  string
}

// Provider talks to one OpenID provider. It is safe for concurrent use.
type Provider struct {
	cfg    Config
	client *http.Client
	// Now is replaceable so tests can move the clock.
	Now func() time.Time

	mu        sync.Mutex
	disc      *discovery
	keys      map[string]crypto.PublicKey
	keysFetch time.Time
}

type discovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

// New returns a provider client. Nothing is fetched until first use, so a
// provider that is down does not stop diskyard from starting.
func New(cfg Config) *Provider {
	return &Provider{
		cfg: cfg,
		Now: time.Now,
		client: &http.Client{
			Timeout: 10 * time.Second,
			// A redirect to another host could hand the token request,
			// with the client secret, to someone else.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
					return fmt.Errorf("refusing to follow a redirect to %s", req.URL.Host)
				}
				return nil
			},
		},
	}
}

// Error is a failure whose message is safe to show and to log: it never
// contains a token, code or secret.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func fail(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

// clean shortens provider-supplied text and drops control characters, so it
// can go into a log line or an error page as it is.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func (p *Provider) get(ctx context.Context, rawURL string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	return p.do(req, v)
}

// do sends req and decodes a JSON reply of at most maxBody bytes.
func (p *Provider) do(req *http.Request, v any) error {
	resp, err := p.client.Do(req)
	if err != nil {
		// The error names the URL and the network failure; neither is secret.
		return fail("the sign-in provider could not be reached: %v", err)
	}
	defer func() { _ = resp.Body.Close() }() // body fully read or abandoned; nothing to report
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return fail("reading the sign-in provider's reply failed: %v", err)
	}
	if len(body) > maxBody {
		return fail("the sign-in provider's reply is larger than 1 MiB")
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error != "" {
			return fail("the sign-in provider refused: %s %s", clean(e.Error), clean(e.Description))
		}
		return fail("the sign-in provider answered HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fail("the sign-in provider's reply is not valid JSON")
	}
	return nil
}

// endpointOK applies the same rule as the configured URLs: https, or http to
// this machine only.
func endpointOK(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	host := u.Hostname()
	return u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}

// discover fetches the provider metadata once. A failure is not cached, so
// the next sign-in tries again.
func (p *Provider) discover(ctx context.Context) (*discovery, error) {
	p.mu.Lock()
	d := p.disc
	p.mu.Unlock()
	if d != nil {
		return d, nil
	}
	var doc discovery
	if err := p.get(ctx, strings.TrimSuffix(p.cfg.Issuer, "/")+"/.well-known/openid-configuration", &doc); err != nil {
		return nil, err
	}
	if doc.Issuer != p.cfg.Issuer {
		return nil, fail("the sign-in provider says its issuer is %q, but the config says %q", clean(doc.Issuer), p.cfg.Issuer)
	}
	for _, e := range []string{doc.AuthorizationEndpoint, doc.TokenEndpoint, doc.JWKSURI} {
		if !endpointOK(e) {
			return nil, fail("the sign-in provider lists an endpoint that is not https: %q", clean(e))
		}
	}
	p.mu.Lock()
	p.disc = &doc
	p.mu.Unlock()
	return &doc, nil
}

// Random returns 32 random bytes, base64url-encoded, for state, nonce and the
// PKCE verifier.
func Random() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Challenge is the PKCE S256 challenge for a verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// AuthURL is where to send the browser to sign in.
func (p *Provider) AuthURL(ctx context.Context, state, nonce, verifier string) (string, error) {
	d, err := p.discover(ctx)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(d.AuthorizationEndpoint)
	if err != nil {
		return "", fail("the sign-in provider's authorization endpoint is not a URL")
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", p.cfg.ClientID)
	q.Set("redirect_uri", p.cfg.RedirectURL)
	q.Set("scope", scopes)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", Challenge(verifier))
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Exchange trades an authorization code for the raw ID token.
func (p *Provider) Exchange(ctx context.Context, code, verifier string) (string, error) {
	d, err := p.discover(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.cfg.RedirectURL},
		"code_verifier": {verifier},
	}
	if p.cfg.ClientSecret == "" {
		form.Set("client_id", p.cfg.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if p.cfg.ClientSecret != "" {
		// client_secret_basic: RFC 6749 2.3.1 form-encodes both parts first.
		req.SetBasicAuth(url.QueryEscape(p.cfg.ClientID), url.QueryEscape(p.cfg.ClientSecret))
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := p.do(req, &tok); err != nil {
		return "", err
	}
	if tok.IDToken == "" {
		return "", fail("the sign-in provider returned no ID token")
	}
	return tok.IDToken, nil
}

// Claims are the parts of the ID token diskyard uses.
type Claims struct {
	Subject       string
	Email         string
	EmailVerified bool
	Groups        []string
	// Username is the provider's preferred_username claim, as it was sent:
	// the name a person's own share account would be called.
	Username string
}

type rawClaims struct {
	Iss           string          `json:"iss"`
	Sub           string          `json:"sub"`
	Aud           json.RawMessage `json:"aud"`
	Azp           string          `json:"azp"`
	Exp           *json.Number    `json:"exp"`
	Iat           *json.Number    `json:"iat"`
	Nonce         string          `json:"nonce"`
	Email         string          `json:"email"`
	EmailVerified bool            `json:"email_verified"`
	Groups        []string        `json:"groups"`
	Username      string          `json:"preferred_username"`
}

func audience(raw json.RawMessage) ([]string, error) {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, err
	}
	return many, nil
}

func numericDate(n *json.Number) (time.Time, bool) {
	if n == nil {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}

// Verify checks a raw ID token: signature, issuer, audience, times and nonce.
func (p *Provider) Verify(ctx context.Context, raw, nonce string) (*Claims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, fail("the ID token is not a signed JWT")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(hb, &header) != nil {
		return nil, fail("the ID token header is damaged")
	}
	// Only the two algorithms providers actually use; in particular never
	// "none", and never an HMAC that would make the public key a secret.
	if header.Alg != "RS256" && header.Alg != "ES256" {
		return nil, fail("the ID token uses signature algorithm %q, which diskyard does not accept", clean(header.Alg))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fail("the ID token signature is damaged")
	}
	key, err := p.key(ctx, header.Kid, header.Alg)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !verifySig(key, header.Alg, digest[:], sig) {
		return nil, fail("the ID token signature is not valid")
	}

	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fail("the ID token payload is damaged")
	}
	var c rawClaims
	dec := json.NewDecoder(strings.NewReader(string(pb)))
	dec.UseNumber()
	if err := dec.Decode(&c); err != nil {
		return nil, fail("the ID token payload is damaged")
	}
	if c.Iss != p.cfg.Issuer {
		return nil, fail("the ID token was issued by %q, not the configured provider", clean(c.Iss))
	}
	aud, err := audience(c.Aud)
	if err != nil || !contains(aud, p.cfg.ClientID) {
		return nil, fail("the ID token is not meant for this client")
	}
	if (len(aud) > 1 || c.Azp != "") && c.Azp != p.cfg.ClientID {
		return nil, fail("the ID token was issued to another party (azp)")
	}
	now := p.Now()
	exp, ok := numericDate(c.Exp)
	if !ok {
		return nil, fail("the ID token has no expiry")
	}
	if !now.Before(exp.Add(leeway)) {
		return nil, fail("the ID token has expired")
	}
	iat, ok := numericDate(c.Iat)
	if !ok || iat.After(now.Add(leeway)) {
		return nil, fail("the ID token's issue time is missing or in the future")
	}
	if subtle.ConstantTimeCompare([]byte(c.Nonce), []byte(nonce)) != 1 || nonce == "" {
		return nil, fail("the ID token does not belong to this sign-in (nonce mismatch)")
	}
	if c.Sub == "" {
		return nil, fail("the ID token has no subject")
	}
	return &Claims{Subject: c.Sub, Email: c.Email, EmailVerified: c.EmailVerified, Groups: c.Groups, Username: c.Username}, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func verifySig(key crypto.PublicKey, alg string, digest, sig []byte) bool {
	switch k := key.(type) {
	case *rsa.PublicKey:
		return alg == "RS256" && rsa.VerifyPKCS1v15(k, crypto.SHA256, digest, sig) == nil
	case *ecdsa.PublicKey:
		if alg != "ES256" || len(sig) != 64 {
			return false
		}
		r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(k, digest, r, s)
	}
	return false
}

// key finds the verification key. An unknown kid usually means the provider
// rotated its keys, so the set is fetched again, but at most once a minute so
// forged tokens cannot make diskyard hammer the provider.
func (p *Provider) key(ctx context.Context, kid, alg string) (crypto.PublicKey, error) {
	p.mu.Lock()
	keys, fetched := p.keys, p.keysFetch
	p.mu.Unlock()
	k, ok := pick(keys, kid, alg)
	if !ok && (keys == nil || p.Now().Sub(fetched) >= minRefetch) {
		var err error
		if keys, err = p.fetchKeys(ctx); err != nil {
			return nil, err
		}
		k, ok = pick(keys, kid, alg)
	}
	if !ok {
		return nil, fail("the ID token is signed with a key the provider does not publish")
	}
	return k, nil
}

func pick(keys map[string]crypto.PublicKey, kid, alg string) (crypto.PublicKey, bool) {
	match := func(k crypto.PublicKey) bool {
		_, isRSA := k.(*rsa.PublicKey)
		return isRSA == (alg == "RS256")
	}
	if kid != "" {
		k, ok := keys[kid]
		return k, ok && match(k)
	}
	// No kid: acceptable only when exactly one key could have signed it.
	var found crypto.PublicKey
	for _, k := range keys {
		if match(k) {
			if found != nil {
				return nil, false
			}
			found = k
		}
	}
	return found, found != nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func (p *Provider) fetchKeys(ctx context.Context) (map[string]crypto.PublicKey, error) {
	d, err := p.discover(ctx)
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	// Recorded before the fetch, so a failing provider is also rate-limited.
	p.mu.Lock()
	p.keysFetch = p.Now()
	p.mu.Unlock()
	if err := p.get(ctx, d.JWKSURI, &set); err != nil {
		return nil, err
	}
	keys := map[string]crypto.PublicKey{}
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if pub, err := parseJWK(k); err == nil {
			keys[k.Kid] = pub
		}
	}
	p.mu.Lock()
	p.keys = keys
	p.mu.Unlock()
	return keys, nil
}

func b64int(s string) (*big.Int, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(b), nil
}

func parseJWK(k jwk) (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err1 := b64int(k.N)
		e, err2 := b64int(k.E)
		if err1 != nil || err2 != nil || !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31 {
			return nil, errors.New("bad RSA key")
		}
		if n.BitLen() < 2048 {
			return nil, errors.New("RSA key shorter than 2048 bits")
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	case "EC":
		if k.Crv != "P-256" {
			return nil, errors.New("unsupported curve")
		}
		x, err1 := b64int(k.X)
		y, err2 := b64int(k.Y)
		if err1 != nil || err2 != nil {
			return nil, errors.New("bad EC key")
		}
		pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
		// Reject points off the curve: verifying against one is unsafe.
		if _, err := pub.ECDH(); err != nil {
			return nil, errors.New("EC key is not on the curve")
		}
		return pub, nil
	}
	return nil, errors.New("unsupported key type")
}

// Allow lists who may become admin.
type Allow struct {
	Subjects, Emails, Groups []string
}

// Authorize reports whether the claims match an allow list. An email counts
// only when the provider says it is verified, otherwise anyone could put the
// admin's address on a new account.
func (a Allow) Authorize(c *Claims) bool {
	if contains(a.Subjects, c.Subject) {
		return true
	}
	if c.EmailVerified && c.Email != "" {
		for _, e := range a.Emails {
			if strings.EqualFold(e, c.Email) {
				return true
			}
		}
	}
	for _, g := range c.Groups {
		if contains(a.Groups, g) {
			return true
		}
	}
	return false
}
