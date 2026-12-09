// Package devidp is a fake OpenID provider for "serve --dev" and for tests.
// Its authorize endpoint signs in a fixed subject at once, without asking
// anything. It is only ever mounted by dev mode and tests; nothing in a normal
// "serve" reaches it.
package devidp

import (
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
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Provider serves the endpoints under the path of its Issuer URL.
type Provider struct {
	Issuer       string
	ClientID     string
	ClientSecret string // when set, the token endpoint requires it (basic auth)
	RedirectURL  string

	// The account that signs in.
	Subject       string
	Email         string
	EmailVerified bool
	Groups        []string
	// Username is sent as the preferred_username claim: the name a share
	// account of their own would be given.
	Username string

	// Test hooks, all optional.
	Claims func(map[string]any) // edit the ID token claims before signing
	Header func(map[string]any) // edit the JOSE header before signing
	Token  func(string) string  // replace the finished ID token
	Now    func() time.Time

	mu         sync.Mutex
	key        crypto.Signer
	kid        string
	codes      map[string]grant
	jwksServed int
}

type grant struct {
	nonce, challenge, redirect string
	expires                    time.Time
}

// New returns a provider signing with a fresh ES256 key.
func New(issuer, clientID, redirectURL string) (*Provider, error) {
	p := &Provider{Issuer: issuer, ClientID: clientID, RedirectURL: redirectURL, Now: time.Now, codes: map[string]grant{}}
	if err := p.Rotate(); err != nil {
		return nil, err
	}
	return p, nil
}

// Rotate replaces the signing key with a new ES256 key and key id.
func (p *Provider) Rotate() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	return p.SetKey(key)
}

// SetKey signs with key (an *ecdsa.PrivateKey on P-256 or an
// *rsa.PrivateKey) under a new key id.
func (p *Provider) SetKey(key crypto.Signer) error {
	switch key.(type) {
	case *ecdsa.PrivateKey, *rsa.PrivateKey:
	default:
		return errors.New("devidp: unsupported key type")
	}
	kid, err := random()
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.key, p.kid = key, kid[:12]
	return nil
}

// JWKSServed counts how often the key set was fetched.
func (p *Provider) JWKSServed() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.jwksServed
}

