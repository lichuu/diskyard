package web_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

// fakeIdP is a minimal OpenID Connect provider for tests: discovery, JWKS,
// a token endpoint that returns an RS256 ID token carrying the claims set
// with next, and a userinfo endpoint returning the same claims.
type fakeIdP struct {
	srv      *httptest.Server
	key      *rsa.PrivateKey
	clientID string

	mu     sync.Mutex
	claims map[string]any
	// proof is the code_verifier of the last token request.
	proof string
	// onToken, if set, runs while the token endpoint answers.
	onToken func()
	// refuse, if set, answers at the token endpoint.
	refuse http.HandlerFunc
}

func newFakeIdP(t *testing.T, clientID string) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{key: key, clientID: clientID}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		iss := f.srv.URL
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                iss,
			"authorization_endpoint":                iss + "/authorize",
			"token_endpoint":                        iss + "/token",
			"userinfo_endpoint":                     iss + "/userinfo",
			"jwks_uri":                              iss + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		pub := f.key.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.proof = r.FormValue("code_verifier")
		f.mu.Unlock()
		if f.onToken != nil {
			f.onToken()
		}
		if f.refuse != nil {
			f.refuse(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "fake-access",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     f.idToken(t),
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		c := map[string]any{}
		for k, v := range f.claims {
			if k != "nonce" {
				c[k] = v
			}
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(c)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) URL() string { return f.srv.URL }

// next sets the claims the next token exchange returns.
func (f *fakeIdP) next(claims map[string]any) {
	f.mu.Lock()
	f.claims = claims
	f.mu.Unlock()
}

func (f *fakeIdP) idToken(t *testing.T) string {
	f.mu.Lock()
	claims := map[string]any{}
	for k, v := range f.claims {
		claims[k] = v
	}
	f.mu.Unlock()
	now := time.Now()
	claims["iss"] = f.srv.URL
	claims["aud"] = f.clientID
	claims["iat"] = now.Unix()
	claims["exp"] = now.Add(5 * time.Minute).Unix()
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "k1"})
	payload, _ := json.Marshal(claims)
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Errorf("sign id token: %v", err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// oidcSignIn runs the browser's side of a sign-in through the real handlers:
// start at /api/v1/auth/oidc/login, have the provider return claims, and
// finish at the callback. It returns the callback response and the session
// cookie, if one was set.
func oidcSignIn(t *testing.T, h http.Handler, idp *fakeIdP, claims map[string]any) (*httptest.ResponseRecorder, *http.Cookie) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?home", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("oidc login: %d %s", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("oidc login redirect: %v", err)
	}
	q := loc.Query()
	c := map[string]any{"nonce": q.Get("nonce")}
	for k, v := range claims {
		c[k] = v
	}
	idp.next(c)
	cb := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?state="+url.QueryEscape(q.Get("state"))+"&code=fake-code", nil)
	for _, ck := range rec.Result().Cookies() {
		cb.AddCookie(ck)
	}
	cbRec := httptest.NewRecorder()
	h.ServeHTTP(cbRec, cb)
	idp.mu.Lock()
	proof := idp.proof
	idp.proof = ""
	idp.mu.Unlock()
	if sum := sha256.Sum256([]byte(proof)); proof != "" && base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
		t.Errorf("code_verifier %q does not belong to the code_challenge of the start", proof)
	}
	for _, ck := range cbRec.Result().Cookies() {
		if ck.Name == "diskyard_session" && ck.Value != "" {
			return cbRec, ck
		}
	}
	return cbRec, nil
}