func random() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (p *Provider) base() string { return strings.TrimSuffix(p.Issuer, "/") }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // dev only; a lost client is not an error worth more
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(p.base())
	if err != nil {
		http.Error(w, "bad issuer", http.StatusInternalServerError)
		return
	}
	switch strings.TrimPrefix(r.URL.Path, strings.TrimSuffix(u.Path, "/")) {
	case "/.well-known/openid-configuration":
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                p.Issuer,
			"authorization_endpoint":                p.base() + "/authorize",
			"token_endpoint":                        p.base() + "/token",
			"jwks_uri":                              p.base() + "/jwks",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"ES256", "RS256"},
			"code_challenge_methods_supported":      []string{"S256"},
		})
	case "/authorize":
		p.authorize(w, r)
	case "/token":
		p.token(w, r)
	case "/jwks":
		p.jwks(w)
	default:
		http.NotFound(w, r)
	}
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case q.Get("response_type") != "code":
		http.Error(w, "response_type must be code", http.StatusBadRequest)
		return
	case q.Get("client_id") != p.ClientID:
		http.Error(w, "unknown client_id", http.StatusBadRequest)
		return
	case q.Get("redirect_uri") != p.RedirectURL:
		http.Error(w, "redirect_uri does not match", http.StatusBadRequest)
		return
	case q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		http.Error(w, "PKCE S256 is required", http.StatusBadRequest)
		return
	case !strings.Contains(" "+q.Get("scope")+" ", " openid "):
		http.Error(w, "scope must include openid", http.StatusBadRequest)
		return
	}
	code, err := random()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	p.mu.Lock()
	p.codes[code] = grant{nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), expires: p.Now().Add(time.Minute)}
	p.mu.Unlock()
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	bq := back.Query()
	bq.Set("code", code)
	bq.Set("state", q.Get("state"))
	back.RawQuery = bq.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST only")
		return
	}
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "bad form")
		return
	}
	if p.ClientSecret != "" {
		id, secret, ok := r.BasicAuth()
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
		if !ok || id != p.ClientID || subtle.ConstantTimeCompare([]byte(secret), []byte(p.ClientSecret)) != 1 {
			oauthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
			return
		}
	} else if r.PostForm.Get("client_id") != p.ClientID {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client")
		return
	}
	code := r.PostForm.Get("code")
	p.mu.Lock()
	g, ok := p.codes[code]
	delete(p.codes, code)
	p.mu.Unlock()
	switch {
	case r.PostForm.Get("grant_type") != "authorization_code":
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "")
		return
	case !ok || p.Now().After(g.expires):
		oauthError(w, http.StatusBadRequest, "invalid_grant", "unknown or used code")
		return
	case r.PostForm.Get("redirect_uri") != g.redirect:
		oauthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match")
		return
	case challenge(r.PostForm.Get("code_verifier")) != g.challenge:
		oauthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	}
	idToken, err := p.IDToken(g.nonce)
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": "dev-access-token", "token_type": "Bearer", "expires_in": 300, "id_token": idToken,
	})
}

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// IDToken signs an ID token for the configured subject with the given nonce.
func (p *Provider) IDToken(nonce string) (string, error) {
	now := p.Now()
	claims := map[string]any{
		"iss": p.Issuer, "sub": p.Subject, "aud": p.ClientID, "nonce": nonce,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	}
	if p.Email != "" {
		claims["email"] = p.Email
		claims["email_verified"] = p.EmailVerified
	}
	if p.Groups != nil {
		claims["groups"] = p.Groups
	}
	if p.Username != "" {
		claims["preferred_username"] = p.Username
	}
	if p.Claims != nil {
		p.Claims(claims)
	}
	p.mu.Lock()
	key, kid := p.key, p.kid
	p.mu.Unlock()
	tok, err := Sign(key, kid, claims, p.Header)
	if err != nil {
		return "", err
	}
	if p.Token != nil {
		tok = p.Token(tok)
	}
	return tok, nil
}

// Sign makes a compact JWS of claims with key: ES256 for a P-256 key, RS256
// for an RSA key. editHeader, if set, may change the header first.
func Sign(key crypto.Signer, kid string, claims map[string]any, editHeader func(map[string]any)) (string, error) {
	header := map[string]any{"typ": "JWT", "kid": kid}
	switch key.(type) {
	case *ecdsa.PrivateKey:
		header["alg"] = "ES256"
	case *rsa.PrivateKey:
		header["alg"] = "RS256"
	default:
		return "", errors.New("devidp: unsupported key type")
	}
	if editHeader != nil {
		editHeader(header)
	}
	hb, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	digest := sha256.Sum256([]byte(input))
	var sig []byte
	switch k := key.(type) {
	case *ecdsa.PrivateKey:
		r, s, err := ecdsa.Sign(rand.Reader, k, digest[:])
		if err != nil {
			return "", err
		}
		sig = make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
	case *rsa.PrivateKey:
		if sig, err = rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, digest[:]); err != nil {
			return "", err
		}
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func b64(i *big.Int, size int) string {
	b := make([]byte, size)
	i.FillBytes(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (p *Provider) jwks(w http.ResponseWriter) {
	p.mu.Lock()
	p.jwksServed++
	key, kid := p.key, p.kid
	p.mu.Unlock()
	var jwk map[string]string
	switch k := key.Public().(type) {
	case *ecdsa.PublicKey:
		jwk = map[string]string{"kty": "EC", "crv": "P-256", "x": b64(k.X, 32), "y": b64(k.Y, 32), "alg": "ES256"}
	case *rsa.PublicKey:
		jwk = map[string]string{"kty": "RSA", "n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()), "alg": "RS256"}
	default:
		http.Error(w, fmt.Sprintf("unsupported key %T", k), http.StatusInternalServerError)
		return
	}
	jwk["kid"], jwk["use"] = kid, "sig"
	writeJSON(w, http.StatusOK, map[string]any{"keys": []any{jwk}})
}
